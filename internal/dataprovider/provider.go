// Package dataprovider has mcpd's built-in providers for data pipelines.
// Each step reads a file on this machine and makes something from it:
//
//   - unpack: files out of compressed files and archives.
//   - csv: records out of CSV and TSV files.
//   - dataframe: statistics and summaries of records.
//   - sqlite: tables loaded from records, and queries.
//
// Records travel between steps as a file of JSON lines plus the list of
// its columns. Every step takes the SHA-256 of its source, so a change at
// the start of a pipeline shows in the plan of every step after it.
package dataprovider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/provkit"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Provider names; resource types start with them. The archive provider is
// not called archive, which would hide hashicorp/archive.
const (
	Unpack    = "unpack"
	CSV       = "csv"
	Dataframe = "dataframe"
	SQLite    = "sqlite"
)

// Names lists the providers of this package.
var Names = []string{Unpack, CSV, Dataframe, SQLite}

// Dirs are the directories the providers work with.
type Dirs struct {
	Files     string   // where output goes unless configured
	Protected []string // mcpd's own files and directories: neither read nor written, but for Files
}

// Provider is one of the built-in data providers.
type Provider struct {
	name   string
	dirs   Dirs
	schema *tfplugin.ProviderSchema
	kinds  map[string]kind
	data   map[string]func(*Provider, context.Context, cty.Value) (map[string]cty.Value, error)
	dir    string // output directory, once configured
}

// kind is how one resource type is built.
type kind struct {
	schema *tfplugin.Block
	place  []string // attributes that say where it goes: changing one replaces it
	record []string // attributes that change nothing that is stored
	ext    func(source string) string
	check  func(cfg cty.Value) error
	build  func(p *Provider, ctx context.Context, prior, cfg cty.Value) (map[string]cty.Value, tfplugin.Diagnostics, error)
	remove func(p *Provider, ctx context.Context, prior cty.Value) error
	// read returns whether it is still there, and unchanged.
	read func(p *Provider, ctx context.Context, cur cty.Value) (there, intact bool, err error)
}

// New returns provider name.
func New(name string, d Dirs) *Provider {
	p := &Provider{name: name, dirs: d, kinds: map[string]kind{}}
	var data map[string]*tfplugin.Schema
	switch name {
	case Unpack:
		p.kinds = unpackKinds()
	case CSV:
		p.kinds, data = csvKinds(), csvData()
		p.data = map[string]func(*Provider, context.Context, cty.Value) (map[string]cty.Value, error){"csv_preview": (*Provider).preview}
	case Dataframe:
		p.kinds = dataframeKinds()
	case SQLite:
		p.kinds, data = sqliteKinds(), sqliteData()
		p.data = map[string]func(*Provider, context.Context, cty.Value) (map[string]cty.Value, error){"sqlite_query": (*Provider).query}
	}
	p.schema = &tfplugin.ProviderSchema{
		Provider: &tfplugin.Schema{Block: &tfplugin.Block{Description: "Where output is stored.", Attributes: map[string]*tfplugin.Attribute{
			"directory": provkit.Attr(cty.String, "optional", "Absolute path of the directory output goes to (default: files in mcpd's state directory, where the file provider stores downloads)."),
		}}},
		Resources: map[string]*tfplugin.Schema{}, DataSources: data,
	}
	for typ, k := range p.kinds {
		p.schema.Resources[typ] = &tfplugin.Schema{Block: k.schema}
	}
	return p
}

// Schema returns the schema of provider name.
func Schema(name string) *tfplugin.ProviderSchema { return New(name, Dirs{}).schema }

// Schema implements tfplugin.Interface.
func (p *Provider) Schema() *tfplugin.ProviderSchema { return p.schema }

// attrs adds the attributes every resource has.
func attrs(more map[string]*tfplugin.Attribute) map[string]*tfplugin.Attribute {
	m := map[string]*tfplugin.Attribute{
		"source":        provkit.Attr(cty.String, "required", "Absolute path of the file to read: ${resource.NAME.path} of the step before."),
		"source_sha256": provkit.Attr(cty.String, "required", "SHA-256 of source: ${resource.NAME.sha256} of the step before. A new hash runs this step again; a source that does not match is refused."),
		"id":            provkit.Attr(cty.String, "computed", "Identifies what was stored."),
		"directory":     provkit.Attr(cty.String, "computed", "The directory it is stored in."),
		"path":          provkit.Attr(cty.String, "computed", "Path of what was stored. Unknown in a plan that changes it, so steps that read it wait."),
		"intact":        provkit.Attr(cty.Bool, "computed", "False when what was stored is incomplete or changed since; the next apply makes it again."),
	}
	for k, a := range more {
		m[k] = a
	}
	return m
}

