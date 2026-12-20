package cli

import (
	"context"
	"fmt"

	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/runtime"
)

func secretCmd(g *globals) *cli.Command {
	cmd := &cli.Command{Name: "secret", Aliases: []string{"secrets"}, Usage: "Manage credentials for plugins (encrypted at rest)",
		Description: `Secrets are encrypted at rest and never returned to agents. Name a secret
plugin/name to scope it to one plugin; a bare name is global. Plugins use them
as secret:NAME in env or headers and ${secret.NAME} in plans and provider config.`}

	var value, file, desc string
	set := &cli.Command{
		Name:      "set",
		ArgsUsage: "NAME",
		Usage:     "Store a secret (value from --value, --file or stdin)",
		UsageText: `  echo -n "$TOKEN" | mcpd secret set github/gh_token
  mcpd secret set aws/secret_key --file ~/.aws/key`,
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			scope, name, err := runtime.SplitName(args[0])
			if err != nil {
				return err
			}
			v, err := g.readValue(value, file)
			if err != nil {
				return err
			}
			if err := runtime.CheckValue(v); err != nil {
				return err
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				if err := a.Vault.Set(ctx, scope, name, v, desc); err != nil {
					return err
				}
				return g.done(map[string]any{"stored": args[0]}, "stored %s", args[0])
			})
		}),
	}
	set.Flags = append(set.Flags, &cli.StringFlag{Name: "value", Usage: "the value (visible in shell history; prefer stdin)", Destination: &value})
	set.Flags = append(set.Flags, &cli.StringFlag{Name: "file", Usage: "read the value from a file", Destination: &file})
	set.Flags = append(set.Flags, &cli.StringFlag{Name: "description", Usage: "what the secret is for", Destination: &desc})

	var all bool
	var scope string
	list := &cli.Command{
		Name:  "list",
		Usage: "List secret names (never values)",
		Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				ss, err := a.Vault.List(ctx, scope, all || scope == "")
				if err != nil {
					return err
				}
				var rows [][]string
				for _, s := range ss {
					n := s.Name
					if s.Scope != "" {
						n = s.Scope + "/" + s.Name
					}
					rows = append(rows, []string{n, s.Description, ago(s.UpdatedAt)})
				}
				return g.table(ss, []string{"NAME", "DESCRIPTION", "UPDATED"}, rows)
			})
		}),
	}
	list.Flags = append(list.Flags, &cli.StringFlag{Name: "plugin", Usage: "only this plugin's secrets", Destination: &scope})
	list.Flags = append(list.Flags, &cli.BoolFlag{Name: "all", Usage: "every scope", Destination: &all})

	get := &cli.Command{
		Name:      "get",
		ArgsUsage: "NAME",
		Usage:     "Print a secret's value (CLI only; agents cannot read secrets)",
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			scope, name, err := runtime.SplitName(args[0])
			if err != nil {
				return err
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				v, err := a.Vault.Reveal(ctx, scope, name)
				if err != nil {
					return err
				}
				return g.done(map[string]any{"name": args[0], "value": v}, "%s", v)
			})
		}),
	}

	var delYes bool
	del := &cli.Command{
		Name:      "delete",
		ArgsUsage: "NAME",
		Usage:     "Delete a secret",
		Flags:     []cli.Flag{yesFlag(&delYes)},
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			scope, name, err := runtime.SplitName(args[0])
			if err != nil {
				return err
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				if _, err := a.Store.SealedSecret(ctx, scope, name); err != nil {
					return err
				}
				if err := g.sure(delYes, fmt.Sprintf("Delete secret %s? Plugins using it lose it.", args[0])); err != nil {
					return err
				}
				if err := a.Vault.Delete(ctx, scope, name); err != nil {
					return err
				}
				return g.done(map[string]any{"deleted": args[0]}, "deleted %s", args[0])
			})
		}),
	}
	cmd.Commands = append(cmd.Commands, set, list, get, del)
	return cmd
}
