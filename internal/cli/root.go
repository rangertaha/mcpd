// Package cli is mcpd's command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal"
	"github.com/rangertaha/mcpd/internal/actor"
	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/paths"
)

type globals struct {
	json   bool
	args   []string
	app    *app.App // opened up front for the provider commands
	dirs   paths.Dirs
	stdout io.Writer
	stderr io.Writer
	stdin  io.Reader
	ctx    context.Context // ends on Ctrl-C
	lines  lineReader
}

// Execute runs the command line and returns the exit code.
//
//mcpd:stdout
func Execute() int {
	return runCLI(os.Args, os.Stdin, os.Stdout, os.Stderr)
}

func runCLI(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runCLIContext(context.Background(), args, stdin, stdout, stderr)
}

// runCLIContext runs the CLI; ending parent acts as Ctrl-C (for tests).
//
//mcpd:stdout
func runCLIContext(parent context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	// The in-process CLI acts for the person running it; every command
	// inherits this context.
	ctx, stop := signal.NotifyContext(actor.With(parent, app.DefaultPerson), os.Interrupt, syscall.SIGTERM)
	defer stop()
	g := &globals{stdout: stdout, stderr: stderr, stdin: stdin, args: args, ctx: ctx}
	if wantsProviders(args[1:]) {
		g.dirs = paths.Resolve()
		if a, err := g.open(ctx); err == nil {
			g.app = a
			defer a.Close()
		}
	}
	return g.execute(ctx)
}

func (g *globals) execute(ctx context.Context) int {
	root := newRoot(g, ctx)
	if err := root.Run(ctx, g.args); err != nil {
		var code exitCode
		if errors.As(err, &code) {
			return int(code)
		}
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			fmt.Fprintln(g.stderr, "Interrupted.")
			return 130 // as shells report SIGINT
		}
		if err != errSilent {
			fmt.Fprintln(g.stderr, "Error:", strings.TrimPrefix(err.Error(), "Error: "))
		}
		return 1
	}
	return 0
}

// rerun runs the same command line again, after the provider tree changed.
func (g *globals) rerun(ctx context.Context) int { return g.execute(ctx) }

// newRoot writes to stdout.
//
//mcpd:stdout
func newRoot(g *globals, ctx context.Context) *cli.Command {
	root := &cli.Command{
		Name:  "mcpd",
		Usage: "Model Context Protocol orchestration layer for AI agents and their human operators",
		Description: `A Terraform-compatible control plane for AI agents: run any Terraform provider
and MCP server through one MCP server and one consistent CLI, with state,
locks, drift detection, lifecycle protection and encrypted secrets, plus
shells and port forwarding to connections and compute resources.

Agents connect over MCP (mcpd serve, or mcpd mcp on stdio) and apply a whole
plan in one request. People use the same operations from this CLI.`,
		Version:               fmt.Sprintf("%s (commit %s, built %s)", internal.VERSION, internal.COMMIT, internal.COMPILED),
		Reader:                stdin(g),
		Writer:                g.stdout,
		ErrWriter:             g.stderr,
		EnableShellCompletion: true,
		HideHelpCommand:       true,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "json", Usage: "machine-readable output for scripts", Hidden: true, Destination: &g.json},
		},
		Before: func(ctx context.Context, _ *cli.Command) (context.Context, error) {
			g.dirs = paths.Resolve()
			return ctx, nil
		},
		ExitErrHandler: func(context.Context, *cli.Command, error) {}, // errors are printed by run
	}
	root.Commands = []*cli.Command{serveCmd(g), mcpCmd(g), initCmd(g), versionCmd(g),
		configCmd(g), connectCmd(g), forwardCmd(g), pluginCmd(g), providerCmd(g, g.app, ctx), secretCmd(g), contextCmd(g), planCmd(g), runCmd(g), stateCmd(g), manCmd(root)}
	applyAliases(root)
	groupActions(root)
	return root
}

// groupActions gives every command that only groups others an action:
// with no arguments it shows the group's help, "help [COMMAND...]" shows
// the help of the command named, and anything else is an unknown
// command. Without it urfave reports these as missing help topics.
func groupActions(c *cli.Command) {
	if len(c.Commands) > 0 && c.Action == nil {
		c.Action = groupAction
	}
	for _, sub := range c.Commands {
		groupActions(sub)
	}
}

func groupAction(ctx context.Context, cmd *cli.Command) error {
	args := cmd.Args().Slice()
	if len(args) == 0 {
		return showHelp(ctx, cmd)
	}
	if args[0] != "help" {
		if cmd.Name == "provider" {
			return fmt.Errorf("unknown provider %q; see mcpd plugin list", args[0])
		}
		return fmt.Errorf("unknown command %q (see %s --help)", args[0], cmd.FullName())
	}
	target := cmd
	for _, a := range args[1:] {
		if a == "help" { // mcpd help help: help itself has no page; show this one
			continue
		}
		next := target.Command(a)
		if next == nil {
			return fmt.Errorf("unknown command %q (see %s --help)", a, target.FullName())
		}
		target = next
	}
	return showHelp(ctx, target)
}

