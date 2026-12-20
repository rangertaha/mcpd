// Package app wires mcpd together: state database, secret vault, plugin
// installer, warm provider pool, MCP sessions, plan engine and run
// manager. The daemon, the CLI and stdio MCP sessions all build one.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	neturl "net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/rangertaha/mcpd/internal/config"
	"github.com/rangertaha/mcpd/internal/connect"
	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/installer"
	"github.com/rangertaha/mcpd/internal/k8scon"
	"github.com/rangertaha/mcpd/internal/k8sprovider"
	"github.com/rangertaha/mcpd/internal/mcpprovider"
	"github.com/rangertaha/mcpd/internal/metrics"
	"github.com/rangertaha/mcpd/internal/paths"
	"github.com/rangertaha/mcpd/internal/rdpprovider"
	"github.com/rangertaha/mcpd/internal/runs"
	"github.com/rangertaha/mcpd/internal/runtime"
	"github.com/rangertaha/mcpd/internal/secrets"
	"github.com/rangertaha/mcpd/internal/sshprovider"
	"github.com/rangertaha/mcpd/internal/store"
	"github.com/rangertaha/mcpd/internal/tfplugin"
	"github.com/rangertaha/mcpd/internal/wincon"
)

// App is a running mcpd.
type App struct {
	audits    atomic.Int64 // host operations recorded, to prune now and then
	Dirs      paths.Dirs
	Config    config.Config
	Store     *store.Store
	Vault     *runtime.Vault
	Sessions  *runtime.Sessions
	Launcher  *runtime.Launcher
	Pool      *runtime.Pool
	Engine    *engine.Engine
	Runs      *runs.Manager
	Installer *installer.Installer
	Connect   *connect.Manager
	Win       *wincon.Manager
	K8s       *k8scon.Manager
	Log       *slog.Logger
}

// Options tune Open.
type Options struct {
	// Idle is how long an unused provider stays warm. The daemon keeps
	// providers for minutes; one-shot CLI commands stop them on exit.
	Idle   time.Duration
	Log    *slog.Logger
	Stderr io.Writer // provider stderr; nil discards
}

