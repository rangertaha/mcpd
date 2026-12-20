package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/store"
)

func readSpec(g *globals, stdin io.Reader, file string) ([]byte, error) {
	if file == "" {
		return nil, errors.New("-f FILE is required (- for stdin)")
	}
	if file == "-" {
		if g == nil {
			g = &globals{stdin: stdin}
		}
		return g.readAll(16 << 20)
	}
	return os.ReadFile(file)
}

func planCmd(g *globals) *cli.Command {
	cmd := &cli.Command{Name: "plan", Aliases: []string{"plans"}, Usage: "Create, inspect and run plans"}
	var file, desc, status string

	put := func(use, short string, create bool) *cli.Command {
		var force bool
		c := &cli.Command{
			Name:      use,
			ArgsUsage: "NAME -f FILE",
			Usage:     short,
			Hidden:    true, // plans are written by agents
			Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
				raw, err := readSpec(g, g.stdin, file)
				if err != nil {
					return err
				}
				mode := app.SaveUpdate
				if create {
					mode = app.SaveCreate
				}
				return g.with(ctx, func(ctx context.Context, a *app.App) error {
					if _, err := a.SavePlan(ctx, app.LocalPerson(), app.SavePlanRequest{Name: args[0], Spec: raw, Description: desc, Mode: mode, Force: force}); errors.Is(err, app.ErrBreaksUsers) {
						return fmt.Errorf("%w (--force to save anyway)", err)
					} else if err != nil {
						return err
					}
					return g.done(map[string]any{"plan": args[0], use + "d": true}, "%sd plan %s", use, args[0])
				})
			}),
		}
		c.Flags = append(c.Flags, &cli.StringFlag{Name: "file", Aliases: []string{"f"}, Usage: "plan document (JSON), - for stdin", Destination: &file})
		c.Flags = append(c.Flags, &cli.StringFlag{Name: "description", Usage: "description (default: the spec's)", Destination: &desc})
		if !create {
			c.Flags = append(c.Flags, &cli.BoolFlag{Name: "force", Usage: "save even if plans using this one as a module would no longer work with it", Destination: &force})
		}
		return c
	}

	validate := &cli.Command{
		Name:      "validate",
		ArgsUsage: "-f FILE",
		Usage:     "Check a plan document and print its execution order",
		Hidden:    true,
		Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
			raw, err := readSpec(g, g.stdin, file)
			if err != nil {
				return err
			}
			var check app.PlanCheck
			if err := g.with(ctx, func(ctx context.Context, a *app.App) error {
				check, err = a.ValidatePlan(ctx, app.LocalPerson(), raw)
				return err
			}); err != nil {
				return err
			}
			if g.json {
				return g.printJSON(check)
			}
			for i, l := range check.Levels {
				g.human("%d: %s\n", i+1, strings.Join(l, ", "))
			}
			return nil
		}),
	}
	validate.Flags = append(validate.Flags, &cli.StringFlag{Name: "file", Aliases: []string{"f"}, Usage: "plan document (JSON), - for stdin", Destination: &file})

	list := &cli.Command{
		Name:      "list",
		ArgsUsage: "[QUERY]",
		Usage:     "List plans",
		Action: run(between(0, 1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			q := ""
			if len(args) == 1 {
				q = args[0]
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				ps, err := a.Store.SearchPlans(ctx, q, status)
				if err != nil {
					return err
				}
				var rows [][]string
				for _, p := range ps {
					rows = append(rows, []string{p.Name, p.Status, p.Description, ago(p.UpdatedAt)})
				}
				return g.table(ps, []string{"NAME", "STATUS", "DESCRIPTION", "UPDATED"}, rows)
			})
		}),
	}
	list.Flags = append(list.Flags, &cli.StringFlag{Name: "status", Usage: "only draft, applied, failed or destroyed", Destination: &status})

	show := &cli.Command{
		Name:      "show",
		ArgsUsage: "NAME",
		Usage:     "Show a plan's spec, status and outputs",
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				p, err := a.Store.GetPlan(ctx, args[0])
				if err != nil {
					return err
				}
				out := map[string]any{"name": p.Name, "description": p.Description, "status": p.Status, "outputs": p.Outputs, "updated": p.UpdatedAt}
				if spec, err := engine.Parse([]byte(p.Spec)); err == nil {
					nodes := []string{} // [] in --json when empty
					for n, r := range spec.Resources {
						nodes = append(nodes, "resource."+n+"  ("+r.Type+")")
					}
					for n, d := range spec.Data {
						nodes = append(nodes, "data."+n+"  ("+d.Type+")")
					}
					sort.Strings(nodes)
					out["nodes"] = nodes
				}
				if locks, _ := a.Store.Locks(ctx, p.Name); len(locks) > 0 {
					var ps []string
					for _, l := range locks {
						ps = append(ps, l.Name+"  "+l.Source+" "+l.Version)
					}
					out["providers"] = ps
				}
				return g.show(out)
			})
		}),
	}

	var force, delYes bool
	del := &cli.Command{
		Name:      "delete",
		ArgsUsage: "NAME",
		Usage:     "Delete a plan (destroy its resources first, or --force to forget them)",
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				if _, err := a.Store.GetPlan(ctx, args[0]); err != nil {
					return err
				}
				prompt := fmt.Sprintf("Delete plan %s?", args[0])
				if force {
					prompt = fmt.Sprintf("Delete plan %s and forget the resources it manages (they are not destroyed)?", args[0])
				}
				if err := g.sure(delYes, prompt); err != nil {
					return err
				}
				res, err := a.DeletePlan(ctx, app.LocalPerson(), args[0], force)
				switch {
				case errors.Is(err, app.ErrUsedAsModule):
					return fmt.Errorf("plan %s is used as a module by %s: delete or change those first, or --force", args[0], strings.Join(res.Users, ", "))
				case errors.Is(err, store.ErrPlanManages):
					return fmt.Errorf("plan %s still manages %d resources: run 'mcpd plan destroy %s' first, or --force", args[0], res.Managed, args[0])
				case err != nil:
					return err
				}
				return g.done(map[string]any{"deleted": args[0]}, "deleted plan %s", args[0])
			})
		}),
	}
	del.Flags = append(del.Flags, &cli.BoolFlag{Name: "force", Usage: "delete even if resources are managed (they are forgotten, not destroyed)", Destination: &force}, yesFlag(&delYes))

	var forceUnlock bool
	unlock := &cli.Command{
		Name:      "unlock",
		ArgsUsage: "NAME",
		Usage:     "Release a plan's lock left by a dead run",
		Flags: []cli.Flag{&cli.BoolFlag{Name: "force", Destination: &forceUnlock,
			Usage: "also release a live run's lock; that run is marked interrupted and stops"}},
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				run, err := a.Store.Unlock(ctx, args[0], forceUnlock)
				if err != nil {
					return err
				}
				if run == 0 {
					return g.done(map[string]any{"plan": args[0], "released_run": 0}, "%s is not locked", args[0])
				}
				return g.done(map[string]any{"plan": args[0], "released_run": run}, "released %s from run %d", args[0], run)
			})
		}),
	}

	check := &cli.Command{
		Name:  "check",
		Usage: "List stored plans that can't be read (plan updates and deletes wait for them)",
		Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				bad, err := a.UnreadablePlans(ctx)
				if err != nil {
					return err
				}
				if bad == nil {
					bad = []string{}
				}
				if len(bad) == 0 {
					return g.done(map[string]any{"unreadable": bad}, "every stored plan can be read")
				}
				return g.done(map[string]any{"unreadable": bad},
					"these stored plans can't be read: %s\nFix each with mcpd plan update NAME -f FILE, or delete it; until then plan updates and deletes need --force from a person",
					strings.Join(bad, ", "))
			})
		}),
	}

	var id string
	var impVars []string
	imp := &cli.Command{
		Name:      "import",
		ArgsUsage: "PLAN RESOURCE ID",
		Usage:     "Adopt an existing object as a resource of a plan",
		Action: run(exact(3), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				vm, err := varMap(impVars)
				if err != nil {
					return err
				}
				rep, err := a.Engine.Import(ctx, args[0], args[1], args[2], vm)
				if rep != nil {
					g.report(rep)
				}
				return err
			})
		}),
		Flags: []cli.Flag{&cli.StringSliceFlag{Name: "var", Usage: "set a plan input: NAME=VALUE (repeatable)", Destination: &impVars}},
	}
	_ = id

	upgrade := &cli.Command{
		Name:      "upgrade",
		ArgsUsage: "NAME [PROVIDER]",
		Usage:     "Unlock a plan's provider versions so the next run takes the newest allowed",
		Action: run(between(1, 2), func(ctx context.Context, cmd *cli.Command, args []string) error {
			prov := ""
			if len(args) == 2 {
				prov = args[1]
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				if _, err := a.Store.GetPlan(ctx, args[0]); err != nil {
					return err
				}
				if err := a.Store.DeleteLocks(ctx, args[0], prov); err != nil {
					return err
				}
				return g.done(map[string]any{"plan": args[0], "providers_unlocked": true}, "unlocked; the next run of %s resolves provider versions again", args[0])
			})
		}),
	}
	cmd.Commands = append(cmd.Commands, upgrade)
	cmd.Commands = append(cmd.Commands, put("create", "Create a plan from a JSON document", true), put("update", "Replace a plan's document", false),
		validate, list, show, del, unlock, check, imp)
	for _, action := range []string{engine.ActionPlan, engine.ActionApply, engine.ActionDestroy, engine.ActionRefresh} {
		cmd.Commands = append(cmd.Commands, actionCmd(g, action))
	}
	return cmd
}