// showHelp prints a command's help as --help does.
func showHelp(ctx context.Context, cmd *cli.Command) error {
	lineage := cmd.Lineage()
	switch {
	case len(lineage) == 1:
		return cli.ShowRootCommandHelp(cmd)
	case len(cmd.VisibleCommands()) > 0:
		return cli.ShowSubcommandHelp(cmd)
	default:
		return cli.ShowCommandHelp(ctx, lineage[1], cmd.Name)
	}
}

func stdin(g *globals) io.Reader { return g.stdin }

// argCheck validates positional arguments.
type argCheck func(cmd *cli.Command, args []string) error

func usageErr(cmd *cli.Command, want string, got int) error {
	return fmt.Errorf("%s takes %s, got %d (usage: %s)", cmd.FullName(), want, got, usageLine(cmd))
}

// usageLine is how to call cmd: its usage text's first line, which names
// the flags it needs, or else its name and arguments.
func usageLine(cmd *cli.Command) string {
	if u, _, _ := strings.Cut(strings.TrimSpace(cmd.UsageText), "\n"); u != "" {
		return strings.TrimSpace(u)
	}
	return strings.TrimSpace(cmd.FullName() + " " + cmd.ArgsUsage)
}

// exact wants exactly n arguments.
func exact(n int) argCheck {
	return func(cmd *cli.Command, args []string) error {
		if len(args) != n {
			if n == 0 {
				return usageErr(cmd, "no arguments", len(args))
			}
			return usageErr(cmd, fmt.Sprintf("%d argument(s)", n), len(args))
		}
		return nil
	}
}

// between wants from lo to hi arguments.
func between(lo, hi int) argCheck {
	return func(cmd *cli.Command, args []string) error {
		if len(args) < lo || len(args) > hi {
			return usageErr(cmd, fmt.Sprintf("%d to %d arguments", lo, hi), len(args))
		}
		return nil
	}
}

// run adapts a command body: it checks arguments, then calls fn.
func run(check argCheck, fn func(context.Context, *cli.Command, []string) error) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		args := cmd.Args().Slice()
		if check != nil {
			if err := check(cmd, args); err != nil {
				return err
			}
		}
		return fn(ctx, cmd, args)
	}
}

func (g *globals) open(ctx context.Context) (*app.App, error) {
	return app.Open(ctx, g.dirs, app.Options{Log: slog.New(slog.NewTextHandler(g.stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))})
}

// with opens the app for one command and closes it afterwards.
func (g *globals) with(ctx context.Context, fn func(context.Context, *app.App) error) error {
	if g.app != nil {
		return fn(ctx, g.app)
	}
	a, err := g.open(ctx)
	if err != nil {
		return err
	}
	defer a.Close()
	return fn(ctx, a)
}

// printJSON writes to stdout.
//
//mcpd:stdout
func (g *globals) printJSON(v any) error {
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice && rv.IsNil() {
		v = []any{} // an empty list, not null
	}
	enc := json.NewEncoder(g.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// table prints rows, or JSON of v with --json.
//
//mcpd:stdout
func (g *globals) table(v any, header []string, rows [][]string) error {
	if g.json {
		return g.printJSON(v)
	}
	tw := tabwriter.NewWriter(g.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, r := range rows {
		fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	return tw.Flush()
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t).Round(time.Second)
	switch {
	case d < time.Minute:
		return d.String() + " ago"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return t.Local().Format("2006-01-02")
}

func versionCmd(g *globals) *cli.Command {
	return &cli.Command{
		Name:  "version",
		Usage: "Print the version",
		Action: run(exact(0), func(context.Context, *cli.Command, []string) error {
			if g.json {
				return g.printJSON(map[string]string{"version": internal.VERSION, "commit": internal.COMMIT, "compiled": internal.COMPILED})
			}
			g.human("mcpd %s (commit %s, built %s)\n", internal.VERSION, internal.COMMIT, internal.COMPILED)
			return nil
		}),
	}
}

// kv parses KEY=VALUE pairs.
func kv(pairs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("%q: want KEY=VALUE", p)
		}
		out[k] = v
	}
	return out, nil
}

// msgs is where messages and prompts for a person go: stdout, or stderr
// with --json, so stdout holds only the JSON.
//
//mcpd:stdout
func (g *globals) msgs() io.Writer {
	if g.json {
		return g.stderr
	}
	return g.stdout
}

// say writes a message line for a person.
func (g *globals) say(format string, a ...any) {
	fmt.Fprintf(g.msgs(), format+"\n", a...)
}
