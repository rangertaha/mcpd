package cli

import (
	"strings"

	"github.com/urfave/cli/v3"
)

// One-letter aliases come from fixed tables, so they stay the same as
// providers, types and commands are added. Levels without a table give a
// command its first letter when no sibling has that letter.
var (
	topAliases  = map[string]string{"provider": "p", "connect": "c", "forward": "f", "secret": "s", "run": "r", "init": "i", "man": "m", "version": "v"}
	verbAliases = map[string]string{"list": "l", "get": "g", "create": "c", "update": "u", "delete": "d", "import": "i", "read": "r"}
	provAliases = map[string]string{"test": "t"}
	subAliases  = map[string]string{"list": "l", "connect": "c", "delete": "d", "update": "u"}
	helpLetters = map[string]bool{"h": true} // help
)

// applyAliases adds one-letter aliases throughout the command tree.
func applyAliases(root *cli.Command) {
	setAliases(root.Commands, topAliases)
	for _, c := range root.Commands {
		switch c.Name {
		case "provider":
			for _, prov := range c.Commands {
				var types []*cli.Command
				for _, sub := range prov.Commands {
					if len(sub.Commands) > 0 {
						types = append(types, sub)
					}
				}
				setAliases(prov.Commands, provAliases)
				for _, t := range types {
					setAliases(t.Commands, verbAliases)
				}
			}
		case "forward", "connect":
			setAliases(c.Commands, subAliases)
		default:
			firstLetters(c)
		}
	}
}

func taken(cmds []*cli.Command) map[string]bool {
	used := map[string]bool{}
	for k := range helpLetters {
		used[k] = true
	}
	for _, c := range cmds {
		used[c.Name] = true
		for _, a := range c.Aliases {
			used[a] = true
		}
	}
	return used
}

func setAliases(cmds []*cli.Command, table map[string]string) {
	used := taken(cmds)
	for _, c := range cmds {
		if a, ok := table[c.Name]; ok && !used[a] {
			c.Aliases = append(c.Aliases, a)
			used[a] = true
		}
	}
}

// firstLetters gives each subcommand its first letter where no sibling
// shares it, recursively.
func firstLetters(parent *cli.Command) {
	count := map[string]int{}
	for _, c := range parent.Commands {
		count[c.Name[:1]]++
	}
	used := taken(parent.Commands)
	for _, c := range parent.Commands {
		l := strings.ToLower(c.Name[:1])
		if count[l] == 1 && !used[l] {
			c.Aliases = append(c.Aliases, l)
			used[l] = true
		}
		firstLetters(c)
	}
}