// Open builds an App from dirs, creating directories and the key as needed.
func Open(ctx context.Context, dirs paths.Dirs, o Options) (*App, error) {
	if err := dirs.Ensure(); err != nil {
		return nil, err
	}
	cfg, err := config.Load(dirs.ConfigFile())
	if err != nil {
		return nil, err
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	dsn := cfg.Database
	if dsn == "" {
		dsn = dirs.Database()
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		return nil, err
	}
	key, err := secrets.LoadKey(dirs.SecretKey())
	if err != nil {
		st.Close()
		return nil, err
	}
	sealer, err := secrets.New(key)
	if err != nil {
		st.Close()
		return nil, err
	}
	st.Reserved = builtin
	st.ModulesOf, st.MigrateSpec = engine.ModulesOf, engine.MigrateSpec
	mig, err := st.MigrateSpecs(ctx)
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("migrating stored plans: %w", err)
	}
	if len(mig.Rewritten) > 0 {
		log.Warn("rewrote stored plans to the form the current parser reads; each still means what it did (mcpd state history PLAN shows the original)", "count", len(mig.Rewritten), "plans", strings.Join(mig.Rewritten, ", "))
	}
	if len(mig.Unreadable) > 0 {
		log.Warn("stored plans can't be read; plan updates and deletes are refused until they are fixed or deleted (mcpd plan check)", "plans", strings.Join(mig.Unreadable, ", "))
	}
	a := &App{Dirs: dirs, Config: cfg, Store: st, Log: log}
	a.Vault = runtime.NewVault(st, sealer)
	if err := a.moveOffBuiltinNames(ctx); err != nil {
		st.Close()
		return nil, err
	}
	a.Sessions = runtime.NewSessions(a.Vault, st.GetPlugin)
	// A rotated or revoked secret must not stay in use, wherever it was
	// changed (this process, the CLI, another daemon): sessions compare
	// the store's settings counter before each call.
	a.Sessions.Epoch = st.SettingsEpoch
	a.Sessions.StartReaper(o.Idle)
	a.Sessions.Observe = func(server string, d time.Duration, failed bool) {
		metrics.MCPCall.WithLabelValues(server).Observe(d.Seconds())
		if failed {
			metrics.MCPErrors.WithLabelValues(server).Inc()
		}
	}
	a.Launcher = runtime.NewLauncher(a.Vault, st.GetPlugin)
	a.Launcher.Logger = hclog.New(&hclog.LoggerOptions{Name: "provider", Level: hclog.Warn, Output: providerLog(o.Stderr)})
	a.Pool = runtime.NewPool(a.start, o.Idle)
	// Warm providers started with a secret or settings that have since
	// changed (here or in another process) are not reused.
	a.Pool.Epoch, a.Pool.Fingerprint = st.SettingsEpoch, a.fingerprint
	a.Engine = &engine.Engine{Store: st, Providers: a.Pool, Secret: a.Vault.Lookup, Parallelism: cfg.Parallelism, HistoryRuns: cfg.HistoryRuns}
	a.Runs = runs.New(a.Engine, runs.Limits{Runs: cfg.MaxConcurrentRuns, Nodes: cfg.MaxParallelNodes})
	a.Installer = &installer.Installer{Dir: dirs.Plugins(), Cache: dirs.Cache}
	a.Launcher.VersionPath = a.Installer.VersionPath
	connIdle, err := cfg.ConnIdle()
	if err != nil {
		return nil, fmt.Errorf("connection_idle: %w", err)
	}
	a.Connect = connect.New(func(ctx context.Context, name string) (string, error) {
		return a.Vault.Lookup(ctx, sshprovider.Name, name)
	}, connIdle)
	a.Connect.Observe = func(op string, d time.Duration, failed bool) {
		metrics.ConnectOp.WithLabelValues(op).Observe(d.Seconds())
		if failed {
			metrics.ConnectErrors.WithLabelValues(op).Inc()
		}
	}
	a.Win = wincon.New(func(ctx context.Context, name string) (string, error) {
		return a.Vault.Lookup(ctx, rdpprovider.Name, name)
	}, connIdle)
	a.Win.Observe = a.Connect.Observe
	a.K8s = k8scon.New(func(ctx context.Context, name string) (string, error) {
		return a.Vault.Lookup(ctx, k8sprovider.Name, name)
	})
	a.K8s.Observe = a.Connect.Observe
	res := &resolver{a: a, locks: map[string]*sync.Mutex{}, hashes: map[string]hashed{}}
	a.Engine.Resolve = res.Resolve
	a.Engine.DataGuard = a.dataGuard
	if tok, err := a.Vault.Get(ctx, "", cfg.GitHubTokenSecret); err == nil {
		a.Installer.GitHubToken = tok
	} else if v := os.Getenv("GITHUB_TOKEN"); v != "" {
		a.Installer.GitHubToken = v
	}
	return a, nil
}

func providerLog(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

// builtin reports whether name is a provider built into mcpd.
func builtin(name string) bool {
	for _, b := range builtinNames {
		if name == b {
			return true
		}
	}
	return false
}

// builtinNames are the providers mcpd runs in process.
var builtinNames = []string{mcpprovider.Name, sshprovider.Name, rdpprovider.Name, k8sprovider.Name}

// Builtins returns the names of the built-in Terraform providers, sorted.
func Builtins() []string {
	out := append([]string(nil), builtinNames...)
	sort.Strings(out)
	return out
}

// start launches a provider for the pool: a built-in provider, or an
// installed plugin, wrapped to record metrics.
func (a *App) start(ctx context.Context, plugin string) (tfplugin.Interface, store.Plugin, error) {
	if builtin(plugin) {
		var p tfplugin.Interface = mcpprovider.New(a.Sessions)
		switch plugin {
		case sshprovider.Name:
			p = sshprovider.New(a.Connect)
		case rdpprovider.Name:
			p = rdpprovider.New(a.Win)
		case k8sprovider.Name:
			p = k8sprovider.New(a.K8s)
		}
		return metrics.Instrument(plugin, p), store.Plugin{Name: plugin, Kind: store.KindTerraform, Source: "builtin", Enabled: true}, nil
	}
	t := time.Now()
	p, pl, err := a.Launcher.Start(ctx, plugin)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			err = fmt.Errorf("%w; install it with: mcpd plugin install <owner/repo> --name %s", err, plugin)
		}
		return nil, pl, err
	}
	metrics.ProviderStarts.WithLabelValues(plugin).Inc()
	metrics.ProviderStartSeconds.WithLabelValues(plugin).Observe(time.Since(t).Seconds())
	return metrics.Instrument(plugin, p), pl, nil
}