var nameAttr = "Name to store it under, folders allowed (default: next to source, or its base name when source is somewhere else)."

// Configure sets the output directory.
func (p *Provider) Configure(_ context.Context, cfg cty.Value) (tfplugin.Diagnostics, error) {
	dir := p.dirs.Files
	if cfg != cty.NilVal && !cfg.IsNull() && provkit.Str(cfg, "directory") != "" {
		dir = provkit.Str(cfg, "directory")
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("directory %q: want an absolute path", dir)
		}
		if err := provkit.Outside(dir, p.dirs.Protected); err != nil {
			return nil, err
		}
	}
	p.dir = filepath.Clean(dir)
	return nil, nil
}

// Close implements tfplugin.Interface.
func (p *Provider) Close() {}

func (p *Provider) kind(typ string) (kind, error) {
	k, ok := p.kinds[typ]
	if !ok {
		return k, fmt.Errorf("provider %s has no resource type %q", p.name, typ)
	}
	if p.dir == "" {
		return k, fmt.Errorf("provider %s is not configured", p.name)
	}
	return k, nil
}

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (k kind) valid(cfg cty.Value) error {
	if !filepath.IsAbs(provkit.Str(cfg, "source")) {
		return fmt.Errorf("source %q: want an absolute path", provkit.Str(cfg, "source"))
	}
	if !sha256RE.MatchString(provkit.Str(cfg, "source_sha256")) {
		return errors.New("source_sha256: want 64 lowercase hex digits")
	}
	if _, ok := k.schema.Attributes["name"]; ok {
		if n := cfg.GetAttr("name"); !n.IsNull() {
			if err := provkit.CheckName(n.AsString()); err != nil {
				return err
			}
		}
	}
	if k.check != nil {
		return k.check(cfg)
	}
	return nil
}

// Validate checks settings the schema cannot express.
func (p *Provider) Validate(_ context.Context, what, typ string, cfg cty.Value) (tfplugin.Diagnostics, error) {
	k, ok := p.kinds[typ]
	if what != tfplugin.ValidateResource || !ok || cfg.IsNull() || !cfg.IsWhollyKnown() {
		return nil, nil
	}
	if err := k.valid(cfg); err != nil {
		return tfplugin.Diagnostics{{Error: true, Summary: err.Error()}}, nil
	}
	return nil, nil
}

// defaultName is where output of source goes unless named: the same
// folder when source is in the output directory.
func (p *Provider) defaultName(k kind, source string) (string, error) {
	if source == "" {
		return "", errors.New("source is empty")
	}
	name := filepath.Base(source)
	if rel, err := filepath.Rel(p.dir, filepath.Clean(source)); err == nil && filepath.IsLocal(rel) {
		name = filepath.ToSlash(rel)
	}
	name = k.ext(name)
	return name, provkit.CheckName(name)
}

// swapExt is name with ext in place of its extension.
func swapExt(name, ext string) string {
	return strings.TrimSuffix(name, path.Ext(name)) + ext
}

