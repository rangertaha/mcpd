// Package sshprovider is mcpd's built-in "ssh" Terraform provider:
// connectors and provisioners for hosts reachable over SSH.
//
//   - resource ssh_host: how to reach a host (address, user, the names
//     of the secrets to log in with, optional bastion). The host key is
//     pinned on first contact. Agents look the host up in state and run
//     commands on it without knowing any credentials.
//   - resource ssh_exec: runs a command once (again when it, its
//     connection's host, or triggers change); optional destroy_command.
//   - resource ssh_file: places a file, atomically, and keeps it in place.
//   - data ssh_exec: runs a read-only command on every plan.
//   - data ssh_file: reads a file.
package sshprovider

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zclconf/go-cty/cty"
	"golang.org/x/crypto/ssh"

	"github.com/rangertaha/mcpd/internal/connect"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Name is the provider's name; resource types start with "ssh_".
const Name = "ssh"

// Provider is the built-in ssh provider.
type Provider struct {
	m      *connect.Manager
	schema *tfplugin.ProviderSchema
}

// New returns the provider, connecting through m.
func New(m *connect.Manager) *Provider { return &Provider{m: m, schema: Schema()} }

func attr(t cty.Type, use string, desc string) *tfplugin.Attribute {
	a := &tfplugin.Attribute{Type: t, TypeName: t.FriendlyName(), Description: desc}
	switch use {
	case "required":
		a.Required = true
	case "optional":
		a.Optional = true
	case "computed":
		a.Computed = true
	case "optional+computed":
		a.Optional, a.Computed = true, true
	}
	return a
}

func hostAttrs() map[string]*tfplugin.Attribute {
	return map[string]*tfplugin.Attribute{
		"host":                       attr(cty.String, "required", "Hostname or IP address."),
		"port":                       attr(cty.Number, "optional", "SSH port (default 22)."),
		"user":                       attr(cty.String, "required", "User to log in as."),
		"password_secret":            attr(cty.String, "optional", "Name of the secret holding the password."),
		"private_key_secret":         attr(cty.String, "optional", "Name of the secret holding the private key (PEM or OpenSSH)."),
		"passphrase_secret":          attr(cty.String, "optional", "Name of the secret holding the private key's passphrase."),
		"agent":                      attr(cty.Bool, "optional", "Also use the daemon's SSH agent (SSH_AUTH_SOCK)."),
		"host_key":                   attr(cty.String, "optional+computed", "Pinned host key (authorized_keys format). Empty: pinned on first contact."),
		"insecure":                   attr(cty.Bool, "optional", "Accept any host key on every connection. Not recommended."),
		"timeout":                    attr(cty.String, "optional", "Connect timeout, such as 15s (default)."),
		"bastion_host":               attr(cty.String, "optional", "Jump host to connect through."),
		"bastion_port":               attr(cty.Number, "optional", "Jump host port (default 22)."),
		"bastion_user":               attr(cty.String, "optional", "Jump host user (default: user)."),
		"bastion_password_secret":    attr(cty.String, "optional", "Name of the secret holding the jump host password."),
		"bastion_private_key_secret": attr(cty.String, "optional", "Name of the secret holding the jump host private key."),
		"bastion_host_key":           attr(cty.String, "optional+computed", "Pinned jump host key. Empty: pinned on first contact."),
		"id":                         attr(cty.String, "computed", "user@host:port."),
		"fingerprint":                attr(cty.String, "computed", "SHA256 fingerprint of the host key."),
		"system":                     attr(cty.String, "computed", "uname -srm of the host, when it has one."),
		"connection":                 attr(connect.Type, "computed", "Connection details for ssh_exec and ssh_file: ${resource.NAME.connection}."),
	}
}

