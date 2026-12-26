package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/catalog"
	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/store"
)

// wantsProviders reports whether a command line needs the provider
// tree, which is built from the schema cache.
func wantsProviders(args []string) bool {
	for _, a := range args {
		if a == "--generate-shell-completion" {
			return true
		}
	}
	help := false
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if a == "help" && !help { // mcpd help p ...
			help = true
			continue
		}
		return a == "p" || a == "provider" || a == "man"
	}
	return false
}

const providerUsage = "Manage resources of Terraform providers: list, get, create, update, delete, import, read"

// providerCmd is "mcpd provider" (alias p). Its subcommands come from
// the catalogs of the installed providers when a is set.
func providerCmd(g *globals, a *app.App, ctx context.Context) *cli.Command {
	cmd := &cli.Command{
		Name:    "provider",
		Aliases: []string{"p"},
		Usage:   providerUsage,
		Description: `Every resource type and data source of every Terraform provider becomes
a command, with one flag per attribute:

  mcpd p PROVIDER [CONFIG FLAGS] TYPE VERB [FLAGS]

Verbs: list, get, create, update, delete and import for resources; read
for data sources. Run "help" at any level to see what is available.

Values: plain text, numbers and true/false. Lists: a,b or repeat the flag.
Maps: Key=Value,Key2=Value2. Nested blocks: Key=Value,Inner={K=V}, and
lists of blocks: [{K=V},{K=V}] or repeat the flag. file://PATH reads a
value from a file; secret://NAME refers to a stored secret, and is the
only way to give a sensitive attribute.`,
		DisableSliceFlagSeparator: true,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "output", Aliases: []string{"o"}, Value: "table", Usage: "table or text", Validator: outputFormat},
			&cli.StringFlag{Name: "query", Usage: "show only these attributes: a.b, list[0].c, comma separated"},
		},
	}
	if a == nil {
		return cmd
	}
	names, err := a.ProviderNames(ctx)
	if err != nil {
		return cmd
	}
	for _, name := range names {
		cmd.Commands = append(cmd.Commands, g.providerSub(ctx, a, name))
	}
	return cmd
}

// reserved flag names; attributes with these names get an "attr-" prefix.
var reserved = map[string]bool{"ref": true, "profile": true, "dry-run": true, "yes": true, "refresh": true, "output": true,
	"query": true, "unset": true, "max-items": true, "starting-token": true, "help": true, "file": true, "id": true,
	"prevent-destroy": true, "no-prevent-destroy": true, "ignore-changes": true, "create-before-destroy": true}

