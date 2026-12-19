package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/store"
)

func runCmd(g *globals) *cli.Command {
	cmd := &cli.Command{Name: "run", Aliases: []string{"runs"}, Usage: "Inspect run history"}
	var status string
	var limit int
	list := &cli.Command{
		Name:      "list",
		ArgsUsage: "[PLAN]",
		Usage:     "List runs, newest first",
		Action: run(between(0, 1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				var runs []store.Run
				var err error
				if len(args) == 1 {
					runs, err = a.Store.Runs(ctx, args[0], limit)
				} else {
					runs, err = a.Store.ListRuns(ctx, status, limit)
				}
				if err != nil {
					return err
				}
				var rows [][]string
				for _, r := range runs {
					rows = append(rows, []string{fmt.Sprint(r.ID), r.Plan, r.Action, r.Status, r.Summary, ago(r.StartedAt)})
				}
				return g.table(runs, []string{"RUN", "PLAN", "ACTION", "STATUS", "SUMMARY", "STARTED"}, rows)
			})
		}),
	}
	list.Flags = append(list.Flags, &cli.StringFlag{Name: "status", Usage: "only runs with this status", Destination: &status})
	list.Flags = append(list.Flags, &cli.IntFlag{Name: "limit", Value: 20, Usage: "how many", Destination: &limit})

	show := &cli.Command{
		Name:      "show",
		ArgsUsage: "RUN",
		Usage:     "Show a run with every change it made",
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("run id %q is not a number", args[0])
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				r, err := a.Store.GetRun(ctx, id)
				if err != nil {
					return err
				}
				cs, err := a.Store.Changes(ctx, store.ChangeFilter{Run: id})
				if err != nil {
					return err
				}
				if g.json {
					return g.printJSON(map[string]any{"run": r, "changes": cs})
				}
				_ = g.fields(r, [2]string{"run", fmt.Sprint(r.ID)}, [2]string{"plan", r.Plan}, [2]string{"action", r.Action},
					[2]string{"status", r.Status}, [2]string{"summary", r.Summary},
					[2]string{"started", r.StartedAt.Local().Format("2006-01-02 15:04:05")})
				fmt.Fprintln(g.stdout)
				var rows [][]string
				for _, c := range cs {
					msg := c.Error
					if msg == "" {
						msg = strings.SplitN(c.Output, "\n", 2)[0]
					}
					rows = append(rows, []string{c.Address, c.Action, c.Status, msg})
				}
				return g.table(nil, []string{"NODE", "ACTION", "STATUS", "DETAIL"}, rows)
			})
		}),
	}
	cmd.Commands = append(cmd.Commands, list, show)
	return cmd
}

func stateCmd(g *globals) *cli.Command {
	cmd := &cli.Command{Name: "state", Usage: "Read stored state (no provider calls)"}
	show := &cli.Command{
		Name:      "show",
		ArgsUsage: "PLAN [ADDRESS]",
		Usage:     "Show nodes' state, sensitive values redacted",
		Action: run(between(1, 2), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				if len(args) == 2 {
					r, err := a.Store.GetResource(ctx, args[0], args[1])
					if err != nil {
						return err
					}
					return g.show(map[string]any{"address": r.Address, "type": r.Type, "provider": r.Plugin, "tainted": r.Tainted,
						"updated": r.UpdatedAt, "attributes": decodeJSON(string(r.View))})
				}
				vs, err := a.Store.Views(ctx, args[0])
				if err != nil {
					return err
				}
				if len(vs) == 0 {
					if _, err := a.Store.GetPlan(ctx, args[0]); err != nil {
						return err
					}
				}
				var rows [][]string
				for _, v := range vs {
					rows = append(rows, []string{v.Address, v.Type, v.Plugin, ago(v.UpdatedAt)})
				}
				return g.table(vs, []string{"ADDRESS", "TYPE", "PLUGIN", "UPDATED"}, rows)
			})
		}),
	}
	var address string
	var limit int
	history := &cli.Command{
		Name:      "history",
		ArgsUsage: "PLAN",
		Usage:     "Show every change with before and after",
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				cs, more, err := a.Store.History(ctx, store.ChangeFilter{Plan: args[0], Address: address, Limit: limit})
				if err != nil {
					return err
				}
				if len(cs) == 0 { // a deleted plan's history is still shown
					if _, err := a.Store.GetPlan(ctx, args[0]); err != nil {
						return err
					}
				}
				if more {
					g.say("Showing the latest %d changes; older ones are left out (--limit N for more).", len(cs))
				}
				var rows [][]string
				for _, c := range cs {
					rows = append(rows, []string{fmt.Sprint(c.Run), c.Address, c.Action, c.Status, ago(c.At)})
				}
				return g.table(cs, []string{"RUN", "ADDRESS", "ACTION", "STATUS", "WHEN"}, rows)
			})
		}),
	}
	history.Flags = append(history.Flags, &cli.StringFlag{Name: "address", Usage: "only this node", Destination: &address},
		&cli.IntFlag{Name: "limit", Usage: "how many of the latest changes to show (default 500)", Destination: &limit})
	cmd.Commands = append(cmd.Commands, show, history)
	return cmd
}
