package cli

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

func pluginCmd(g *globals) *cli.Command {
	cmd := &cli.Command{Name: "plugin", Aliases: []string{"plugins"}, Usage: "Install and manage Terraform providers and MCP servers"}

	var kind, name string
	var insecure bool
	install := &cli.Command{
		Name:      "install",
		ArgsUsage: "SOURCE",
		Usage:     "Install or upgrade a plugin",
		Description: `Install or upgrade a plugin. SOURCE is one of:
  owner/repo[@tag]                GitHub release (MCP servers, providers)
  tf:namespace/name[@version]     Terraform Registry provider
  tofu:namespace/name[@version]   OpenTofu Registry provider
  ./path/to/binary                local executable
Release checksums are verified; --insecure allows releases without them.`,
		UsageText: `  mcpd plugin install github/github-mcp-server
  mcpd plugin install tf:hashicorp/aws
  mcpd plugin install hashicorp/terraform-provider-local@v2.5.2`,
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				a.Installer.Insecure = insecure
				p, cleared, err := a.InstallCleared(ctx, args[0], kind, name)
				if err == nil {
					if note := clearedNote(cleared); note != "" {
						fmt.Fprintf(g.stderr, "note: %s now comes from %s, so %s; set them again with mcpd plugin configure\n", p.Name, p.Source, note)
					}
				}
				if err != nil {
					return err
				}
				if g.json {
					return g.printJSON(p)
				}
				return g.done(map[string]any{"name": p.Name, "version": p.Version, "kind": p.Kind, "source": p.Source}, "installed %s %s (%s) from %s", p.Name, p.Version, p.Kind, p.Source)
			})
		}),
	}
	install.Flags = append(install.Flags, &cli.StringFlag{Name: "kind", Usage: "terraform or mcp (default: guessed from the source)", Destination: &kind})
	install.Flags = append(install.Flags, &cli.StringFlag{Name: "name", Usage: "plugin name (default: derived from the source)", Destination: &name})
	install.Flags = append(install.Flags, &cli.BoolFlag{Name: "insecure", Usage: "install even if the release publishes no checksums", Destination: &insecure})

	var transport string
	var headers []string
	add := &cli.Command{
		Name:      "add",
		ArgsUsage: "NAME URL",
		Usage:     "Register a remote MCP server",
		UsageText: `  mcpd plugin add tracker https://mcp.example.com/mcp --header Authorization=secret:tracker_auth`,
		Action: run(exact(2), func(ctx context.Context, cmd *cli.Command, args []string) error {
			h, err := kv(headers)
			if err != nil {
				return err
			}
			if len(headers) == 0 {
				h = nil
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				p, err := a.AddRemote(ctx, args[0], args[1], transport, h)
				if err != nil {
					return err
				}
				return g.done(map[string]any{"name": p.Name, "url": p.URL}, "added %s (%s)", p.Name, p.URL)
			})
		}),
	}
	add.Flags = append(add.Flags, &cli.StringFlag{Name: "transport", Usage: "http (Streamable HTTP, default) or sse", Destination: &transport})
	add.Flags = append(add.Flags, &cli.StringSliceFlag{Name: "header", Usage: "HTTP header KEY=VALUE; VALUE may be secret:NAME (repeatable)", Destination: &headers})

	list := &cli.Command{
		Name:  "list",
		Usage: "List plugins",
		Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				ps, err := a.Store.ListPlugins(ctx, kind, "")
				if err != nil {
					return err
				}
				var rows [][]string
				if kind == "" || kind == store.KindTerraform {
					for _, n := range app.Builtins() {
						rows = append(rows, []string{n, store.KindTerraform, "builtin", "-", "yes"})
					}
				}
				for _, p := range ps {
					src := p.Source
					if p.URL != "" {
						src = p.URL
					}
					rows = append(rows, []string{p.Name, p.Kind, src, p.Version, map[bool]string{true: "yes", false: "no"}[p.Enabled]})
				}
				return g.table(ps, []string{"NAME", "KIND", "SOURCE", "VERSION", "ENABLED"}, rows)
			})
		}),
	}
	list.Flags = append(list.Flags, &cli.StringFlag{Name: "kind", Usage: "only terraform or mcp", Destination: &kind})

	show := &cli.Command{
		Name:      "show",
		ArgsUsage: "NAME",
		Usage:     "Show a plugin's settings",
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				p, err := a.Store.GetPlugin(ctx, args[0])
				if err != nil {
					return err
				}
				return g.show(p)
			})
		}),
	}

	var envs, cfgs, pargs []string
	var enable, disable, clearArgs, dropProfile bool
	var profile string
	configure := &cli.Command{
		Name:      "configure",
		ArgsUsage: "NAME",
		Usage:     "Set a plugin's env, provider config or args",
		Description: `Set a plugin's environment (or headers for remote MCP servers), provider
configuration or command arguments. Values may reference secrets:
env as secret:NAME, provider config as secret://NAME. An empty value
(KEY=) removes the key. With --profile, the provider config is saved as
a named configuration to use with: mcpd p NAME --profile PROFILE ...`,
		UsageText: `  mcpd plugin configure github --env GITHUB_PERSONAL_ACCESS_TOKEN=secret:gh_token
  mcpd plugin configure aws --config region=us-east-1 --config access_key=secret://aws_key
  mcpd plugin configure aws --profile prod --config region=eu-west-1`,
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			e, err := kv(envs)
			if err != nil {
				return err
			}
			c, err := kv(cfgs)
			if err != nil {
				return err
			}
			for k, v := range c {
				if name, ok := strings.CutPrefix(v, "secret://"); ok {
					c[k] = "${secret." + name + "}"
				}
			}
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				p, err := a.Store.GetPlugin(ctx, args[0])
				if err != nil {
					return err
				}
				if profile != "" && profile != app.DefaultProfile {
					if dropProfile {
						if err := a.Store.DeleteProfile(ctx, p.Name, profile); err != nil {
							return err
						}
						return g.done(map[string]any{"plugin": p.Name, "profile": profile, "deleted": true}, "deleted profile %s of %s", profile, p.Name)
					}
					pr, err := a.Store.GetProfile(ctx, p.Name, profile)
					if err != nil {
						pr = store.Profile{Plugin: p.Name, Name: profile}
					}
					if pr.Config == nil {
						pr.Config = map[string]any{}
					}
					for k, v := range c {
						if v == "" {
							delete(pr.Config, k)
						} else {
							pr.Config[k] = v
						}
					}
					if err := a.Store.PutProfile(ctx, pr); err != nil {
						return err
					}
					return g.done(map[string]any{"plugin": p.Name, "profile": profile}, "saved profile %s of %s", profile, p.Name)
				}
				if p.Env == nil {
					p.Env = map[string]string{}
				}
				for k, v := range e {
					if v == "" {
						delete(p.Env, k)
					} else {
						p.Env[k] = v
					}
				}
				if p.Config == nil {
					p.Config = map[string]any{}
				}
				for k, v := range c {
					if v == "" {
						delete(p.Config, k)
					} else {
						p.Config[k] = v
					}
				}
				if clearArgs {
					p.Args = nil
				}
				if len(pargs) > 0 {
					p.Args = pargs
				}
				if enable {
					p.Enabled = true
				}
				if disable {
					p.Enabled = false
				}
				if err := a.Store.PutPlugin(ctx, p); err != nil {
					return err
				}
				a.Reset(p.Name)
				return g.done(map[string]any{"name": p.Name}, "updated %s", p.Name)
			})
		}),
	}
	configure.Flags = append(configure.Flags, &cli.StringSliceFlag{Name: "env", Usage: "KEY=VALUE environment variable or header (repeatable)", Destination: &envs})
	configure.Flags = append(configure.Flags, &cli.StringSliceFlag{Name: "config", Usage: "KEY=VALUE provider config attribute (repeatable)", Destination: &cfgs})
	configure.Flags = append(configure.Flags, &cli.StringSliceFlag{Name: "arg", Usage: "command argument (repeatable; replaces the list)", Destination: &pargs})
	configure.Flags = append(configure.Flags, &cli.BoolFlag{Name: "clear-args", Usage: "remove all arguments", Destination: &clearArgs})
	configure.Flags = append(configure.Flags, &cli.BoolFlag{Name: "enable", Usage: "enable the plugin", Destination: &enable})
	configure.Flags = append(configure.Flags, &cli.BoolFlag{Name: "disable", Usage: "disable the plugin", Destination: &disable})
	configure.Flags = append(configure.Flags, &cli.StringFlag{Name: "profile", Usage: "save --config as this named provider configuration", Destination: &profile})
	configure.Flags = append(configure.Flags, &cli.BoolFlag{Name: "delete-profile", Usage: "delete the --profile", Destination: &dropProfile})

	var removeYes bool
	remove := &cli.Command{
		Name:      "remove",
		ArgsUsage: "NAME",
		Usage:     "Uninstall a plugin and its plugin-scoped secrets",
		Flags:     []cli.Flag{yesFlag(&removeYes)},
		Action: run(exact(1), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				if !builtinName(args[0]) {
					if _, err := a.Store.GetPlugin(ctx, args[0]); err != nil {
						return err
					}
					if err := g.sure(removeYes, fmt.Sprintf("Remove plugin %s, its settings and the secrets stored for it?", args[0])); err != nil {
						return err
					}
				}
				if err := a.Remove(ctx, args[0]); err != nil {
					return err
				}
				return g.done(map[string]any{"removed": args[0]}, "removed %s", args[0])
			})
		}),
	}

	schema := &cli.Command{
		Name:      "schema",
		ArgsUsage: "NAME [TYPE]",
		Usage:     "List a provider's types, or describe one type",
		Action: run(between(1, 2), func(ctx context.Context, cmd *cli.Command, args []string) error {
			return g.with(ctx, func(ctx context.Context, a *app.App) error {
				ps, err := a.Schema(ctx, args[0])
				if err != nil {
					return err
				}
				if len(args) == 1 {
					if g.json {
						return g.printJSON(map[string]any{"resources": tfplugin.Names(ps.Resources), "data_sources": tfplugin.Names(ps.DataSources)})
					}
					g.human("resources:\n  %s\ndata sources:\n  %s\n", strings.Join(tfplugin.Names(ps.Resources), "\n  "), strings.Join(tfplugin.Names(ps.DataSources), "\n  "))
					return nil
				}
				s, ok := ps.Resources[args[1]]
				if !ok {
					s, ok = ps.DataSources[args[1]]
				}
				if !ok {
					return fmt.Errorf("%s has no type %q", args[0], args[1])
				}
				if g.json {
					return g.printJSON(s)
				}
				g.schemaTable(s.Block, "")
				return nil
			})
		}),
	}
	cmd.Commands = append(cmd.Commands, install, add, list, show, configure, remove, schema)
	_ = store.KindMCP
	return cmd
}

