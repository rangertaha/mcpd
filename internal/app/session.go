package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/user"
	"strings"
	"time"

	"github.com/rangertaha/mcpd/internal/connect"
	"github.com/rangertaha/mcpd/internal/k8scon"
	"github.com/rangertaha/mcpd/internal/wincon"
)

// localUser names the person at the terminal, for the audit trail.
func localUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return "unknown"
}

// SessionRequest is an interactive session on a host.
type SessionRequest struct {
	Term         connect.Term
	Command      string
	ForwardAgent bool
	// Interrupt cancels the running command of a Windows session.
	Interrupt <-chan struct{}
}

// Session runs an interactive session on a host: an SSH login shell with
// a terminal, or a PowerShell line session over WinRM. It returns the
// exit code; start and end are recorded in the host's history.
func (a *App) Session(ctx context.Context, h Host, r SessionRequest) (int, error) {
	start := time.Now()
	code, err := a.session(ctx, h, r)
	what := "interactive session"
	if r.Command != "" {
		what = "command: " + r.Command
	}
	a.Audit(ctx, h, "connect", fmt.Sprintf("%s by %s, exit %d, %s", what, localUser(), code, time.Since(start).Round(time.Second)), err)
	return code, err
}

func (a *App) session(ctx context.Context, h Host, r SessionRequest) (int, error) {
	if h.Kind == KindK8s {
		if r.ForwardAgent {
			return -1, errors.New("agent forwarding needs SSH; this is a Kubernetes pod")
		}
		ref, err := h.pod()
		if err != nil {
			return -1, err
		}
		er := k8scon.ExecRequest{Stdin: r.Term.Stdin, Stdout: r.Term.Stdout, Stderr: r.Term.Stderr, TTY: r.Term.TTY,
			Size: k8scon.Size{Cols: r.Term.Size.Cols, Rows: r.Term.Size.Rows}}
		if r.Command != "" {
			er.Command = []string{"/bin/sh", "-c", r.Command}
		}
		if r.Term.Resize != nil {
			ch := make(chan k8scon.Size, 1)
			done := make(chan struct{})
			defer close(done)
			go func() {
				defer close(ch)
				for {
					select {
					case <-done:
						return
					case sz, ok := <-r.Term.Resize:
						if !ok {
							return
						}
						select {
						case ch <- k8scon.Size{Cols: sz.Cols, Rows: sz.Rows}:
						default:
						}
					}
				}
			}()
			er.Resize = ch
		}
		return a.K8s.Exec(ctx, h.k8s, ref, er)
	}
	if h.Kind == KindSSH {
		return a.Connect.Interactive(ctx, h.ssh, r.Term, connect.SessionOptions{Command: r.Command, ForwardAgent: r.ForwardAgent})
	}
	if r.ForwardAgent {
		return -1, errors.New("agent forwarding needs SSH; this is a Windows host reached over WinRM")
	}
	if r.Command != "" {
		res, err := a.Win.Exec(ctx, h.win, wincon.ExecRequest{Command: r.Command})
		if res != nil {
			io.WriteString(r.Term.Stdout, res.Stdout)
			io.WriteString(r.Term.Stderr, res.Stderr)
			return res.ExitCode, err
		}
		return -1, err
	}
	repl, err := a.Win.NewREPL(ctx, h.win)
	if err != nil {
		return -1, err
	}
	fmt.Fprintf(r.Term.Stdout, "Connected to %s over WinRM. Each line runs in PowerShell; type exit to leave.\n", h.Target)
	return repl.Interact(ctx, r.Term.Stdin, r.Term.Stdout, r.Term.Stderr, r.Interrupt)
}

// StartPodForward opens port forwards into a cluster's pod, service or
// deployment. Close the result to stop; start and end are audited.
func (a *App) StartPodForward(ctx context.Context, h Host, ports []k8scon.PortSpec) (*k8scon.Forwarder, func(), error) {
	ref, err := h.pod()
	if err != nil {
		return nil, nil, err
	}
	f, err := a.K8s.Forward(ctx, h.k8s, ref, ports)
	if err != nil {
		a.Audit(ctx, h, "forward", "start by "+localUser()+" to "+ref.String(), err)
		return nil, nil, err
	}
	start := time.Now()
	var names []string
	for _, p := range f.Active {
		names = append(names, p.String())
	}
	a.Audit(ctx, h, "forward", fmt.Sprintf("start by %s to %s (pod %s): %s", localUser(), ref, f.Pod(), strings.Join(names, ", ")), nil)
	stop := func() {
		f.Close()
		a.Audit(context.WithoutCancel(ctx), h, "forward", fmt.Sprintf("stop by %s after %s: %s", localUser(), time.Since(start).Round(time.Second), strings.Join(names, ", ")), nil)
	}
	return f, stop, nil
}

// StartForward opens port forwards through a host. Close the result to
// stop; the start and end are recorded in the host's history.
func (a *App) StartForward(ctx context.Context, h Host, specs []connect.ForwardSpec) (*connect.Forwarder, func(), error) {
	switch h.Kind {
	case KindWindows:
		return nil, nil, fmt.Errorf("%s is a Windows host reached over WinRM, which cannot forward ports; give it an ssh_host (Windows OpenSSH) to forward through it", h.Ref)
	case KindK8s:
		return nil, nil, fmt.Errorf("%s is a Kubernetes cluster: forward to a pod, service or deployment (pod/NAME LPORT:PORT)", h.Ref)
	}
	f, err := a.Connect.Forward(ctx, h.ssh, specs)
	if err != nil {
		a.Audit(ctx, h, "forward", "start by "+localUser(), err)
		return nil, nil, err
	}
	start := time.Now()
	var names []string
	for _, s := range f.Active {
		names = append(names, s.String())
	}
	a.Audit(ctx, h, "forward", fmt.Sprintf("start by %s: %s", localUser(), strings.Join(names, ", ")), nil)
	stop := func() {
		f.Close()
		a.Audit(context.WithoutCancel(ctx), h, "forward", fmt.Sprintf("stop by %s after %s: %s", localUser(), time.Since(start).Round(time.Second), strings.Join(names, ", ")), nil)
	}
	return f, stop, nil
}
