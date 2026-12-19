// Package rdpprovider is mcpd's built-in "rdp" provider: Windows hosts
// reached over RDP (reachability, NLA, certificate pinning) and WinRM
// (commands and files, the Windows counterpart of the ssh provider).
package rdpprovider

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/tfplugin"
	"github.com/rangertaha/mcpd/internal/wincon"
)

// Name is the provider's name in plans.
const Name = "rdp"

// Provider implements tfplugin.Interface in process.
type Provider struct {
	m      *wincon.Manager
	schema *tfplugin.ProviderSchema
	// Probe checks the RDP listener; tests replace it.
	Probe func(ctx context.Context, host string, port int, pin string, timeout time.Duration) (*wincon.RDPInfo, error)
}

// New returns the provider, connecting through m.
func New(m *wincon.Manager) *Provider {
	return &Provider{m: m, schema: Schema(), Probe: wincon.ProbeRDP}
}

func attr(t cty.Type, use, desc string) *tfplugin.Attribute {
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
		"host":            attr(cty.String, "required", "Hostname or IP address."),
		"port":            attr(cty.Number, "optional", "RDP port (default 3389)."),
		"user":            attr(cty.String, "required", "User to log in as."),
		"domain":          attr(cty.String, "optional", "Windows domain of the user."),
		"password_secret": attr(cty.String, "required", "Name of the secret holding the password."),
		"rdp_cert_pin":    attr(cty.String, "optional+computed", "Pinned RDP certificate (sha256:HEX). Empty: pinned on first contact."),
		"rdp":             attr(cty.Bool, "optional", "Probe the RDP listener (default true). Set false for hosts reached only over WinRM."),
		"winrm":           attr(cty.Bool, "optional", "Enable commands and files over WinRM (default true)."),
		"winrm_port":      attr(cty.Number, "optional", "WinRM port (default 5986, or 5985 with winrm_http)."),
		"winrm_http":      attr(cty.Bool, "optional", "WinRM over plain HTTP. Refused unless insecure: credentials and commands would cross the network unprotected."),
		"winrm_auth":      attr(cty.String, "optional", "ntlm (default) or basic."),
		"winrm_cert_pin":  attr(cty.String, "optional+computed", "Pinned WinRM HTTPS certificate (sha256:HEX). Empty: pinned on first contact."),
		"insecure":        attr(cty.Bool, "optional", "Skip certificate pinning and allow plain HTTP. Not recommended."),
		"timeout":         attr(cty.String, "optional", "Connect timeout, such as 30s (default)."),
		"id":              attr(cty.String, "computed", `DOMAIN\user@host.`),
		"security":        attr(cty.String, "computed", "RDP security the server chose: nla or tls."),
		"nla":             attr(cty.Bool, "computed", "Whether the server requires Network Level Authentication."),
		"cert_subject":    attr(cty.String, "computed", "Subject of the RDP certificate."),
		"cert_expires":    attr(cty.String, "computed", "Expiry of the RDP certificate (RFC 3339)."),
		"system":          attr(cty.String, "computed", "Windows version, from WinRM."),
		"connection":      attr(wincon.Type, "computed", "Connection details for rdp_exec and rdp_file: ${resource.NAME.connection}."),
	}
}

func execAttrs(resource bool) map[string]*tfplugin.Attribute {
	m := map[string]*tfplugin.Attribute{
		"connection":    attr(wincon.Type, "required", "Where to run: ${resource.HOST.connection} of an rdp_host."),
		"command":       attr(cty.String, "required", "Command or script."),
		"shell":         attr(cty.String, "optional", "powershell (default) or cmd."),
		"stdin":         attr(cty.String, "optional", "Input for the command."),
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
		"connection":      attr(wincon.Type, "required", "Where to write: ${resource.HOST.connection} of an rdp_host."),
		"destination":     attr(cty.String, "required", `Absolute path, such as C:\app\config.json.`),
		"content":         attr(cty.String, "optional", "Text content."),
		"content_base64":  attr(cty.String, "optional", "Binary content, base64 encoded."),
		"keep_on_destroy": attr(cty.Bool, "optional", "Leave the file in place when the resource is destroyed."),
		"id":              attr(cty.String, "computed", "host:path."),
		"sha256":          attr(cty.String, "computed", "SHA-256 of the content."),
		"size":            attr(cty.Number, "computed", "Size in bytes."),
	}
}

