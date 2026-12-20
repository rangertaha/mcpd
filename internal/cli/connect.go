package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/urfave/cli/v3"
	"golang.org/x/term"

	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/connect"
	"github.com/rangertaha/mcpd/internal/k8scon"
	"github.com/rangertaha/mcpd/internal/store"
)

// exitCode ends the command with a status and no message.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func sessionFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "command", Aliases: []string{"c"}, Usage: "run one command and exit with its status, instead of a shell"},
		&cli.BoolFlag{Name: "no-tty", Aliases: []string{"T"}, Usage: "do not ask for a terminal (for piping)"},
		&cli.StringFlag{Name: "connector", Usage: "ssh, winrm or k8s (default: from the host)"},
		&cli.StringFlag{Name: "pod", Usage: "clusters: the pod, or svc/NAME or deploy/NAME (one of its ready pods)"},
		&cli.StringFlag{Name: "namespace", Aliases: []string{"n"}, Usage: "clusters: namespace (default: the cluster's)"},
		&cli.StringFlag{Name: "container", Usage: "clusters: container (default: the pod's first)"},
		&cli.BoolFlag{Name: "forward-agent", Aliases: []string{"A"}, Usage: "forward the local SSH agent (only to hosts you trust)"},
		&cli.StringSliceFlag{Name: "local", Aliases: []string{"L"}, Usage: "forward [BIND:]LPORT:HOST:PORT while connected (repeat)"},
		&cli.StringSliceFlag{Name: "dynamic", Aliases: []string{"D"}, Usage: "SOCKS5 proxy on [BIND:]PORT while connected (repeat)"},
	}
}

func connectCmd(g *globals) *cli.Command {
	return &cli.Command{
		Name:      "connect",
		Usage:     "Open a shell on a host or pod that a plan manages",
		ArgsUsage: "NAME | PLAN/NAME",
		Description: `Open an interactive shell on a host (ssh_host or rdp_host) with mcpd's
stored credentials and pinned keys. NAME is enough when only one plan has a
host by that name. SSH hosts get a full terminal; Windows hosts get a
PowerShell line session over WinRM, where Ctrl-C cancels the running command.

The session's start and end are recorded in the host's history. The
read_only setting applies to agents, not to people at a terminal.`,
		UsageText: `  mcpd c list
  mcpd c web
  mcpd c web -c 'systemctl status nginx'
  mcpd c prod/web -L 5432:db.internal:5432
  mcpd c prod-cluster --pod svc/api -n shop`,
		Flags: sessionFlags(),
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				h, err := a.FindHost(ctx, args[0])
				if err != nil {
					return err
				}
				return g.session(ctx, a, h, cmd)
			})
		}),
		Commands: []*cli.Command{{
			Name: "list", Usage: "List the hosts you can connect to",
			Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
				return g.with(ctx, func(ctx context.Context, a *app.App) error {
					hs, err := a.Hosts(ctx)
					if err != nil {
						return err
					}
					rows := make([][]string, 0, len(hs))
					for _, h := range hs {
						state := ""
						if h.Connected {
							state = "connected"
						}
						rows = append(rows, []string{h.Name(), h.Plan, h.Kind, h.Target, state})
					}
					return g.table(hs, []string{"NAME", "PLAN", "KIND", "ADDRESS", "STATE"}, rows)
				})
			}),
		}},
	}
}