func execAttrs(resource bool) map[string]*tfplugin.Attribute {
	m := map[string]*tfplugin.Attribute{
		"connection":    attr(connect.Type, "required", "Where to run: ${resource.HOST.connection} of an ssh_host."),
		"command":       attr(cty.String, "required", "Shell command or script (POSIX sh)."),
		"stdin":         attr(cty.String, "optional", "Input for the command."),
		"env":           attr(cty.Map(cty.String), "optional", "Environment variables."),
		"dir":           attr(cty.String, "optional", "Working directory."),
		"timeout":       attr(cty.String, "optional", "Time limit, such as 10m. Default: none."),
		"allow_failure": attr(cty.Bool, "optional", "Record a non-zero exit instead of failing."),
		"exit_code":     attr(cty.Number, "computed", "Exit status."),
		"stdout":        attr(cty.String, "computed", "Standard output (first 1 MiB)."),
		"stderr":        attr(cty.String, "computed", "Standard error (first 1 MiB)."),
	}
	if resource {
		m["id"] = attr(cty.String, "computed", "Run identifier.")
		m["triggers"] = attr(cty.Map(cty.String), "optional", "Any change runs the command again.")
		m["destroy_command"] = attr(cty.String, "optional", "Command to run when the resource is destroyed.")
	}
	return m
}

func fileAttrs() map[string]*tfplugin.Attribute {
	return map[string]*tfplugin.Attribute{
		"connection":      attr(connect.Type, "required", "Where to write: ${resource.HOST.connection} of an ssh_host."),
		"destination":     attr(cty.String, "required", "Absolute path of the file."),
		"content":         attr(cty.String, "optional", "Text content."),
		"content_base64":  attr(cty.String, "optional", "Binary content, base64 encoded."),
		"mode":            attr(cty.String, "optional", "Permissions in octal, such as 0644 (default)."),
		"keep_on_destroy": attr(cty.Bool, "optional", "Leave the file in place when the resource is destroyed."),
		"id":              attr(cty.String, "computed", "host:path."),
		"sha256":          attr(cty.String, "computed", "SHA-256 of the content."),
		"size":            attr(cty.Number, "computed", "Size in bytes."),
	}
}

// Schema returns the provider schema.
func Schema() *tfplugin.ProviderSchema {
	content := attr(cty.String, "computed", "Content as text, when it is valid UTF-8.")
	return &tfplugin.ProviderSchema{
		Provider: &tfplugin.Schema{Block: &tfplugin.Block{}},
		Resources: map[string]*tfplugin.Schema{
			"ssh_host": {Block: &tfplugin.Block{Attributes: hostAttrs(), Description: "A host reachable over SSH. Agents use it by name to run commands and copy files."}},
			"ssh_exec": {Block: &tfplugin.Block{Attributes: execAttrs(true), Description: "Runs a command on a host (a provisioner)."}},
			"ssh_file": {Block: &tfplugin.Block{Attributes: fileAttrs(), Description: "A file placed on a host."}},
		},
		DataSources: map[string]*tfplugin.Schema{
			"ssh_exec": {Block: &tfplugin.Block{Attributes: execAttrs(false), Description: "Runs a read-only command on every plan."}},
			"ssh_file": {Block: &tfplugin.Block{Description: "Reads a file from a host.", Attributes: map[string]*tfplugin.Attribute{
				"connection":     attr(connect.Type, "required", "Where to read: ${resource.HOST.connection} of an ssh_host."),
				"path":           attr(cty.String, "required", "Path of the file."),
				"content":        content,
				"content_base64": attr(cty.String, "computed", "Content, base64 encoded."),
				"sha256":         attr(cty.String, "computed", "SHA-256 of the content."),
				"size":           attr(cty.Number, "computed", "Size in bytes."),
				"mode":           attr(cty.String, "computed", "Permissions in octal."),
			}}},
		},
	}
}

// Schema implements tfplugin.Interface.
func (p *Provider) Schema() *tfplugin.ProviderSchema { return p.schema }

// Configure does nothing: the provider has no settings.
func (p *Provider) Configure(context.Context, cty.Value) (tfplugin.Diagnostics, error) {
	return nil, nil
}

// Close does nothing; connections belong to the manager.
func (p *Provider) Close() {}

func (p *Provider) block(typ string) (*tfplugin.Block, error) {
	s, ok := p.schema.Resources[typ]
	if !ok {
		return nil, fmt.Errorf("provider ssh has no resource type %q", typ)
	}
	return s.Block, nil
}

// connKnown reports whether every connection setting in v is known.
func connKnown(v cty.Value) bool {
	for name := range connect.Type.AttributeTypes() {
		if v.Type().HasAttribute(name) && !v.GetAttr(name).IsWhollyKnown() {
			return false
		}
	}
	return true
}

