package fileprovider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/provkit"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

func object(b *tfplugin.Block, vals map[string]cty.Value) cty.Value {
	m := map[string]cty.Value{}
	for k, a := range b.Attributes {
		m[k] = cty.NullVal(a.Type)
	}
	for k, v := range vals {
		m[k] = v
	}
	return cty.ObjectVal(m)
}

type tester struct {
	*testing.T
	p    *Provider
	dirs Dirs
}

func open(t *testing.T, cfg map[string]cty.Value) *tester {
	t.Helper()
	base := t.TempDir()
	d := Dirs{Files: filepath.Join(base, "state", "files"), Spool: filepath.Join(base, "spool"), Protected: []string{filepath.Join(base, "state")}}
	p := New(d)
	if _, err := p.Configure(context.Background(), object(p.schema.Provider.Block, cfg)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return &tester{t, p, d}
}

// apply plans and applies as the engine does, checking that the result
// agrees with what was planned.
func (t *tester) apply(typ string, prior cty.Value, vals map[string]cty.Value) (cty.Value, error) {
	t.Helper()
	ctx := context.Background()
	b := t.p.schema.Resources[typ].Block
	if prior == cty.NilVal {
		prior = cty.NullVal(b.ImpliedType())
	}
	cfg := cty.NullVal(b.ImpliedType())
	if vals != nil {
		cfg = object(b, vals)
		if ds, _ := t.p.Validate(ctx, tfplugin.ValidateResource, typ, cfg); ds.Err() != nil {
			return cty.NilVal, ds.Err()
		}
	}
	pl, err := t.p.Plan(ctx, typ, prior, cfg, nil)
	if err != nil {
		return cty.NilVal, err
	}
	res, err := t.p.Apply(ctx, typ, prior, pl.Planned, cfg, nil)
	if err == nil && vals != nil {
		if !res.State.IsWhollyKnown() || !res.State.Type().Equals(b.ImpliedType()) {
			t.Fatalf("state: %#v", res.State)
		}
		for k, v := range pl.Planned.AsValueMap() {
			if v.IsWhollyKnown() && !v.RawEquals(res.State.GetAttr(k)) {
				t.Fatalf("%s planned as %#v, applied as %#v", k, v, res.State.GetAttr(k))
			}
		}
	}
	if left, _ := os.ReadDir(t.dirs.Spool); len(left) > 0 {
		t.Fatalf("spool not cleaned: %v", left)
	}
	return res.State, err
}

func (t *tester) must(typ string, prior cty.Value, vals map[string]cty.Value) cty.Value {
	t.Helper()
	st, err := t.apply(typ, prior, vals)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (t *tester) read(typ string, st cty.Value) cty.Value {
	t.Helper()
	res, err := t.p.Read(context.Background(), typ, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.State
}

func (t *tester) refused(err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func s(v string) cty.Value { return cty.StringVal(v) }

func sum(v string) string { h := sha256.Sum256([]byte(v)); return hex.EncodeToString(h[:]) }

func content(t *testing.T, p, want string) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil || string(b) != want {
		t.Fatalf("%s: %q %v, want %q", p, b, err, want)
	}
}

func site(t *testing.T, pages map[string]string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := pages[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		ct := "application/octet-stream"
		if strings.HasPrefix(body, "<") {
			ct = "text/html; charset=utf-8"
		}
		w.Header().Set("Content-Type", ct)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDownload(t *testing.T) {
	x := open(t, nil)
	pages := map[string]string{"/pub/data.csv": "a,b\n1,2\n"}
	srv := site(t, pages)
	cfg := map[string]cty.Value{"url": s(srv.URL + "/pub/data.csv"), "sha256": s(sum("a,b\n1,2\n"))}
	st := x.must(download, cty.NilVal, cfg)
	p := provkit.Str(st, "path")
	if p != filepath.Join(x.dirs.Files, "data.csv") || provkit.Str(st, "location") != "file://"+p {
		t.Fatalf("path %s location %s", p, provkit.Str(st, "location"))
	}
	content(t, p, "a,b\n1,2\n")

	// Nothing to do: the plan is the state.
	b := x.p.schema.Resources[download].Block
	pl, err := x.p.Plan(context.Background(), download, st, object(b, cfg), nil)
	if err != nil || !pl.Planned.RawEquals(st) {
		t.Fatalf("not idempotent: %#v %v", pl.Planned, err)
	}

	// Another file already there is not overwritten, nor later deleted.
	_, err = x.apply(download, cty.NilVal, cfg)
	x.refused(err, "already exists")

	// A wrong checksum leaves the stored file alone.
	bad := map[string]cty.Value{"url": cfg["url"], "sha256": s(sum("other"))}
	_, err = x.apply(download, st, bad)
	x.refused(err, "has sha256")
	content(t, p, "a,b\n1,2\n")

	// Renaming moves it; a trigger downloads the new content.
	pages["/pub/data.csv"] = "new"
	st = x.must(download, st, map[string]cty.Value{"url": cfg["url"], "name": s("in/x.csv"), "triggers": cty.MapVal(map[string]cty.Value{"v": s("2")})})
	content(t, filepath.Join(x.dirs.Files, "in", "x.csv"), "new")
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("old file left: %v", err)
	}

	// Read back for later steps.
	res, err := x.p.ReadData(context.Background(), "file_content", object(x.p.schema.DataSources["file_content"].Block, map[string]cty.Value{"name": s("in/x.csv")}))
	if err != nil || provkit.Str(res.State, "content") != "new" {
		t.Fatalf("%#v %v", res.State, err)
	}

	// A changed file is downloaded again; a missing one is recreated.
	if err := os.WriteFile(provkit.Str(st, "path"), []byte("truncated?"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st = x.read(download, st); provkit.IsTrue(st, "intact") {
		t.Fatal("change not noticed")
	}
	st = x.must(download, st, map[string]cty.Value{"url": cfg["url"], "name": s("in/x.csv"), "triggers": st.GetAttr("triggers")})
	content(t, provkit.Str(st, "path"), "new")
	x.must(download, st, nil)
	if _, err := os.Stat(filepath.Join(x.dirs.Files, "in")); !os.IsNotExist(err) {
		t.Fatalf("folder left behind: %v", err)
	}
	if !x.read(download, st).IsNull() {
		t.Fatal("deleted file still in state")
	}
}

func TestDownloadRefused(t *testing.T) {
	x := open(t, nil)
	srv := site(t, map[string]string{"/big": strings.Repeat("x", 100)})
	for _, c := range []struct {
		vals map[string]cty.Value
		want string
	}{
		{map[string]cty.Value{"url": s("file:///etc/passwd")}, "http or https"},
		{map[string]cty.Value{"url": s("http://user:pw@example.com/f")}, "headers"},
		{map[string]cty.Value{"url": s(srv.URL + "/")}, "give a name"},
		{map[string]cty.Value{"url": s(srv.URL + "/big"), "name": s("../big")}, "relative path"},
		{map[string]cty.Value{"url": s(srv.URL + "/big"), "name": s("/big")}, "relative path"},
		{map[string]cty.Value{"url": s(srv.URL + "/%2e%2e")}, "relative path"},
		{map[string]cty.Value{"url": s(srv.URL + "/big"), "max_size": cty.NumberIntVal(99)}, "max_size"},
		{map[string]cty.Value{"url": s(srv.URL + "/none?sig=S3CRET")}, "404"},
		{map[string]cty.Value{"url": s("http://169.254.169.254/latest")}, "link-local"},
	} {
		_, err := x.apply(download, cty.NilVal, c.vals)
		x.refused(err, c.want)
		if strings.Contains(err.Error(), "S3CRET") {
			t.Fatalf("query in error: %v", err)
		}
	}
	x.must(download, cty.NilVal, map[string]cty.Value{"url": s(srv.URL + "/big"), "max_size": cty.NumberIntVal(100)})
}

// Headers go to the site asked for, and not to one it redirects to.
func TestHeadersStayWithSite(t *testing.T) {
	x := open(t, nil)
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("X-Api-Key")
		fmt.Fprint(w, "file")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "k" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.Redirect(w, r, other.URL+"/f", http.StatusFound)
	}))
	defer srv.Close()
	x.must(download, cty.NilVal, map[string]cty.Value{"url": s(srv.URL + "/f"), "headers": cty.MapVal(map[string]cty.Value{"X-Api-Key": s("k")})})
	if leaked != "" {
		t.Fatalf("header sent on: %q", leaked)
	}
}

func names(st cty.Value) string {
	var out []string
	for _, f := range st.GetAttr("files").AsValueSlice() {
		out = append(out, provkit.Str(f, "name"))
	}
	return strings.Join(out, " ")
}

func TestFolder(t *testing.T) {
	x := open(t, nil)
	pages := map[string]string{
		"/pub/data/": `<a href="../">up</a> <a href="?C=N;O=D">sort</a> <a href="a.csv">a</a> <a href="b%20c.csv">b</a>
			<a href="sub/">sub</a> <a href="/other/z.csv">z</a> <a href="https://example.com/pub/data/e.csv">e</a> <a href="gone.csv">g</a> <a href="/pub/data">self</a>`,
		"/pub/data/a.csv":         "A",
		"/pub/data/b c.csv":       "BC",
		"/pub/data/sub/":          `<a href="/pub/data/">up</a><a href="d.txt#x">d</a><a href="page.html">p</a>`,
		"/pub/data/sub/d.txt":     "D",
		"/pub/data/sub/page.html": `<img src="i.png">`,
		"/pub/data/sub/i.png":     "I",
		"/other/z.csv":            "Z",
	}
	srv := site(t, pages)
	cfg := map[string]cty.Value{"url": s(srv.URL + "/pub/data")}
	st := x.must(folder, cty.NilVal, cfg)
	if got := names(st); got != "a.csv b c.csv sub/d.txt sub/page.html sub/i.png" {
		t.Fatalf("files: %s", got)
	}
	if sk := provkit.Strs(st, "skipped"); len(sk) != 1 || !strings.Contains(sk[0], "gone.csv: 404") {
		t.Fatalf("skipped: %v", sk)
	}
	root := filepath.Join(x.dirs.Files, "data")
	content(t, filepath.Join(root, "b c.csv"), "BC")
	content(t, filepath.Join(root, "sub", "i.png"), "I")

	// A lost file is noticed and fetched again.
	if err := os.Remove(filepath.Join(root, "a.csv")); err != nil {
		t.Fatal(err)
	}
	if st = x.read(folder, st); provkit.IsTrue(st, "intact") {
		t.Fatal("loss not noticed")
	}
	st = x.must(folder, st, cfg)
	content(t, filepath.Join(root, "a.csv"), "A")

	// Narrowing it removes what is no longer wanted, only that.
	if err := os.WriteFile(filepath.Join(root, "mine"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg["include"] = cty.ListVal([]cty.Value{s("*.csv")})
	cfg["exclude"] = cty.ListVal([]cty.Value{s("a.*")})
	if st = x.must(folder, st, cfg); names(st) != "b c.csv" {
		t.Fatalf("files: %s", names(st))
	}
	if _, err := os.Stat(filepath.Join(root, "sub")); !os.IsNotExist(err) {
		t.Fatalf("sub left: %v", err)
	}
	x.must(folder, st, nil)
	if left, _ := os.ReadDir(root); len(left) != 1 || left[0].Name() != "mine" {
		t.Fatalf("left: %v", left)
	}

	_, err := x.apply(folder, cty.NilVal, map[string]cty.Value{"url": s(srv.URL + "/pub/data/"), "max_files": cty.NumberIntVal(2)})
	x.refused(err, "max_files")
	st = x.must(folder, cty.NilVal, map[string]cty.Value{"url": s(srv.URL + "/pub/data/"), "name": s("one"), "depth": cty.NumberIntVal(1), "save_listings": cty.True})
	if names(st) != "index.html a.csv b c.csv sub/index.html" {
		t.Fatalf("files: %s", names(st))
	}
}

// A link cannot name a file outside the folder.
func TestFolderEscape(t *testing.T) {
	x := open(t, nil)
	for _, link := range []string{"x/%2e%2e/%2e%2e/evil", "a%5Cb", "%2e%2e%2fevil"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/d/" {
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprintf(w, `<a href="%s">x</a>`, link)
				return
			}
			fmt.Fprint(w, "evil")
		}))
		_, err := x.apply(folder, cty.NilVal, map[string]cty.Value{"url": s(srv.URL + "/d/")})
		srv.Close()
		if err == nil {
			t.Errorf("%s: stored", link)
		}
	}
	if fs, _ := os.ReadDir(x.dirs.Files); len(fs) > 0 {
		t.Fatalf("stored: %v", fs)
	}
}

func TestSettings(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	link := filepath.Join(base, "link")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(state, link); err != nil {
		t.Fatal(err)
	}
	d := Dirs{Files: filepath.Join(state, "files"), Spool: filepath.Join(base, "spool"), Protected: []string{state}}
	for _, c := range []struct {
		cfg  map[string]cty.Value
		want string
	}{
		{map[string]cty.Value{"storage": s("ftp")}, "want local"},
		{map[string]cty.Value{"bucket": s("b")}, "does not apply to local"},
		{map[string]cty.Value{"directory": s("rel")}, "absolute"},
		{map[string]cty.Value{"directory": s(state)}, "overlaps"},
		{map[string]cty.Value{"directory": s(base)}, "overlaps"},
		{map[string]cty.Value{"directory": s("/")}, "overlaps"},
		{map[string]cty.Value{"directory": s(filepath.Join(link, "new"))}, "overlaps"},
		{map[string]cty.Value{"storage": s("s3")}, "needs a bucket"},
		{map[string]cty.Value{"storage": s("s3"), "bucket": s("b"), "access_key_id": s("a")}, "together"},
		{map[string]cty.Value{"storage": s("azure"), "bucket": s("b")}, "account_name"},
		{map[string]cty.Value{"storage": s("azure"), "bucket": s("b"), "account_name": s("a"), "endpoint": s("https://x")}, "account_key or sas_token"},
		{map[string]cty.Value{"storage": s("gcs"), "bucket": s("b"), "credentials_json": s(`{"type":"external_account"}`)}, "service account"},
	} {
		p := New(d)
		_, err := p.Configure(context.Background(), object(p.schema.Provider.Block, c.cfg))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.cfg, err, c.want)
		}
	}
}