// specsFrom reads -L and -D flags and positional forward specs.
func specsFrom(local, dynamic []string) ([]connect.ForwardSpec, error) {
	var out []connect.ForwardSpec
	for _, l := range local {
		s, err := connect.ParseForward(l)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	for _, d := range dynamic {
		s, err := connect.ParseDynamic(d)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func (g *globals) warnExposed(specs []connect.ForwardSpec) {
	for _, s := range specs {
		if s.Exposed() {
			fmt.Fprintf(g.stderr, "Warning: %s listens on %s: anyone who can reach this machine can use it.\n", s, s.Bind)
		}
	}
}

func (g *globals) printForwards(f *connect.Forwarder, via string) {
	for _, s := range f.Active {
		fmt.Fprintf(g.stderr, "Forwarding %s via %s\n", s, via)
	}
}

var connectors = map[string]string{"ssh": app.KindSSH, "winrm": app.KindWindows, "k8s": app.KindK8s}

func connectorOf(kind string) string {
	for k, v := range connectors {
		if v == kind {
			return k
		}
	}
	return kind
}

// session writes to stdout.
//
//mcpd:stdout
func (g *globals) session(ctx context.Context, a *app.App, h app.Host, cmd *cli.Command) error {
	if c := cmd.String("connector"); c != "" {
		want := connectors[c]
		if want == "" {
			return fmt.Errorf("--connector %q: want ssh, winrm or k8s", c)
		}
		if want != h.Kind {
			return fmt.Errorf("%s is reached over %s, not %s", h.Ref, connectorOf(h.Kind), c)
		}
	}
	if h.Kind == app.KindK8s {
		if cmd.String("pod") == "" {
			return fmt.Errorf("%s is a Kubernetes cluster: give --pod NAME (or svc/NAME, deploy/NAME)", h.Name())
		}
		ref, err := k8scon.ParsePodRef(cmd.String("pod"), cmd.String("namespace"), cmd.String("container"))
		if err != nil {
			return err
		}
		h = h.WithPod(ref)
	} else if cmd.String("pod") != "" {
		return fmt.Errorf("--pod is for Kubernetes clusters; %s is a %s host", h.Name(), h.Kind)
	}
	specs, err := specsFrom(cmd.StringSlice("local"), cmd.StringSlice("dynamic"))
	if err != nil {
		return err
	}
	if len(specs) > 0 {
		g.warnExposed(specs)
		f, stop, err := a.StartForward(ctx, h, specs)
		if err != nil {
			return err
		}
		defer stop()
		g.printForwards(f, h.Ref)
	}
	req := app.SessionRequest{Command: cmd.String("command"), ForwardAgent: cmd.Bool("forward-agent")}
	req.Term = connect.Term{Stdin: g.stdin, Stdout: g.stdout, Stderr: g.stderr, Type: os.Getenv("TERM")}

	sctx := ctx
	if h.Kind == app.KindWindows && req.Command == "" {
		// Ctrl-C cancels the running line, not the session.
		intr := make(chan struct{}, 1)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt)
		defer signal.Stop(sig)
		go func() {
			for range sig {
				select {
				case intr <- struct{}{}:
				default:
				}
			}
		}()
		req.Interrupt = intr
		// Ctrl-C must not end the session, but SIGTERM (kill, a
		// supervisor's timeout) must.
		var stopTerm context.CancelFunc
		sctx, stopTerm = signal.NotifyContext(context.WithoutCancel(ctx), syscall.SIGTERM)
		defer stopTerm()
	}
	if (h.Kind == app.KindSSH || h.Kind == app.KindK8s) && req.Command == "" && !cmd.Bool("no-tty") {
		restore, err := g.rawTerminal(&req.Term)
		if err != nil {
			return err
		}
		defer restore()
	}
	code, err := a.Session(sctx, h, req)
	if errors.Is(err, context.Canceled) && ctx.Err() != nil && code <= 0 {
		// Interrupted, with no exit status from the host: report the
		// interrupt (130), never success.
		return ctx.Err()
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	if code != 0 {
		return exitCode(code)
	}
	return nil
}

// rawTerminal puts the local terminal in raw mode for a remote terminal,
// forwarding window changes. Without a terminal it changes nothing.
func (g *globals) rawTerminal(t *connect.Term) (func(), error) {
	in, ok := g.stdin.(*os.File)
	if !ok || !term.IsTerminal(int(in.Fd())) {
		return func() {}, nil
	}
	fd := int(in.Fd())
	t.TTY = true
	if w, h, err := term.GetSize(fd); err == nil {
		t.Size = connect.Size{Cols: w, Rows: h}
	}
	old, err := term.MakeRaw(fd)
	if err != nil {
		return nil, fmt.Errorf("terminal: %w", err)
	}
	resize := make(chan connect.Size, 1)
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-winch:
				if w, h, err := term.GetSize(fd); err == nil {
					select {
					case resize <- connect.Size{Cols: w, Rows: h}:
					default:
					}
				}
			}
		}
	}()
	t.Resize = resize
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		signal.Stop(winch)
		close(done)
		_ = term.Restore(fd, old)
	}
	// Run deferred: restores on panic too, then lets the panic continue.
	return func() {
		if r := recover(); r != nil {
			restore()
			panic(r)
		}
		restore()
	}, nil
}

// forwardRun is one set of forwards to start.
type forwardRun struct {
	target    string
	resource  string // clusters
	namespace string // clusters
	raw       []string
}