// targetOf reads a connection from an ssh_host config or a connection attribute.
func targetOf(v cty.Value) (connect.Target, error) {
	m := map[string]cty.Value{}
	for name := range connect.Type.AttributeTypes() {
		if v.Type().HasAttribute(name) {
			av := v.GetAttr(name)
			if !av.IsKnown() {
				av = cty.NullVal(av.Type()) // planned computed values, such as a host_key to pin
			}
			m[name] = av
		}
	}
	return connect.FromValue(cty.ObjectVal(m))
}

// Validate checks settings the schema cannot express.
func (p *Provider) Validate(_ context.Context, what, typ string, cfg cty.Value) (tfplugin.Diagnostics, error) {
	if what == tfplugin.ValidateProvider || cfg.IsNull() || !cfg.IsWhollyKnown() {
		return nil, nil
	}
	diag := func(err error) (tfplugin.Diagnostics, error) {
		return tfplugin.Diagnostics{{Error: true, Summary: err.Error()}}, nil
	}
	switch typ {
	case "ssh_host":
		t, err := targetOf(cfg)
		if err == nil {
			err = t.Validate()
		}
		if err != nil {
			return diag(err)
		}
	case "ssh_file":
		if what == tfplugin.ValidateResource {
			c, b := cfg.GetAttr("content"), cfg.GetAttr("content_base64")
			if c.IsNull() == b.IsNull() {
				return diag(fmt.Errorf("set exactly one of content and content_base64"))
			}
			if !b.IsNull() {
				if _, err := base64.StdEncoding.DecodeString(b.AsString()); err != nil {
					return diag(fmt.Errorf("content_base64: %w", err))
				}
			}
			if _, err := mode(cfg.GetAttr("mode")); err != nil {
				return diag(err)
			}
		}
	}
	for _, k := range []string{"timeout"} {
		if cfg.Type().HasAttribute(k) && !cfg.GetAttr(k).IsNull() {
			if _, err := time.ParseDuration(cfg.GetAttr(k).AsString()); err != nil {
				return diag(fmt.Errorf("timeout: %w", err))
			}
		}
	}
	return nil, nil
}

func mode(v cty.Value) (os.FileMode, error) {
	if v.IsNull() {
		return 0o644, nil
	}
	n, err := strconv.ParseUint(v.AsString(), 8, 32)
	if err != nil || n > 0o7777 {
		return 0, fmt.Errorf("mode %q: want octal permissions such as 0644", v.AsString())
	}
	return os.FileMode(n), nil
}

func str(v cty.Value) string {
	if v.IsNull() || !v.IsKnown() {
		return ""
	}
	return v.AsString()
}

func isTrue(v cty.Value) bool { return !v.IsNull() && v.IsKnown() && v.True() }

// endpoint is what identifies the machine behind a connection: changing
// credentials does not re-run provisioners, moving to another host does.
func endpoint(v cty.Value) string {
	if v.IsNull() || !v.IsKnown() {
		return ""
	}
	t, err := connect.FromValue(v)
	if err != nil {
		return ""
	}
	return t.String()
}

func setComputed(cfg cty.Value, vals map[string]cty.Value) cty.Value {
	m := cfg.AsValueMap()
	for k, v := range vals {
		m[k] = v
	}
	return cty.ObjectVal(m)
}

