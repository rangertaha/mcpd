package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/rangertaha/mcpd/internal/connect"
	"github.com/rangertaha/mcpd/internal/k8scon"
	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/wincon"
)

// Resource types of connectable hosts.
const (
	SSHHost    = "ssh_host"
	RDPHost    = "rdp_host"
	K8sCluster = "k8s_cluster"
)

// Host kinds.
const (
	KindSSH     = "ssh"
	KindWindows = "windows"
	KindK8s     = "kubernetes"
)

// Host is a connectable host recorded in a plan's state.
type Host struct {
	Ref         string `json:"ref"` // plan/name
	Plan        string `json:"plan"`
	Address     string `json:"address"`
	Kind        string `json:"kind"`   // ssh or windows
	Target      string `json:"target"` // user@host:port
	System      string `json:"system,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	NLA         *bool  `json:"nla,omitempty"`
	Connected   bool   `json:"connected"`
	ssh         connect.Target
	win         wincon.Target
	k8s         k8scon.Target
	// Pod is the pod a cluster host acts on (set with WithPod).
	Pod *k8scon.PodRef `json:"pod,omitempty"`
}

// WithPod points a cluster host at a pod, service or deployment.
func (h Host) WithPod(ref k8scon.PodRef) Host {
	h.Pod = &ref
	return h
}

func (h Host) pod() (k8scon.PodRef, error) {
	if h.Pod == nil {
		return k8scon.PodRef{}, fmt.Errorf("%s is a Kubernetes cluster: say which pod (pod, or svc/NAME or deploy/NAME)", h.Ref)
	}
	return *h.Pod, nil
}

// SSH returns the SSH target of an ssh host.
func (h Host) SSH() (connect.Target, error) {
	if h.Kind != KindSSH {
		return connect.Target{}, fmt.Errorf("%s is a %s host: persistent shells are SSH only; run commands with shell_exec and host", h.Ref, h.Kind)
	}
	return h.ssh, nil
}

func (h Host) key() string {
	switch h.Kind {
	case KindWindows:
		return h.win.Key()
	case KindK8s:
		return h.k8s.Key()
	}
	return h.ssh.Key()
}

// ParseHostRef splits "plan/name" or "plan/resource.name".
func ParseHostRef(ref string) (plan, address string, err error) {
	plan, name, ok := strings.Cut(ref, "/")
	if !ok || plan == "" || name == "" {
		return "", "", fmt.Errorf("host %q: want PLAN/NAME (see connection_list)", ref)
	}
	if !strings.HasPrefix(name, "resource.") {
		name = "resource." + name
	}
	return plan, name, nil
}

func hostFrom(r store.Resource) (Host, error) {
	var st struct {
		Connection  json.RawMessage `json:"connection"`
		System      string          `json:"system"`
		Fingerprint string          `json:"fingerprint"`
		CertPin     string          `json:"rdp_cert_pin"`
		NLA         *bool           `json:"nla"`
	}
	if err := json.Unmarshal([]byte(r.State), &st); err != nil {
		return Host{}, err
	}
	h := Host{Ref: r.Plan + "/" + strings.TrimPrefix(r.Address, "resource."), Plan: r.Plan, Address: r.Address, System: st.System}
	missing := fmt.Errorf("%s has no connection recorded; apply the plan first", h.Ref)
	switch r.Type {
	case SSHHost:
		if err := json.Unmarshal(st.Connection, &h.ssh); err != nil || h.ssh.Host == "" {
			return Host{}, missing
		}
		h.Kind, h.Target, h.Fingerprint = KindSSH, h.ssh.String(), st.Fingerprint
	case RDPHost:
		if err := json.Unmarshal(st.Connection, &h.win); err != nil || h.win.Host == "" {
			return Host{}, fmt.Errorf("%s has no WinRM connection (winrm is off, or the plan is not applied)", h.Ref)
		}
		h.Kind, h.Target, h.Fingerprint, h.NLA = KindWindows, h.win.String(), st.CertPin, st.NLA
	case K8sCluster:
		if err := json.Unmarshal(st.Connection, &h.k8s); err != nil || (h.k8s.Server == "" && h.k8s.Kubeconfig == "") {
			return Host{}, missing
		}
		h.k8s.Timeout *= time.Second // stored in seconds
		h.Kind, h.Target, h.Fingerprint = KindK8s, h.k8s.String(), h.k8s.CertPin
	default:
		return Host{}, fmt.Errorf("%s is a %s, not a host (%s, %s or %s)", h.Ref, r.Type, SSHHost, RDPHost, K8sCluster)
	}
	h.ssh.Author, h.win.Author, h.k8s.Author = r.Author, r.Author, r.Author
	return h, nil
}

// Host resolves a host reference from state.
func (a *App) Host(ctx context.Context, ref string) (Host, error) {
	plan, addr, err := ParseHostRef(ref)
	if err != nil {
		return Host{}, err
	}
	r, err := a.Store.GetResource(ctx, plan, addr)
	if err != nil {
		return Host{}, err
	}
	return hostFrom(r)
}

// Hosts lists the connectable hosts in every plan's state.
func (a *App) Hosts(ctx context.Context) ([]Host, error) {
	live := map[string]bool{}
	for _, c := range a.Connect.List() {
		live[c.Key] = true
	}
	for _, c := range a.Win.List() {
		live[c.Key] = true
	}
	for _, k := range a.K8s.List() {
		live[k] = true
	}
	var out []Host
	for _, typ := range []string{SSHHost, RDPHost, K8sCluster} {
		rs, err := a.Store.ResourcesOfType(ctx, typ)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			h, err := hostFrom(r)
			if err != nil {
				continue
			}
			h.Connected = live[h.key()]
			out = append(out, h)
		}
	}
	return out, nil
}

// HostExec is a command for any kind of host.
type HostExec struct {
	Command   string
	Stdin     string
	Dir       string
	Env       map[string]string
	Shell     string // windows: powershell (default) or cmd
	Timeout   time.Duration
	MaxOutput int
}

// psQuote quotes s as a PowerShell literal string.
func psQuote(s string) string { return wincon.PSQuote(s) }

// Exec runs one command on a host.
func (a *App) Exec(ctx context.Context, h Host, r HostExec) (*connect.ExecResult, error) {
	if err := connect.CheckEnv(r.Env, r.Dir); err != nil {
		return nil, err
	}
	if h.Kind == KindWindows && r.Shell == "cmd" {
		// cmd.exe has no escape inside "...": a quote or line break in a
		// value or the directory would end it and run what follows.
		for k, v := range r.Env {
			if strings.ContainsAny(v, "\"\r\n") {
				return nil, fmt.Errorf("environment variable %s: quotes and line breaks cannot be passed to cmd", k)
			}
		}
		if strings.ContainsAny(r.Dir, "\"\r\n") {
			return nil, errors.New("directory: quotes and line breaks cannot be passed to cmd")
		}
	}
	if h.Kind == KindK8s {
		return a.podExec(ctx, h, r)
	}
	if h.Kind == KindSSH {
		return a.Connect.Exec(ctx, h.ssh, connect.ExecRequest{Command: r.Command, Stdin: r.Stdin, Dir: r.Dir, Env: r.Env, Timeout: r.Timeout, MaxOutput: r.MaxOutput})
	}
	cmd := r.Command
	switch r.Shell {
	case "", "powershell":
		var pre strings.Builder
		for k, v := range r.Env {
			fmt.Fprintf(&pre, "$env:%s=%s; ", k, psQuote(v))
		}
		if r.Dir != "" {
			fmt.Fprintf(&pre, "Set-Location -LiteralPath %s; ", psQuote(r.Dir))
		}
		cmd = pre.String() + cmd
	case "cmd":
		var pre strings.Builder
		for k, v := range r.Env {
			fmt.Fprintf(&pre, `set "%s=%s" && `, k, v)
		}
		if r.Dir != "" {
			fmt.Fprintf(&pre, `cd /d "%s" && `, r.Dir)
		}
		cmd = pre.String() + cmd
	}
	res, err := a.Win.Exec(ctx, h.win, wincon.ExecRequest{Command: cmd, Shell: r.Shell, Stdin: r.Stdin, Timeout: r.Timeout,
		MaxOutput: min(r.MaxOutput, connect.MaxOutput)}) // 0: the default
	if res == nil {
		return nil, err
	}
	out := &connect.ExecResult{Target: res.Target, Command: r.Command, ExitCode: res.ExitCode, Stdout: res.Stdout, Stderr: res.Stderr,
		Truncated: res.Truncated, TimedOut: res.TimedOut, Millis: res.Millis}
	if r.MaxOutput > 0 {
		if len(out.Stdout) > r.MaxOutput {
			out.Stdout, out.Truncated = out.Stdout[:r.MaxOutput], true
		}
		if len(out.Stderr) > r.MaxOutput {
			out.Stderr, out.Truncated = out.Stderr[:r.MaxOutput], true
		}
	}
	return out, err
}

// ReadFile reads a file from a host, refusing files larger than max.
func (a *App) ReadFile(ctx context.Context, h Host, path string, max int64) ([]byte, *connect.FileInfo, error) {
	if h.Kind == KindK8s {
		return a.podRead(ctx, h, path, max)
	}
	if h.Kind == KindSSH {
		return a.Connect.Download(ctx, h.ssh, path, max)
	}
	b, fi, err := a.Win.Download(ctx, h.win, path, max)
	if err != nil {
		return nil, nil, err
	}
	return b, &connect.FileInfo{Target: fi.Target, Path: fi.Path, Size: fi.Size, SHA256: fi.SHA256}, nil
}

// WriteFile writes a file on a host in one step. Windows hosts ignore mode.
func (a *App) WriteFile(ctx context.Context, h Host, path string, content []byte, mode os.FileMode) (*connect.FileInfo, error) {
	if h.Kind == KindK8s {
		return a.podWrite(ctx, h, path, content, mode)
	}
	if h.Kind == KindSSH {
		return a.Connect.Upload(ctx, h.ssh, path, content, mode)
	}
	fi, err := a.Win.Upload(ctx, h.win, path, content)
	if err != nil {
		return nil, err
	}
	return &connect.FileInfo{Target: fi.Target, Path: fi.Path, Size: fi.Size, SHA256: fi.SHA256}, nil
}

// CopyFile copies a file between hosts of any kind, through mcpd.
func (a *App) CopyFile(ctx context.Context, from Host, fromPath string, to Host, toPath string, mode os.FileMode) (*connect.FileInfo, error) {
	if from.Kind == KindSSH && to.Kind == KindSSH {
		return a.Connect.Copy(ctx, from.ssh, fromPath, to.ssh, toPath, mode)
	}
	b, fi, err := a.ReadFile(ctx, from, fromPath, wincon.MaxFile)
	if err != nil {
		return nil, err
	}
	if mode == 0 {
		mode = 0o644
		if fi.Mode != "" {
			var m uint32
			if _, err := fmt.Sscanf(fi.Mode, "%o", &m); err == nil {
				mode = os.FileMode(m)
			}
		}
	}
	return a.WriteFile(ctx, to, toPath, b, mode)
}

// Disconnect closes mcpd's connections to a host now.
func (a *App) Disconnect(h Host) bool {
	switch h.Kind {
	case KindWindows:
		return a.Win.Disconnect(h.win)
	case KindK8s:
		return a.K8s.Disconnect(h.k8s)
	}
	return a.Connect.Disconnect(h.ssh)
}

// HostByTarget finds the recorded host behind a connection target.
func (a *App) HostByTarget(ctx context.Context, target string) (Host, error) {
	hosts, err := a.Hosts(ctx)
	if err != nil {
		return Host{}, err
	}
	for _, h := range hosts {
		if h.Target == target {
			return h, nil
		}
	}
	return Host{}, errors.New("no host " + target)
}

// Audit records an operation on a host in its plan's history.
func (a *App) Audit(ctx context.Context, h Host, action, detail string, err error) {
	c := store.Change{Plan: h.Plan, Address: h.Address, Action: action, Status: "ok", Output: detail}
	if len(c.Output) > 4096 {
		c.Output = c.Output[:4096] + "..."
	}
	if err != nil {
		c.Status, c.Error = "failed", err.Error()
	}
	_, _ = a.Store.AddChange(context.WithoutCancel(ctx), c)
	// Host operations happen outside runs, which is when history is
	// otherwise pruned.
	if a.audits.Add(1)%100 == 0 && a.Config.HistoryRuns > 0 {
		_ = a.Store.Prune(context.WithoutCancel(ctx), a.Config.HistoryRuns)
	}
}

// Name is the host's short name: its address without "resource.".
func (h Host) Name() string { return strings.TrimPrefix(h.Address, "resource.") }

// FindHost resolves PLAN/NAME, or a bare NAME that is unique across plans.
func (a *App) FindHost(ctx context.Context, ref string) (Host, error) {
	if strings.Contains(ref, "/") {
		return a.Host(ctx, ref)
	}
	hs, err := a.Hosts(ctx)
	if err != nil {
		return Host{}, err
	}
	var found []Host
	for _, h := range hs {
		if h.Name() == ref {
			found = append(found, h)
		}
	}
	switch len(found) {
	case 0:
		// A host that exists but cannot be used (WinRM off, not applied
		// yet) is not listed: give its reason, not "no host".
		for _, typ := range []string{SSHHost, RDPHost, K8sCluster} {
			rs, err := a.Store.ResourcesOfType(ctx, typ)
			if err != nil {
				return Host{}, err
			}
			for _, r := range rs {
				if strings.TrimPrefix(r.Address, "resource.") != ref {
					continue
				}
				if _, err := hostFrom(r); err != nil {
					return Host{}, err // names the host and the reason
				}
			}
		}
		return Host{}, fmt.Errorf("no host named %q (see: mcpd connect list)", ref)
	case 1:
		return found[0], nil
	}
	refs := make([]string, len(found))
	for i, h := range found {
		refs[i] = h.Ref
	}
	return Host{}, fmt.Errorf("%q names %d hosts; use one of: %s", ref, len(found), strings.Join(refs, ", "))
}

// ExecDetail describes a command for the audit log: the command, and the
// directory and environment names it ran with (values may be secret).
func ExecDetail(r HostExec) string {
	d := r.Command
	if r.Dir != "" {
		d += "\n(in " + r.Dir + ")"
	}
	if len(r.Env) > 0 {
		names := make([]string, 0, len(r.Env))
		for k := range r.Env {
			names = append(names, k)
		}
		sort.Strings(names)
		d += "\n(env " + strings.Join(names, ", ") + ")"
	}
	return d
}