// Plan plans a change. Another place replaces the resource; anything else
// makes it again in place.
func (p *Provider) Plan(_ context.Context, typ string, prior, config cty.Value, _ []byte) (tfplugin.PlanResult, error) {
	k, err := p.kind(typ)
	if err != nil {
		return tfplugin.PlanResult{}, err
	}
	if config.IsNull() {
		return tfplugin.PlanResult{Planned: cty.NullVal(k.schema.ImpliedType())}, nil
	}
	want := map[string]cty.Value{"directory": cty.StringVal(p.dir)}
	if k.ext != nil {
		want["name"] = config.GetAttr("name")
		if want["name"].IsNull() {
			want["name"] = cty.UnknownVal(cty.String)
			if src := config.GetAttr("source"); src.IsKnown() {
				n, err := p.defaultName(k, src.AsString())
				if err != nil {
					return tfplugin.PlanResult{}, err
				}
				want["name"] = cty.StringVal(n)
			}
		}
	}
	res := tfplugin.PlanResult{}
	again := prior.IsNull() || !provkit.IsTrue(prior, "intact")
	if !prior.IsNull() {
		for _, a := range append([]string{"directory"}, k.place...) {
			w, ok := want[a]
			if !ok {
				w = config.GetAttr(a)
			}
			if w.IsKnown() && !w.RawEquals(prior.GetAttr(a)) {
				res.RequiresReplace, again = append(res.RequiresReplace, []string{a}), true
			}
		}
		skip := map[string]bool{}
		for _, a := range append(append([]string{}, k.record...), k.place...) {
			skip[a] = true
		}
		for a, sch := range k.schema.Attributes {
			if !sch.Computed && !skip[a] && !config.GetAttr(a).RawEquals(prior.GetAttr(a)) {
				again = true
			}
		}
	}
	for a, sch := range k.schema.Attributes {
		if _, ok := want[a]; ok || !sch.Computed {
			continue
		}
		if want[a] = cty.UnknownVal(sch.Type); !again {
			want[a] = prior.GetAttr(a)
		}
	}
	res.Planned = provkit.Set(config, want)
	return res, nil
}

// Apply makes the output, or removes it.
func (p *Provider) Apply(ctx context.Context, typ string, prior, planned, _ cty.Value, _ []byte) (tfplugin.StateResult, error) {
	k, err := p.kind(typ)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	if planned.IsNull() {
		res := tfplugin.StateResult{State: cty.NullVal(k.schema.ImpliedType())}
		if prior.IsNull() {
			return res, nil
		}
		if d := provkit.Str(prior, "directory"); d != p.dir {
			res.Diagnostics = tfplugin.Diagnostics{{Summary: fmt.Sprintf("%s is not in the directory configured now (%s), so it was left in place", provkit.Str(prior, "path"), p.dir)}}
			return res, nil
		}
		if err := k.remove(p, ctx, prior); err != nil {
			return tfplugin.StateResult{State: prior}, err
		}
		return res, nil
	}
	if !prior.IsNull() && planned.GetAttr("id").IsKnown() {
		return tfplugin.StateResult{State: planned}, nil // only the record changes
	}
	if err := k.valid(planned); err != nil {
		return tfplugin.StateResult{}, err
	}
	if err := os.MkdirAll(p.dir, 0o750); err != nil {
		return tfplugin.StateResult{}, err
	}
	vals, diags, err := k.build(p, ctx, prior, planned)
	if err != nil {
		var part partialError
		if errors.As(err, &part) && !prior.IsNull() {
			return tfplugin.StateResult{State: provkit.Set(prior, map[string]cty.Value{"intact": cty.False})}, err
		}
		return tfplugin.StateResult{}, err
	}
	vals["intact"] = cty.True
	return tfplugin.StateResult{State: provkit.Set(planned, vals), Diagnostics: diags}, nil
}

// partialError is a failure after some of the old output was replaced.
type partialError struct{ error }

func (e partialError) Unwrap() error { return e.error }

// Read checks that what was stored is still there.
func (p *Provider) Read(ctx context.Context, typ string, current cty.Value, private []byte) (tfplugin.StateResult, error) {
	k, err := p.kind(typ)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	same := tfplugin.StateResult{State: current, Private: private}
	if current.IsNull() || provkit.Str(current, "directory") != p.dir {
		return same, nil
	}
	there, intact, err := k.read(p, ctx, current)
	switch {
	case err != nil:
		return tfplugin.StateResult{}, err
	case !there:
		return tfplugin.StateResult{State: cty.NullVal(k.schema.ImpliedType())}, nil
	case !intact:
		same.State = provkit.Set(current, map[string]cty.Value{"intact": cty.False})
	}
	return same, nil
}

// ReadData reads a data source.
func (p *Provider) ReadData(ctx context.Context, typ string, cfg cty.Value) (tfplugin.StateResult, error) {
	read, ok := p.data[typ]
	if !ok {
		return tfplugin.StateResult{}, fmt.Errorf("provider %s has no data source %q", p.name, typ)
	}
	vals, err := read(p, ctx, cfg)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	return tfplugin.StateResult{State: provkit.Set(cfg, vals)}, nil
}