// Plan plans a change.
func (p *Provider) Plan(_ context.Context, typ string, prior, config cty.Value, _ []byte) (tfplugin.PlanResult, error) {
	b, err := p.block(typ)
	if err != nil {
		return tfplugin.PlanResult{}, err
	}
	if config.IsNull() {
		return tfplugin.PlanResult{Planned: cty.NullVal(b.ImpliedType())}, nil
	}
	unknown := func(keys ...string) map[string]cty.Value {
		out := map[string]cty.Value{}
		for _, k := range keys {
			out[k] = cty.UnknownVal(b.Attributes[k].Type)
		}
		return out
	}
	switch typ {
	case "ssh_host":
		vals := unknown("id", "fingerprint", "system", "connection")
		hk := config.GetAttr("host_key")
		switch {
		case !hk.IsNull():
		case !prior.IsNull() && str(prior.GetAttr("host")) == str(config.GetAttr("host")) && prior.GetAttr("port").RawEquals(config.GetAttr("port")):
			hk = prior.GetAttr("host_key") // keep the key pinned on first contact
		default:
			hk = cty.UnknownVal(cty.String)
		}
		vals["host_key"] = hk
		bk := config.GetAttr("bastion_host_key")
		switch {
		case !bk.IsNull() || config.GetAttr("bastion_host").IsNull():
		case !prior.IsNull() && str(prior.GetAttr("bastion_host")) == str(config.GetAttr("bastion_host")) && prior.GetAttr("bastion_port").RawEquals(config.GetAttr("bastion_port")):
			bk = prior.GetAttr("bastion_host_key")
		default:
			bk = cty.UnknownVal(cty.String)
		}
		vals["bastion_host_key"] = bk
		// What apply will record, when it can be known now: with the host
		// (and bastion) key pinned and the settings known, the connection
		// is known, so its ssh_exec and ssh_file are not planned for
		// replacement on a change that keeps the endpoint.
		planned := setComputed(config, vals)
		if !hk.IsNull() && connKnown(planned) {
			if t, err := targetOf(planned); err == nil {
				vals["id"], vals["connection"] = cty.StringVal(t.String()), t.Value()
			}
		}
		if !prior.IsNull() {
			same := true
			for k := range hostAttrs() {
				if b.Attributes[k].Computed && !b.Attributes[k].Optional {
					continue
				}
				switch k {
				case "host_key":
					same = same && prior.GetAttr(k).RawEquals(hk)
				case "bastion_host_key":
					same = same && prior.GetAttr(k).RawEquals(bk)
				default:
					same = same && prior.GetAttr(k).RawEquals(config.GetAttr(k))
				}
			}
			if same {
				return tfplugin.PlanResult{Planned: prior}, nil
			}
		}
		return tfplugin.PlanResult{Planned: setComputed(config, vals)}, nil

	case "ssh_exec":
		if prior.IsNull() {
			return tfplugin.PlanResult{Planned: setComputed(config, unknown("id", "exit_code", "stdout", "stderr"))}, nil
		}
		var replace [][]string
		for _, k := range []string{"command", "stdin", "env", "dir", "triggers"} {
			if !prior.GetAttr(k).RawEquals(config.GetAttr(k)) {
				replace = append(replace, []string{k})
			}
		}
		if endpoint(prior.GetAttr("connection")) != endpoint(config.GetAttr("connection")) || !config.GetAttr("connection").IsWhollyKnown() {
			replace = append(replace, []string{"connection"})
		}
		if len(replace) > 0 {
			return tfplugin.PlanResult{Planned: setComputed(config, unknown("id", "exit_code", "stdout", "stderr")), RequiresReplace: replace}, nil
		}
		keep := map[string]cty.Value{}
		for _, k := range []string{"id", "exit_code", "stdout", "stderr"} {
			keep[k] = prior.GetAttr(k)
		}
		return tfplugin.PlanResult{Planned: setComputed(config, keep)}, nil

	case "ssh_file":
		if prior.IsNull() {
			return tfplugin.PlanResult{Planned: setComputed(config, unknown("id", "sha256", "size"))}, nil
		}
		var replace [][]string
		if str(prior.GetAttr("destination")) != str(config.GetAttr("destination")) {
			replace = append(replace, []string{"destination"})
		}
		if endpoint(prior.GetAttr("connection")) != endpoint(config.GetAttr("connection")) || !config.GetAttr("connection").IsWhollyKnown() {
			replace = append(replace, []string{"connection"})
		}
		if len(replace) > 0 {
			return tfplugin.PlanResult{Planned: setComputed(config, unknown("id", "sha256", "size")), RequiresReplace: replace}, nil
		}
		content, err := fileContent(config)
		if err != nil || !config.GetAttr("content").IsKnown() || !config.GetAttr("content_base64").IsKnown() {
			return tfplugin.PlanResult{Planned: setComputed(config, unknown("sha256", "size"))}, nil
		}
		vals := map[string]cty.Value{"id": prior.GetAttr("id"), "sha256": cty.StringVal(connect.Sum(content)), "size": cty.NumberIntVal(int64(len(content)))}
		return tfplugin.PlanResult{Planned: setComputed(config, vals)}, nil
	}
	return tfplugin.PlanResult{}, fmt.Errorf("provider ssh has no resource type %q", typ)
}