// With detect_changes every plan compares the website's file with the
// stored one by hash.
func TestDetectChanges(t *testing.T) {
	x := open(t, nil)
	ctx := context.Background()
	pages := map[string]string{"/f": "one"}
	srv := site(t, pages)
	b := x.p.schema.Resources[download].Block
	cfg := map[string]cty.Value{"url": s(srv.URL + "/f"), "detect_changes": cty.True}
	plan := func(st cty.Value, vals map[string]cty.Value) (tfplugin.PlanResult, error) {
		return x.p.Plan(ctx, download, st, object(b, vals), nil)
	}
	st := x.must(download, cty.NilVal, cfg)
	if provkit.Str(st, "sha256") != sum("one") || !st.GetAttr("previous_sha256").IsNull() {
		t.Fatalf("created: %#v", st)
	}
	if pl, err := plan(st, cfg); err != nil || !pl.Planned.RawEquals(st) || len(pl.Diagnostics) > 0 {
		t.Fatalf("unchanged file: %#v %v", pl, err)
	}

	pages["/f"] = "two"
	// Not looked for unless asked.
	quiet := map[string]cty.Value{"url": cfg["url"]}
	if pl, err := plan(st, quiet); err != nil || !pl.Planned.GetAttr("id").IsKnown() {
		t.Fatalf("without detect_changes: %#v %v", pl, err)
	}
	pl, err := plan(st, cfg)
	if err != nil || provkit.Str(pl.Planned, "sha256") != sum("two") || !strings.Contains(pl.Diagnostics.String(), sum("one")+" is now "+sum("two")) {
		t.Fatalf("changed file: %#v %v", pl, err)
	}
	content(t, provkit.Str(st, "path"), "one") // a plan only looks
	if pl.Planned.GetAttr("path").IsKnown() {
		t.Fatal("steps that read the file would read it before it changes")
	}

	// What the plan saw is what is stored, or nothing.
	pages["/f"] = "three"
	_, err = x.p.Apply(ctx, download, st, pl.Planned, cty.NilVal, nil)
	x.refused(err, "has sha256")
	content(t, provkit.Str(st, "path"), "one")
	st = x.must(download, st, cfg)
	content(t, provkit.Str(st, "path"), "three")
	if provkit.Str(st, "sha256") != sum("three") || provkit.Str(st, "previous_sha256") != sum("one") {
		t.Fatalf("updated: %#v", st)
	}

	// A pinned hash is not moved.
	pages["/f"] = "four"
	_, err = plan(st, map[string]cty.Value{"url": cfg["url"], "detect_changes": cty.True, "sha256": s(sum("three"))})
	x.refused(err, "changed on the website")

	// A website that is down fails the check, but not a destroy.
	delete(pages, "/f")
	_, err = plan(st, cfg)
	x.refused(err, "check for changes")
	if x.read(download, st).IsNull() {
		t.Fatal("stored file forgotten")
	}
	x.must(download, st, nil)
}

// State written before an attribute was added still loads.
func TestOlderState(t *testing.T) {
	x := open(t, nil)
	res, err := x.p.Upgrade(context.Background(), download, 0, []byte(`{"url":"http://x/f","name":"f","sha256":"ab"}`))
	if err != nil || !res.State.GetAttr("previous_sha256").IsNull() || provkit.Str(res.State, "name") != "f" {
		t.Fatalf("%#v %v", res.State, err)
	}
}
