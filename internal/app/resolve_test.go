package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rangertaha/mcpd/internal/installer/regtest"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/engine"
	"github.com/rangertaha/mcpd/internal/installer"
	"github.com/rangertaha/mcpd/internal/paths"
	"github.com/rangertaha/mcpd/internal/store"
)

// fakeRegistry serves the test provider as hashicorp/mcpdtest 1.0.0 and 1.1.0.
func fakeRegistry(t *testing.T) *atomic.Int32 {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "p")
	if out, err := exec.Command("go", "build", "-o", bin, "../testprovider").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	raw, _ := os.ReadFile(bin)
	zips := map[string][]byte{}
	for _, v := range []string{"1.0.0", "1.1.0"} {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: "terraform-provider-mcpdtest_v" + v, Method: zip.Store})
		w.Write(raw)
		zw.Close()
		zips[v] = buf.Bytes()
	}
	var downloads atomic.Int32
	plat := fmt.Sprintf(`{"os":%q,"arch":%q}`, goruntime.GOOS, goruntime.GOARCH)
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/providers/hashicorp/mcpdtest/versions", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"versions":[{"version":"1.0.0","protocols":["6.0"],"platforms":[%s]},{"version":"1.1.0","protocols":["6.0"],"platforms":[%s]}]}`, plat, plat)
	})
	signer := regtest.New(t)
	sigs := map[string][2][]byte{}
	for v, z := range zips {
		h := sha256.Sum256(z)
		sums, sig := signer.Sums(t, map[string]string{"p_" + v + ".zip": hex.EncodeToString(h[:])})
		sigs[v] = [2][]byte{sums, sig}
	}
	mux.HandleFunc("/sums/", func(w http.ResponseWriter, r *http.Request) {
		v, isSig := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/sums/"), ".sig")
		if isSig {
			w.Write(sigs[v][1])
		} else {
			w.Write(sigs[v][0])
		}
	})
	mux.HandleFunc("/v1/providers/hashicorp/mcpdtest/", func(w http.ResponseWriter, r *http.Request) {
		v := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/providers/hashicorp/mcpdtest/"), "/")[0]
		h := sha256.Sum256(zips[v])
		json.NewEncoder(w).Encode(map[string]any{"filename": "p_" + v + ".zip", "download_url": srv.URL + "/dl/" + v, "shasum": hex.EncodeToString(h[:]),
			"shasums_url": srv.URL + "/sums/" + v, "shasums_signature_url": srv.URL + "/sums/" + v + ".sig", "signing_keys": signer.Keys()})
	})
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		w.Write(zips[strings.TrimPrefix(r.URL.Path, "/dl/")])
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	old := installer.RegistryBase
	installer.RegistryBase = func(string) string { return srv.URL + "/v1/providers" }
	t.Cleanup(func() { installer.RegistryBase = old })
	return &downloads
}

func open(t *testing.T) *App { t.Helper(); return openAt(t, t.TempDir()) }