func (g *globals) providerSub(ctx context.Context, a *app.App, name string) *cli.Command {
	cat, err := a.CachedCatalog(ctx, name)
	if err != nil {
		// Not cached yet: read the schema once, then run the command again.
		return &cli.Command{
			Name: name, Usage: "Terraform provider (schema not read yet: the first use reads it)", SkipFlagParsing: true,
			Action: func(ctx context.Context, _ *cli.Command) error {
				fmt.Fprintf(g.stderr, "Reading the %s provider's schema (once)...\n", name)
				if _, err := a.Catalog(ctx, name); err != nil {
					return err
				}
				if code := g.rerun(ctx); code != 0 {
					return exitCode(code) // its own status, 130 included
				}
				return nil
			},
		}
	}
	usage := "Terraform provider"
	if cat.Version != "" && cat.Version != "builtin" && !strings.HasPrefix(cat.Version, "path:") {
		usage += " " + cat.Version
	}
	if cat.Version == "builtin" {
		usage = "Built-in provider"
	}
	pc := &cli.Command{
		Name: name, Usage: usage, DisableSliceFlagSeparator: true,
		Description: firstNonEmpty(cat.Description, fmt.Sprintf("Resources and data sources of the %s provider. Provider settings come from\nits stored configuration (mcpd plugin configure), a --profile, or the\nflags below.", name)),
		Flags:       []cli.Flag{&cli.StringFlag{Name: "profile", Usage: "use a stored provider configuration (default: the plugin's own)", Local: true}},
	}
	cfgFlags, _ := attrFlags(cat.Config, true)
	pc.Flags = append(pc.Flags, cfgFlags...)
	pc.Before = func(ctx context.Context, cmd *cli.Command) (context.Context, error) {
		_, err := collect(cmd, cat.Config) // check provider settings whatever the command
		return ctx, err
	}
	pc.Commands = append(pc.Commands, &cli.Command{
		Name: "test", Usage: "Start the provider with its configuration and check it is accepted",
		Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
			pcmd := providerOf(cmd)
			cfg, err := collect(pcmd, cat.Config)
			if err != nil {
				return err
			}
			if err := a.ProviderTest(ctx, name, pcmd.String("profile"), cfg); err != nil {
				return err
			}
			return g.done(map[string]any{"provider": name, "accepted": true}, "%s: configuration accepted", name)
		}),
	})
	pc.Commands = append(pc.Commands, &cli.Command{
		Name: "types", Usage: "List the provider's resource types and data sources",
		Flags: []cli.Flag{&cli.StringFlag{Name: "search", Usage: "only types whose name or description contains this"}},
		Action: run(exact(0), func(_ context.Context, cmd *cli.Command, _ []string) error {
			q := strings.ToLower(cmd.String("search"))
			var rows [][]string
			var list []map[string]any
			for _, t := range cat.Types {
				if q != "" && !strings.Contains(strings.ToLower(t.Name+" "+t.Description), q) {
					continue
				}
				rows = append(rows, []string{t.Short, strings.Join(t.Verbs(), ","), firstLine(t.Description)})
				list = append(list, map[string]any{"type": t.Name, "verbs": t.Verbs()})
			}
			return g.table(list, []string{"TYPE", "VERBS", "DESCRIPTION"}, rows)
		}),
	})
	pc.Commands = append(pc.Commands, &cli.Command{
		Name: "configure", Usage: "Save provider settings and attribute defaults in a profile",
		Description: `Save the provider settings given before "configure" and attribute defaults
in a profile (the plugin's own configuration without --profile). Defaults
apply to every type that has the attribute, unless a flag sets it:

  mcpd p ` + name + ` --profile prod configure --default location=eastus
  mcpd p ` + name + ` configure --default location=   (removes the default)`,
		Flags: []cli.Flag{&cli.StringSliceFlag{Name: "default", Usage: "attribute=value used by every type with that attribute (repeat)"}},
		Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
			pcmd := providerOf(cmd)
			cfg, err := collect(pcmd, cat.Config)
			if err != nil {
				return err
			}
			profile := pcmd.String("profile")
			if profile == "" {
				profile = app.DefaultProfile
			}
			pr, err := a.Store.GetProfile(ctx, name, profile)
			if err != nil {
				pr = store.Profile{Plugin: name, Name: profile}
			}
			if pr.Defaults == nil {
				pr.Defaults = map[string]string{}
			}
			for _, d := range cmd.StringSlice("default") {
				k, v, ok := strings.Cut(d, "=")
				if !ok {
					return fmt.Errorf("--default %q: want attribute=value", d)
				}
				k = strings.ReplaceAll(strings.TrimPrefix(k, "--"), "-", "_")
				if v == "" {
					delete(pr.Defaults, k)
				} else {
					pr.Defaults[k] = v
				}
			}
			if len(cfg) > 0 {
				// A built-in has no plugin record: its own configuration is
				// the default profile.
				if profile == app.DefaultProfile && !builtinName(name) {
					p, err := a.Store.GetPlugin(ctx, name)
					if err != nil {
						return err
					}
					if p.Config == nil {
						p.Config = map[string]any{}
					}
					for k, v := range cfg {
						p.Config[k] = v
					}
					if err := a.Store.PutPlugin(ctx, p); err != nil {
						return err
					}
					a.Reset(name)
				} else {
					if pr.Config == nil {
						pr.Config = map[string]any{}
					}
					for k, v := range cfg {
						pr.Config[k] = v
					}
				}
			}
			if err := a.Store.PutProfile(ctx, pr); err != nil {
				return err
			}
			keys := make([]string, 0, len(pr.Defaults))
			for k := range pr.Defaults {
				keys = append(keys, k+"="+pr.Defaults[k])
			}
			sort.Strings(keys)
			msg := fmt.Sprintf("saved profile %s of %s", profile, name)
			if len(keys) > 0 {
				msg += fmt.Sprintf(" (defaults: %s)", strings.Join(keys, ", "))
			}
			return g.done(map[string]any{"provider": name, "profile": profile, "defaults": keys}, "%s", msg)
		}),
	})
	for _, t := range cat.Types {
		pc.Commands = append(pc.Commands, g.typeCmd(a, cat, t))
	}
	return pc
}

var errSilent = errors.New("")

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// providerOf finds the provider command above cmd.
func providerOf(cmd *cli.Command) *cli.Command {
	l := cmd.Lineage()
	for i, c := range l {
		if i+1 < len(l) && l[i+1].Name == "provider" {
			return c
		}
	}
	return cmd
}