func fileContent(cfg cty.Value) ([]byte, error) {
	if b := cfg.GetAttr("content_base64"); !b.IsNull() && b.IsKnown() {
		return base64.StdEncoding.DecodeString(b.AsString())
	}
	return []byte(str(cfg.GetAttr("content"))), nil
}

func duration(v cty.Value) time.Duration {
	d, _ := time.ParseDuration(str(v))
	return d
}

func envOf(v cty.Value) map[string]string {
	if v.IsNull() || !v.IsKnown() {
		return nil
	}
	out := map[string]string{}
	for k, e := range v.AsValueMap() {
		out[k] = str(e)
	}
	return out
}

func (p *Provider) exec(ctx context.Context, cfg cty.Value, command string) (*connect.ExecResult, error) {
	t, err := connect.FromValue(cfg.GetAttr("connection"))
	if err != nil {
		return nil, err
	}
	res, err := p.m.Exec(ctx, t, connect.ExecRequest{Command: command, Stdin: str(cfg.GetAttr("stdin")),
		Env: envOf(cfg.GetAttr("env")), Dir: str(cfg.GetAttr("dir")), Timeout: duration(cfg.GetAttr("timeout"))})
	if err != nil {
		return nil, err
	}
	if res.TimedOut {
		return res, fmt.Errorf("%s: command timed out after %s", t, cfg.GetAttr("timeout").AsString())
	}
	if res.ExitCode != 0 && !isTrue(cfg.GetAttr("allow_failure")) {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		if len(msg) > 2000 {
			msg = "..." + msg[len(msg)-2000:]
		}
		return res, fmt.Errorf("%s: exit %d: %s", t, res.ExitCode, msg)
	}
	return res, nil
}

func execState(cfg cty.Value, res *connect.ExecResult, id string) cty.Value {
	vals := map[string]cty.Value{"exit_code": cty.NumberIntVal(int64(res.ExitCode)), "stdout": cty.StringVal(res.Stdout), "stderr": cty.StringVal(res.Stderr)}
	if id != "" {
		vals["id"] = cty.StringVal(id)
	}
	return setComputed(cfg, vals)
}

// Apply carries out a change.
func (p *Provider) Apply(ctx context.Context, typ string, prior, planned, _ cty.Value, _ []byte) (tfplugin.StateResult, error) {
	b, err := p.block(typ)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	null := tfplugin.StateResult{State: cty.NullVal(b.ImpliedType())}
	switch typ {
	case "ssh_host":
		if planned.IsNull() {
			if t, err := targetOf(prior); err == nil {
				p.m.Disconnect(t)
			}
			return null, nil
		}
		t, err := targetOf(planned)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		if !prior.IsNull() {
			if old, err := targetOf(prior); err == nil {
				p.m.Disconnect(old)
			}
		}
		// First contact accepts the keys the host and bastion present;
		// they are pinned in state and verified on every later connection.
		seen, err := p.m.Check(ctx, t)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		if t.HostKey == "" {
			t.HostKey = seen.Host
		} else if t.HostKey != seen.Host {
			return tfplugin.StateResult{}, fmt.Errorf("%s: host key changed", t)
		}
		if t.BastionHost != "" && t.BastionHostKey == "" {
			t.BastionHostKey = seen.Bastion
		}
		key, _ := connect.ParseKey(seen.Host)
		system := ""
		if res, err := p.m.Exec(ctx, t, connect.ExecRequest{Command: "uname -srm", Timeout: 10 * time.Second, MaxOutput: 512}); err == nil && res.ExitCode == 0 {
			system = strings.TrimSpace(res.Stdout)
		}
		return tfplugin.StateResult{State: setComputed(planned, map[string]cty.Value{
			"id": cty.StringVal(t.String()), "host_key": cty.StringVal(t.HostKey), "bastion_host_key": strOrNull(t.BastionHostKey),
			"fingerprint": cty.StringVal(ssh.FingerprintSHA256(key)),
			"system":      cty.StringVal(system), "connection": t.Value(),
		})}, nil

	case "ssh_exec":
		if planned.IsNull() {
			if dc := str(prior.GetAttr("destroy_command")); dc != "" {
				if _, err := p.exec(ctx, prior, dc); err != nil {
					return tfplugin.StateResult{}, fmt.Errorf("destroy_command: %w", err)
				}
			}
			return null, nil
		}
		if !prior.IsNull() && planned.GetAttr("id").IsKnown() {
			return tfplugin.StateResult{State: planned}, nil // settings change only
		}
		res, err := p.exec(ctx, planned, str(planned.GetAttr("command")))
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		return tfplugin.StateResult{State: execState(planned, res, fmt.Sprintf("%s#%d", res.Target, time.Now().UnixNano()))}, nil

	case "ssh_file":
		if planned.IsNull() {
			if !isTrue(prior.GetAttr("keep_on_destroy")) {
				t, err := connect.FromValue(prior.GetAttr("connection"))
				if err != nil {
					return tfplugin.StateResult{}, err
				}
				if err := p.m.Remove(ctx, t, str(prior.GetAttr("destination"))); err != nil {
					return tfplugin.StateResult{}, err
				}
			}
			return null, nil
		}
		t, err := connect.FromValue(planned.GetAttr("connection"))
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		content, err := fileContent(planned)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		md, _ := mode(planned.GetAttr("mode"))
		fi, err := p.m.Upload(ctx, t, str(planned.GetAttr("destination")), content, md)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		return tfplugin.StateResult{State: setComputed(planned, map[string]cty.Value{
			"id": cty.StringVal(t.String() + ":" + fi.Path), "sha256": cty.StringVal(fi.SHA256), "size": cty.NumberIntVal(fi.Size),
		})}, nil
	}
	return tfplugin.StateResult{}, fmt.Errorf("provider ssh has no resource type %q", typ)
}

