package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/store"
)

func contextCmd(g *globals) *cli.Command {
	cmd := &cli.Command{Name: "context", Usage: "Manage context agents keep for plugins, plans or globally",
		Description: `Context entries are values kept per scope (a plugin, a plan, or _ for
global): text, numbers, true/false, lists or objects. Plans read them as
${context.SCOPE.KEY}. Every write is versioned with its author; locked
entries can only be changed from the CLI.`}

	var desc string
	set := &cli.Command{
		Name:      "set",
		ArgsUsage: "SCOPE KEY VALUE",
		Usage:     "Write an entry (plain text is stored as text)",
		UsageText: `  mcpd context set aws default_region us-east-1
  mcpd context set _ oncall ops --description "team on call"`,
		Action: run(exact(3), func(ctx context.Context, cmd *cli.Command, args []string) error {
			val := args[2]
			if !json.Valid([]byte(val)) {
				b, _ := json.Marshal(val)
				val = string(b)
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				e, err := a.Store.PutEntry(ctx, store.Entry{Scope: args[0], Key: args[1], Value: store.JSON(val), Description: desc, Author: "cli"}, store.PutOptions{Human: true})
				if err != nil {
					return err
				}
				return g.done(map[string]any{"scope": e.Scope, "key": e.Key, "version": e.Version}, "%s.%s at version %d", e.Scope, e.Key, e.Version)
			})
		}),
	}
	set.Flags = append(set.Flags, &cli.StringFlag{Name: "description", Usage: "what the entry is", Destination: &desc})

	get := &cli.Command{
		Name:      "get",
		ArgsUsage: "SCOPE KEY",
		Usage:     "Print an entry",
		Action: run(exact(2), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				e, err := a.Store.GetEntry(ctx, args[0], args[1])
				if err != nil {
					return err
				}
				if g.json {
					return g.printJSON(entryView(e))
				}
				val := decodeJSON(string(e.Value))
				if val == nil {
					val = "(null)"
				}
				return g.show(map[string]any{"scope": e.Scope, "key": e.Key, "value": val, "description": e.Description,
					"version": e.Version, "author": e.Author, "locked": e.Locked, "updated": e.UpdatedAt})
			})
		}),
	}

	var query string
	list := &cli.Command{
		Name:      "list",
		ArgsUsage: "[SCOPE]",
		Usage:     "List entries",
		Action: run(between(0, 1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			scope := ""
			if len(args) == 1 {
				scope = args[0]
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				es, err := a.Store.ListEntries(ctx, scope, query)
				if err != nil {
					return err
				}
				if g.json {
					views := make([]map[string]any, len(es))
					for i, e := range es {
						views[i] = entryView(e)
					}
					return g.printJSON(views)
				}
				var rows [][]string
				for _, e := range es {
					v := cell(inline(decodeJSON(string(e.Value))), 60)
					lock := ""
					if e.Locked {
						lock = "locked"
					}
					rows = append(rows, []string{e.Scope, e.Key, v, fmt.Sprint(e.Version), e.Author, lock})
				}
				return g.table(es, []string{"SCOPE", "KEY", "VALUE", "VERSION", "AUTHOR", ""}, rows)
			})
		}),
	}
	list.Flags = append(list.Flags, &cli.StringFlag{Name: "query", Usage: "text to search for", Destination: &query})

	history := &cli.Command{
		Name:      "history",
		ArgsUsage: "SCOPE KEY",
		Usage:     "Show an entry's past values",
		Action: run(exact(2), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				h, err := a.Store.EntryHistory(ctx, args[0], args[1], 0)
				if err != nil {
					return err
				}
				var rows [][]string
				for _, r := range h {
					v := cell(inline(decodeJSON(string(r.Value))), 60)
					if r.Deleted {
						v = "(deleted)"
					}
					rows = append(rows, []string{fmt.Sprint(r.Version), v, r.Author, ago(r.CreatedAt)})
				}
				return g.table(h, []string{"VERSION", "VALUE", "AUTHOR", "WHEN"}, rows)
			})
		}),
	}

	lockCmd := func(use string, lock bool) *cli.Command {
		return &cli.Command{
			Name:      use,
			ArgsUsage: "SCOPE KEY",
			Usage:     map[bool]string{true: "Stop agents from changing an entry", false: "Let agents change an entry again"}[lock],
			Action: run(exact(2), func(ctx context.Context, cmd *cli.Command, args []string) error {
				return g.with(ctx, func(ctx context.Context, a *app.App) error {
					e, err := a.Store.GetEntry(ctx, args[0], args[1])
					if err != nil {
						return err
					}
					l := lock
					_, err = a.Store.PutEntry(ctx, store.Entry{Scope: e.Scope, Key: e.Key, Value: e.Value, Author: "cli"}, store.PutOptions{Human: true, Lock: &l})
					if err != nil {
						return err
					}
					return g.done(map[string]any{"scope": e.Scope, "key": e.Key, "locked": lock}, "%sed %s.%s", use, e.Scope, e.Key)
				})
			}),
		}
	}

	var delYes bool
	del := &cli.Command{
		Name:      "delete",
		ArgsUsage: "SCOPE KEY",
		Usage:     "Delete an entry",
		Flags:     []cli.Flag{yesFlag(&delYes)},
		Action: run(exact(2), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				if _, err := a.Store.GetEntry(ctx, args[0], args[1]); err != nil {
					return err
				}
				if err := g.sure(delYes, fmt.Sprintf("Delete context %s.%s?", args[0], args[1])); err != nil {
					return err
				}
				if err := a.Store.DeleteEntry(ctx, args[0], args[1], "cli", true); err != nil {
					return err
				}
				return g.done(map[string]any{"scope": args[0], "key": args[1], "deleted": true}, "deleted %s.%s", args[0], args[1])
			})
		}),
	}
	cmd.Commands = append(cmd.Commands, set, get, list, history, lockCmd("lock", true), lockCmd("unlock", false), del)
	return cmd
}

// entryView is a context entry as --json shows it, the same in get and
// list: the value as stored (null kept).
func entryView(e store.Entry) map[string]any {
	return map[string]any{"scope": e.Scope, "key": e.Key, "value": e.Value, "description": e.Description,
		"version": e.Version, "author": e.Author, "locked": e.Locked, "updated": e.UpdatedAt}
}