// runForwards starts every set and holds them until Ctrl-C.
func (g *globals) runForwards(ctx context.Context, a *app.App, runs []forwardRun) error {
	var stops []func()
	defer func() {
		for _, s := range stops {
			s()
		}
	}()
	logf := func(format string, args ...any) { fmt.Fprintf(g.stderr, format+"\n", args...) }
	for _, r := range runs {
		h, err := a.FindHost(ctx, r.target)
		if err != nil {
			return err
		}
		if h.Kind == app.KindK8s {
			ref, ports, err := podSpecs(r)
			if err != nil {
				return err
			}
			for _, p := range ports {
				if (connect.ForwardSpec{Bind: p.Bind}).Exposed() {
					fmt.Fprintf(g.stderr, "Warning: %s listens on %s: anyone who can reach this machine can use it.\n", p, p.Bind)
				}
			}
			f, stop, err := a.StartPodForward(ctx, h.WithPod(ref), ports)
			if err != nil {
				return err
			}
			stops = append(stops, stop)
			f.SetLog(logf)
			for _, p := range f.Active {
				fmt.Fprintf(g.stderr, "Forwarding %s:%d -> %s port %s via %s (pod %s)\n", p.Bind, p.Local, ref, p.Remote, h.Name(), f.Pod())
			}
			continue
		}
		specs, err := parseSaved(r.raw)
		if err != nil {
			return err
		}
		g.warnExposed(specs)
		f, stop, err := a.StartForward(ctx, h, specs)
		if err != nil {
			return err
		}
		stops = append(stops, stop)
		f.SetLog(logf)
		g.printForwards(f, h.Name())
	}
	fmt.Fprintln(g.stderr, "Press Ctrl-C to stop.")
	<-ctx.Done()
	fmt.Fprintln(g.stderr, "Stopped.")
	return nil
}

// podSpecs reads a cluster forward: its pod reference and ports.
func podSpecs(r forwardRun) (k8scon.PodRef, []k8scon.PortSpec, error) {
	ref, err := k8scon.ParsePodRef(r.resource, r.namespace, "")
	if err != nil {
		return ref, nil, err
	}
	var ports []k8scon.PortSpec
	for _, s := range r.raw {
		p, err := k8scon.ParsePort(s)
		if err != nil {
			return ref, nil, err
		}
		ports = append(ports, p)
	}
	return ref, ports, nil
}

// savedRuns loads saved forward sets by name.
func savedRuns(ctx context.Context, a *app.App, names []string) ([]forwardRun, error) {
	var runs []forwardRun
	for _, n := range names {
		fs, err := a.Store.GetForwardSet(ctx, n)
		if err != nil {
			return nil, err
		}
		r := forwardRun{target: fs.Target, resource: fs.Resource, namespace: fs.Namespace, raw: fs.Specs}
		if err := checkRun(r); err != nil {
			return nil, fmt.Errorf("saved forward %s: %w", n, err)
		}
		runs = append(runs, r)
	}
	return runs, nil
}

// fitsHost says whether a host can run a set: pod forwards need a
// cluster, port forwards an SSH host.
func fitsHost(h app.Host, pods bool) error {
	switch {
	case h.Kind == app.KindWindows:
		return fmt.Errorf("%s is a Windows host reached over WinRM, which cannot forward ports", h.Name())
	case h.Kind == app.KindK8s && !pods:
		return fmt.Errorf("%s is a Kubernetes cluster; these forwards need an SSH host", h.Name())
	case h.Kind != app.KindK8s && pods:
		return fmt.Errorf("these forwards go to a pod; %s is not a Kubernetes cluster", h.Name())
	}
	return nil
}

// checkRun validates a set's specs for its kind of host.
func checkRun(r forwardRun) error {
	if len(r.raw) == 0 {
		return errors.New("give at least one forward")
	}
	if r.resource != "" {
		_, _, err := podSpecs(r)
		return err
	}
	_, err := parseSaved(r.raw)
	return err
}

// describeSet lists a set's forwards for people.
func describeSet(s store.ForwardSet) string {
	if s.Resource != "" {
		ref, _ := k8scon.ParsePodRef(s.Resource, s.Namespace, "")
		var m []string
		for _, x := range s.Specs {
			if p, err := k8scon.ParsePort(x); err == nil {
				m = append(m, fmt.Sprintf("%s:%d -> %s port %s", p.Bind, p.Local, ref, p.Remote))
			}
		}
		return strings.Join(m, "; ")
	}
	specs, _ := parseSaved(s.Specs)
	m := make([]string, len(specs))
	for i, sp := range specs {
		m[i] = sp.String()
	}
	return strings.Join(m, "; ")
}

