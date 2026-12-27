package dataprovider

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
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
	base string // holds mcpd's state directory and others
	dirs Dirs
	ps   map[string]*Provider
}

func setup(t *testing.T) *tester {
	base := t.TempDir()
	x := &tester{T: t, base: base, ps: map[string]*Provider{}, dirs: Dirs{Files: filepath.Join(base, "state", "files"), Protected: []string{filepath.Join(base, "state")}}}
	for _, n := range Names {
		x.ps[n] = New(n, x.dirs)
		if _, err := x.ps[n].Configure(context.Background(), cty.NilVal); err != nil {
			t.Fatal(err)
		}
	}
	return x
}

func (t *tester) of(typ string) *Provider { n, _, _ := strings.Cut(typ, "_"); return t.ps[n] }

// apply plans and applies as the engine does, checking that the result
// agrees with what was planned.
func (t *tester) apply(typ string, prior cty.Value, vals map[string]cty.Value) (cty.Value, error) {
	t.Helper()
	ctx, p := context.Background(), t.of(typ)
	b := p.schema.Resources[typ].Block
	if prior == cty.NilVal {
		prior = cty.NullVal(b.ImpliedType())
	}
	cfg := cty.NullVal(b.ImpliedType())
	if vals != nil {
		cfg = object(b, vals)
		if ds, _ := p.Validate(ctx, tfplugin.ValidateResource, typ, cfg); ds.Err() != nil {
			return cty.NilVal, ds.Err()
		}
	}
	pl, err := p.Plan(ctx, typ, prior, cfg, nil)
	if err != nil {
		return cty.NilVal, err
	}
	res, err := p.Apply(ctx, typ, prior, pl.Planned, cfg, nil)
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
	if left, _ := filepath.Glob(filepath.Join(p.dir, ".making-*")); len(left) > 0 {
		t.Fatalf("not cleaned: %v", left)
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

func (t *tester) fails(want, typ string, prior cty.Value, vals map[string]cty.Value) {
	t.Helper()
	_, err := t.apply(typ, prior, vals)
	t.refused(err, want)
}

func (t *tester) refused(err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func (t *tester) read(typ string, st cty.Value) cty.Value {
	t.Helper()
	res, err := t.of(typ).Read(context.Background(), typ, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.State
}

func (t *tester) data(typ string, vals map[string]cty.Value) (cty.Value, error) {
	p := t.of(typ)
	res, err := p.ReadData(context.Background(), typ, object(p.schema.DataSources[typ].Block, vals))
	return res.State, err
}

func s(v string) cty.Value { return cty.StringVal(v) }

func list(v ...string) cty.Value {
	out := make([]cty.Value, len(v))
	for i, x := range v {
		out[i] = s(x)
	}
	return cty.ListVal(out)
}

// file writes a source and returns the attributes that name it.
func (t *tester) file(name string, content []byte, more map[string]cty.Value) map[string]cty.Value {
	t.Helper()
	f := filepath.Join(t.dirs.Files, filepath.FromSlash(name))
	if filepath.IsAbs(name) {
		f = name
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, content, 0o644); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(content)
	out := map[string]cty.Value{"source": s(f), "source_sha256": s(hex.EncodeToString(h[:]))}
	for k, v := range more {
		out[k] = v
	}
	return out
}

func (t *tester) content(st cty.Value, want string) {
	t.Helper()
	if b, err := os.ReadFile(provkit.Str(st, "path")); err != nil || string(b) != want {
		t.Fatalf("stored %q %v, want %q", b, err, want)
	}
}

func after(st cty.Value, columns string, more map[string]cty.Value) map[string]cty.Value {
	out := map[string]cty.Value{"source": st.GetAttr("path"), "source_sha256": st.GetAttr("sha256"), "columns": st.GetAttr(columns)}
	for k, v := range more {
		out[k] = v
	}
	return out
}

func gz(content string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte(content))
	_ = w.Close()
	return b.Bytes()
}

func TestSchemas(t *testing.T) {
	for _, n := range Names {
		sch := Schema(n)
		if len(sch.Resources) == 0 {
			t.Fatalf("%s has no resources", n)
		}
		for typ := range sch.Resources {
			if !strings.HasPrefix(typ, n+"_") {
				t.Errorf("%s has %s", n, typ)
			}
		}
	}
}

// What every resource that makes a file does, seen on unpack_file.
func TestLifecycle(t *testing.T) {
	x := setup(t)
	const typ = "unpack_file"
	src := x.file("raw/day1/orders.csv.gz", gz("one"), nil)
	st := x.must(typ, cty.NilVal, src)
	if provkit.Str(st, "name") != "raw/day1/orders.csv" {
		t.Fatalf("name %s", provkit.Str(st, "name"))
	}
	x.content(st, "one")
	if again := x.must(typ, st, src); !again.RawEquals(st) {
		t.Fatalf("not a no-op: %#v", again)
	}

	// New content: everything after it has to wait for the new path.
	src = x.file("raw/day1/orders.csv.gz", gz("two"), nil)
	pl, err := x.of(typ).Plan(context.Background(), typ, st, object(x.of(typ).schema.Resources[typ].Block, src), nil)
	if err != nil || len(pl.RequiresReplace) > 0 || pl.Planned.GetAttr("path").IsKnown() || pl.Planned.GetAttr("sha256").IsKnown() {
		t.Fatalf("plan: %#v %v", pl, err)
	}
	st = x.must(typ, st, src)
	x.content(st, "two")

	// The hash is of the file read, or nothing changes.
	x.fails("has sha256", typ, st, map[string]cty.Value{"source": src["source"], "source_sha256": s(strings.Repeat("0", 64))})
	x.fails("64 lowercase hex", typ, st, map[string]cty.Value{"source": src["source"], "source_sha256": s("x")})
	x.content(st, "two")

	// Another name replaces it; a file of someone else's stays.
	mine := x.file("mine.txt", []byte("mine"), nil)
	src["name"] = s("mine.txt")
	x.fails("already exists", typ, cty.NilVal, src)
	delete(src, "name")
	if b, _ := os.ReadFile(provkit.Str(cty.ObjectVal(mine), "source")); string(b) != "mine" {
		t.Fatal("overwrote a file it did not make")
	}
	for _, bad := range []string{"../x", "/x", "a/../b", ""} {
		src["name"] = s(bad)
		x.fails("name", typ, cty.NilVal, src)
	}
	delete(src, "name")

	// Changed or lost outside mcpd.
	if err := os.WriteFile(provkit.Str(st, "path"), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st = x.read(typ, st); provkit.IsTrue(st, "intact") {
		t.Fatal("edit not noticed")
	}
	st = x.must(typ, st, src)
	x.content(st, "two")
	x.must(typ, st, nil)
	if !x.read(typ, st).IsNull() {
		t.Fatal("still there after destroy")
	}
	if _, err := os.Stat(provkit.Str(cty.ObjectVal(src), "source")); err != nil {
		t.Fatalf("destroy took the source: %v", err)
	}
}

// Agents choose these paths: none may reach mcpd's database or key.
func TestOwnFilesRefused(t *testing.T) {
	x := setup(t)
	key := x.file(filepath.Join(x.base, "state", "secret.key"), gz("key"), map[string]cty.Value{"name": s("k")})
	x.fails("is mcpd's own", "unpack_file", cty.NilVal, key)
	link := filepath.Join(x.base, "link")
	if err := os.Symlink(filepath.Join(x.base, "state"), link); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(x.base, "state", "secret.key"), filepath.Join(link, "secret.key"), filepath.Join(x.dirs.Files, "..", "secret.key")} {
		if err := os.MkdirAll(x.dirs.Files, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := x.data("sqlite_query", map[string]cty.Value{"database": s(f), "sql": s("SELECT 1")})
		x.refused(err, "is mcpd's own")
		_, err = x.data("csv_preview", map[string]cty.Value{"source": s(f)})
		x.refused(err, "is mcpd's own")
	}
	// Its database may be a file anywhere, even among the downloads.
	own := filepath.Join(x.dirs.Files, "mcpd.db")
	x.file("mcpd.db", nil, nil)
	x.ps[SQLite].dirs.Protected = append(x.dirs.Protected, own)
	_, qerr := x.data("sqlite_query", map[string]cty.Value{"database": s(own), "sql": s("SELECT 1")})
	x.refused(qerr, "is mcpd's own")
	x.fails("is mcpd's own", "sqlite_table", cty.NilVal, x.file("r.jsonl", []byte("{\"a\":1}\n"), map[string]cty.Value{"database": s("mcpd.db"), "table": s("t"), "columns": columnsVal([]column{{"a", typeInteger}})}))
	// Nor may output go there, through a setting or a symlink.
	p := New(SQLite, x.dirs)
	_, err := p.Configure(context.Background(), object(p.schema.Provider.Block, map[string]cty.Value{"directory": s(filepath.Join(link, "x"))}))
	x.refused(err, "overlaps mcpd's own directory")
	if err := os.Symlink(filepath.Join(x.base, "state"), filepath.Join(x.dirs.Files, "up")); err != nil {
		t.Fatal(err)
	}
	rec := x.file("r.jsonl", []byte("{\"a\":1}\n"), map[string]cty.Value{"database": s("up/mcpd.db"), "table": s("t"), "columns": columnsVal([]column{{"a", typeInteger}})})
	x.fails("leads out of", "sqlite_table", cty.NilVal, rec)
	src := x.file("a.gz", gz("x"), map[string]cty.Value{"name": s("up/planted")})
	if _, err := x.apply("unpack_file", cty.NilVal, src); err == nil {
		t.Fatal("wrote through a symlink")
	}
}

func TestUnpackFile(t *testing.T) {
	x := setup(t)
	whole := gz("some content")
	x.fails("unexpected EOF", "unpack_file", cty.NilVal, x.file("cut.gz", whole[:len(whole)-6], nil))
	x.fails("not a gzip or bzip2", "unpack_file", cty.NilVal, x.file("plain.gz", []byte("plain"), nil))
	x.fails("raise max_size", "unpack_file", cty.NilVal, x.file("bomb.gz", gz(strings.Repeat("0", 5000)), map[string]cty.Value{"max_size": cty.NumberIntVal(4999)}))
	x.must("unpack_file", cty.NilVal, x.file("fits.gz", gz(strings.Repeat("0", 5000)), map[string]cty.Value{"max_size": cty.NumberIntVal(5000)}))
	bz, err := base64.StdEncoding.DecodeString("QlpoOTFBWSZTWRkxZT0AAACBAAJEoAAhmmgzTQczi7kinChIDJiynoA=")
	if err != nil {
		t.Fatal(err)
	}
	x.content(x.must("unpack_file", cty.NilVal, x.file("h.bz2", bz, nil)), "hello")
	for in, want := range map[string]string{"a.csv.gz": "a.csv", "a.tar.gz": "a", "d/a.TGZ": "d/a", "a.zip": "a", "a": "a.out", ".gz": ".gz.out", "d/.gz": "d/.gz.out"} {
		if got := stripExt(in); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}

type entry struct {
	name, body string
	typ        byte
}

func tarOf(t *tester, es ...entry) []byte {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, e := range es {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o644, Size: int64(len(e.body))}
		if e.typ == tar.TypeSymlink {
			h.Linkname, h.Size = e.body, 0
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			_, _ = w.Write([]byte(e.body))
		}
	}
	_ = w.Close()
	return b.Bytes()
}

func zipOf(t *tester, es ...entry) []byte {
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, e := range es {
		f, err := w.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte(e.body))
	}
	_ = w.Close()
	return b.Bytes()
}

func TestUnpackArchive(t *testing.T) {
	x := setup(t)
	const typ = "unpack_archive"
	good := []entry{{"./b/two.csv", "2", tar.TypeReg}, {"one.csv", "1", tar.TypeReg}}
	for name, body := range map[string][]byte{"t.tar": tarOf(x, good...), "g.tar.gz": gz(string(tarOf(x, good...))), "z.zip": zipOf(x, entry{"b/two.csv", "2", 0}, entry{"one.csv", "1", 0})} {
		st := x.must(typ, cty.NilVal, x.file(name, body, nil))
		fs := st.GetAttr("files").AsValueSlice()
		if len(fs) != 2 || provkit.Str(fs[0], "name") != "b/two.csv" || provkit.Str(fs[1], "name") != "one.csv" {
			t.Fatalf("%s: %#v", name, fs)
		}
		x.content(fs[0], "2")
		// The next version has no two.csv.
		src := x.file(name, tarOf(x, entry{"one.csv", "1b", tar.TypeReg}), nil)
		st = x.must(typ, st, src)
		x.content(st.GetAttr("files").AsValueSlice()[0], "1b")
		if _, err := os.Stat(filepath.Join(provkit.Str(st, "path"), "b")); !os.IsNotExist(err) {
			t.Fatalf("%s: old file left: %v", name, err)
		}
		x.must(typ, st, nil)
		if _, err := os.Stat(provkit.Str(st, "path")); !os.IsNotExist(err) {
			t.Fatalf("%s: folder left: %v", name, err)
		}
	}
	for want, body := range map[string][]byte{
		"want a relative path":   tarOf(x, entry{"../../evil", "x", tar.TypeReg}),
		"twice":                  tarOf(x, entry{"a", "x", tar.TypeReg}, entry{"a", "y", tar.TypeReg}),
		"has no files":           tarOf(x, entry{"l", "/etc/passwd", tar.TypeSymlink}),
		"not a zip or tar":       bytes.Repeat([]byte("nonsense"), 200),
		"raise max_files":        tarOf(x, entry{"1", "", tar.TypeReg}, entry{"2", "", tar.TypeReg}, entry{"3", "", tar.TypeReg}),
		"more than 10 bytes":     zipOf(x, entry{"a", strings.Repeat("0", 6), 0}, entry{"b", strings.Repeat("0", 6), 0}),
		"relative path without ": zipOf(x, entry{"/abs", "x", 0}),
	} {
		x.fails(want, typ, cty.NilVal, x.file("bad", body, map[string]cty.Value{"max_files": cty.NumberIntVal(2), "max_size": cty.NumberIntVal(10)}))
	}
	// A link is skipped, and nothing is written through it.
	st := x.must(typ, cty.NilVal, x.file("l.tar", tarOf(x, entry{"l", x.base, tar.TypeSymlink}, entry{"l/f", "x", tar.TypeReg}), nil))
	if n := st.GetAttr("files").LengthInt(); n != 1 {
		t.Fatalf("%d files", n)
	}
	if _, err := os.Stat(filepath.Join(x.base, "f")); !os.IsNotExist(err) {
		t.Fatal("followed a link in the archive")
	}
}

func TestCSV(t *testing.T) {
	x := setup(t)
	const typ = "csv_records"
	st := x.must(typ, cty.NilVal, x.file("d/a.csv", []byte("\xef\xbb\xbfid,zip,price,note,\n1,007,1.50,\"a, \"\"b\"\"\n<c>\",x\n-2,123,,,\n"), nil))
	if got := provkit.Str(st, "name"); got != "d/a.jsonl" {
		t.Fatal(got)
	}
	x.content(st, `{"id":1,"zip":"007","price":1.50,"note":"a, \"b\"\n<c>","column_5":"x"}`+"\n"+`{"id":-2,"zip":"123","price":null,"note":"","column_5":""}`+"\n")
	want := columnsVal([]column{{"id", typeInteger}, {"zip", typeText}, {"price", typeReal}, {"note", typeText}, {"column_5", typeText}})
	if !st.GetAttr("columns").RawEquals(want) {
		t.Fatalf("columns: %#v", st.GetAttr("columns"))
	}

	st = x.must(typ, cty.NilVal, x.file("t.tsv", []byte("1\ta,b\n2\tc\n"), map[string]cty.Value{"header": cty.False, "types": cty.MapVal(map[string]cty.Value{"column_1": s("real")})}))
	x.content(st, "{\"column_1\":1,\"column_2\":\"a,b\"}\n{\"column_1\":2,\"column_2\":\"c\"}\n")
	st = x.must(typ, cty.NilVal, x.file("s.csv", []byte("a;b\n1;2\n"), map[string]cty.Value{"delimiter": s(";")}))
	x.content(st, "{\"a\":1,\"b\":2}\n")
	st = x.must(typ, cty.NilVal, x.file("empty.csv", []byte("a,b\n"), nil))
	x.content(st, "")

	types := func(v string) map[string]cty.Value {
		return map[string]cty.Value{"types": cty.MapVal(map[string]cty.Value{"a": s(v)})}
	}
	x.fails("line 3: a: \"x\" is not of type integer", typ, cty.NilVal, x.file("e1.csv", []byte("a\n1\nx\n"), types("integer")))
	x.fails("not of type real", typ, cty.NilVal, x.file("e2.csv", []byte("a\nNaN\n"), types("real")))
	x.fails("want integer, real or text", typ, cty.NilVal, x.file("e3.csv", []byte("a\n1\n"), types("date")))
	x.fails("there is no column \"a\"", typ, cty.NilVal, x.file("e4.csv", []byte("b\n1\n"), types("text")))
	x.fails("line 3", typ, cty.NilVal, x.file("e5.csv", []byte("a,b\n1,2\n3\n"), nil))
	x.fails("two columns", typ, cty.NilVal, x.file("e6.csv", []byte("a,a\n1,2\n"), nil))
	x.fails("not UTF-8", typ, cty.NilVal, x.file("e7.csv", []byte("a\n\xe9\n"), nil))
	x.fails("file is empty", typ, cty.NilVal, x.file("e8.csv", nil, nil))
	x.fails("want one character", typ, cty.NilVal, x.file("e9.csv", []byte("a\n"), map[string]cty.Value{"delimiter": s("ab")}))
}

// A column is a number only if every value survives being one.
func TestGuess(t *testing.T) {
	for in, want := range map[string]string{
		"1,-2,0": typeInteger, "1,,3": typeInteger, "1.5,2": typeReal, "2,1.5": typeReal, "": typeText, ",": typeText,
		"01": typeText, "1e5": typeText, "+1": typeText, "-0": typeText, " 1": typeText, "1,x": typeText, "x,1": typeText, "NaN": typeText,
		"999999999999999999": typeInteger, "9999999999999999999": typeText,
		"12345678901234567,1.5": typeText, "1.5,12345678901234567": typeText, "0.12345678901234567": typeText,
	} {
		var gs []guess
		for _, f := range strings.Split(in, ",") {
			gs = see(gs, []string{f})
		}
		if got := gs[0].typ(); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestPreview(t *testing.T) {
	x := setup(t)
	src := x.file("a.csv", []byte("id,n\n1,a\n2,b\nx,c\n"), nil)["source"]
	st, err := x.data("csv_preview", map[string]cty.Value{"source": src, "limit": cty.NumberIntVal(2)})
	if err != nil || st.GetAttr("records").LengthInt() != 2 || !st.GetAttr("columns").RawEquals(columnsVal([]column{{"id", typeInteger}, {"n", typeText}})) {
		t.Fatalf("%#v %v", st, err)
	}
	_, err = x.data("csv_preview", map[string]cty.Value{"source": src, "limit": cty.NumberIntVal(1001)})
	x.refused(err, "at most 1000")
	if st, err = x.data("csv_preview", map[string]cty.Value{"source": x.file("h.csv", []byte("a\n"), nil)["source"]}); err != nil || st.GetAttr("records").LengthInt() != 0 {
		t.Fatalf("%#v %v", st, err)
	}
}

const orders = "state,qty,price\nNY,1,1.5\nCA,2,0.5\nNY,3,\nCA,4,2.5\n,10,1.0\n"

func TestStats(t *testing.T) {
	x := setup(t)
	recs := x.must("csv_records", cty.NilVal, x.file("o.csv", []byte(orders), nil))
	st := x.must("dataframe_stats", cty.NilVal, after(recs, "columns", nil))
	// Checked against pandas: describe() of the same file.
	x.content(st, `{"column":"state","type":"text","count":5,"nulls":0,"distinct":3,"min":null,"max":null,"mean":null,"stddev":null,"sum":null,"p25":null,"median":null,"p75":null}
{"column":"qty","type":"integer","count":5,"nulls":0,"distinct":5,"min":1,"max":10,"mean":4,"stddev":3.5355339059327378,"sum":20,"p25":2,"median":3,"p75":4}
{"column":"price","type":"real","count":4,"nulls":1,"distinct":4,"min":0.5,"max":2.5,"mean":1.375,"stddev":0.8539125638299665,"sum":5.5,"p25":0.875,"median":1.25,"p75":1.75}
`)
	if m := st.GetAttr("stats").AsValueSlice()[1].GetAttr("mean"); !m.RawEquals(cty.NumberFloatVal(4)) {
		t.Fatalf("mean %#v", m)
	}
	x.fails("raise max_rows", "dataframe_stats", cty.NilVal, after(recs, "columns", map[string]cty.Value{"name": s("n"), "max_rows": cty.NumberIntVal(4)}))
	x.fails("not in columns", "dataframe_stats", cty.NilVal, after(recs, "columns", map[string]cty.Value{"name": s("n"), "columns": columnsVal([]column{{"qty", typeInteger}})}))
	x.fails("not of type integer", "dataframe_stats", cty.NilVal, after(recs, "columns", map[string]cty.Value{"name": s("n"),
		"columns": columnsVal([]column{{"state", typeInteger}, {"qty", typeInteger}, {"price", typeReal}})}))
}

func TestSummary(t *testing.T) {
	x := setup(t)
	recs := x.must("csv_records", cty.NilVal, x.file("o.csv", []byte(orders), nil))
	run := func(vals map[string]cty.Value) (cty.Value, error) {
		vals["name"] = s("out.jsonl")
		return x.apply("dataframe_summary", cty.NilVal, after(recs, "columns", vals))
	}
	for _, c := range []struct {
		vals map[string]cty.Value
		want string
	}{
		{map[string]cty.Value{"group_by": list("state"), "aggregates": list("sum(qty) as total", "count(*)", "mean(price)", "count(price) as priced"), "sort_by": list("-total")},
			`{"state":"","total":10,"count":1,"mean_price":1,"priced":1}` + "\n" + `{"state":"CA","total":6,"count":2,"mean_price":1.5,"priced":2}` + "\n" + `{"state":"NY","total":4,"count":2,"mean_price":1.5,"priced":1}` + "\n"},
		{map[string]cty.Value{"where": list("qty >= 2", "state != "), "sort_by": list("state", "-qty")},
			`{"state":"CA","qty":4,"price":2.5}` + "\n" + `{"state":"CA","qty":2,"price":0.5}` + "\n" + `{"state":"NY","qty":3,"price":null}` + "\n"},
		{map[string]cty.Value{"sort_by": list("-price"), "limit": cty.NumberIntVal(1)}, `{"state":"CA","qty":4,"price":2.5}` + "\n"},
		{map[string]cty.Value{"where": list("price<0"), "aggregates": list("sum(qty)", "median(price)", "stddev(price)", "max(state)", "distinct(state)")},
			`{"sum_qty":null,"median_price":null,"stddev_price":null,"max_state":null,"distinct_state":0}` + "\n"},
		{map[string]cty.Value{"aggregates": list("median(qty)", "min(state) as a", "max(state) as z", "distinct(state)")},
			`{"median_qty":3,"a":"","z":"NY","distinct_state":3}` + "\n"},
	} {
		st, err := run(c.vals)
		if err != nil {
			t.Fatal(err)
		}
		x.content(st, c.want)
		x.must("dataframe_summary", st, nil)
	}
	for want, vals := range map[string]map[string]cty.Value{
		"there is no column \"nope\"": {"where": list("nope = 1")},
		"want COLUMN OPERATOR VALUE":  {"where": list("qty")},
		"is not of type integer":      {"where": list("qty > many")},
		"group_by needs aggregates":   {"group_by": list("state")},
		"sum needs a number column":   {"aggregates": list("sum(state)")},
		"want count, distinct":        {"aggregates": list("mode(qty)")},
		"two result columns":          {"aggregates": list("sum(qty) as a", "min(qty) as a")},
		"sort_by: there is no column": {"aggregates": list("sum(qty)"), "sort_by": list("qty")},
		"want FUNCTION(COLUMN)":       {"aggregates": list("qty")},
		"only count takes *":          {"aggregates": list("sum(*)")},
	} {
		_, err := run(vals)
		x.refused(err, want)
	}
	big := x.file("big.jsonl", []byte("{\"n\":9223372036854775807}\n{\"n\":1}\n"), map[string]cty.Value{"columns": columnsVal([]column{{"n", typeInteger}}), "aggregates": list("sum(n)")})
	x.fails("too large", "dataframe_summary", cty.NilVal, big)
}

func TestSQLite(t *testing.T) {
	x := setup(t)
	const typ = "sqlite_table"
	recs := x.must("csv_records", cty.NilVal, x.file("o.csv", []byte(orders), nil))
	in := after(recs, "columns", map[string]cty.Value{"database": s("wh/sales.db"), "table": s("orders")})
	st := x.must(typ, cty.NilVal, in)
	query := func(sql string, args ...string) (cty.Value, error) {
		vals := map[string]cty.Value{"database": st.GetAttr("path"), "sql": s(sql)}
		if len(args) > 0 {
			vals["args"] = list(args...)
		}
		return x.data("sqlite_query", vals)
	}
	answer := func(want, sql string, args ...string) {
		t.Helper()
		if q, err := query(sql, args...); err != nil || provkit.Str(q, "json") != want {
			t.Fatalf("%s: %s %v, want %s", sql, provkit.Str(q, "json"), err, want)
		}
	}
	answer(`[{"state":"CA","n":6,"p":3},`+"\n"+`{"state":"NY","n":4,"p":1.5}]`, "SELECT state, sum(qty) AS n, sum(price) AS p FROM orders WHERE state <> ? GROUP BY 1 ORDER BY 1;", "")
	answer(`[{"qty":3,"price":null}]`, "SELECT qty, price FROM orders WHERE qty = ? -- three; not two\n", "3")
	answer(`[]`, "SELECT * FROM orders WHERE 0")
	answer(`[{"a;b":"x;y"}]`, `SELECT 'x;y' AS "a;b" /* ; */ ;`)
	answer(`[{"t":"integer"}]`, "SELECT typeof(qty) AS t FROM orders LIMIT 1")

	// It reads, and only this database.
	other := filepath.Join(x.base, "other.db")
	for q, want := range map[string]string{
		"SELECT 1; ATTACH '" + other + "' AS o":     "more than one statement",
		"SELECT ''';'; ATTACH '" + other + "' AS o": "more than one statement",
		"/* a */ ATTACH '" + other + "' AS o":       "want a SELECT",
		"DROP TABLE orders":                         "want a SELECT",
		"WITH a AS (SELECT 1) DELETE FROM orders":   "readonly",
		"":                      "sql is empty",
		"; SELECT 1":            "more than one statement",
		"SELECT 1 AS a, 2 AS a": "two result columns",
		"SELECT * FROM nope":    "no such table",
		"WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r) SELECT n FROM r": "more than 1000 rows",
		"SELECT hex(zeroblob(700000)) AS h":                                             "is over",
	} {
		_, err := query(q)
		x.refused(err, want)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatal("a query made a file")
	}

	// Another table in the same file, loaded from a summary.
	sum := x.must("dataframe_summary", cty.NilVal, after(recs, "columns", map[string]cty.Value{"group_by": list("state"), "aggregates": list("sum(qty) as total")}))
	st2 := x.must(typ, cty.NilVal, after(sum, "result_columns", map[string]cty.Value{"database": s("wh/sales.db"), "table": s("by_state"), "primary_key": list("state")}))
	answer(`[{"total":6,"n":2}]`, "SELECT total, count(*) AS n FROM by_state JOIN orders USING (state) WHERE state = 'CA'")

	// A load that fails leaves the old records.
	dup := x.file("dup.jsonl", []byte("{\"state\":\"CA\",\"total\":1}\n{\"state\":\"CA\",\"total\":2}\n"), map[string]cty.Value{"columns": st2.GetAttr("columns"), "database": s("wh/sales.db"), "table": s("by_state"), "primary_key": list("state")})
	x.fails("UNIQUE constraint", typ, st2, dup)
	answer(`[{"n":3}]`, "SELECT count(*) AS n FROM by_state")
	x.fails("already has a table", typ, cty.NilVal, in)
	in["table"] = s("ORDERS")
	x.fails("already has a table", typ, cty.NilVal, in)
	in["table"] = s("sqlite_x")
	x.fails("does not start with", typ, cty.NilVal, in)
	in["table"] = s(`odd "name"; DROP TABLE orders`)
	odd := x.must(typ, cty.NilVal, in)
	x.must(typ, odd, nil)
	answer(`[{"n":5}]`, "SELECT count(*) AS n FROM orders")

	// Records removed outside mcpd are noticed and loaded again.
	db, err := sql.Open("sqlite", provkit.Str(st, "path"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM orders WHERE qty = 1"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if st = x.read(typ, st); provkit.IsTrue(st, "intact") {
		t.Fatal("lost record not noticed")
	}
	in["table"] = s("orders")
	st = x.must(typ, st, in)
	answer(`[{"n":5}]`, "SELECT count(*) AS n FROM orders")

	// The file goes with its last table, not before.
	x.must(typ, st2, nil)
	if !x.read(typ, st2).IsNull() || x.read(typ, st).IsNull() {
		t.Fatal("dropped the wrong table")
	}
	x.must(typ, st, nil)
	if _, err := os.Stat(filepath.Join(x.dirs.Files, "wh")); !os.IsNotExist(err) {
		t.Fatalf("database left: %v", err)
	}
	// Neither does a failed first load leave one.
	x.fails("UNIQUE constraint", typ, cty.NilVal, dup)
	if _, err := os.Stat(filepath.Join(x.dirs.Files, "wh")); !os.IsNotExist(err) {
		t.Fatalf("database left: %v", err)
	}
}

// Tables of one database load in parallel without running into its lock.
func TestSQLiteParallel(t *testing.T) {
	x := setup(t)
	rec := x.file("r.jsonl", []byte(strings.Repeat("{\"a\":1}\n", 2000)), map[string]cty.Value{"database": s("p.db"), "columns": columnsVal([]column{{"a", typeInteger}})})
	p := x.of("sqlite_table")
	b := p.schema.Resources["sqlite_table"].Block
	errs := make(chan error, 8)
	for i := range 8 {
		vals := map[string]cty.Value{"table": s(string(rune('a' + i)))}
		for k, v := range rec {
			vals[k] = v
		}
		go func() {
			cfg, none := object(b, vals), cty.NullVal(b.ImpliedType())
			pl, err := p.Plan(context.Background(), "sqlite_table", none, cfg, nil)
			if err == nil {
				_, err = p.Apply(context.Background(), "sqlite_table", none, pl.Planned, cfg, nil)
			}
			errs <- err
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func FuzzOneQuery(f *testing.F) {
	for _, q := range []string{"SELECT 1", "SELECT ';'; --", "WITH a AS (SELECT 1) SELECT * FROM a;", "SELECT 1; SELECT 2", "SELECT [;] /*"} {
		f.Add(q)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		f.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	f.Cleanup(func() { db.Close() })
	f.Fuzz(func(t *testing.T, q string) {
		if oneQuery(q) != nil {
			return
		}
		// Whatever it accepts, a second statement after it is refused:
		// either as one, or because it is inside a string or comment that
		// SQLite does not see as ended either.
		if two := q + "\n;ATTACH ':memory:' AS sneaky"; oneQuery(two) == nil {
			_, _ = db.Exec(two)
			var n int
			if err := db.QueryRow("SELECT count(*) FROM pragma_database_list WHERE name = 'sneaky'").Scan(&n); err != nil || n > 0 {
				t.Fatalf("%q ran a second statement (%v)", two, err)
			}
		}
	})
}