// Upgrade decodes stored state.
func (p *Provider) Upgrade(_ context.Context, typ string, _ int64, stateJSON []byte) (tfplugin.StateResult, error) {
	k, ok := p.kinds[typ]
	if !ok {
		return tfplugin.StateResult{}, fmt.Errorf("provider %s has no resource type %q", p.name, typ)
	}
	v, err := tfplugin.ValueFromState(k.schema, stateJSON)
	return tfplugin.StateResult{State: v}, err
}

// readable refuses files of mcpd's own, such as its database and secret
// key. It returns the path with symlinks followed.
func (p *Provider) readable(file string) (string, error) {
	if !filepath.IsAbs(file) {
		return "", fmt.Errorf("%q: want an absolute path", file)
	}
	real, err := filepath.EvalSymlinks(file)
	if err != nil {
		return "", err
	}
	files := provkit.Resolved(p.dirs.Files)
	for _, d := range p.dirs.Protected {
		own := provkit.Resolved(d)
		if provkit.Within(real, own) && !(provkit.Within(files, own) && provkit.Within(real, files)) {
			return "", fmt.Errorf("%s is mcpd's own, in %s", file, d)
		}
	}
	return real, nil
}

// open opens a file to read.
func (p *Provider) open(file string) (*os.File, error) {
	real, err := p.readable(file)
	if err != nil {
		return nil, err
	}
	// Before opening: opening a named pipe would wait for a writer.
	if st, err := os.Stat(real); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", file)
	}
	return os.Open(real)
}

