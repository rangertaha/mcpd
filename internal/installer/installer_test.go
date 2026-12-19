package installer

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/rangertaha/mcpd/internal/installer/regtest"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/store"
)

func targz(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func zipOf(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	zw.Close()
	return buf.Bytes()
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

type fakeGH struct {
	srv    *httptest.Server
	assets map[string][]byte
	tag    string
	noSums bool
	token  string
}

func newGH(t *testing.T) *fakeGH {
	f := &fakeGH{assets: map[string][]byte{}, tag: "v1.2.3"}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, r *http.Request) {
		f.token = r.Header.Get("Authorization")
		if strings.Contains(r.URL.Path, "/assets/") {
			name := filepath.Base(r.URL.Path)
			w.Write(f.assets[name])
			return
		}
		if strings.HasSuffix(r.URL.Path, "/tags/v9.9.9") {
			http.NotFound(w, r)
			return
		}
		var assets []ghAsset
		var sums strings.Builder
		for name, b := range f.assets {
			assets = append(assets, ghAsset{Name: name, URL: f.srv.URL + "/repos/o/r/releases/assets/" + name})
			fmt.Fprintf(&sums, "%s  %s\n", sum(b), name)
		}
		if !f.noSums {
			f.assets["x_checksums.txt"] = []byte(sums.String())
			assets = append(assets, ghAsset{Name: "x_checksums.txt", URL: f.srv.URL + "/repos/o/r/releases/assets/x_checksums.txt"})
		}
		json.NewEncoder(w).Encode(ghRelease{TagName: f.tag, Assets: assets})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func newInstaller(t *testing.T, gh *fakeGH) *Installer {
	d := t.TempDir()
	return &Installer{Dir: filepath.Join(d, "plugins"), Cache: filepath.Join(d, "cache"), GitHubAPI: gh.srv.URL, GitHubToken: "tok", OS: "linux", Arch: "amd64"}
}

func TestParseSourceAndGuesses(t *testing.T) {
	cases := map[string]Source{
		"github/github-mcp-server@v1":         {Kind: FromGitHub, Owner: "github", Repo: "github-mcp-server", Version: "v1"},
		"github.com/o/terraform-provider-x":   {Kind: FromGitHub, Owner: "o", Repo: "terraform-provider-x"},
		"https://github.com/o/r.git":          {Kind: FromGitHub, Owner: "o", Repo: "r"},
		"tf:hashicorp/local@2.5.0":            {Kind: FromRegistry, Host: "registry.terraform.io", Owner: "hashicorp", Repo: "local", Version: "2.5.0"},
		"tofu:hashicorp/null":                 {Kind: FromRegistry, Host: "registry.opentofu.org", Owner: "hashicorp", Repo: "null"},
		"registry.terraform.io/hashicorp/aws": {Kind: FromRegistry, Host: "registry.terraform.io", Owner: "hashicorp", Repo: "aws"},
		"./bin/thing":                         {Kind: FromLocal, Path: "./bin/thing"},
	}
	for in, want := range cases {
		got, err := ParseSource(in)
		if err != nil || got != want {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
	if _, err := ParseSource("not a source"); err == nil {
		t.Error("bad source accepted")
	}
	names := map[string][2]string{
		"github/github-mcp-server":    {"github", store.KindMCP},
		"o/terraform-provider-aws":    {"aws", store.KindTerraform},
		"o/mcp-server-fetch":          {"fetch", store.KindMCP},
		"o/slack-mcp":                 {"slack", store.KindMCP},
		"tf:hashicorp/random":         {"random", store.KindTerraform},
		"/x/terraform-provider-k_1.0": {"k", store.KindTerraform},
		"o/plain":                     {"plain", store.KindMCP},
	}
	for in, want := range names {
		s, _ := ParseSource(in)
		if s.GuessName() != want[0] || s.GuessKind() != want[1] {
			t.Errorf("%s: %s %s", in, s.GuessName(), s.GuessKind())
		}
	}
	for _, s := range []string{"o/r@v1", "tf:a/b@1", "/p"} {
		src, _ := ParseSource(s)
		if src.String() == "" {
			t.Error("empty string")
		}
	}
}

func TestPickAsset(t *testing.T) {
	assets := []ghAsset{{Name: "x_Linux_x86_64.tar.gz"}, {Name: "x_Linux_x86_64_musl.tar.gz"}, {Name: "x_Darwin_arm64.tar.gz"},
		{Name: "x_linux_amd64.deb"}, {Name: "x_checksums.txt"}, {Name: "x_linux_amd64"}}
	a, ok := pickAsset(assets, "linux", "amd64")
	if !ok || a.Name != "x_Linux_x86_64.tar.gz" {
		t.Fatalf("%v %v", a, ok)
	}
	if a, ok := pickAsset(assets, "darwin", "arm64"); !ok || a.Name != "x_Darwin_arm64.tar.gz" {
		t.Fatal(a)
	}
	if _, ok := pickAsset(assets, "windows", "amd64"); ok {
		t.Fatal("matched windows")
	}
}

func TestInstallGitHub(t *testing.T) {
	gh := newGH(t)
	gh.assets["github-mcp-server_Linux_x86_64.tar.gz"] = targz(t, map[string]string{"README.md": "x", "LICENSE": "x", "github-mcp-server": "#!/bin/sh\necho mcp\n"})
	gh.assets["github-mcp-server_Darwin_arm64.tar.gz"] = []byte("nope")
	in := newInstaller(t, gh)
	src, _ := ParseSource("github/github-mcp-server")
	res, err := in.Install(context.Background(), src, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Name != "github" || res.Kind != store.KindMCP || res.Version != "v1.2.3" || gh.token != "Bearer tok" {
		t.Fatalf("%+v %s", res, gh.token)
	}
	b, _ := os.ReadFile(res.Path)
	if !strings.Contains(string(b), "echo mcp") || filepath.Base(res.Path) != "github-mcp-server" {
		t.Fatalf("installed %s", res.Path)
	}
	fi, _ := os.Stat(res.Path)
	if fi.Mode().Perm()&0o111 == 0 {
		t.Fatal("not executable")
	}

	// A tampered asset fails the checksum.
	gh.noSums = true
	gh.assets["x_checksums.txt"] = []byte(strings.Repeat("0", 64) + "  github-mcp-server_Linux_x86_64.tar.gz\n")
	gh.noSums = false
	gh.tag = "v1.2.4"
	orig := gh.assets["github-mcp-server_Linux_x86_64.tar.gz"]
	gh.srv.Config.Handler = tamper(gh.srv.Config.Handler, "github-mcp-server_Linux_x86_64.tar.gz")
	if _, err := in.Install(context.Background(), src, "", ""); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("tamper: %v", err)
	}
	_ = orig

	if err := in.Prune("github", "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	if err := in.Remove("github"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(res.Path); !os.IsNotExist(err) {
		t.Fatal("not removed")
	}
	if err := in.Remove("../etc"); err == nil {
		t.Fatal("path traversal in remove")
	}
}

// tamper corrupts one asset's bytes in transit.
func tamper(h http.Handler, name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/assets/"+name) {
			w.Write([]byte("tampered"))
			return
		}
		h.ServeHTTP(w, r)
	})
}

func TestInstallGitHubNoSumsAndZip(t *testing.T) {
	gh := newGH(t)
	gh.noSums = true
	gh.assets["terraform-provider-x_1.2.3_linux_amd64.zip"] = zipOf(t, map[string]string{"CHANGELOG.md": "x", "terraform-provider-x_v1.2.3": "bin"})
	in := newInstaller(t, gh)
	src, _ := ParseSource("o/terraform-provider-x")
	if _, err := in.Install(context.Background(), src, "", ""); err == nil || !strings.Contains(err.Error(), "no checksum") {
		t.Fatalf("want refusal, got %v", err)
	}
	in.Insecure = true
	res, err := in.Install(context.Background(), src, "", "")
	if err != nil || res.Name != "x" || res.Kind != store.KindTerraform || filepath.Base(res.Path) != "terraform-provider-x_v1.2.3" {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := in.Install(context.Background(), Source{Kind: FromGitHub, Owner: "o", Repo: "r", Version: "v9.9.9"}, "", ""); err == nil {
		t.Fatal("missing tag")
	}
	if _, err := in.Install(context.Background(), src, "", "bad name!"); err == nil {
		t.Fatal("bad name accepted")
	}
}

func TestInstallRegistryAndFallback(t *testing.T) {
	zipped := zipOf(t, map[string]string{"terraform-provider-local_v2.5.0_x5": "provider"})
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/v1/providers/hashicorp/local/versions", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"versions":[{"version":"2.4.0","platforms":[{"os":"linux","arch":"amd64"}]},{"version":"2.5.0","platforms":[{"os":"linux","arch":"amd64"}]},{"version":"2.6.0-beta","platforms":[{"os":"linux","arch":"amd64"}]},{"version":"2.10.0","platforms":[{"os":"darwin","arch":"arm64"}]}]}`)
	})
	signer := regtest.New(t)
	sums, sig := signer.Sums(t, map[string]string{"p.zip": sum(zipped), "other.zip": strings.Repeat("0", 64)})
	tamper := false
	mux.HandleFunc("/v1/providers/hashicorp/local/2.5.0/download/linux/amd64", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"filename": "p.zip", "download_url": srv.URL + "/dl/p.zip", "shasum": sum(zipped),
			"shasums_url": srv.URL + "/dl/SUMS", "shasums_signature_url": srv.URL + "/dl/SUMS.sig", "signing_keys": signer.Keys()})
	})
	mux.HandleFunc("/dl/p.zip", func(w http.ResponseWriter, r *http.Request) { w.Write(zipped) })
	mux.HandleFunc("/dl/SUMS", func(w http.ResponseWriter, r *http.Request) {
		if tamper {
			w.Write(bytes.Replace(sums, []byte("other"), []byte("evil!"), 1))
			return
		}
		w.Write(sums)
	})
	mux.HandleFunc("/dl/SUMS.sig", func(w http.ResponseWriter, r *http.Request) { w.Write(sig) })
	srv = httptest.NewServer(mux)
	defer srv.Close()
	old := RegistryBase
	RegistryBase = func(string) string { return srv.URL + "/v1/providers" }
	defer func() { RegistryBase = old }()

	gh := newGH(t) // no assets: HashiCorp style
	in := newInstaller(t, gh)
	src, _ := ParseSource("hashicorp/terraform-provider-local")
	res, err := in.Install(context.Background(), src, "", "")
	if err != nil || res.Version != "v2.5.0" || res.Name != "local" || !strings.HasPrefix(res.Source, "registry.terraform.io/") {
		t.Fatalf("fallback: %+v %v", res, err)
	}
	// Checksums whose signature does not verify are refused.
	tamper = true
	in2 := newInstaller(t, gh)
	if _, err := in2.Install(context.Background(), src, "", "other"); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("tampered checksums accepted: %v", err)
	}
	tamper = false
	reg, _ := ParseSource("tf:hashicorp/local@2.5.0")
	if _, err := in.Install(context.Background(), reg, store.KindMCP, "x"); err == nil {
		t.Fatal("registry MCP install accepted")
	}
	if !semverLess("2.9.0", "2.10.0") || semverLess("2.10.0", "2.9.0") || semverLess("1.0", "1.0") {
		t.Fatal("semver")
	}
}

