package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal"
)

// manCmd writes a man page per command (mcpd.1, mcpd-plan-apply.1, ...).
func manCmd(root *cli.Command) *cli.Command {
	return &cli.Command{
		Name:      "man",
		Usage:     "Write man pages to DIR",
		ArgsUsage: "DIR",
		Hidden:    true,
		Action: run(exact(1), func(_ context.Context, _ *cli.Command, args []string) error {
			if err := os.MkdirAll(args[0], 0o755); err != nil {
				return err
			}
			return writeMan(root, nil, args[0], time.Now())
		}),
	}
}

func writeMan(cmd *cli.Command, parents []string, dir string, date time.Time) error {
	path := append(append([]string{}, parents...), cmd.Name)
	f, err := os.Create(filepath.Join(dir, strings.Join(path, "-")+".1"))
	if err != nil {
		return err
	}
	manPage(f, cmd, path, date)
	if err := f.Close(); err != nil {
		return err
	}
	for _, sub := range cmd.Commands {
		if sub.Hidden || sub.Name == "help" || sub.Name == "completion" {
			continue
		}
		if err := writeMan(sub, path, dir, date); err != nil {
			return err
		}
	}
	return nil
}

// roff escapes text for troff.
func roff(s string) string {
	s = strings.ReplaceAll(s, `\`, `\e`)
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, ".") || strings.HasPrefix(l, "'") {
			l = `\&` + l
		}
		out = append(out, strings.ReplaceAll(l, "-", `\-`))
	}
	return strings.Join(out, "\n")
}

func manPage(w io.Writer, cmd *cli.Command, path []string, date time.Time) {
	full := strings.Join(path, " ")
	fmt.Fprintf(w, ".TH %q 1 %q %q \"mcpd manual\"\n", strings.ToUpper(strings.Join(path, "-")), date.Format("2006-01-02"), "mcpd "+internal.VERSION)
	fmt.Fprintf(w, ".SH NAME\n%s \\- %s\n", roff(strings.Join(path, "-")), roff(cmd.Usage))
	fmt.Fprintf(w, ".SH SYNOPSIS\n.B %s\n", roff(full))
	if len(visible(cmd.Commands)) > 0 {
		fmt.Fprintf(w, "COMMAND\n")
	} else {
		if len(cmd.Flags) > 0 {
			fmt.Fprintf(w, "[OPTIONS] ")
		}
		fmt.Fprintf(w, "%s\n", roff(cmd.ArgsUsage))
	}
	if cmd.Description != "" {
		fmt.Fprintf(w, ".SH DESCRIPTION\n%s\n", roff(cmd.Description))
	}
	if cmd.UsageText != "" {
		fmt.Fprintf(w, ".SH EXAMPLES\n.nf\n%s\n.fi\n", roff(cmd.UsageText))
	}
	var flags []cli.Flag
	for _, f := range cmd.Flags {
		if v, ok := f.(cli.VisibleFlag); ok && !v.IsVisible() {
			continue
		}
		flags = append(flags, f)
	}
	if len(flags) > 0 {
		fmt.Fprintf(w, ".SH OPTIONS\n")
		for _, f := range flags {
			var names []string
			for _, n := range f.Names() {
				if len(n) == 1 {
					names = append(names, "-"+n)
				} else {
					names = append(names, "--"+n)
				}
			}
			usage := ""
			if d, ok := f.(cli.DocGenerationFlag); ok {
				usage = d.GetUsage()
			}
			fmt.Fprintf(w, ".TP\n.B %s\n%s\n", roff(strings.Join(names, ", ")), roff(usage))
		}
	}
	if subs := visible(cmd.Commands); len(subs) > 0 {
		fmt.Fprintf(w, ".SH COMMANDS\n")
		for _, s := range subs {
			fmt.Fprintf(w, ".TP\n.B %s %s\n%s\n", roff(s.Name), roff(s.ArgsUsage), roff(s.Usage))
		}
		fmt.Fprintf(w, ".SH SEE ALSO\n")
		var refs []string
		for _, s := range subs {
			refs = append(refs, fmt.Sprintf(".BR %s (1)", roff(strings.Join(append(append([]string{}, path...), s.Name), "-"))))
		}
		fmt.Fprintln(w, strings.Join(refs, ",\n"))
	}
}

func visible(cmds []*cli.Command) []*cli.Command {
	var out []*cli.Command
	for _, c := range cmds {
		if !c.Hidden && c.Name != "help" && c.Name != "completion" {
			out = append(out, c)
		}
	}
	return out
}