// schemaTable prints a block's attributes and nested blocks.
//
//mcpd:stdout
func (g *globals) schemaTable(b *tfplugin.Block, prefix string) {
	if b == nil {
		return
	}
	if prefix == "" {
		fmt.Fprintf(g.stdout, "%-36s %-22s %-9s %s\n", "ATTRIBUTE", "TYPE", "", "DESCRIPTION")
	}
	names := make([]string, 0, len(b.Attributes))
	for n := range b.Attributes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		a := b.Attributes[n]
		use := "optional"
		switch {
		case a.Required:
			use = "required"
		case a.Computed && !a.Optional:
			use = "computed"
		}
		if a.Sensitive {
			use += ",secret"
		}
		desc := strings.SplitN(a.Description, "\n", 2)[0]
		if len(desc) > 80 {
			desc = desc[:77] + "..."
		}
		fmt.Fprintf(g.stdout, "%-36s %-22s %-9s %s\n", prefix+n, a.TypeName, use, desc)
	}
	bnames := make([]string, 0, len(b.BlockTypes))
	for n := range b.BlockTypes {
		bnames = append(bnames, n)
	}
	sort.Strings(bnames)
	for _, n := range bnames {
		nb := b.BlockTypes[n]
		fmt.Fprintf(g.stdout, "%-36s %-22s\n", prefix+n, "block ("+nb.Nesting.String()+")")
		g.schemaTable(nb.Block, prefix+n+".")
	}
}

// clearedNote says what an install cleared, or "" for nothing.
func clearedNote(c app.Cleared) string {
	var parts []string
	if c.Settings {
		parts = append(parts, "its env and config were cleared")
	}
	if len(c.Profiles) > 0 {
		parts = append(parts, "its profiles ("+strings.Join(c.Profiles, ", ")+") were removed")
	}
	return strings.Join(parts, " and ")
}

// builtinName reports whether name is a built-in provider.
func builtinName(name string) bool {
	for _, n := range app.Builtins() {
		if n == name {
			return true
		}
	}
	return false
}