// describe is a flag's help text.
func describe(a *catalog.Attr) string {
	var tags []string
	switch {
	case a.Required:
		tags = append(tags, "required")
	case a.Computed:
		tags = append(tags, "optional, computed if unset")
	}
	if a.Sensitive {
		tags = append(tags, "sensitive: secret://NAME only")
	}
	if a.Deprecated {
		tags = append(tags, "deprecated")
	}
	shape := a.Kind
	switch a.Kind {
	case catalog.KindList:
		shape = a.Elem + " list: a,b or repeat"
	case catalog.KindMap:
		shape = "map: Key=Value,..."
	case catalog.KindObject:
		var keys []string
		for _, s := range a.Attrs {
			if s.Settable() {
				keys = append(keys, s.Name+"=")
			}
		}
		shape = "block: " + strings.Join(keys, ",")
	case catalog.KindObjects:
		shape = "blocks: [{...},{...}] or repeat"
	}
	tags = append([]string{shape}, tags...)
	desc := strings.TrimSpace(strings.SplitN(a.Description, "\n", 2)[0])
	return "(" + strings.Join(tags, "; ") + ") " + desc
}

// flagName is the flag of an attribute, avoiding mcpd's own flags.
func flagName(a *catalog.Attr) string {
	if reserved[a.Flag] {
		return "attr-" + a.Flag
	}
	return a.Flag
}

// attrFlags makes flags for settable attributes.
func attrFlags(attrs []*catalog.Attr, local bool) ([]cli.Flag, []string) {
	var flags []cli.Flag
	var unsupported []string
	for _, a := range attrs {
		if !a.Settable() {
			continue
		}
		if a.Kind == catalog.KindOther {
			unsupported = append(unsupported, fmt.Sprintf("%s (%s)", a.Name, a.Unsupported))
			continue
		}
		f := flagName(a)
		if a.Kind == catalog.KindBool && !a.Sensitive {
			flags = append(flags,
				&cli.BoolFlag{Name: f, Usage: describe(a), Local: local},
				&cli.BoolFlag{Name: "no-" + f, Usage: "set " + a.Name + " to false", Local: local})
			continue
		}
		flags = append(flags, &cli.StringSliceFlag{Name: f, Usage: describe(a), Local: local})
	}
	return flags, unsupported
}

// collect reads attribute flags set on cmd into config values.
func collect(cmd *cli.Command, attrs []*catalog.Attr) (map[string]any, error) {
	out := map[string]any{}
	for _, a := range attrs {
		if !a.Settable() || a.Kind == catalog.KindOther {
			continue
		}
		f := flagName(a)
		if a.Kind == catalog.KindBool && !a.Sensitive {
			if cmd.IsSet(f) && cmd.IsSet("no-"+f) {
				return nil, fmt.Errorf("--%s and --no-%s both given", f, f)
			}
			if cmd.IsSet(f) {
				out[a.Name] = true
			} else if cmd.IsSet("no-" + f) {
				out[a.Name] = false
			}
			continue
		}
		if !cmd.IsSet(f) {
			continue
		}
		v, err := catalog.Parse(a, cmd.StringSlice(f))
		if err != nil {
			return nil, err
		}
		out[a.Name] = v
	}
	return out, nil
}

func hasAttr(attrs []*catalog.Attr, name string) bool {
	for _, a := range attrs {
		if a.Name == name && a.Settable() && a.Kind == catalog.KindString {
			return true
		}
	}
	return false
}