// fingerprint hashes what plugin would be started with now. A built-in
// provider runs in process with nothing to change.
func (a *App) fingerprint(ctx context.Context, plugin string) (string, error) {
	if builtin(plugin) {
		return "builtin", nil
	}
	return a.Launcher.Fingerprint(ctx, plugin)
}

// Schema returns a plugin's provider schema, starting it if needed.
func (a *App) Schema(ctx context.Context, plugin string) (*tfplugin.ProviderSchema, error) {
	if plugin == mcpprovider.Name {
		if _, err := a.Store.GetPlugin(ctx, plugin); errors.Is(err, store.ErrNotFound) {
			return mcpprovider.Schema(), nil
		}
	}
	p, _, err := a.start(ctx, plugin)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	return p.Schema(), nil
}

// Install installs a plugin from source and records it. An existing
// plugin keeps its settings (env, args, config) across upgrades.
func (a *App) Install(ctx context.Context, source, kind, name string) (store.Plugin, error) {
	p, _, err := a.InstallCleared(ctx, source, kind, name)
	return p, err
}

// Cleared is what an install removed because a different program now has
// the plugin's name.
type Cleared struct {
	Settings bool     // env and config
	Profiles []string // profile names
}

// InstallCleared is Install, also reporting what it cleared.
func (a *App) InstallCleared(ctx context.Context, source, kind, name string) (store.Plugin, Cleared, error) {
	var cleared Cleared
	p, err := a.install(ctx, source, kind, name, &cleared)
	return p, cleared, err
}

func (a *App) install(ctx context.Context, source, kind, name string, cleared *Cleared) (store.Plugin, error) {
	src, err := installer.ParseSource(source)
	if err != nil {
		return store.Plugin{}, err
	}
	if name == "" {
		name = src.GuessName()
	}
	// Any kind: built-ins have no plugin record, so a plugin of their name
	// would shadow them and take over their profiles.
	if builtinSchema(name) != nil {
		return store.Plugin{}, fmt.Errorf("plugin name %q is a built-in provider; choose another with --name", name)
	}
	unlock, err := a.Installer.Lock(name)
	if err != nil {
		return store.Plugin{}, err
	}
	defer unlock()
	res, err := a.Installer.Install(ctx, src, kind, name)
	if err != nil {
		return store.Plugin{}, err
	}
	p, err := a.Store.GetPlugin(ctx, res.Name)
	fresh := errors.Is(err, store.ErrNotFound)
	if err != nil && !fresh {
		return store.Plugin{}, err
	}
	if fresh {
		p = store.Plugin{Name: res.Name, Enabled: true}
	}
	// Credentials were given to one program: installing another one (a
	// different source, or a local binary over a remote server) under the
	// same name drops them, so they never reach a program nobody gave them.
	// A new plugin starts clean too: profiles left by a removed one (from
	// before remove deleted them) are not its own.
	if fresh || p.URL != "" || (p.Source != "" && !strings.EqualFold(p.Source, res.Source)) {
		cleared.Settings = len(p.Env) > 0 || len(p.Config) > 0
		p.Env, p.Config = nil, nil
		// Profiles too: each is a provider config with its own credentials.
		profiles, err := a.Store.Profiles(ctx, res.Name)
		if err != nil {
			return store.Plugin{}, err
		}
		for _, pr := range profiles {
			if err := a.Store.DeleteProfile(ctx, res.Name, pr.Name); err != nil {
				return store.Plugin{}, err
			}
			cleared.Profiles = append(cleared.Profiles, pr.Name)
		}
	}
	p.Kind, p.Source, p.Version, p.Path, p.URL = res.Kind, res.Source, res.Version, res.Path, ""
	if err := a.Store.PutPlugin(ctx, p); err != nil {
		return p, err
	}
	// Old versions go, except those a plan has locked; if the locks
	// cannot be read, keep everything rather than prune a locked one.
	if keep, err := a.Store.LockedVersions(ctx, res.Name); err == nil {
		_ = a.Installer.Prune(res.Name, append(keep, res.Version)...)
	} else {
		a.Log.Warn("keeping old versions", "plugin", res.Name, "err", err)
	}
	a.Reset(p.Name)
	if p.Kind == store.KindTerraform {
		// Cache the catalog now, so commands and help never wait for it.
		if _, err := a.Catalog(ctx, p.Name); err != nil {
			a.Log.Warn("reading provider schema", "plugin", p.Name, "err", err)
		}
	}
	return a.Store.GetPlugin(ctx, p.Name)
}

