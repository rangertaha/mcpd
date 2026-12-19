package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	version "github.com/hashicorp/go-version"

	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/installer"
	"github.com/rangertaha/mcpd/internal/store"
)

// resolver installs and locks providers per plan, as terraform init does.
type resolver struct {
	a      *App
	mu     sync.Mutex
	locks  map[string]*sync.Mutex // per plugin name: one install at a time
	hashes map[string]hashed      // binary path -> verified hash
	hashMu sync.Mutex
}

type hashed struct {
	sum   string
	mtime time.Time
	size  int64
}

// lock serializes work on one plugin: in this process with a mutex, and
// across processes (CLI, daemon, stdio) with the installer's file lock.
func (r *resolver) lock(name string) (func(), error) {
	r.mu.Lock()
	m, ok := r.locks[name]
	if !ok {
		m = &sync.Mutex{}
		r.locks[name] = m
	}
	r.mu.Unlock()
	m.Lock()
	unlock, err := r.a.Installer.Lock(name)
	if err != nil {
		m.Unlock()
		return nil, err
	}
	return func() { unlock(); m.Unlock() }, nil
}

// hash returns the SHA-256 of a file, cached by size and mtime.
func (r *resolver) hash(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	r.hashMu.Lock()
	h, ok := r.hashes[path]
	r.hashMu.Unlock()
	if ok && h.size == st.Size() && h.mtime.Equal(st.ModTime()) {
		return h.sum, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sh := sha256.New()
	if _, err := io.Copy(sh, f); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(sh.Sum(nil))
	r.hashMu.Lock()
	r.hashes[path] = hashed{sum: sum, mtime: st.ModTime(), size: st.Size()}
	r.hashMu.Unlock()
	return sum, nil
}

func canonical(s installer.Source) string { return s.Host + "/" + s.Owner + "/" + s.Repo }

func satisfies(constraint, v string) bool {
	if constraint == "" {
		return true
	}
	c, err := version.NewConstraint(constraint)
	if err != nil {
		return false
	}
	ver, err := version.NewVersion(v)
	return err == nil && c.Check(ver)
}

// Resolve implements engine.ResolveFunc.
func (r *resolver) Resolve(ctx context.Context, plan, plugin string, decl *engine.Provider) (string, error) {
	if builtin(plugin) && decl != nil && decl.Source != "" {
		// Installing it would shadow the built-in, in every plan, and hand
		// it the built-in's profiles.
		return "", fmt.Errorf("provider name %q is a built-in; give %s another local name in the plan's providers", plugin, decl.Source)
	}
	if builtin(plugin) && (decl == nil || decl.Source == "") {
		if _, err := r.a.Store.GetPlugin(ctx, plugin); errors.Is(err, store.ErrNotFound) {
			return plugin, nil
		}
	}
	installed, err := r.a.Store.GetPlugin(ctx, plugin)
	have := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}

	var src installer.Source
	switch {
	case decl != nil && decl.Source != "":
		if src, err = installer.ProviderAddress(decl.Source, decl.Version); err != nil {
			return "", err
		}
	case have:
		// Installed by hand (GitHub, local path) and not declared: use it
		// as is; there is no registry identity to lock.
		if installed.Kind != store.KindTerraform {
			return "", fmt.Errorf("plugin %s is an %s server, not a Terraform provider", plugin, installed.Kind)
		}
		return plugin, nil
	case !r.a.Config.AutoInstalls():
		return "", fmt.Errorf("plugin %s is not installed (auto_install is off): mcpd plugin install tf:hashicorp/%s", plugin, plugin)
	default:
		// Undeclared: Terraform's default namespace.
		src = installer.Source{Kind: installer.FromRegistry, Host: "registry.terraform.io", Owner: "hashicorp", Repo: plugin}
	}
	want := canonical(src)
	if have {
		if err := standsIn(installed, want); err != nil {
			return "", err
		}
	}
	unlock, err := r.lock(plugin)
	if err != nil {
		return "", err
	}
	defer unlock()
	// Another run or process may have installed, replaced or removed it
	// while this one waited: read it again and check it again.
	switch p, err := r.a.Store.GetPlugin(ctx, plugin); {
	case err == nil:
		if err := standsIn(p, want); err != nil {
			return "", err
		}
		installed, have = p, true
	case errors.Is(err, store.ErrNotFound):
		installed, have = store.Plugin{}, false
	default:
		return "", err
	}
	platform := r.a.Installer.Platform()

	// A lock that still matches the source and constraint wins.
	if l, err := r.a.Store.GetLock(ctx, plan, plugin); err == nil && l.Source == want && satisfies(src.Version, l.Version) {
		path, err := r.a.Installer.VersionPath(plugin, l.Version)
		if err != nil {
			// Locked but not on disk (pruned, new host): fetch that exact version.
			exact := src
			exact.Version = l.Version
			res, err := r.a.Installer.Install(ctx, exact, store.KindTerraform, plugin)
			if err != nil {
				return "", fmt.Errorf("install locked %s %s: %w", want, l.Version, err)
			}
			path = res.Path
		}
		sum, err := r.hash(path)
		if err != nil {
			return "", err
		}
		switch locked := l.Hashes[platform]; {
		case locked == "":
			// First use on this platform: the binary was verified against the
			// registry's checksums when installed; record its hash.
			if l.Hashes == nil {
				l.Hashes = map[string]string{}
			}
			l.Hashes[platform] = sum
			if err := r.a.Store.PutLock(ctx, l); err != nil {
				return "", err
			}
		case locked != sum:
			return "", fmt.Errorf("%s %s: binary hash %s does not match the plan's lock %s; reinstall it or unlock the plan (mcpd plan upgrade %s)", want, l.Version, short(sum), short(locked), plan)
		}
		if !have {
			if err := r.record(ctx, plugin, want, l.Version, path); err != nil {
				return "", err
			}
		}
		return plugin + "@" + l.Version, nil
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}

	// No usable lock: reuse the installed version if it fits, else fetch
	// the newest matching release.
	var ver, path string
	if have && satisfies(src.Version, installed.Version) && installed.Path != "" {
		ver, path = installed.Version, installed.Path
	} else {
		r.a.Log.Info("installing provider", "plan", plan, "provider", want, "constraint", src.Version)
		res, err := r.a.Installer.Install(ctx, src, store.KindTerraform, plugin)
		if err != nil {
			return "", err
		}
		ver, path = res.Version, res.Path
		if !have {
			if err := r.record(ctx, plugin, want, ver, path); err != nil {
				return "", err
			}
		}
	}
	sum, err := r.hash(path)
	if err != nil {
		return "", err
	}
	if err := r.a.Store.PutLock(ctx, store.ProviderLock{Plan: plan, Name: plugin, Source: want, Version: ver, Hashes: map[string]string{platform: sum}}); err != nil {
		return "", err
	}
	return plugin + "@" + ver, nil
}

func (r *resolver) record(ctx context.Context, name, source, ver, path string) error {
	return r.a.Store.PutPlugin(ctx, store.Plugin{Name: name, Kind: store.KindTerraform, Source: source, Version: ver, Path: path, Enabled: true})
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// standsIn reports whether an installed plugin may serve as the provider
// at registry address want: only a Terraform provider installed from that
// same address. A hand-installed or forked binary is not that provider.
func standsIn(p store.Plugin, want string) error {
	if p.Kind != store.KindTerraform {
		return fmt.Errorf("plugin %s is an %s server, not a Terraform provider", p.Name, p.Kind)
	}
	is, err := installer.ParseSource(p.Source)
	if err != nil || is.Kind != installer.FromRegistry || canonical(is) != want {
		return fmt.Errorf("plugin %s is installed from %s but the plan wants %s; give the plan's provider another local name (plugin), or reinstall it from %s", p.Name, p.Source, want, want)
	}
	return nil
}