func (g *globals) typeCmd(a *app.App, cat *catalog.Provider, t *catalog.Type) *cli.Command {
	tc := &cli.Command{Name: t.Short, Usage: firstLine(firstNonEmpty(t.Description, kindOf(t))), DisableSliceFlagSeparator: true,
		Description: firstNonEmpty(t.Description, kindOf(t))}
	if t.Short != t.Name {
		tc.Aliases = []string{t.Name}
	}
	prov := cat.Name
	req := func(cmd *cli.Command) app.ResourceRequest {
		pcmd := providerOf(cmd)
		cfg, _ := collect(pcmd, cat.Config)
		return app.ResourceRequest{Provider: prov, Type: t.Name, Profile: pcmd.String("profile"), Config: cfg}
	}
	if t.IsResource {
		named := hasAttr(t.Resource, "name") // --name sets the attribute and names the resource
		refFlags := []cli.Flag{&cli.StringFlag{Name: "ref", Usage: "mcpd's name for the resource"}}
		if !named {
			refFlags = append(refFlags, &cli.StringFlag{Name: "name", Usage: "mcpd's name for the resource (same as --ref)"})
		}
		nameOf := func(cmd *cli.Command, attrs map[string]any) (string, error) {
			switch {
			case cmd.IsSet("ref"):
				return cmd.String("ref"), nil
			case named:
				if s, ok := attrs["name"].(string); ok && s != "" {
					return s, nil
				}
				if cmd.IsSet("name") {
					v := cmd.StringSlice("name")
					if len(v) == 1 {
						return v[0], nil
					}
				}
			case cmd.String("name") != "":
				return cmd.String("name"), nil
			}
			return "", errors.New("give --ref NAME, mcpd's name for the resource")
		}
		aflags, unsupported := attrFlags(t.Resource, false)
		extra := ""
		if len(unsupported) > 0 {
			extra = "\n\nSet with -f only: " + strings.Join(unsupported, "; ")
		}
		nameHint := "--name NAME"
		if !named {
			nameHint = "--ref NAME"
		}
		path := "mcpd p " + prov + " " + t.Short

		tc.Commands = append(tc.Commands, &cli.Command{
			Name: catalog.VerbList, Usage: "List the " + t.Short + " resources mcpd manages (from state, no provider calls)",
			Flags: []cli.Flag{
				&cli.IntFlag{Name: "max-items", Usage: "show at most N"},
				&cli.StringFlag{Name: "starting-token", Usage: "continue after a previous NextToken"},
				&cli.StringSliceFlag{Name: "filter", Usage: "only resources whose attribute has this value: key=value (repeat; tags.Env=prod reaches into maps)"},
			},
			Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
				if cmd.String("query") != "" {
					return errors.New("--query picks attributes of one resource (get, create, update); to narrow a list use --filter key=value")
				}
				filter := map[string]string{}
				for _, f := range cmd.StringSlice("filter") {
					k, v, ok := strings.Cut(f, "=")
					if !ok {
						return fmt.Errorf("--filter %q: want key=value", f)
					}
					filter[k] = v
				}
				items, next, err := a.ResourceList(ctx, prov, t.Name, cmd.String("starting-token"), cmd.Int("max-items"), filter)
				if err != nil {
					return err
				}
				if g.json {
					return g.printJSON(map[string]any{"items": items, "next_token": next})
				}
				rows := make([][]string, 0, len(items))
				for _, it := range items {
					rows = append(rows, []string{it.Name, it.ID, it.Status, it.UpdatedAt})
				}
				if cmd.String("output") == "text" {
					for _, r := range rows {
						g.human("%s\n", strings.Join(r, "\t"))
					}
				} else if err := g.table(items, []string{"NAME", "ID", "STATUS", "UPDATED"}, rows); err != nil {
					return err
				}
				if next != "" {
					g.human("NextToken: %s\n", next)
				}
				return nil
			}),
		})
		tc.Commands = append(tc.Commands, &cli.Command{
			Name: catalog.VerbGet, Aliases: []string{"show", "describe"}, Usage: "Show a resource's recorded attributes (sensitive values masked)", UsageText: path + " get " + nameHint,
			Flags: append([]cli.Flag{&cli.BoolFlag{Name: "refresh", Usage: "read it from the provider first"}}, nameFlags(named, refFlags)...),
			Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
				r := req(cmd)
				var err error
				if r.Name, err = nameOf(cmd, nil); err != nil {
					return err
				}
				st, err := a.ResourceGet(ctx, r, cmd.Bool("refresh"))
				if err != nil {
					return err
				}
				return g.emit(cmd, st)
			}),
		})
		change := func(verb string) *cli.Command {
			flags := append([]cli.Flag{}, refFlags...)
			usageText := path + " " + verb + " " + nameHint
			switch verb {
			case catalog.VerbCreate, catalog.VerbUpdate:
				flags = append(flags, aflags...)
				flags = append(flags, &cli.StringFlag{Name: "file", Aliases: []string{"f"}, Hidden: true})
				usageText += requiredHint(t.Resource)
			}
			if verb == catalog.VerbDelete {
				flags = nameFlags(named, flags) // no attribute flags here, so --name needs its own
			}
			if verb == catalog.VerbUpdate {
				flags = append(flags, &cli.StringSliceFlag{Name: "unset", Usage: "clear an attribute (repeat for several)"})
			}
			if verb == catalog.VerbCreate || verb == catalog.VerbUpdate {
				flags = append(flags,
					&cli.BoolFlag{Name: "prevent-destroy", Usage: "refuse to delete or replace it (lift with unprotect)"},
					&cli.StringSliceFlag{Name: "ignore-changes", Usage: "attributes whose changes are ignored: name, name.key or all (comma-separated; empty clears)"},
					&cli.BoolFlag{Name: "create-before-destroy", Usage: "when it must be replaced, create the new one before deleting the old"},
					&cli.BoolFlag{Name: "no-create-before-destroy", Hidden: true})
			}
			flags = append(flags,
				&cli.BoolFlag{Name: "dry-run", Usage: "show the planned change and change nothing"},
				&cli.BoolFlag{Name: "yes", Aliases: []string{"y"}, Usage: "do not ask for confirmation"})
			usage := map[string]string{
				catalog.VerbCreate: "Create a " + t.Short,
				catalog.VerbUpdate: "Change a " + t.Short + "'s attributes (others keep their values)",
				catalog.VerbDelete: "Delete a " + t.Short,
			}[verb]
			return &cli.Command{
				Name: verb, Usage: usage, UsageText: usageText, Flags: flags, DisableSliceFlagSeparator: true,
				Description: usage + "." + extra,
				Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
					r := req(cmd)
					attrs := map[string]any{}
					var err error
					if verb != catalog.VerbDelete {
						if attrs, err = collect(cmd, t.Resource); err != nil {
							return err
						}
						if f := cmd.String("file"); f != "" {
							if err := mergeFile(attrs, f); err != nil {
								return err
							}
						}
					}
					if r.Name, err = nameOf(cmd, attrs); err != nil {
						return err
					}
					if verb == catalog.VerbCreate {
						if attrs, err = a.WithDefaults(ctx, prov, r.Profile, t.Resource, attrs); err != nil {
							return err
						}
						if missing := missingRequired(t.Resource, attrs); len(missing) > 0 {
							return fmt.Errorf("missing required: %s", strings.Join(missing, ", "))
						}
					}
					r.Attrs = attrs
					lcChange := false
					if cmd.IsSet("prevent-destroy") {
						v := cmd.Bool("prevent-destroy")
						r.PreventDestroy, lcChange = &v, true
					}
					if cmd.IsSet("ignore-changes") {
						var ic []string
						for _, x := range cmd.StringSlice("ignore-changes") {
							for _, p := range strings.Split(x, ",") {
								if p = strings.TrimSpace(p); p != "" {
									ic = append(ic, strings.ReplaceAll(p, "-", "_"))
								}
							}
						}
						r.IgnoreChanges, lcChange = &ic, true
					}
					if cmd.IsSet("create-before-destroy") || cmd.IsSet("no-create-before-destroy") {
						v := cmd.Bool("create-before-destroy") && !cmd.Bool("no-create-before-destroy")
						r.CreateBeforeDestroy, lcChange = &v, true
					}
					for _, u := range cmd.StringSlice("unset") {
						r.Unset = append(r.Unset, strings.ReplaceAll(strings.TrimPrefix(u, "--"), "-", "_"))
					}
					// With --json, stdout gets one document: the final report,
					// or the preview when nothing is applied.
					final := func(rep *engine.Report) error {
						if g.json && rep != nil {
							return g.printJSON(rep)
						}
						return nil
					}
					ch, err := a.ResourceChange(ctx, verb, r)
					if err != nil {
						if ch != nil && ch.Report != nil {
							g.printChange(ch.Report)
						}
						return err
					}
					if cmd.Bool("dry-run") || noChange(ch.Report) {
						g.printChange(ch.Report)
					} else {
						g.preview(ch.Report, func() { g.printChange(ch.Report) })
					}
					if cmd.Bool("dry-run") {
						g.say("Dry run: nothing changed.")
						return ch.Cancel(ctx)
					}
					if noChange(ch.Report) {
						if lcChange {
							rep, err := ch.Commit(ctx)
							if err != nil {
								return err
							}
							g.say("No changes to the resource; lifecycle settings saved.")
							return final(rep)
						}
						g.say("No changes.")
						return ch.Cancel(ctx)
					}
					ask := verb == catalog.VerbDelete || app.Replaces(ch.Report) || verb == catalog.VerbUpdate
					if ask && !cmd.Bool("yes") {
						prompt := "Apply these changes?"
						if app.Replaces(ch.Report) {
							prompt = "This REPLACES the resource (destroys and recreates it). Continue?"
						} else if verb == catalog.VerbDelete {
							prompt = "Delete it?"
						}
						if !g.confirm(prompt) {
							if err := ch.Cancel(ctx); err != nil {
								return err
							}
							return g.declined()
						}
					}
					rep, err := ch.Commit(ctx)
					if err != nil {
						if rep != nil {
							g.printChange(rep) // the one document with --json
						}
						return err
					}
					if g.json {
						return g.printJSON(rep)
					}
					g.say("%s", strings.TrimPrefix(rep.Summary, "apply: "))
					return nil
				}),
			}
		}
		tc.Commands = append(tc.Commands, change(catalog.VerbCreate), change(catalog.VerbUpdate), change(catalog.VerbDelete))
		tc.Commands = append(tc.Commands, &cli.Command{
			Name: catalog.VerbImport, Usage: "Manage an existing " + t.Short + " by its provider id",
			UsageText: path + " import " + nameHint + " --id ID", DisableSliceFlagSeparator: true,
			Flags: append(append([]cli.Flag{&cli.StringFlag{Name: "id", Usage: "the provider's id of the object", Required: true}}, refFlags...), aflags...),
			Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
				r := req(cmd)
				attrs, err := collect(cmd, t.Resource)
				if err != nil {
					return err
				}
				if r.Name, err = nameOf(cmd, attrs); err != nil {
					return err
				}
				r.Attrs, r.ID = attrs, cmd.String("id")
				rep, err := a.ResourceImport(ctx, r, t)
				if err != nil {
					return err
				}
				return g.done(map[string]any{"id": r.ID, "name": r.Name, "summary": rep.Summary}, "Imported %s as %s (%s)", r.ID, r.Name, rep.Summary)
			}),
		})
	}
	if t.IsResource {
		for _, on := range []bool{true, false} {
			on := on
			name, usage := "protect", "Refuse to delete or replace the resource until it is unprotected"
			if !on {
				name, usage = "unprotect", "Allow the resource to be deleted or replaced again"
			}
			tc.Commands = append(tc.Commands, &cli.Command{
				Name: name, Usage: usage, UsageText: "mcpd p " + prov + " " + t.Short + " " + name + " --ref NAME",
				Flags: []cli.Flag{&cli.StringFlag{Name: "ref", Usage: "mcpd's name for the resource"}, &cli.StringFlag{Name: "name", Usage: "same as --ref"}},
				Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
					r := req(cmd)
					r.Name = cmd.String("ref")
					if r.Name == "" {
						r.Name = cmd.String("name")
					}
					if r.Name == "" {
						return errors.New("give --ref NAME")
					}
					if err := a.ResourceProtect(ctx, r, on); err != nil {
						return err
					}
					return g.done(map[string]any{"name": r.Name, "protected": on}, "%sed %s", name, r.Name)
				}),
			})
		}
	}
	if t.IsResource && cat.Version == "builtin" && (t.Name == app.SSHHost || t.Name == app.RDPHost || t.Name == app.K8sCluster) {
		tc.Commands = append(tc.Commands, &cli.Command{
			Name: "connect", Usage: "Open a shell on the host (clusters: in a pod)", UsageText: "mcpd p " + prov + " " + t.Short + " connect --ref NAME",
			Flags: append([]cli.Flag{&cli.StringFlag{Name: "ref", Usage: "mcpd's name for the host"}, &cli.StringFlag{Name: "name", Usage: "same as --ref"}}, sessionFlags()...),
			Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
				name := cmd.String("ref")
				if name == "" {
					name = cmd.String("name")
				}
				if name == "" {
					return errors.New("give --ref NAME")
				}
				h, err := a.Host(ctx, app.ResourcePlanName(prov, t.Name, name)+"/"+name)
				if err != nil {
					return err
				}
				return g.session(ctx, a, h, cmd)
			}),
		})
	}
	if t.IsData {
		dflags, unsupported := attrFlags(t.Data, false)
		desc := "Read the " + t.Short + " data source from the provider; nothing is stored."
		if len(unsupported) > 0 {
			desc += "\n\nSet with -f only: " + strings.Join(unsupported, "; ")
		}
		tc.Commands = append(tc.Commands, &cli.Command{
			Name: catalog.VerbRead, Usage: "Read the " + t.Short + " data source", Description: desc, DisableSliceFlagSeparator: true,
			UsageText: "mcpd p " + prov + " " + t.Short + " read" + requiredHint(t.Data),
			Flags:     append(dflags, &cli.StringFlag{Name: "file", Aliases: []string{"f"}, Hidden: true}),
			Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
				r := req(cmd)
				attrs, err := collect(cmd, t.Data)
				if err != nil {
					return err
				}
				if f := cmd.String("file"); f != "" {
					if err := mergeFile(attrs, f); err != nil {
						return err
					}
				}
				if attrs, err = a.WithDefaults(ctx, prov, r.Profile, t.Data, attrs); err != nil {
					return err
				}
				if missing := missingRequired(t.Data, attrs); len(missing) > 0 {
					return fmt.Errorf("missing required: %s", strings.Join(missing, ", "))
				}
				r.Attrs = attrs
				st, err := a.DataRead(ctx, r)
				if err != nil {
					return err
				}
				return g.emit(cmd, st)
			}),
		})
	}
	return tc
}