// source opens the source of cfg and checks its hash.
func (p *Provider) source(ctx context.Context, cfg cty.Value) (*os.File, error) {
	name := provkit.Str(cfg, "source")
	f, err := p.open(name)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	h := sha256.New()
	_, err = io.Copy(h, reader{ctx, f})
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if got := hex.EncodeToString(h.Sum(nil)); err == nil && got != provkit.Str(cfg, "source_sha256") {
		err = fmt.Errorf("source: %s has sha256 %s, not %s", name, got, provkit.Str(cfg, "source_sha256"))
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// reader stops reading when its context is done.
type reader struct {
	ctx context.Context
	r   io.Reader
}

func (r reader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

// made is a finished file waiting in the staging folder.
type made struct {
	name   string // under the output directory, slash-separated
	tmp    string // in the staging folder
	size   int64
	sha256 string
}

// stage holds output until all of it is ready. Everything goes through
// os.Root, so no name or symlink leads out of the output directory.
type stage struct {
	root  *os.Root
	dir   string
	files []made
}

func (p *Provider) stage() (*stage, error) {
	root, err := os.OpenRoot(p.dir)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(p.dir, ".making-*")
	if err != nil {
		root.Close()
		return nil, err
	}
	return &stage{root: root, dir: filepath.Base(dir)}, nil
}

func (s *stage) close() {
	_ = s.root.RemoveAll(s.dir)
	s.root.Close()
}

// add writes one file, to be stored as name, with what write puts in it.
func (s *stage) add(name string, write func(io.Writer) error) error {
	tmp := path.Join(s.dir, fmt.Sprint(len(s.files)))
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}
	h := sha256.New()
	n := &counter{}
	err = errors.Join(write(io.MultiWriter(f, h, n)), f.Close())
	if err != nil {
		return err
	}
	s.files = append(s.files, made{name: name, tmp: tmp, size: n.n, sha256: hex.EncodeToString(h.Sum(nil))})
	return nil
}

type counter struct{ n int64 }

func (c *counter) Write(b []byte) (int, error) { c.n += int64(len(b)); return len(b), nil }

// commit moves the files in place. It replaces only files in old, and
// deletes the ones of old that are no longer made.
func (s *stage) commit(old map[string]int64) error {
	for _, f := range s.files {
		if _, ours := old[f.name]; ours {
			continue
		}
		if _, err := s.root.Lstat(f.name); err == nil {
			return fmt.Errorf("%s already exists and this resource did not put it there; choose another name or remove it", filepath.Join(s.root.Name(), f.name))
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	var added []string
	left := map[string]bool{}
	for n := range old {
		left[n] = true
	}
	for _, f := range s.files {
		err := s.root.MkdirAll(path.Dir(f.name), 0o750)
		if err == nil {
			err = s.root.Rename(f.tmp, f.name)
		}
		if err != nil {
			err = errors.Join(err, removeFiles(s.root, added))
			if len(old) > 0 {
				return partialError{err}
			}
			return err
		}
		if _, ours := old[f.name]; !ours {
			added = append(added, f.name)
		}
		delete(left, f.name)
	}
	gone := make([]string, 0, len(left))
	for n := range left {
		gone = append(gone, n)
	}
	if err := removeFiles(s.root, gone); err != nil {
		return partialError{err}
	}
	return nil
}

// removeFiles deletes names and the folders that leaves empty.
func removeFiles(root *os.Root, names []string) error {
	var errs []error
	for _, n := range names {
		if err := root.Remove(n); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		for d := path.Dir(n); d != "."; d = path.Dir(d) {
			if root.Remove(d) != nil {
				break // not empty
			}
		}
	}
	return errors.Join(errs...)
}

// stored returns the files in state v with their sizes.
func stored(v cty.Value) map[string]int64 {
	out := map[string]int64{}
	if v.IsNull() {
		return out
	}
	put := func(name string, size cty.Value) {
		n, _ := size.AsBigFloat().Int64()
		out[name] = n
	}
	if !v.Type().HasAttribute("files") {
		put(provkit.Str(v, "name"), v.GetAttr("size"))
		return out
	}
	for _, f := range v.GetAttr("files").AsValueSlice() {
		put(provkit.Str(v, "name")+"/"+provkit.Str(f, "name"), f.GetAttr("size"))
	}
	return out
}

func removeStored(p *Provider, _ context.Context, prior cty.Value) error {
	root, err := os.OpenRoot(p.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer root.Close()
	names := make([]string, 0)
	for n := range stored(prior) {
		names = append(names, n)
	}
	sort.Strings(names)
	return removeFiles(root, names)
}

func readStored(p *Provider, _ context.Context, cur cty.Value) (there, intact bool, err error) {
	root, err := os.OpenRoot(p.dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	} else if err != nil {
		return false, false, err
	}
	defer root.Close()
	intact = true
	for n, size := range stored(cur) {
		st, err := root.Lstat(n)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, false, err
		}
		if err == nil {
			there = true
		}
		if err != nil || !st.Mode().IsRegular() || st.Size() != size {
			intact = false
		}
	}
	return there, intact, nil
}

// fileKind is a kind that makes one file, called name.
func fileKind(b *tfplugin.Block, ext func(string) string, check func(cty.Value) error,
	write func(ctx context.Context, src *os.File, cfg cty.Value, w io.Writer) (map[string]cty.Value, tfplugin.Diagnostics, error)) kind {
	b.Attributes = attrs(b.Attributes)
	b.Attributes["name"] = provkit.Attr(cty.String, "optional+computed", nameAttr)
	b.Attributes["size"] = provkit.Attr(cty.Number, "computed", "Size in bytes.")
	b.Attributes["sha256"] = provkit.Attr(cty.String, "computed", "SHA-256 of the file, for the source_sha256 of the next step.")
	return kind{schema: b, place: []string{"name"}, ext: ext, check: check, remove: removeStored, read: readStored,
		build: func(p *Provider, ctx context.Context, prior, cfg cty.Value) (map[string]cty.Value, tfplugin.Diagnostics, error) {
			src, err := p.source(ctx, cfg)
			if err != nil {
				return nil, nil, err
			}
			defer src.Close()
			st, err := p.stage()
			if err != nil {
				return nil, nil, err
			}
			defer st.close()
			name := provkit.Str(cfg, "name")
			var vals map[string]cty.Value
			var diags tfplugin.Diagnostics
			if err := st.add(name, func(w io.Writer) (err error) { vals, diags, err = write(ctx, src, cfg, w); return err }); err != nil {
				return nil, nil, err
			}
			if err := st.commit(stored(prior)); err != nil {
				return nil, nil, err
			}
			if vals == nil {
				vals = map[string]cty.Value{}
			}
			file := cty.StringVal(filepath.Join(p.dir, filepath.FromSlash(name)))
			vals["id"], vals["path"] = file, file
			vals["size"], vals["sha256"] = cty.NumberIntVal(st.files[0].size), cty.StringVal(st.files[0].sha256)
			return vals, diags, nil
		}}
}

var _ tfplugin.Interface = (*Provider)(nil)