func TestInstallLocal(t *testing.T) {
	gh := newGH(t)
	in := newInstaller(t, gh)
	bin := filepath.Join(t.TempDir(), "terraform-provider-demo")
	os.WriteFile(bin, []byte("x"), 0o755)
	res, err := in.Install(context.Background(), Source{Kind: FromLocal, Path: bin}, "", "")
	if err != nil || res.Name != "demo" || res.Kind != store.KindTerraform || res.Version != "local" {
		t.Fatalf("%+v %v", res, err)
	}
	plain := filepath.Join(t.TempDir(), "notexec")
	os.WriteFile(plain, []byte("x"), 0o644)
	if _, err := in.Install(context.Background(), Source{Kind: FromLocal, Path: plain}, "", ""); err == nil {
		t.Fatal("non-executable accepted")
	}
	if _, err := in.Install(context.Background(), Source{Kind: FromLocal, Path: "/nonexistent"}, "", ""); err == nil {
		t.Fatal("missing file accepted")
	}
	if parseSums([]byte("short x\n" + strings.Repeat("a", 64) + " *f.zip\n"))["f.zip"] == "" {
		t.Fatal("sums")
	}
}

// The plugin lock excludes other holders until released.
func TestPluginLock(t *testing.T) {
	in := &Installer{Dir: t.TempDir()}
	unlock, err := in.Lock("aws")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan struct{})
	go func() {
		u, err := in.Lock("aws")
		if err == nil {
			u()
		}
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("second holder got the lock")
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("lock never released")
	}
	if err := in.Prune("aws"); err != nil {
		t.Fatal(err)
	}
}