// Read refreshes state. Files are checked on the host: a deleted or
// changed file is put back on the next apply. Hosts and commands are
// not contacted.
func (p *Provider) Read(ctx context.Context, typ string, current cty.Value, private []byte) (tfplugin.StateResult, error) {
	if typ != "ssh_file" || current.IsNull() {
		return tfplugin.StateResult{State: current, Private: private}, nil
	}
	t, err := connect.FromValue(current.GetAttr("connection"))
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	path := str(current.GetAttr("destination"))
	fi, err := p.m.Stat(ctx, t, path)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	if fi == nil {
		b, _ := p.block(typ)
		return tfplugin.StateResult{State: cty.NullVal(b.ImpliedType())}, nil
	}
	sum := str(current.GetAttr("sha256"))
	if fi.Size <= 8<<20 {
		if content, got, err := p.m.Download(ctx, t, path, 8<<20); err == nil {
			sum = got.SHA256
			_ = content
		}
	}
	return tfplugin.StateResult{State: setComputed(current, map[string]cty.Value{"sha256": cty.StringVal(sum), "size": cty.NumberIntVal(fi.Size)}), Private: private}, nil
}

// Upgrade decodes stored state; the schema has one version.
func (p *Provider) Upgrade(_ context.Context, typ string, _ int64, stateJSON []byte) (tfplugin.StateResult, error) {
	b, err := p.block(typ)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	v, err := tfplugin.ValueFromState(b, stateJSON)
	return tfplugin.StateResult{State: v}, err
}

// ReadData reads ssh_exec or ssh_file.
func (p *Provider) ReadData(ctx context.Context, typ string, cfg cty.Value) (tfplugin.StateResult, error) {
	switch typ {
	case "ssh_exec":
		res, err := p.exec(ctx, cfg, str(cfg.GetAttr("command")))
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		return tfplugin.StateResult{State: execState(cfg, res, "")}, nil
	case "ssh_file":
		t, err := connect.FromValue(cfg.GetAttr("connection"))
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		b, fi, err := p.m.Download(ctx, t, str(cfg.GetAttr("path")), 0)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		text := cty.NullVal(cty.String)
		if utf8.Valid(b) {
			text = cty.StringVal(string(b))
		}
		return tfplugin.StateResult{State: setComputed(cfg, map[string]cty.Value{
			"content": text, "content_base64": cty.StringVal(base64.StdEncoding.EncodeToString(b)),
			"sha256": cty.StringVal(fi.SHA256), "size": cty.NumberIntVal(fi.Size), "mode": cty.StringVal(fi.Mode),
		})}, nil
	}
	return tfplugin.StateResult{}, fmt.Errorf("provider ssh has no data source %q", typ)
}

var _ tfplugin.Interface = (*Provider)(nil)

func strOrNull(s string) cty.Value {
	if s == "" {
		return cty.NullVal(cty.String)
	}
	return cty.StringVal(s)
}