func nameFlags(named bool, refFlags []cli.Flag) []cli.Flag {
	if named {
		return append(refFlags, &cli.StringSliceFlag{Name: "name", Usage: "the resource's name"})
	}
	return refFlags
}

func kindOf(t *catalog.Type) string {
	switch {
	case t.IsResource && t.IsData:
		return "Resource type and data source " + t.Name
	case t.IsData:
		return "Data source " + t.Name
	}
	return "Resource type " + t.Name
}

func firstLine(s string) string { return strings.TrimSpace(strings.SplitN(s, "\n", 2)[0]) }

func requiredHint(attrs []*catalog.Attr) string {
	var s strings.Builder
	for _, a := range attrs {
		if a.Required && a.Kind != catalog.KindOther {
			fmt.Fprintf(&s, " --%s VALUE", flagName(a))
		}
	}
	return s.String()
}

func missingRequired(attrs []*catalog.Attr, set map[string]any) []string {
	var out []string
	for _, a := range attrs {
		if a.Required {
			if _, ok := set[a.Name]; !ok {
				out = append(out, "--"+flagName(a))
			}
		}
	}
	return out
}

// mergeFile adds attributes from a JSON file (for agents and scripts).
func mergeFile(attrs map[string]any, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var m map[string]any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber() // large ids keep every digit
	if err := d.Decode(&m); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for k, v := range m {
		if _, ok := attrs[k]; !ok {
			attrs[k] = fileValue(v)
		}
	}
	return nil
}