func actionCmd(g *globals, action string) *cli.Command {
	short := map[string]string{
		engine.ActionPlan:    "Preview a plan's changes",
		engine.ActionApply:   "Apply a plan: create, update and delete to match it",
		engine.ActionDestroy: "Delete every resource a plan manages",
		engine.ActionRefresh: "Re-read a plan's resources from their providers",
	}[action]
	use := action
	if action == engine.ActionPlan {
		use = "preview"
	}
	var vars []string
	var noRefresh, yes bool
	var par int
	c := &cli.Command{
		Name:      use,
		ArgsUsage: "NAME",
		Usage:     short,
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			vm, err := varMap(vars)
			if err != nil {
				return err
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				o := engine.Options{Action: action, Variables: vm, NoRefresh: noRefresh, Parallelism: par}
				if !yes {
					// Show what will change and ask first, as for single
					// resources; apply then does only what was shown.
					expect, done, err := g.previewRun(ctx, a, args[0], o)
					if err != nil {
						return err
					}
					if done != nil {
						if g.json {
							return g.printJSON(done)
						}
						return nil
					}
					o.Expect = expect
				}
				rep, err := a.Runs.Run(ctx, args[0], o, true)
				if rep != nil {
					g.report(rep)
					if err == nil && rep.Status != engine.StatusOK {
						err = fmt.Errorf("%s %s", action, rep.Status)
					}
				}
				return err
			})
		}),
	}
	c.Flags = append(c.Flags, &cli.StringSliceFlag{Name: "var", Usage: "override a variable: NAME=VALUE (JSON or text; repeatable)", Destination: &vars})
	if action != engine.ActionRefresh && action != engine.ActionDestroy {
		c.Flags = append(c.Flags, &cli.BoolFlag{Name: "no-refresh", Usage: "skip reading resources before planning", Destination: &noRefresh})
	}
	c.Flags = append(c.Flags, &cli.IntFlag{Name: "parallelism", Usage: "nodes run at once", Destination: &par})
	if action == engine.ActionApply || action == engine.ActionDestroy {
		c.Flags = append(c.Flags, &cli.BoolFlag{Name: "yes", Aliases: []string{"y"}, Usage: "do not preview or ask for confirmation", Destination: &yes})
	}
	return c
}