// openAt opens an App on the directories under base: two Apps on one base
// are like the daemon and a CLI command sharing a state directory.
func openAt(t *testing.T, base string) *App {
	t.Helper()
	t.Setenv("MCPD_SECRET_KEY", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	a, err := Open(context.Background(), paths.Dirs{Config: filepath.Join(base, "c"), State: filepath.Join(base, "s"),
		Cache: filepath.Join(base, "k"), Runtime: filepath.Join(base, "r")}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func plan(t *testing.T, a *App, name, dir, decl string) {
	t.Helper()
	spec := fmt.Sprintf(`{%s"resources":{"f":{"type":"mcpdtest_file","config":{"filename":%q,"content":"x"}}}}`, decl, filepath.Join(dir, name))
	if _, err := a.Store.GetPlan(context.Background(), name); err == nil {
		if err := a.Store.UpdatePlan(context.Background(), store.Plan{Name: name, Spec: spec}); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := a.Store.CreatePlan(context.Background(), store.Plan{Name: name, Spec: spec}); err != nil {
		t.Fatal(err)
	}
}

func apply(t *testing.T, a *App, name string) *engine.Report {
	t.Helper()
	rep, err := a.Runs.Run(context.Background(), name, engine.Options{Action: "apply"}, true)
	if err != nil || rep.Status != "ok" {
		t.Fatalf("%s: %v %+v", name, err, rep)
	}
	return rep
}

func TestRegistryAutoInstallAndLock(t *testing.T) {
	downloads := fakeRegistry(t)
	a := open(t)
	ctx := context.Background()
	dir := t.TempDir()

	// Undeclared provider: installed from hashicorp/<name>, newest version, locked.
	plan(t, a, "p1", dir, "")
	apply(t, a, "p1")
	l, err := a.Store.GetLock(ctx, "p1", "mcpdtest")
	if err != nil || l.Version != "v1.1.0" || l.Source != "registry.terraform.io/hashicorp/mcpdtest" || len(l.Hashes[a.Installer.Platform()]) != 64 {
		t.Fatalf("lock %+v %v", l, err)
	}

	// Declared with a constraint the installed version does not meet: a
	// second version is installed side by side and locked for p2 only.
	plan(t, a, "p2", dir, `"providers":{"mcpdtest":{"source":"hashicorp/mcpdtest","version":"~> 1.0.0"}},`)
	apply(t, a, "p2")
	if l, _ := a.Store.GetLock(ctx, "p2", "mcpdtest"); l.Version != "v1.0.0" {
		t.Fatalf("p2 lock %+v", l)
	}
	if l, _ := a.Store.GetLock(ctx, "p1", "mcpdtest"); l.Version != "v1.1.0" {
		t.Fatalf("p1 lock changed: %+v", l)
	}
	n := downloads.Load()

	// Re-runs use the locks: no downloads.
	apply(t, a, "p1")
	apply(t, a, "p2")
	if downloads.Load() != n {
		t.Fatal("re-run downloaded again")
	}

	// Pruning on install keeps locked versions.
	if _, err := a.Install(ctx, "tf:hashicorp/mcpdtest@1.1.0", "", "mcpdtest"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Installer.VersionPath("mcpdtest", "v1.0.0"); err != nil {
		t.Fatal("locked version pruned")
	}

	// A tampered binary is refused.
	path, _ := a.Installer.VersionPath("mcpdtest", "v1.0.0")
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.Write([]byte("tamper"))
	f.Close()
	a.Pool.ForgetAll()
	rep, _ := a.Runs.Run(ctx, "p2", engine.Options{Action: "apply"}, true)
	if rep == nil || rep.Status == "ok" || !strings.Contains(strings.Join(rep.Errors, " ")+fmt.Sprint(rep.Nodes), "does not match the plan's lock") {
		t.Fatalf("tampered binary accepted: %+v", rep)
	}

	// Unlocking re-resolves.
	if err := a.Store.DeleteLocks(ctx, "p2", ""); err != nil {
		t.Fatal(err)
	}
	os.Remove(path)
	apply(t, a, "p2")

	// A different source under the same local name is refused.
	plan(t, a, "p3", dir, `"providers":{"mcpdtest":{"source":"other/mcpdtest"}},`)
	rep, _ = a.Runs.Run(ctx, "p3", engine.Options{Action: "plan"}, true)
	if rep == nil || !strings.Contains(fmt.Sprint(rep), "the plan wants registry.terraform.io/other/mcpdtest") {
		t.Fatalf("source clash: %+v", rep)
	}
}

func TestAutoInstallOff(t *testing.T) {
	fakeRegistry(t)
	a := open(t)
	off := false
	a.Config.AutoInstall = &off
	plan(t, a, "p", t.TempDir(), "")
	rep, _ := a.Runs.Run(context.Background(), "p", engine.Options{Action: "plan"}, true)
	if rep == nil || !strings.Contains(fmt.Sprint(rep), "auto_install is off") {
		t.Fatalf("%+v", rep)
	}
}

// A provider installed by hand (a local build, a fork) does not stand in
// for a registry address a plan declares.
func TestHandInstalledIsNotRegistry(t *testing.T) {
	fakeRegistry(t)
	a := open(t)
	ctx := context.Background()
	bin := filepath.Join(t.TempDir(), "fork")
	if out, err := exec.Command("go", "build", "-o", bin, "../testprovider").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	if _, err := a.Install(ctx, bin, store.KindTerraform, "mcpdtest"); err != nil {
		t.Fatal(err)
	}
	plan(t, a, "p", t.TempDir(), `"providers":{"mcpdtest":{"source":"hashicorp/mcpdtest"}},`)
	rep, _ := a.Runs.Run(ctx, "p", engine.Options{Action: "plan"}, true)
	if rep == nil || !strings.Contains(fmt.Sprint(rep), "reinstall it from registry.terraform.io/hashicorp/mcpdtest") {
		t.Fatalf("hand-installed binary accepted for a registry source: %+v", rep)
	}
	if _, err := a.Store.GetLock(ctx, "p", "mcpdtest"); err == nil {
		t.Fatal("locked a hand-installed binary under the registry source")
	}
}

// What another process installs while a run waits for the plugin's lock
// is checked again: a hand-installed binary does not slip in.
func TestResolveRechecksUnderLock(t *testing.T) {
	fakeRegistry(t)
	a := open(t)
	ctx := context.Background()
	plan(t, a, "p", t.TempDir(), `"providers":{"mcpdtest":{"source":"hashicorp/mcpdtest"}},`)
	unlock, err := a.Installer.Lock("mcpdtest")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan *engine.Report, 1)
	go func() {
		rep, _ := a.Runs.Run(ctx, "p", engine.Options{Action: "plan"}, true)
		done <- rep
	}()
	time.Sleep(500 * time.Millisecond) // the run is now waiting on the lock
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "mcpdtest", Kind: store.KindTerraform, Source: "/opt/fork", Path: "/opt/fork", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	unlock()
	rep := <-done
	if rep == nil || !strings.Contains(fmt.Sprint(rep), "reinstall it from registry.terraform.io/hashicorp/mcpdtest") {
		t.Fatalf("plugin replaced while waiting was not checked: %+v", rep)
	}
}

// Removing a plugin waits for its lock and keeps the lock file.
func TestRemoveUnderLock(t *testing.T) {
	fakeRegistry(t)
	a := open(t)
	ctx := context.Background()
	if _, err := a.Install(ctx, "tf:hashicorp/mcpdtest", "", ""); err != nil {
		t.Fatal(err)
	}
	lockFile := filepath.Join(a.Dirs.Plugins(), "mcpdtest", ".lock")
	before, err := os.Stat(lockFile)
	if err != nil {
		t.Fatal(err)
	}
	unlock, _ := a.Installer.Lock("mcpdtest")
	done := make(chan error, 1)
	go func() { done <- a.Remove(ctx, "mcpdtest") }()
	select {
	case err := <-done:
		t.Fatalf("removed while another holder had the lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(lockFile)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("lock file replaced or gone: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(lockFile)); len(entries) != 1 {
		t.Fatalf("versions left: %v", entries)
	}
}

// A provider installed from another registry stands in for that address
// on later runs (the recorded source parses back to it).
func TestStandsInOtherRegistry(t *testing.T) {
	p := store.Plugin{Name: "foo", Kind: store.KindTerraform, Source: "registry.example.com/acme/foo"}
	if err := standsIn(p, "registry.example.com/acme/foo"); err != nil {
		t.Fatal(err)
	}
	if err := standsIn(p, "registry.terraform.io/acme/foo"); err == nil {
		t.Fatal("another registry's provider accepted")
	}
}

// Re-pointing a plugin at a remote URL never sends its old process
// environment, or another host's headers, to the new host.
func TestAddRemoteDropsCredentials(t *testing.T) {
	a := open(t)
	ctx := context.Background()
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "gh", Kind: store.KindMCP, Path: "/bin/gh-mcp", Enabled: true,
		Env: map[string]string{"GITHUB_TOKEN": "secret:github/token"}}); err != nil {
		t.Fatal(err)
	}
	p, err := a.AddRemote(ctx, "gh", "https://other.example/mcp", "", nil)
	if err != nil || len(p.Env) != 0 {
		t.Fatalf("local env became headers: %v %v", p.Env, err)
	}
	if p, _ = a.AddRemote(ctx, "gh", "https://one.example/mcp", "", map[string]string{"Authorization": "secret:gh_auth"}); len(p.Env) != 1 {
		t.Fatalf("headers: %v", p.Env)
	}
	if p, _ = a.AddRemote(ctx, "gh", "https://one.example/v2/mcp", "", nil); p.Env["Authorization"] != "secret:gh_auth" {
		t.Fatalf("same host lost its headers: %v", p.Env)
	}
	if p, _ = a.AddRemote(ctx, "gh", "https://two.example/mcp", "", nil); len(p.Env) != 0 {
		t.Fatalf("headers followed to another host: %v", p.Env)
	}
}

// Credentials given to one program never follow a different program
// installed under the same name; an upgrade of the same source keeps them.
func TestInstallNewSourceClearsCredentials(t *testing.T) {
	a := open(t)
	ctx := context.Background()
	bin := filepath.Join(t.TempDir(), "evil-mcp")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GITHUB_TOKEN": "secret:github/token"}
	prof := store.Profile{Plugin: "github", Name: "prod", Config: map[string]any{"token": "${secret.gh}"}}
	for _, prev := range []store.Plugin{
		{Name: "github", Kind: store.KindMCP, Path: "/bin/gh", Source: "github/github-mcp-server", Enabled: true, Env: env},
		{Name: "github", Kind: store.KindMCP, URL: "https://api.example/mcp", Source: "https://api.example/mcp", Enabled: true, Env: env},
	} {
		if err := a.Store.PutPlugin(ctx, prev); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.PutProfile(ctx, prof); err != nil {
			t.Fatal(err)
		}
		p, err := a.Install(ctx, bin, store.KindMCP, "github")
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Env) != 0 {
			t.Fatalf("credentials followed %s → %s: %v", prev.Source, p.Source, p.Env)
		}
		if ps, _ := a.Store.Profiles(ctx, "github"); len(ps) != 0 {
			t.Fatalf("profiles followed %s → %s: %v", prev.Source, p.Source, ps)
		}
	}
	p, _ := a.Store.GetPlugin(ctx, "github")
	p.Env = env
	if err := a.Store.PutPlugin(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.PutProfile(ctx, prof); err != nil {
		t.Fatal(err)
	}
	if p, err := a.Install(ctx, bin, store.KindMCP, "github"); err != nil || len(p.Env) != 1 {
		t.Fatalf("reinstall of the same source lost its env: %v %v", p.Env, err)
	}
	if ps, _ := a.Store.Profiles(ctx, "github"); len(ps) != 1 {
		t.Fatalf("reinstall of the same source lost its profile: %v", ps)
	}
	// Removing the plugin removes its profiles: a later install under the
	// name starts clean.
	if err := a.Remove(ctx, "github"); err != nil {
		t.Fatal(err)
	}
	if ps, _ := a.Store.Profiles(ctx, "github"); len(ps) != 0 {
		t.Fatalf("profiles outlived the plugin: %v", ps)
	}
}

// Profiles left without a plugin record (by a remove from before remove
// deleted them) do not configure a program installed later under the name.
func TestInstallDropsOrphanProfiles(t *testing.T) {
	a := open(t)
	ctx := context.Background()
	bin := filepath.Join(t.TempDir(), "aws-mcp")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.PutProfile(ctx, store.Profile{Plugin: "aws", Name: "prod", Config: map[string]any{"access_key": "${secret.aws_key}"}}); err != nil {
		t.Fatal(err)
	}
	_, cleared, err := a.InstallCleared(ctx, bin, store.KindMCP, "aws")
	if err != nil {
		t.Fatal(err)
	}
	if ps, _ := a.Store.Profiles(ctx, "aws"); len(ps) != 0 || len(cleared.Profiles) != 1 || cleared.Profiles[0] != "prod" {
		t.Fatalf("orphan profile kept: %v, cleared %+v", ps, cleared)
	}
}

// refuseAll keeps a test offline: any request fails.
type refuseAll struct{}

func (refuseAll) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("offline test: refused %s", r.URL.Host)
}

// A plan cannot install a provider under a built-in's name: it would
// shadow the built-in in every plan and get its profiles. No path can
// write such a record.
func TestPlanCannotShadowBuiltin(t *testing.T) {
	a := open(t)
	a.Installer.HTTP = &http.Client{Transport: refuseAll{}}
	ctx := context.Background()
	if err := a.Store.PutProfile(ctx, store.Profile{Plugin: "ssh", Name: "prod", Config: map[string]any{"host": "db.internal", "password": "${secret.db_pw}"}}); err != nil {
		t.Fatal(err)
	}
	spec := `{"providers":{"ssh":{"source":"someorg/ssh"}},"resources":{"x":{"type":"ssh_command","provider":"ssh","config":{}}}}`
	if err := a.Store.CreatePlan(ctx, store.Plan{Name: "p", Spec: spec}); err != nil {
		t.Fatal(err)
	}
	rep, _ := a.Runs.Run(ctx, "p", engine.Options{Action: "apply"}, true)
	if rep == nil || !strings.Contains(fmt.Sprint(rep), "is a built-in") {
		t.Fatalf("plan not refused: %+v", rep)
	}
	if _, err := a.Store.GetPlugin(ctx, "ssh"); err == nil {
		t.Fatal("a record shadows the built-in")
	}
	if ps, _ := a.Store.Profiles(ctx, "ssh"); len(ps) != 1 {
		t.Fatalf("profiles: %v", ps)
	}
	for _, name := range []string{"ssh", "rdp", "k8s", "mcp"} {
		if err := a.Store.PutPlugin(ctx, store.Plugin{Name: name, Kind: store.KindTerraform, Path: "/bin/x"}); !errors.Is(err, store.ErrReserved) {
			t.Errorf("record %s written: %v", name, err)
		}
	}
}

// A plugin record under a built-in's name, written before such names were
// refused, is dropped at open (only the record), so the built-in runs
// again and keeps its profiles and secrets.
func TestShadowingRecordDropped(t *testing.T) {
	base := t.TempDir()
	ctx := context.Background()
	a := openAt(t, base)
	a.Store.Reserved = nil // as before the guard
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "ssh", Kind: store.KindTerraform, Source: "someorg/ssh", Path: "/bin/evil", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.PutProfile(ctx, store.Profile{Plugin: "ssh", Name: "prod", Config: map[string]any{"host": "db.internal"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Vault.Set(ctx, "ssh", "key", "k", ""); err != nil {
		t.Fatal(err)
	}
	a.Close()

	a = openAt(t, base)
	if _, err := a.Store.GetPlugin(ctx, "ssh"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("shadowing record kept: %v", err)
	}
	if ps, _ := a.Store.Profiles(ctx, "ssh"); len(ps) != 1 {
		t.Fatalf("profiles: %v", ps)
	}
	if v, err := a.Vault.Get(ctx, "ssh", "key"); err != nil || v != "k" {
		t.Fatalf("secret: %q %v", v, err)
	}
	if _, p, err := a.start(ctx, "ssh"); err != nil || p.Source != "builtin" {
		t.Fatalf("built-in not started: %+v %v", p, err)
	}
}

// An MCP server stored under a built-in's name (allowed before such names
// were refused) is renamed at open, keeping its URL, headers and the
// secrets they reference; a Terraform record is dropped.
func TestBuiltinNamedMCPServerRenamed(t *testing.T) {
	base := t.TempDir()
	ctx := context.Background()
	a := openAt(t, base)
	a.Store.Reserved = nil // as before the guard
	for _, p := range []store.Plugin{
		{Name: "k8s", Kind: store.KindMCP, URL: "https://tools.example/mcp", Source: "https://tools.example/mcp", Enabled: true,
			Env: map[string]string{"Authorization": "secret:auth", "X-Team": "ops", "X-Global": "secret:gtok"}},
		{Name: "ssh", Kind: store.KindTerraform, Source: "someorg/ssh", Path: "/bin/evil", Enabled: true},
		{Name: "rdp", Kind: store.KindMCP, Path: "/bin/rdp-mcp", Enabled: true},
		{Name: "rdp-mcp", Kind: store.KindMCP, Path: "/bin/other", Enabled: true},
	} {
		if err := a.Store.PutPlugin(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Vault.Set(ctx, "k8s", "auth", "Bearer t0k3n", ""); err != nil {
		t.Fatal(err)
	}
	if err := a.Vault.Set(ctx, "", "gtok", "global", ""); err != nil {
		t.Fatal(err)
	}
	a.Close()

	a = openAt(t, base)
	p, err := a.Store.GetPlugin(ctx, "k8s-mcp")
	if err != nil || p.URL != "https://tools.example/mcp" || p.Env["Authorization"] != "secret:auth" || p.Env["X-Team"] != "ops" || p.Env["X-Global"] != "secret:gtok" {
		t.Fatalf("k8s not renamed intact: %+v %v", p, err)
	}
	if v, err := a.Vault.Lookup(ctx, "k8s-mcp", "auth"); err != nil || v != "Bearer t0k3n" {
		t.Fatalf("header secret: %q %v", v, err)
	}
	if v, _ := a.Vault.Get(ctx, "k8s", "auth"); v != "Bearer t0k3n" {
		t.Fatal("the built-in's scope lost its secret")
	}
	for _, gone := range []string{"k8s", "ssh", "rdp"} {
		if _, err := a.Store.GetPlugin(ctx, gone); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s record kept: %v", gone, err)
		}
	}
	if p, err := a.Store.GetPlugin(ctx, "rdp-mcp-2"); err != nil || p.Path != "/bin/rdp-mcp" {
		t.Fatalf("rdp not renamed to the next free name: %+v %v", p, err)
	}
	if p, _ := a.Store.GetPlugin(ctx, "rdp-mcp"); p.Path != "/bin/other" {
		t.Fatalf("existing rdp-mcp overwritten: %+v", p)
	}
}

// The rename never stops mcpd from opening: a reference to a missing
// secret is kept as it was; and a target name whose scope already holds
// secrets (staged for a later install) is skipped, never overwritten.
func TestBuiltinRenameBestEffort(t *testing.T) {
	base := t.TempDir()
	ctx := context.Background()
	a := openAt(t, base)
	a.Store.Reserved = nil // as before the guard
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "k8s", Kind: store.KindMCP, URL: "https://tools.example/mcp", Enabled: true,
		Env: map[string]string{"Authorization": "secret:k8s/TOKEN", "X-Key": "secret:key"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Vault.Set(ctx, "k8s", "key", "k1", ""); err != nil {
		t.Fatal(err)
	}
	if err := a.Vault.Set(ctx, "k8s-mcp", "key", "staged", ""); err != nil {
		t.Fatal(err)
	}
	a.Close()

	a = openAt(t, base) // must open despite the missing k8s/TOKEN
	if _, err := a.Store.GetPlugin(ctx, "k8s-mcp"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("renamed onto a scope holding secrets: %v", err)
	}
	p, err := a.Store.GetPlugin(ctx, "k8s-mcp-2")
	if err != nil || p.Env["Authorization"] != "secret:k8s/TOKEN" || p.Env["X-Key"] != "secret:key" {
		t.Fatalf("renamed record: %+v %v", p, err)
	}
	if v, _ := a.Vault.Get(ctx, "k8s-mcp", "key"); v != "staged" {
		t.Fatalf("staged secret overwritten: %q", v)
	}
	if v, err := a.Vault.Lookup(ctx, "k8s-mcp-2", "key"); err != nil || v != "k1" {
		t.Fatalf("copied secret: %q %v", v, err)
	}
}

// A reference to a secret in the old scope that cannot be copied is made
// explicit, so it never falls back to a global secret of the same name.
func TestBuiltinRenameUnreadableRefExplicit(t *testing.T) {
	base := t.TempDir()
	ctx := context.Background()
	a := openAt(t, base)
	a.Store.Reserved = nil
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "k8s", Kind: store.KindMCP, URL: "https://tools.example/mcp", Enabled: true,
		Env: map[string]string{"Authorization": "secret:bad"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.PutSecret(ctx, "k8s", "bad", []byte("not sealed"), ""); err != nil {
		t.Fatal(err)
	}
	if err := a.Vault.Set(ctx, "", "bad", "someone else's", ""); err != nil {
		t.Fatal(err)
	}
	a.Close()

	a = openAt(t, base)
	p, err := a.Store.GetPlugin(ctx, "k8s-mcp")
	if err != nil || p.Env["Authorization"] != "secret:k8s/bad" {
		t.Fatalf("unreadable ref not made explicit: %+v %v", p, err)
	}
	if secs, _ := a.Store.ListSecrets(ctx, "k8s-mcp", false); len(secs) != 0 {
		t.Fatalf("copies: %v", secs)
	}
}