func TestSumsFile(t *testing.T) {
	for name, want := range map[string]bool{
		"checksums.txt": true, "p_SHA256SUMS": true, "checksums.txt.sig": false,
		"checksums.txt.pem": false, "checksums.txt.sigstore.json": false, "p_SHA256SUMS.sig": false,
	} {
		if sumsFile(name) != want {
			t.Errorf("%s: %v", name, !want)
		}
	}
}

// A source on another registry, as recorded after installing it, parses
// back to that registry: the next run must recognise the install.
func TestParseSourceOtherRegistry(t *testing.T) {
	src, err := ParseSource("Registry.Example.com/acme/foo")
	if err != nil || src.Kind != FromRegistry || src.Host != "registry.example.com" || src.Owner != "acme" || src.Repo != "foo" {
		t.Fatalf("%+v %v", src, err)
	}
	if src, err := ParseSource("registry.example.com/acme/foo@1.2.3"); err != nil || src.Version != "1.2.3" {
		t.Fatalf("%+v %v", src, err)
	}
	// Still GitHub: owner/repo, and github.com/owner/repo.
	for _, s := range []string{"acme/foo", "github.com/acme/foo"} {
		if src, err := ParseSource(s); err != nil || src.Kind != FromGitHub {
			t.Fatalf("%s: %+v %v", s, src, err)
		}
	}
}