// previewRun shows what an apply or destroy would change and asks to go
// on. It returns the action previewed for each node, which the run must
// keep; done, if there is nothing to do (the run is skipped and done is
// the result); or errNotConfirmed if the answer was not yes.
func (g *globals) previewRun(ctx context.Context, a *app.App, name string, o engine.Options) (expect map[string]string, done *engine.Report, err error) {
	switch o.Action {
	case engine.ActionApply:
		po := o
		po.Action = engine.ActionPlan
		rep, err := a.Runs.Run(ctx, name, po, true)
		if err != nil {
			return nil, nil, err
		}
		if rep.Status != engine.StatusOK {
			g.report(rep)
			return nil, nil, fmt.Errorf("preview %s", rep.Status)
		}
		if noChange(rep) {
			// The preview is the result; with --json the caller prints it.
			if !g.json {
				g.report(rep)
			}
			g.say("Nothing to change.")
			return nil, rep, nil
		}
		g.preview(rep, func() { g.report(rep) })
		expect := map[string]string{}
		for _, n := range rep.Nodes {
			if n.Action != "no-op" && n.Action != "read" {
				expect[n.Address] = n.Action
			}
		}
		if !g.confirm(fmt.Sprintf("Apply these changes to %s?", name)) {
			return nil, nil, g.declined()
		}
		return expect, nil, nil
	case engine.ActionDestroy:
		if _, err := a.Store.GetPlan(ctx, name); err != nil {
			return nil, nil, err
		}
		res, err := a.Store.Resources(ctx, name)
		if err != nil {
			return nil, nil, err
		}
		expect := map[string]string{}
		for _, r := range res {
			if r.Kind == "resource" || r.Kind == "" {
				g.say("- delete   %s", r.Address)
				expect[r.Address] = "delete"
			}
		}
		if len(expect) == 0 {
			g.say("Nothing to delete.")
			return nil, &engine.Report{Plan: name, Action: o.Action, Status: engine.StatusOK, Summary: "destroy: nothing to do", Nodes: []engine.NodeResult{}}, nil
		}
		if !g.confirm(fmt.Sprintf("Delete these %d resources of %s?", len(expect), name)) {
			return nil, nil, g.declined()
		}
		// Only these: a resource added meanwhile is not deleted unseen.
		return expect, nil, nil
	}
	return nil, nil, nil
}