// Schema is the provider's schema.
func Schema() *tfplugin.ProviderSchema {
	return &tfplugin.ProviderSchema{
		Provider: &tfplugin.Schema{Block: &tfplugin.Block{}},
		Resources: map[string]*tfplugin.Schema{
			"rdp_host": {Block: &tfplugin.Block{Attributes: hostAttrs(), Description: "A Windows host: RDP reachability and certificate pinning, commands and files over WinRM. Agents use it by name."}},
			"rdp_exec": {Block: &tfplugin.Block{Attributes: execAttrs(true), Description: "Runs a command on a Windows host (a provisioner)."}},
			"rdp_file": {Block: &tfplugin.Block{Attributes: fileAttrs(), Description: "A file placed on a Windows host."}},
		},
		DataSources: map[string]*tfplugin.Schema{
			"rdp_exec": {Block: &tfplugin.Block{Attributes: execAttrs(false), Description: "Runs a read-only command on every plan."}},
			"rdp_file": {Block: &tfplugin.Block{Description: "Reads a file from a Windows host.", Attributes: map[string]*tfplugin.Attribute{
				"connection":     attr(wincon.Type, "required", "Where to read: ${resource.HOST.connection} of an rdp_host."),
				"path":           attr(cty.String, "required", "Path of the file."),
				"content":        attr(cty.String, "computed", "Content as text, when it is valid UTF-8."),
				"content_base64": attr(cty.String, "computed", "Content, base64 encoded."),
				"sha256":         attr(cty.String, "computed", "SHA-256 of the content."),
				"size":           attr(cty.Number, "computed", "Size in bytes."),
			}}},
			"rdp_check": {Block: &tfplugin.Block{Description: "Checks an RDP listener without logging in.", Attributes: map[string]*tfplugin.Attribute{
				"host":             attr(cty.String, "required", "Hostname or IP address."),
				"port":             attr(cty.Number, "optional", "RDP port (default 3389)."),
				"cert_pin":         attr(cty.String, "optional", "Expected certificate (sha256:HEX); a different one fails the check."),
				"timeout":          attr(cty.String, "optional", "Time limit, such as 10s (default)."),
				"security":         attr(cty.String, "computed", "nla or tls."),
				"nla":              attr(cty.Bool, "computed", "Whether NLA is required."),
				"cert_fingerprint": attr(cty.String, "computed", "Certificate presented (sha256:HEX)."),
				"cert_subject":     attr(cty.String, "computed", "Certificate subject."),
				"cert_expires":     attr(cty.String, "computed", "Certificate expiry (RFC 3339)."),
				"millis":           attr(cty.Number, "computed", "Handshake time in milliseconds."),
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

// Close does nothing; clients belong to the manager.
func (p *Provider) Close() {}

func (p *Provider) block(typ string) (*tfplugin.Block, error) {
	s, ok := p.schema.Resources[typ]
	if !ok {
		return nil, fmt.Errorf("provider rdp has no resource type %q", typ)
	}
	return s.Block, nil
}

func str(v cty.Value) string {
	if v.IsNull() || !v.IsKnown() {
		return ""
	}
	return v.AsString()
}

func num(v cty.Value) int {
	if v.IsNull() || !v.IsKnown() {
		return 0
	}
	i, _ := v.AsBigFloat().Int64()
	return int(i)
}

func isTrue(v cty.Value) bool { return !v.IsNull() && v.IsKnown() && v.True() }

// on is a bool attribute that defaults to true.
func on(v cty.Value) bool { return v.IsNull() || !v.IsKnown() || v.True() }

func strOrNull(s string) cty.Value {
	if s == "" {
		return cty.NullVal(cty.String)
	}
	return cty.StringVal(s)
}

func duration(v cty.Value) time.Duration {
	d, _ := time.ParseDuration(str(v))
	return d
}

// targetOf builds the WinRM target of an rdp_host config.
func targetOf(cfg cty.Value) wincon.Target {
	return wincon.Target{
		Host: str(cfg.GetAttr("host")), Port: num(cfg.GetAttr("winrm_port")), User: str(cfg.GetAttr("user")),
		Domain: str(cfg.GetAttr("domain")), PasswordSecret: str(cfg.GetAttr("password_secret")),
		HTTP: isTrue(cfg.GetAttr("winrm_http")), Auth: str(cfg.GetAttr("winrm_auth")), CertPin: str(cfg.GetAttr("winrm_cert_pin")),
		Insecure: isTrue(cfg.GetAttr("insecure")), Timeout: str(cfg.GetAttr("timeout")),
	}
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
	case "rdp_host":
		if !on(cfg.GetAttr("rdp")) && !on(cfg.GetAttr("winrm")) {
			return diag(errors.New("rdp and winrm are both off: nothing to manage"))
		}
		if pin := str(cfg.GetAttr("rdp_cert_pin")); pin != "" && !strings.HasPrefix(pin, "sha256:") {
			return diag(fmt.Errorf("rdp_cert_pin %q: want sha256:HEX", pin))
		}
		if err := targetOf(cfg).Validate(); err != nil {
			return diag(err)
		}
	case "rdp_exec":
		if s := str(cfg.GetAttr("shell")); s != "" && s != "powershell" && s != "cmd" {
			return diag(fmt.Errorf("shell %q: want powershell or cmd", s))
		}
	case "rdp_file":
		if what == tfplugin.ValidateResource {
			c, b := cfg.GetAttr("content"), cfg.GetAttr("content_base64")
			if c.IsNull() == b.IsNull() {
				return diag(errors.New("set exactly one of content and content_base64"))
			}
			if !b.IsNull() {
				if _, err := base64.StdEncoding.DecodeString(b.AsString()); err != nil {
					return diag(fmt.Errorf("content_base64: %w", err))
				}
			}
		}
	}
	if cfg.Type().HasAttribute("timeout") && !cfg.GetAttr("timeout").IsNull() {
		if _, err := time.ParseDuration(cfg.GetAttr("timeout").AsString()); err != nil {
			return diag(fmt.Errorf("timeout: %w", err))
		}
	}
	return nil, nil
}

func setComputed(cfg cty.Value, vals map[string]cty.Value) cty.Value {
	m := cfg.AsValueMap()
	for k, v := range vals {
		m[k] = v
	}
	return cty.ObjectVal(m)
}

// endpoint identifies the machine behind a connection.
func endpoint(v cty.Value) string {
	if v.IsNull() || !v.IsKnown() {
		return ""
	}
	t, err := wincon.FromValue(v)
	if err != nil {
		return ""
	}
	return t.Host
}

// knownAttrs reports whether every named attribute of v is known.
func knownAttrs(v cty.Value, names ...string) bool {
	for _, n := range names {
		if !v.GetAttr(n).IsWhollyKnown() {
			return false
		}
	}
	return true
}

// keepPin carries a pin from prior state while the endpoint is the same.
func keepPin(prior, config cty.Value, pin string, endpointAttrs ...string) cty.Value {
	v := config.GetAttr(pin)
	if !v.IsNull() {
		return v
	}
	if prior.IsNull() {
		return cty.UnknownVal(cty.String)
	}
	for _, k := range append([]string{"host"}, endpointAttrs...) {
		if !prior.GetAttr(k).RawEquals(config.GetAttr(k)) {
			return cty.UnknownVal(cty.String)
		}
	}
	if old := prior.GetAttr(pin); !old.IsNull() {
		return old
	}
	return cty.UnknownVal(cty.String)
}

var hostComputed = []string{"id", "security", "nla", "cert_subject", "cert_expires", "system", "connection"}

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
	case "rdp_host":
		vals := unknown(hostComputed...)
		vals["rdp_cert_pin"] = keepPin(prior, config, "rdp_cert_pin", "port")
		vals["winrm_cert_pin"] = keepPin(prior, config, "winrm_cert_pin", "winrm_port", "winrm_http")
		if !on(config.GetAttr("rdp")) {
			vals["rdp_cert_pin"] = config.GetAttr("rdp_cert_pin")
		}
		if !on(config.GetAttr("winrm")) || isTrue(config.GetAttr("winrm_http")) {
			vals["winrm_cert_pin"] = config.GetAttr("winrm_cert_pin")
		}
		// What apply will record, when it can be known now: a host whose
		// connection settings and pin are known keeps a known connection,
		// so its rdp_exec and rdp_file are not planned for replacement
		// (only a pin still to be learned on first contact is unknown).
		planned := setComputed(config, vals)
		if knownAttrs(planned, "host", "user", "domain") {
			vals["id"] = cty.StringVal(hostID(targetOf(planned)))
		}
		if !on(config.GetAttr("winrm")) {
			vals["connection"] = cty.NullVal(wincon.Type)
		} else if knownAttrs(planned, "host", "winrm_port", "user", "domain", "password_secret", "winrm_http", "winrm_auth", "winrm_cert_pin", "insecure", "timeout") {
			vals["connection"] = targetOf(planned).Value()
		}
		if !prior.IsNull() {
			same := true
			for k, a := range b.Attributes {
				if a.Computed && !a.Optional {
					continue
				}
				want := config.GetAttr(k)
				if v, ok := vals[k]; ok {
					want = v
				}
				same = same && prior.GetAttr(k).RawEquals(want)
			}
			if same {
				return tfplugin.PlanResult{Planned: prior}, nil
			}
		}
		return tfplugin.PlanResult{Planned: setComputed(config, vals)}, nil

	case "rdp_exec":
		if prior.IsNull() {
			return tfplugin.PlanResult{Planned: setComputed(config, unknown("id", "exit_code", "stdout", "stderr"))}, nil
		}
		var replace [][]string
		for _, k := range []string{"command", "shell", "stdin", "triggers"} {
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

	case "rdp_file":
		if prior.IsNull() {
			return tfplugin.PlanResult{Planned: setComputed(config, unknown("id", "sha256", "size"))}, nil
		}
		var replace [][]string
		if !strings.EqualFold(str(prior.GetAttr("destination")), str(config.GetAttr("destination"))) {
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
		return tfplugin.PlanResult{Planned: setComputed(config, map[string]cty.Value{
			"id": prior.GetAttr("id"), "sha256": cty.StringVal(wincon.Sum(content)), "size": cty.NumberIntVal(int64(len(content))),
		})}, nil
	}
	return tfplugin.PlanResult{}, fmt.Errorf("provider rdp has no resource type %q", typ)
}

func fileContent(cfg cty.Value) ([]byte, error) {
	if b := cfg.GetAttr("content_base64"); !b.IsNull() && b.IsKnown() {
		return base64.StdEncoding.DecodeString(b.AsString())
	}
	return []byte(str(cfg.GetAttr("content"))), nil
}

func (p *Provider) exec(ctx context.Context, cfg cty.Value, command string) (*wincon.ExecResult, error) {
	t, err := wincon.FromValue(cfg.GetAttr("connection"))
	if err != nil {
		return nil, err
	}
	res, err := p.m.Exec(ctx, t, wincon.ExecRequest{Command: command, Shell: str(cfg.GetAttr("shell")),
		Stdin: str(cfg.GetAttr("stdin")), Timeout: duration(cfg.GetAttr("timeout"))})
	if err != nil {
		return nil, err
	}
	if res.TimedOut {
		return res, fmt.Errorf("%s: command timed out after %s", t, str(cfg.GetAttr("timeout")))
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

func execState(cfg cty.Value, res *wincon.ExecResult, id string) cty.Value {
	vals := map[string]cty.Value{"exit_code": cty.NumberIntVal(int64(res.ExitCode)), "stdout": cty.StringVal(res.Stdout), "stderr": cty.StringVal(res.Stderr)}
	if id != "" {
		vals["id"] = cty.StringVal(id)
	}
	return setComputed(cfg, vals)
}

func (p *Provider) applyHost(ctx context.Context, prior, planned cty.Value) (tfplugin.StateResult, error) {
	t := targetOf(planned)
	if !prior.IsNull() {
		p.m.Disconnect(targetOf(prior))
	}
	timeout, _ := time.ParseDuration(t.Timeout)
	insecure := isTrue(planned.GetAttr("insecure"))
	vals := map[string]cty.Value{
		"id":       cty.StringVal(hostID(t)),
		"security": cty.NullVal(cty.String), "nla": cty.NullVal(cty.Bool), "cert_subject": cty.NullVal(cty.String),
		"cert_expires": cty.NullVal(cty.String), "system": cty.NullVal(cty.String), "connection": cty.NullVal(wincon.Type),
		"rdp_cert_pin": strOrNull(str(planned.GetAttr("rdp_cert_pin"))), "winrm_cert_pin": strOrNull(t.CertPin),
	}
	if on(planned.GetAttr("rdp")) {
		pin := str(planned.GetAttr("rdp_cert_pin"))
		if insecure {
			pin = ""
		}
		info, err := p.Probe(ctx, t.Host, num(planned.GetAttr("port")), pin, timeout)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		vals["security"], vals["nla"] = cty.StringVal(info.Security), cty.BoolVal(info.NLA)
		vals["cert_subject"], vals["cert_expires"] = strOrNull(info.CertSubject), cty.StringVal(info.CertExpires.UTC().Format(time.RFC3339))
		if str(planned.GetAttr("rdp_cert_pin")) == "" {
			vals["rdp_cert_pin"] = strOrNull(info.CertPin) // first contact: pin what it presented
		}
	}
	if on(planned.GetAttr("winrm")) {
		if !t.HTTP && t.CertPin == "" {
			// First contact accepts the certificate WinRM presents; it is
			// pinned in state and verified on every later connection.
			seen, err := p.m.Check(ctx, t)
			if err != nil {
				return tfplugin.StateResult{}, err
			}
			t.CertPin = seen
			vals["winrm_cert_pin"] = strOrNull(seen)
		}
		res, err := p.m.Exec(ctx, t, wincon.ExecRequest{Command: "[Environment]::OSVersion.VersionString", Timeout: 30 * time.Second})
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		if res.ExitCode == 0 {
			vals["system"] = cty.StringVal(strings.TrimSpace(res.Stdout))
		}
		vals["connection"] = t.Value()
	}
	return tfplugin.StateResult{State: setComputed(planned, vals)}, nil
}

// Apply carries out a change.
func (p *Provider) Apply(ctx context.Context, typ string, prior, planned, _ cty.Value, _ []byte) (tfplugin.StateResult, error) {
	b, err := p.block(typ)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	null := tfplugin.StateResult{State: cty.NullVal(b.ImpliedType())}
	switch typ {
	case "rdp_host":
		if planned.IsNull() {
			p.m.Disconnect(targetOf(prior))
			return null, nil
		}
		return p.applyHost(ctx, prior, planned)

	case "rdp_exec":
		if planned.IsNull() {
			if dc := str(prior.GetAttr("destroy_command")); dc != "" {
				if _, err := p.exec(ctx, prior, dc); err != nil {
					return tfplugin.StateResult{}, fmt.Errorf("destroy_command: %w", err)
				}
			}
			return null, nil
		}
		if !prior.IsNull() && planned.GetAttr("id").IsKnown() {
			return tfplugin.StateResult{State: planned}, nil
		}
		res, err := p.exec(ctx, planned, str(planned.GetAttr("command")))
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		return tfplugin.StateResult{State: execState(planned, res, fmt.Sprintf("%s#%d", res.Target, time.Now().UnixNano()))}, nil

	case "rdp_file":
		if planned.IsNull() {
			if !isTrue(prior.GetAttr("keep_on_destroy")) {
				t, err := wincon.FromValue(prior.GetAttr("connection"))
				if err != nil {
					return tfplugin.StateResult{}, err
				}
				if err := p.m.Remove(ctx, t, str(prior.GetAttr("destination"))); err != nil {
					return tfplugin.StateResult{}, err
				}
			}
			return null, nil
		}
		t, err := wincon.FromValue(planned.GetAttr("connection"))
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		content, err := fileContent(planned)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		fi, err := p.m.Upload(ctx, t, str(planned.GetAttr("destination")), content)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		return tfplugin.StateResult{State: setComputed(planned, map[string]cty.Value{
			"id": cty.StringVal(t.Host + ":" + fi.Path), "sha256": cty.StringVal(fi.SHA256), "size": cty.NumberIntVal(fi.Size),
		})}, nil
	}
	return tfplugin.StateResult{}, fmt.Errorf("provider rdp has no resource type %q", typ)
}

// Read refreshes state. Files are checked on the host, so a deleted or
// changed file is put back on the next apply; hosts are not contacted.
func (p *Provider) Read(ctx context.Context, typ string, current cty.Value, private []byte) (tfplugin.StateResult, error) {
	if typ != "rdp_file" || current.IsNull() {
		return tfplugin.StateResult{State: current, Private: private}, nil
	}
	t, err := wincon.FromValue(current.GetAttr("connection"))
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	sum, ok, err := p.m.Exists(ctx, t, str(current.GetAttr("destination")))
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	if !ok {
		b, _ := p.block(typ)
		return tfplugin.StateResult{State: cty.NullVal(b.ImpliedType())}, nil
	}
	return tfplugin.StateResult{State: setComputed(current, map[string]cty.Value{"sha256": cty.StringVal(sum)}), Private: private}, nil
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

// ReadData reads rdp_exec, rdp_file or rdp_check.
func (p *Provider) ReadData(ctx context.Context, typ string, cfg cty.Value) (tfplugin.StateResult, error) {
	switch typ {
	case "rdp_exec":
		res, err := p.exec(ctx, cfg, str(cfg.GetAttr("command")))
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		return tfplugin.StateResult{State: execState(cfg, res, "")}, nil
	case "rdp_file":
		t, err := wincon.FromValue(cfg.GetAttr("connection"))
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
			"sha256": cty.StringVal(fi.SHA256), "size": cty.NumberIntVal(fi.Size),
		})}, nil
	case "rdp_check":
		info, err := p.Probe(ctx, str(cfg.GetAttr("host")), num(cfg.GetAttr("port")), str(cfg.GetAttr("cert_pin")), duration(cfg.GetAttr("timeout")))
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		return tfplugin.StateResult{State: setComputed(cfg, map[string]cty.Value{
			"security": cty.StringVal(info.Security), "nla": cty.BoolVal(info.NLA), "cert_fingerprint": strOrNull(info.CertPin),
			"cert_subject": strOrNull(info.CertSubject), "cert_expires": cty.StringVal(info.CertExpires.UTC().Format(time.RFC3339)),
			"millis": cty.NumberIntVal(info.Millis),
		})}, nil
	}
	return tfplugin.StateResult{}, fmt.Errorf("provider rdp has no data source %q", typ)
}

var _ tfplugin.Interface = (*Provider)(nil)

// hostID is DOMAIN\user@host.
func hostID(t wincon.Target) string {
	u := t.User
	if t.Domain != "" {
		u = t.Domain + `\` + u
	}
	return u + "@" + t.Host
}