// fileValue keeps a -f value literal: a script's ${HOME}, or text that
// happens to contain ${resource.x.id}, is not a reference. Only a whole
// value naming a stored secret is: ${secret.NAME}, or secret://NAME as on
// the command line.
func fileValue(v any) any {
	switch x := v.(type) {
	case string:
		if name, ok := strings.CutPrefix(x, catalog.SecretPrefix); ok && secretName(name) {
			return "${secret." + name + "}"
		}
		if name, ok := strings.CutPrefix(x, "${secret."); ok && strings.HasSuffix(name, "}") && secretName(strings.TrimSuffix(name, "}")) {
			return x
		}
		return catalog.Literal(x)
	case map[string]any:
		for k, e := range x {
			x[k] = fileValue(e)
		}
	case []any:
		for i, e := range x {
			x[i] = fileValue(e)
		}
	}
	return v
}

// outputFormat refuses an --output the CLI cannot give, rather than
// printing a table for it.
func outputFormat(s string) error {
	if s != "table" && s != "text" {
		return fmt.Errorf("--output %q: want table or text", s)
	}
	return nil
}

// secretName reports whether s can name a secret.
func secretName(s string) bool { return s != "" && !strings.ContainsAny(s, "{}$ ") }

// confirm asks a yes/no question on the terminal.
func (g *globals) confirm(prompt string) bool {
	fmt.Fprintf(g.msgs(), "%s [y/N] ", prompt)
	line, err := g.readLine()
	if errors.Is(err, context.Canceled) {
		return false
	}
	if err != nil && line == "" {
		fmt.Fprintln(g.msgs(), "\n(no answer; use --yes to confirm without asking)")
		return false
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

func noChange(rep *engine.Report) bool {
	for _, n := range rep.Nodes {
		if n.Action != "no-op" && n.Action != "read" {
			return false
		}
	}
	return true
}

var symbols = map[string]string{"create": "+", "update": "~", "replace": "-/+", "delete": "-", "forget": "-", "no-op": " ", "read": "<="}

// printChange shows planned or applied changes, attribute by attribute.
//
//mcpd:stdout
func (g *globals) printChange(rep *engine.Report) {
	if g.json {
		_ = g.printJSON(rep)
		return
	}
	for _, n := range rep.Nodes {
		if n.Action == "read" {
			continue
		}
		sym := symbols[n.Action]
		if sym == "" {
			sym = "!"
		}
		fmt.Fprintf(g.stdout, "%s %s (%s) %s\n", sym, strings.TrimPrefix(n.Address, "resource."), n.Type, n.Action)
		before, _ := asMap(n.Before)
		after, _ := asMap(n.After)
		keys := map[string]bool{}
		for k := range before {
			keys[k] = true
		}
		for k := range after {
			keys[k] = true
		}
		names := make([]string, 0, len(keys))
		for k := range keys {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			b, af := before[k], after[k]
			bs, as := valueText(b), valueText(af)
			if bs == as || (af == nil && (b == nil || n.Action == "create")) {
				continue
			}
			switch {
			case n.Action == "delete":
				if b != nil {
					fmt.Fprintf(g.stdout, "    %s: %s\n", k, bs)
				}
			case b == nil:
				fmt.Fprintf(g.stdout, "    %s: %s\n", k, as)
			case af == nil:
				fmt.Fprintf(g.stdout, "    %s: %s -> (none)\n", k, bs) // cleared
			default:
				fmt.Fprintf(g.stdout, "    %s: %s -> %s\n", k, bs, as)
			}
		}
		if n.Error != "" {
			fmt.Fprintf(g.stdout, "    error: %s\n", n.Error)
		}
		if n.Diagnostics != "" {
			for _, l := range strings.Split(n.Diagnostics, "\n") {
				fmt.Fprintf(g.stdout, "    %s\n", l)
			}
		}
	}
	for _, e := range rep.Errors {
		fmt.Fprintf(g.stdout, "error: %s\n", e)
	}
}

func asMap(v any) (map[string]any, bool) {
	if m, ok := v.(map[string]any); ok {
		return m, true
	}
	if v == nil {
		return nil, false
	}
	b, _ := json.Marshal(v)
	var m map[string]any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return m, d.Decode(&m) == nil
}

func valueText(v any) string {
	switch x := v.(type) {
	case nil:
		return "(none)"
	case string:
		if strings.ContainsAny(x, " ,\n") || x == "" {
			return strconv.Quote(x)
		}
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	b, _ := json.Marshal(v)
	return compactShorthand(string(b))
}

// compactShorthand shows JSON objects in the same shorthand the flags take.
func compactShorthand(s string) string {
	r := strings.NewReplacer(`":`, "=", `"`, "")
	return r.Replace(s)
}

// emit prints attributes, narrowed by --query, as --output asks.
//
//mcpd:stdout
func (g *globals) emit(cmd *cli.Command, v map[string]any) error {
	var out any = v
	if q := cmd.String("query"); q != "" {
		sel := map[string]any{}
		for _, p := range strings.Split(q, ",") {
			p = strings.TrimSpace(p)
			val, ok := pick(v, p)
			if !ok {
				return fmt.Errorf("--query: no attribute %q", p)
			}
			sel[p] = val
		}
		if len(sel) == 1 && !g.json {
			for _, val := range sel {
				if scalar(val) {
					// One value, for scripts: exactly as stored, not
					// formatted for reading (no local times, yes/no, "-").
					fmt.Fprintln(g.stdout, rawScalar(val))
					return nil
				}
				out = val
			}
		} else {
			out = sel
		}
	}
	if !g.json && cmd.String("output") == "text" {
		m, ok := asMap(out)
		if !ok {
			fmt.Fprintln(g.stdout, valueText(out))
			return nil
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if m[k] != nil {
				fmt.Fprintf(g.stdout, "%s\t%s\n", k, valueText(m[k]))
			}
		}
		return nil
	}
	return g.show(out)
}

// pick follows a path such as a.b or list[0].c.
func pick(v any, path string) (any, bool) {
	cur := v
	for _, part := range strings.Split(path, ".") {
		name, idx := part, -1
		if i := strings.Index(part, "["); i >= 0 && strings.HasSuffix(part, "]") {
			n, err := strconv.Atoi(part[i+1 : len(part)-1])
			if err != nil || n < 0 { // -1 would read as "no index"
				return nil, false
			}
			name, idx = part[:i], n
		}
		if name != "" {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			if cur, ok = m[name]; !ok {
				return nil, false
			}
		}
		if idx >= 0 {
			l, ok := cur.([]any)
			if !ok || idx >= len(l) {
				return nil, false
			}
			cur = l[idx]
		}
	}
	return cur, true
}

// rawScalar prints one value as it is: strings bare, null empty, others
// in their JSON form.
func rawScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