// AddRemote registers a remote MCP server by URL.
func (a *App) AddRemote(ctx context.Context, name, url, transport string, headers map[string]string) (store.Plugin, error) {
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return store.Plugin{}, fmt.Errorf("url %q: want http:// or https://", url)
	}
	if builtinSchema(name) != nil {
		return store.Plugin{}, fmt.Errorf("plugin name %q is a built-in provider; choose another name", name)
	}
	if transport != "" && transport != "http" && transport != "sse" {
		return store.Plugin{}, fmt.Errorf("transport %q: want http or sse", transport)
	}
	if u, err := neturl.Parse(url); err != nil {
		return store.Plugin{}, fmt.Errorf("url %q: %w", RedactURL(url), err)
	} else if u.User != nil {
		return store.Plugin{}, fmt.Errorf("url %s carries credentials; keep them in the secrets store and send them as a header (secret:NAME)", RedactURL(url))
	}
	p, err := a.Store.GetPlugin(ctx, name)
	if err != nil {
		p = store.Plugin{Name: name, Enabled: true}
	}
	// Headers carry credentials for one host. Kept only when the plugin
	// was already remote on the same host: a local server's environment
	// never becomes headers, and moving to another host drops them,
	// unless new headers are given.
	if headers == nil && !SameOrigin(p.URL, url) {
		headers = map[string]string{}
	}
	p.Kind, p.URL, p.Transport, p.Path, p.Source = store.KindMCP, url, transport, "", url
	if headers != nil {
		p.Env = headers
	}
	if err := a.Store.PutPlugin(ctx, p); err != nil {
		return p, err
	}
	a.Reset(name)
	return a.Store.GetPlugin(ctx, name)
}

