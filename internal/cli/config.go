package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal/config"
)

func configCmd(g *globals) *cli.Command {
	cmd := &cli.Command{Name: "config", Usage: "Show and change settings",
		Description: "Show and change mcpd's settings. The daemon reads them at start: restart it after a change (systemctl restart mcpd)."}
	list := &cli.Command{
		Name:  "list",
		Usage: "List settings with their values and defaults",
		Action: run(exact(0), func(ctx context.Context, _ *cli.Command, _ []string) error {
			cfg, err := config.Load(g.dirs.ConfigFile())
			if err != nil {
				return err
			}
			var rows [][]string
			out := map[string]string{}
			for _, s := range config.Settings {
				v := s.Value(cfg)
				out[s.Key] = v
				if v == "" {
					v = "-"
				}
				def := s.Default
				if def == "" {
					def = "-"
				}
				rows = append(rows, []string{s.Key, v, def, s.Help})
			}
			return g.table(out, []string{"SETTING", "VALUE", "DEFAULT", "DESCRIPTION"}, rows)
		}),
	}
	get := &cli.Command{
		Name:      "get",
		ArgsUsage: "KEY",
		Usage:     "Print one setting",
		Action: run(exact(1), func(ctx context.Context, _ *cli.Command, args []string) error {
			s, ok := config.Lookup(args[0])
			if !ok {
				return fmt.Errorf("no setting %q; settings are: %s", args[0], strings.Join(config.Keys(), ", "))
			}
			cfg, err := config.Load(g.dirs.ConfigFile())
			if err != nil {
				return err
			}
			if g.json {
				out := map[string]any{"key": s.Key, "value": nil, "default": nil}
				if v := s.Value(cfg); v != "" {
					out["value"] = v
				}
				if s.Default != "" {
					out["default"] = s.Default
				}
				return g.printJSON(out)
			}
			g.human("%s\n", s.Value(cfg))
			return nil
		}),
	}
	set := &cli.Command{
		Name:      "set",
		ArgsUsage: "KEY VALUE",
		Usage:     "Change a setting",
		UsageText: "  mcpd config set listen 127.0.0.1:8765\n  mcpd config set auto_install false",
		Action: run(exact(2), func(ctx context.Context, _ *cli.Command, args []string) error {
			if err := g.dirs.Ensure(); err != nil {
				return err
			}
			if err := config.Set(g.dirs.ConfigFile(), args[0], args[1]); err != nil {
				return err
			}
			return g.done(map[string]any{"key": args[0], "value": args[1]}, "%s = %s (restart the daemon to apply)", args[0], args[1])
		}),
	}
	unset := &cli.Command{
		Name:      "unset",
		ArgsUsage: "KEY",
		Usage:     "Return a setting to its default",
		Action: run(exact(1), func(ctx context.Context, _ *cli.Command, args []string) error {
			if err := config.Unset(g.dirs.ConfigFile(), args[0]); err != nil {
				return err
			}
			s, _ := config.Lookup(args[0])
			def := s.Default
			if def == "" {
				def = "none"
			}
			return g.done(map[string]any{"key": args[0], "default": s.Default}, "%s back to default (%s)", args[0], def)
		}),
	}
	cmd.Commands = append(cmd.Commands, list, get, set, unset)
	return cmd
}

// ask prompts on stderr and reads a line; empty input keeps def. It
// fails only when the command is interrupted.
func (g *globals) ask(question, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(g.stderr, "%s [%s]: ", question, def)
	} else {
		fmt.Fprintf(g.stderr, "%s: ", question)
	}
	line, err := g.readLine()
	if errors.Is(err, context.Canceled) {
		return "", err
	}
	if line = strings.TrimSpace(line); line == "" {
		return def, nil
	}
	return line, nil
}