// errNotConfirmed ends a command whose question was not answered yes:
// nothing changed, and the exit status says so.
var errNotConfirmed = errors.New("not confirmed: nothing was changed (pass --yes to skip the question)")

// sure asks before something that cannot be undone, unless yes (--yes)
// was given; without a terminal to answer it is refused.
func (g *globals) sure(yes bool, prompt string) error {
	if yes || g.confirm(prompt) {
		return nil
	}
	return g.declined()
}

// yesFlag is --yes/-y for a command that asks before deleting.
func yesFlag(dst *bool) cli.Flag {
	return &cli.BoolFlag{Name: "yes", Aliases: []string{"y"}, Usage: "do not ask for confirmation", Destination: dst}
}

// declined is the error for a question not answered yes: the interrupt,
// if that is why, so the command reports it as one.
func (g *globals) declined() error {
	if err := g.context().Err(); err != nil {
		return err
	}
	return errNotConfirmed
}

// preview shows a planned change before the question: on stdout, or on
// stderr with --json, where stdout holds only the final result.
func (g *globals) preview(rep *engine.Report, show func()) {
	if !g.json {
		show()
		return
	}
	enc := json.NewEncoder(g.stderr)
	enc.SetIndent("", "  ")
	_ = enc.Encode(rep)
}

// report prints a run's result: JSON with --json, else a summary.
//
//mcpd:stdout
func (g *globals) report(rep *engine.Report) {
	if g.json {
		_ = g.printJSON(rep)
		return
	}
	for _, n := range rep.Nodes {
		mark := map[string]string{engine.StatusOK: "✓", engine.StatusPlanned: "~", engine.StatusFailed: "✗", engine.StatusSkipped: "-"}[n.Status]
		line := fmt.Sprintf("%s %-8s %-40s %6dms", mark, n.Action, n.Address, n.Millis)
		if n.Error != "" {
			line += "  " + n.Error
		}
		fmt.Fprintln(g.stdout, line)
	}
	for _, e := range rep.Errors {
		fmt.Fprintln(g.stdout, "error:", e)
	}
	if len(rep.Outputs) > 0 {
		fmt.Fprintln(g.stdout, "outputs:")
		for k, v := range rep.Outputs {
			b, _ := json.Marshal(v)
			fmt.Fprintf(g.stdout, "  %s = %s\n", k, b)
		}
	}
	fmt.Fprintf(g.stdout, "run %d %s: %s (%dms)\n", rep.Run, rep.Status, rep.Summary, rep.Millis)
}

// varMap parses --var NAME=VALUE flags (JSON values, else text).
func varMap(vars []string) (map[string]any, error) {
	vm := map[string]any{}
	for _, v := range vars {
		k, val, ok := strings.Cut(v, "=")
		if !ok {
			return nil, fmt.Errorf("--var %q: want NAME=VALUE", v)
		}
		var j any
		if json.Unmarshal([]byte(val), &j) == nil {
			vm[k] = j
		} else {
			vm[k] = val
		}
	}
	return vm, nil
}
