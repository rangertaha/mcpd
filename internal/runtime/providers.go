package runtime

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/hashicorp/go-hclog"

	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Launcher starts Terraform providers for installed plugins.
type Launcher struct {
	// VersionPath finds the binary of an installed version.
	VersionPath func(name, version string) (string, error)
	vault       *Vault
	get         func(context.Context, string) (store.Plugin, error)
	Logger      hclog.Logger
	Stderr      io.Writer
}

// NewLauncher returns a launcher. get looks up an installed plugin.
// SplitRef splits name@version.
func SplitRef(ref string) (name, version string) {
	name, version, _ = strings.Cut(ref, "@")
	return name, version
}

func NewLauncher(v *Vault, get func(context.Context, string) (store.Plugin, error)) *Launcher {
	return &Launcher{vault: v, get: get}
}

// Start starts the provider for plugin. The caller configures and closes it.
//
// plugin may name a version, as name@version, to launch that installed
// version instead of the plugin's current one.
func (l *Launcher) Start(ctx context.Context, plugin string) (*tfplugin.Provider, store.Plugin, error) {
	name, version := SplitRef(plugin)
	p, err := l.get(ctx, name)
	if err != nil {
		return nil, p, err
	}
	if version != "" && version != p.Version {
		if l.VersionPath == nil {
			return nil, p, fmt.Errorf("%s: no versioned installs", plugin)
		}
		path, err := l.VersionPath(name, version)
		if err != nil {
			return nil, p, err
		}
		p.Path, p.Version = path, version
	}
	if p.Kind != store.KindTerraform {
		return nil, p, fmt.Errorf("plugin %s is a %s plugin, not a Terraform provider", plugin, p.Kind)
	}
	if !p.Enabled {
		return nil, p, fmt.Errorf("provider %s is disabled (mcpd plugin enable %s)", plugin, plugin)
	}
	env, err := l.vault.Env(ctx, p)
	if err != nil {
		return nil, p, err
	}
	prov, err := tfplugin.Start(ctx, p.Path, tfplugin.Options{Args: p.Args, Env: env, Logger: l.Logger, Stderr: l.Stderr})
	return prov, p, err
}

// Fingerprint hashes what Start would start plugin with: its path,
// version, arguments, enabled flag and resolved env (secret values
// included), without starting it.
func (l *Launcher) Fingerprint(ctx context.Context, plugin string) (string, error) {
	name, version := SplitRef(plugin)
	p, err := l.get(ctx, name)
	if err != nil {
		return "", err
	}
	if version != "" && version != p.Version && l.VersionPath != nil {
		if path, err := l.VersionPath(name, version); err == nil {
			p.Path, p.Version = path, version
		}
	}
	env, err := l.vault.Env(ctx, p)
	if err != nil {
		return "", err
	}
	return settingsHash(p, env)
}

// Secret resolves a secret reference on behalf of plugin.
func (l *Launcher) Secret(ctx context.Context, plugin, ref string) (string, error) {
	return l.vault.Lookup(ctx, plugin, ref)
}