// SameOrigin reports whether two URLs have the same scheme and host.
func SameOrigin(a, b string) bool {
	ua, errA := neturl.Parse(a)
	ub, errB := neturl.Parse(b)
	return a != "" && errA == nil && errB == nil && strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// Remove uninstalls a plugin: its record, binaries and scoped secrets.
func (a *App) Remove(ctx context.Context, name string) error {
	if builtin(name) {
		return fmt.Errorf("%s is a built-in provider: it cannot be removed", name)
	}
	// Under the plugin's lock, so a run auto-installing it or an install
	// in another process does not interleave with the removal.
	unlock, err := a.Installer.Lock(name)
	if err != nil {
		return err
	}
	defer unlock()
	p, err := a.Store.GetPlugin(ctx, name)
	if err != nil {
		return err
	}
	if err := a.Store.DeletePlugin(ctx, name); err != nil {
		return err
	}
	_ = a.Store.DeleteCatalogs(ctx, name)
	a.Reset(name)
	if p.Path != "" && strings.HasPrefix(p.Path, a.Dirs.Plugins()) {
		return a.Installer.Remove(name)
	}
	return nil
}

// Reset drops warm sessions and providers of a plugin after a change.
func (a *App) Reset(name string) {
	a.Sessions.Reset(name)
	a.Pool.Forget(name)
}

// Close stops runs, providers and sessions and closes the database.
func (a *App) Close() error {
	a.Runs.Close()
	a.Pool.Close()
	a.Sessions.Close()
	a.Connect.Close()
	a.Win.Close()
	a.K8s.Close()
	return a.Store.Close()
}

// RedactURL hides what a URL may carry that is secret: user info and
// query values. Agents see this form.
func RedactURL(raw string) string { return runtime.RedactURL(raw) }

// moveOffBuiltinNames handles plugin records under a built-in provider's
// name, written before such names were refused. A Terraform provider
// would shadow the built-in: its record is dropped (only the record; the
// profiles and secrets under the name are the built-in's). An MCP server
// does not shadow it, but cannot keep the name: it is renamed to
// NAME-mcp (or NAME-mcp-N, a name with no record and no secrets), keeping
// everything, and the secrets it references in the old scope are copied
// to the new one (the originals stay, as the built-in may use them).
//
// It is best effort: a row or a secret it cannot move is left as it is,
// with a warning, so that mcpd always opens. Only a database failure
// stops it.
func (a *App) moveOffBuiltinNames(ctx context.Context) error {
	for _, name := range builtinNames {
		p, err := a.Store.GetPlugin(ctx, name)
		if errors.Is(err, store.ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		if p.Kind != store.KindMCP {
			if _, err := a.Store.DropPluginRecord(ctx, name); err != nil {
				return err
			}
			a.Log.Warn("removed a provider record that shadowed a built-in provider; its profiles and secrets were kept", "plugin", name)
			continue
		}
		to, err := a.freePluginName(ctx, name+"-mcp")
		if err != nil {
			return err
		}
		var copies []store.Secret
		p.Env, copies = a.copyScopedRefs(ctx, name, to, p.Env)
		if err := a.Store.RenamePlugin(ctx, name, p, to, copies); err != nil {
			a.Log.Warn("could not rename an MCP server off a built-in provider's name; remove it with mcpd plugin remove", "plugin", name, "err", err)
			continue
		}
		a.Log.Warn("renamed an MCP server off a built-in provider's name", "from", name, "to", to)
	}
	return nil
}

// freePluginName returns base, or base-N, the first with neither a plugin
// record nor secrets in its scope.
func (a *App) freePluginName(ctx context.Context, base string) (string, error) {
	for i := 1; ; i++ {
		to := base
		if i > 1 {
			to = fmt.Sprintf("%s-%d", base, i)
		}
		if _, err := a.Store.GetPlugin(ctx, to); err == nil {
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
		secs, err := a.Store.ListSecrets(ctx, to, false)
		if err != nil {
			return "", err
		}
		if len(secs) == 0 {
			return to, nil
		}
	}
}

// copyScopedRefs prepares copies, sealed for scope to, of the secrets env
// references in scope from, and returns env with those references made
// scope-less; nothing is written (the rename stores the copies with the
// record, in one transaction). A reference to a secret it cannot copy
// (unreadable, or one of that name exists in to already) is made explicit
// as secret:FROM/NAME, so it keeps resolving where it did and never falls
// back to a global secret; one to a missing secret is kept as it was.
func (a *App) copyScopedRefs(ctx context.Context, from, to string, env map[string]string) (map[string]string, []store.Secret) {
	out := map[string]string{}
	var copies []store.Secret
	copied := map[string]bool{}
	for k, v := range env {
		out[k] = v
		ref, isRef := strings.CutPrefix(v, runtime.SecretPrefix)
		if !isRef {
			continue
		}
		scope, sec, err := runtime.SplitName(ref)
		if err != nil || (scope != "" && scope != from) {
			continue // malformed, or another scope's: unchanged
		}
		explicit := runtime.SecretPrefix + from + "/" + sec
		var meta *store.Secret
		list, err := a.Store.ListSecrets(ctx, from, false)
		if err != nil {
			// Unknown whether it is the old scope's: keep it there.
			a.Log.Warn("could not list secrets for a renamed MCP server; its reference now names the old scope", "secret", from+"/"+sec, "err", err)
			out[k] = explicit
			continue
		}
		for i := range list {
			if list[i].Name == sec {
				meta = &list[i]
			}
		}
		if meta == nil {
			continue // a global secret, or nothing: resolves as before
		}
		if copied[sec] {
			out[k] = runtime.SecretPrefix + sec
			continue
		}
		if _, err := a.Store.SealedSecret(ctx, to, sec); err == nil {
			a.Log.Warn("a secret of that name exists already for the renamed MCP server; kept it, reference made explicit", "secret", to+"/"+sec)
			out[k] = explicit
			continue
		}
		val, err := a.Vault.Get(ctx, from, sec)
		var sealed []byte
		if err == nil {
			sealed, err = a.Vault.Seal(to, sec, val)
		}
		if err != nil {
			a.Log.Warn("could not copy a secret for a renamed MCP server; its reference now names the old scope", "secret", from+"/"+sec, "to", to, "err", err)
			out[k] = explicit
			continue
		}
		copies = append(copies, store.Secret{Name: sec, Value: sealed, Description: meta.Description, ByAgent: meta.ByAgent})
		copied[sec] = true
		out[k] = runtime.SecretPrefix + sec
	}
	return out, copies
}