func forwardCmd(g *globals) *cli.Command {
	var fwdDelYes bool
	dyn := func() cli.Flag {
		return &cli.StringSliceFlag{Name: "dynamic", Aliases: []string{"D"}, Usage: "SOCKS5 proxy on [BIND:]PORT (repeat)"}
	}
	return &cli.Command{
		Name:      "forward",
		Usage:     "Forward local ports to services a host can reach (for local development)",
		ArgsUsage: "HOST [BIND:]LPORT:ADDR:PORT... | CLUSTER pod/NAME|svc/NAME|deploy/NAME LPORT:PORT... | SAVED...",
		Description: `Forward local ports through an SSH host to services it can reach, until
Ctrl-C. LPORT:PORT means a port on the host itself; LPORT 0 picks a free
port. Ports listen on 127.0.0.1 unless a bind address is given.

--save remembers the forwards under a name; after that the name alone
starts them. A saved name wins over a host of the same name; --target
forces the host.`,
		UsageText: `  mcpd f web 5432:db.internal:5432 6379:cache:6379 --save dev
  mcpd f dev
  mcpd f list
  mcpd f web -D 1080
  mcpd f prod-cluster svc/api 8080:http -n shop --save api`,
		Flags: []cli.Flag{
			dyn(),
			&cli.StringFlag{Name: "save", Usage: "remember these forwards under this name"},
			&cli.BoolFlag{Name: "target", Usage: "the first argument is a host even if a saved forward has its name"},
			&cli.StringFlag{Name: "namespace", Aliases: []string{"n"}, Usage: "clusters: namespace (default: the cluster's)"},
		},
		Action: run(between(1, 1000), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				raw := append([]string{}, args[1:]...)
				for _, d := range cmd.StringSlice("dynamic") {
					raw = append(raw, "D:"+d)
				}
				if !cmd.Bool("target") && cmd.String("save") == "" && len(cmd.StringSlice("dynamic")) == 0 {
					// Saved names only: start them.
					allSaved := true
					for _, n := range args {
						if _, err := a.Store.GetForwardSet(ctx, n); err != nil {
							allSaved = false
							break
						}
					}
					if allSaved {
						runs, err := savedRuns(ctx, a, args)
						if err != nil {
							return err
						}
						return g.runForwards(ctx, a, runs)
					}
				}
				if len(raw) == 0 {
					return fmt.Errorf("%q is not a saved forward; to forward through a host, give LPORT:ADDR:PORT or -D PORT", args[0])
				}
				h, err := a.FindHost(ctx, args[0])
				if err != nil {
					return err
				}
				r := forwardRun{target: h.Ref, raw: raw}
				if h.Kind == app.KindK8s {
					if len(raw) < 2 || strings.HasPrefix(raw[0], "D:") {
						return fmt.Errorf("%s is a Kubernetes cluster: give pod/NAME, svc/NAME or deploy/NAME, then LPORT:PORT", h.Name())
					}
					r.resource, r.namespace, r.raw = raw[0], cmd.String("namespace"), raw[1:]
				}
				if err := checkRun(r); err != nil {
					return err
				}
				if name := cmd.String("save"); name != "" {
					if err := a.Store.PutForwardSet(ctx, store.ForwardSet{Name: name, Target: h.Ref, Resource: r.resource, Namespace: r.namespace, Specs: r.raw}); err != nil {
						return err
					}
					fmt.Fprintf(g.stderr, "Saved as %s; start it again with: mcpd f %s\n", name, name)
				}
				return g.runForwards(ctx, a, []forwardRun{r})
			})
		}),
		Commands: []*cli.Command{
			{
				Name: "list", Usage: "List saved forwards",
				Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
					return g.with(ctx, func(ctx context.Context, a *app.App) error {
						sets, err := a.Store.ForwardSets(ctx)
						if err != nil {
							return err
						}
						rows := make([][]string, 0, len(sets))
						for _, s := range sets {
							rows = append(rows, []string{s.Name, s.Target, describeSet(s)})
						}
						return g.table(sets, []string{"NAME", "HOST", "FORWARDS"}, rows)
					})
				}),
			},
			{
				Name: "connect", Usage: "Start saved forwards", ArgsUsage: "NAME...",
				Action: run(between(1, 100), func(ctx context.Context, cmd *cli.Command, args []string) error {
					return g.with(ctx, func(ctx context.Context, a *app.App) error {
						runs, err := savedRuns(ctx, a, args)
						if err != nil {
							return err
						}
						return g.runForwards(ctx, a, runs)
					})
				}),
			},
			{
				Name: "update", Usage: "Change a saved forward", ArgsUsage: "NAME [SPEC... replaces all]",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "target", Usage: "forward through this host instead"},
					&cli.StringSliceFlag{Name: "add", Usage: "add a forward (repeat; D:PORT for a SOCKS proxy)"},
					&cli.StringSliceFlag{Name: "remove", Usage: "remove a forward, as listed or as given (repeat)"},
				},
				Action: run(between(1, 1000), func(ctx context.Context, cmd *cli.Command, args []string) error {
					return g.with(ctx, func(ctx context.Context, a *app.App) error {
						fs, err := a.Store.GetForwardSet(ctx, args[0])
						if err != nil {
							return err
						}
						h, err := a.FindHost(ctx, fs.Target)
						if t := cmd.String("target"); t != "" {
							h, err = a.FindHost(ctx, t)
						}
						if err != nil {
							return err
						}
						if err := fitsHost(h, fs.Resource != ""); err != nil {
							return fmt.Errorf("%s: %w", fs.Name, err)
						}
						fs.Target = h.Ref
						if len(args) > 1 {
							fs.Specs = append([]string{}, args[1:]...)
						}
						for _, r := range cmd.StringSlice("remove") {
							kept := fs.Specs[:0]
							found := false
							for _, s := range fs.Specs {
								if sameSpec(s, r) {
									found = true
									continue
								}
								kept = append(kept, s)
							}
							if !found {
								return fmt.Errorf("%s has no forward %s", fs.Name, r)
							}
							fs.Specs = kept
						}
						fs.Specs = append(fs.Specs, cmd.StringSlice("add")...)
						if err := checkRun(forwardRun{target: fs.Target, resource: fs.Resource, namespace: fs.Namespace, raw: fs.Specs}); err != nil {
							return err
						}
						if err := a.Store.PutForwardSet(ctx, fs); err != nil {
							return err
						}
						return g.done(map[string]any{"name": fs.Name, "specs": fs.Specs, "target": fs.Target}, "updated %s: %s via %s", fs.Name, strings.Join(fs.Specs, " "), fs.Target)
					})
				}),
			},
			{
				Name: "delete", Usage: "Delete saved forwards", ArgsUsage: "NAME...",
				Flags: []cli.Flag{yesFlag(&fwdDelYes)},
				Action: run(between(1, 100), func(ctx context.Context, cmd *cli.Command, args []string) error {
					return g.with(ctx, func(ctx context.Context, a *app.App) error {
						for _, n := range args {
							if _, err := a.Store.GetForwardSet(ctx, n); err != nil {
								return err
							}
						}
						if err := g.sure(fwdDelYes, fmt.Sprintf("Delete saved forwards %s?", strings.Join(args, ", "))); err != nil {
							return err
						}
						deleted := []string{}
						for _, n := range args {
							if err := a.Store.DeleteForwardSet(ctx, n); err != nil {
								if len(deleted) > 0 {
									_ = g.done(map[string]any{"deleted": deleted}, "deleted %s", strings.Join(deleted, "\ndeleted "))
								}
								return err
							}
							deleted = append(deleted, n)
						}
						return g.done(map[string]any{"deleted": deleted}, "deleted %s", strings.Join(deleted, "\ndeleted "))
					})
				}),
			},
		},
	}
}

// sameSpec reports whether two saved specs mean the same forward.
func sameSpec(a, b string) bool {
	if a == b {
		return true
	}
	x, err1 := parseSaved([]string{a})
	y, err2 := parseSaved([]string{b})
	return err1 == nil && err2 == nil && x[0] == y[0]
}

// parseSaved reads saved specs; "D:" marks a SOCKS proxy.
func parseSaved(raw []string) ([]connect.ForwardSpec, error) {
	var local, dyn []string
	for _, r := range raw {
		if d, ok := strings.CutPrefix(r, "D:"); ok {
			dyn = append(dyn, d)
		} else {
			local = append(local, r)
		}
	}
	return specsFrom(local, dyn)
}
