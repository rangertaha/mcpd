// Package fileprovider is mcpd's built-in "file" provider: files and
// folders downloaded from websites and stored where later steps can use
// them.
//
//   - resource file_download: one file from a URL.
//   - resource file_folder: every file linked below a URL.
//   - data file_content: reads a stored file.
//   - data file_list: lists stored files.
//
// The provider configuration says where files are stored: a directory on
// this machine (the default), or an S3, Google Cloud Storage or Azure Blob
// bucket.
package fileprovider

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zclconf/go-cty/cty"
	"gocloud.dev/blob"
	"golang.org/x/net/http/httpguts"

	"github.com/rangertaha/mcpd/internal/provkit"
	"github.com/rangertaha/mcpd/internal/tfplugin"
)

// Name is the provider's name; resource types start with "file_".
const Name = "file"

const (
	download = "file_download"
	folder   = "file_folder"

	maxContent = 1 << 20 // largest file file_content returns
	maxList    = 10000   // most files file_list returns
)

// Dirs are the directories the provider works with.
type Dirs struct {
	Files     string   // local storage unless configured
	Spool     string   // downloads in progress
	Protected []string // never usable as local storage
}

// Provider is the built-in file provider.
type Provider struct {
	dirs   Dirs
	schema *tfplugin.ProviderSchema
	st     *stored
}

// New returns the provider; Configure opens its storage.
func New(d Dirs) *Provider { return &Provider{dirs: d, schema: Schema()} }

var fileType = cty.Object(map[string]cty.Type{"name": cty.String, "url": cty.String, "location": cty.String,
	"path": cty.String, "size": cty.Number, "sha256": cty.String})

var entryType = cty.Object(map[string]cty.Type{"name": cty.String, "location": cty.String, "path": cty.String, "size": cty.Number})

func resourceAttrs(more map[string]*tfplugin.Attribute) map[string]*tfplugin.Attribute {
	m := map[string]*tfplugin.Attribute{
		"headers":         provkit.Attr(cty.Map(cty.String), "sensitive", "Request headers, such as Authorization. Sent only to the site in url, not to others it redirects to."),
		"triggers":        provkit.Attr(cty.Map(cty.String), "optional", "Any change downloads again."),
		"max_size":        provkit.Attr(cty.Number, "optional", "Most bytes to download in all (default 5 GiB)."),
		"timeout":         provkit.Attr(cty.String, "optional", "Time limit, such as 10m (default 1h)."),
		"keep_on_destroy": provkit.Attr(cty.Bool, "optional", "Leave what was stored in place when the resource is destroyed."),
		"id":              provkit.Attr(cty.String, "computed", "Same as location."),
		"storage":         provkit.Attr(cty.String, "computed", "The storage it is in."),
		"location":        provkit.Attr(cty.String, "computed", "URL in the storage: file://, s3://, gs:// or https://."),
		"path":            provkit.Attr(cty.String, "computed", "Path on this machine, with local storage."),
		"size":            provkit.Attr(cty.Number, "computed", "Size in bytes."),
		"intact":          provkit.Attr(cty.Bool, "computed", "False when a stored file is missing or its size changed; the next apply downloads again."),
	}
	for k, a := range more {
		m[k] = a
	}
	return m
}

// Schema returns the provider schema.
func Schema() *tfplugin.ProviderSchema {
	return &tfplugin.ProviderSchema{
		Provider: &tfplugin.Schema{Block: &tfplugin.Block{Description: "Where downloads are stored.", Attributes: map[string]*tfplugin.Attribute{
			"storage":           provkit.Attr(cty.String, "optional", "local (default), s3, gcs or azure."),
			"directory":         provkit.Attr(cty.String, "optional", "local: absolute path of the directory (default: files in mcpd's state directory)."),
			"bucket":            provkit.Attr(cty.String, "optional", "s3, gcs: the bucket. azure: the container. It must exist."),
			"prefix":            provkit.Attr(cty.String, "optional", "Folder in the bucket to store under."),
			"region":            provkit.Attr(cty.String, "optional", "s3: region (default: the AWS configuration's)."),
			"endpoint":          provkit.Attr(cty.String, "optional", "s3: URL of an S3-compatible server, such as MinIO. azure: URL of the blob service."),
			"access_key_id":     provkit.Attr(cty.String, "optional", "s3: access key (default: the AWS credentials of the machine)."),
			"secret_access_key": provkit.Attr(cty.String, "sensitive", "s3: secret key."),
			"session_token":     provkit.Attr(cty.String, "sensitive", "s3: session token of temporary credentials."),
			"credentials_json":  provkit.Attr(cty.String, "sensitive", "gcs: service account key (default: the Google credentials of the machine)."),
			"account_name":      provkit.Attr(cty.String, "optional", "azure: storage account."),
			"account_key":       provkit.Attr(cty.String, "sensitive", "azure: account key (default: the Azure identity of the machine)."),
			"sas_token":         provkit.Attr(cty.String, "sensitive", "azure: SAS token, instead of account_key."),
		}}},
		Resources: map[string]*tfplugin.Schema{
			download: {Block: &tfplugin.Block{Description: "A file downloaded from a website and stored. A change on the website is noticed only with detect_changes.", Attributes: resourceAttrs(map[string]*tfplugin.Attribute{
				"url":             provkit.Attr(cty.String, "required", "http or https address of the file."),
				"name":            provkit.Attr(cty.String, "optional+computed", "Name to store it under, folders allowed (default: the last part of url)."),
				"sha256":          provkit.Attr(cty.String, "optional+computed", "SHA-256 of the file. When given, a download that differs is refused."),
				"detect_changes":  provkit.Attr(cty.Bool, "optional", "On every plan, download the file at url and compare its SHA-256 with the stored one; when they differ, the apply stores the new file."),
				"previous_sha256": provkit.Attr(cty.String, "computed", "SHA-256 of the content before the last change, if it has changed."),
				"content_type":    provkit.Attr(cty.String, "computed", "Content type the website gave."),
			})}},
			folder: {Block: &tfplugin.Block{Description: "A folder downloaded from a website: every file linked below a URL, such as a directory listing. A change on the website alone is not noticed.", Attributes: resourceAttrs(map[string]*tfplugin.Attribute{
				"url":           provkit.Attr(cty.String, "required", "http or https address of the folder. Only links below it are followed."),
				"name":          provkit.Attr(cty.String, "optional+computed", "Folder to store under (default: the last part of url, or its host)."),
				"include":       provkit.Attr(cty.List(cty.String), "optional", "Store only files matching one of these patterns, such as *.csv or 2026/*.csv."),
				"exclude":       provkit.Attr(cty.List(cty.String), "optional", "Skip files matching one of these patterns."),
				"depth":         provkit.Attr(cty.Number, "optional", "How many links deep to follow (default 5)."),
				"max_files":     provkit.Attr(cty.Number, "optional", "Fail when there are more files than this (default 1000)."),
				"save_listings": provkit.Attr(cty.Bool, "optional", "Also store the pages of folders, as index.html."),
				"files":         provkit.Attr(cty.List(fileType), "computed", "The files stored."),
				"skipped":       provkit.Attr(cty.List(cty.String), "computed", "Links that did not work, with the answer."),
			})}},
		},
		DataSources: map[string]*tfplugin.Schema{
			"file_content": {Block: &tfplugin.Block{Description: "Reads a stored file of up to 1 MiB.", Attributes: map[string]*tfplugin.Attribute{
				"name":           provkit.Attr(cty.String, "required", "Location in the storage, ${resource.NAME.location} of a file_download, or just the name. A plan reads a location only once the download is done."),
				"content":        provkit.Attr(cty.String, "computed", "Content as text, when it is valid UTF-8."),
				"content_base64": provkit.Attr(cty.String, "computed", "Content, base64 encoded."),
				"size":           provkit.Attr(cty.Number, "computed", "Size in bytes."),
			}}},
			"file_list": {Block: &tfplugin.Block{Description: "Lists stored files.", Attributes: map[string]*tfplugin.Attribute{
				"folder": provkit.Attr(cty.String, "optional", "Only files in this folder (default: all)."),
				"files":  provkit.Attr(cty.List(entryType), "computed", "The files."),
			}}},
		},
	}
}

// Schema implements tfplugin.Interface.
func (p *Provider) Schema() *tfplugin.ProviderSchema { return p.schema }

func settingsOf(cfg cty.Value) settings {
	s := settings{storage: storageLocal}
	if cfg == cty.NilVal || cfg.IsNull() {
		return s
	}
	for k, dst := range map[string]*string{
		"directory": &s.directory, "bucket": &s.bucket, "prefix": &s.prefix, "region": &s.region, "endpoint": &s.endpoint,
		"access_key_id": &s.accessKeyID, "secret_access_key": &s.secretAccessKey, "session_token": &s.sessionToken,
		"credentials_json": &s.credentialsJSON, "account_name": &s.accountName, "account_key": &s.accountKey, "sas_token": &s.sasToken,
	} {
		*dst = provkit.Str(cfg, k)
	}
	if v := provkit.Str(cfg, "storage"); v != "" {
		s.storage = v
	}
	return s
}

// Configure opens the storage downloads go to.
func (p *Provider) Configure(ctx context.Context, cfg cty.Value) (tfplugin.Diagnostics, error) {
	s := settingsOf(cfg)
	if err := s.validate(); err != nil {
		return nil, err
	}
	st, err := s.open(ctx, p.dirs.Files, p.dirs.Protected)
	if err != nil {
		return nil, fmt.Errorf("%s storage: %w", s.storage, err)
	}
	p.Close()
	p.st = st
	return nil, nil
}

// Close releases the storage.
func (p *Provider) Close() {
	if p.st != nil {
		_ = p.st.b.Close()
		p.st = nil
	}
}

// defaultName is the name a resource stores under unless given one.
func defaultName(typ string, u *url.URL) (string, error) {
	name := path.Base(u.Path)
	if typ == folder {
		if name == "/" || name == "." {
			name = strings.ReplaceAll(u.Host, ":", "_")
		}
	} else if strings.HasSuffix(u.Path, "/") || u.Path == "" {
		return "", errors.New("url does not end in a file name; give a name")
	}
	return name, provkit.CheckName(name)
}

// request is a resource's configuration, checked.
type request struct {
	url     *url.URL
	name    string
	sha256  string
	headers map[string]string
	maxSize int64
	timeout time.Duration
	crawl   crawl
}

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func requestOf(typ string, cfg cty.Value) (r request, err error) {
	if r.url, err = parseURL(provkit.Str(cfg, "url")); err != nil {
		return r, err
	}
	if typ == folder {
		if r.url.RawQuery != "" {
			return r, errors.New("url: a folder's address has no query")
		}
		if !strings.HasSuffix(r.url.Path, "/") {
			r.url = r.url.JoinPath("/")
		}
	}
	if r.name = provkit.Str(cfg, "name"); r.name == "" {
		r.name, err = defaultName(typ, r.url)
	} else {
		err = provkit.CheckName(r.name)
	}
	if err != nil {
		return r, err
	}
	if h := cfg.GetAttr("headers"); !h.IsNull() && h.IsWhollyKnown() {
		r.headers = map[string]string{}
		for k, v := range h.AsValueMap() {
			if v.IsNull() {
				continue
			}
			if !httpguts.ValidHeaderFieldName(k) || !httpguts.ValidHeaderFieldValue(v.AsString()) {
				return r, fmt.Errorf("headers: %q is not a valid header", k)
			}
			r.headers[k] = v.AsString()
		}
	}
	if r.maxSize, err = provkit.Number(cfg, "max_size", defaultMaxSize); err != nil {
		return r, err
	}
	r.timeout = defaultTimeout
	if t := provkit.Str(cfg, "timeout"); t != "" {
		if r.timeout, err = time.ParseDuration(t); err != nil || r.timeout <= 0 {
			return r, fmt.Errorf("timeout %q: want a duration such as 10m", t)
		}
	}
	if typ == download {
		if r.sha256 = provkit.Str(cfg, "sha256"); r.sha256 != "" && !sha256RE.MatchString(r.sha256) {
			return r, errors.New("sha256: want 64 lowercase hex digits")
		}
		return r, nil
	}
	depth, err := provkit.Number(cfg, "depth", defaultDepth)
	if err != nil {
		return r, err
	}
	files, err := provkit.Number(cfg, "max_files", defaultMaxFiles)
	if err != nil {
		return r, err
	}
	r.crawl = crawl{include: provkit.Strs(cfg, "include"), exclude: provkit.Strs(cfg, "exclude"), depth: int(depth), maxFiles: int(files), listings: provkit.IsTrue(cfg, "save_listings")}
	for _, pat := range append(append([]string(nil), r.crawl.include...), r.crawl.exclude...) {
		if _, err := path.Match(pat, ""); err != nil {
			return r, fmt.Errorf("pattern %q: %w", pat, err)
		}
	}
	return r, nil
}

// Validate checks settings the schema cannot express.
func (p *Provider) Validate(_ context.Context, what, typ string, cfg cty.Value) (tfplugin.Diagnostics, error) {
	if cfg.IsNull() || !cfg.IsWhollyKnown() {
		return nil, nil
	}
	var err error
	switch what {
	case tfplugin.ValidateProvider:
		err = settingsOf(cfg).validate()
	case tfplugin.ValidateResource:
		if _, ok := p.schema.Resources[typ]; ok {
			_, err = requestOf(typ, cfg)
		}
	}
	if err != nil {
		return tfplugin.Diagnostics{{Error: true, Summary: err.Error()}}, nil
	}
	return nil, nil
}

func (p *Provider) block(typ string) (*tfplugin.Block, error) {
	s, ok := p.schema.Resources[typ]
	if !ok {
		return nil, fmt.Errorf("provider file has no resource type %q", typ)
	}
	if p.st == nil {
		return nil, errors.New("provider file is not configured")
	}
	return s.Block, nil
}

// inputs are the attributes that decide what is downloaded; changing
// another one only changes the record.
var inputs = map[string][]string{
	download: {"url", "triggers"},
	folder:   {"url", "triggers", "include", "exclude", "depth", "save_listings"},
}

// Plan plans a change. Moving to another storage replaces the resource;
// anything else that changes the files updates them in place.
func (p *Provider) Plan(ctx context.Context, typ string, prior, config cty.Value, _ []byte) (tfplugin.PlanResult, error) {
	b, err := p.block(typ)
	if err != nil {
		return tfplugin.PlanResult{}, err
	}
	if config.IsNull() {
		return tfplugin.PlanResult{Planned: cty.NullVal(b.ImpliedType())}, nil
	}
	name := config.GetAttr("name")
	if name.IsNull() {
		name = cty.UnknownVal(cty.String)
		if config.GetAttr("url").IsKnown() {
			r, err := requestOf(typ, config)
			if err != nil {
				return tfplugin.PlanResult{}, err
			}
			name = cty.StringVal(r.name)
		}
	}
	again := prior.IsNull()
	if !again {
		again = !provkit.IsTrue(prior, "intact") || !prior.GetAttr("name").RawEquals(name) || provkit.Str(prior, "storage") != p.st.base
		for _, k := range inputs[typ] {
			again = again || !prior.GetAttr(k).RawEquals(config.GetAttr(k))
		}
		if typ == download {
			sum := config.GetAttr("sha256")
			again = again || !sum.IsNull() && !sum.RawEquals(prior.GetAttr("sha256"))
		}
	}
	var diags tfplugin.Diagnostics
	found := "" // hash of a changed file on the website
	if !again && typ == download && provkit.IsTrue(config, "detect_changes") {
		// Here and not in Read, so a website that is down does not get in
		// the way of destroying what was stored.
		if found, err = p.changed(ctx, config, provkit.Str(prior, "sha256")); err != nil {
			return tfplugin.PlanResult{}, err
		}
		if found != "" {
			again = true
			diags = tfplugin.Diagnostics{{Summary: fmt.Sprintf("the file changed on the website: sha256 %s is now %s", provkit.Str(prior, "sha256"), found)}}
		}
	}
	vals := map[string]cty.Value{}
	for k, a := range b.Attributes {
		switch {
		case !a.Computed || a.Optional && !config.GetAttr(k).IsNull():
		case again:
			vals[k] = cty.UnknownVal(a.Type)
		default:
			vals[k] = prior.GetAttr(k)
		}
	}
	vals["name"], vals["storage"] = name, cty.StringVal(p.st.base)
	if found != "" {
		vals["sha256"] = cty.StringVal(found) // apply stores this version or fails
	}
	res := tfplugin.PlanResult{Planned: provkit.Set(config, vals), Diagnostics: diags}
	if !prior.IsNull() && provkit.Str(prior, "storage") != p.st.base {
		res.RequiresReplace = [][]string{{"storage"}}
	}
	return res, nil
}

// changed downloads the file config names and returns its hash if it is
// not stored, the hash of the file mcpd has.
func (p *Provider) changed(ctx context.Context, config cty.Value, stored string) (string, error) {
	r, err := requestOf(download, config)
	if err != nil {
		return "", err
	}
	spool, err := p.spool()
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(spool)
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	f := newFetcher(r.url, spool, r.headers, r.maxSize)
	defer f.client.CloseIdleConnections()
	got, _, err := f.get(ctx, r.url)
	if err != nil {
		return "", fmt.Errorf("check for changes: %w", err)
	}
	if got.sha256 == stored {
		return "", nil
	}
	if r.sha256 != "" {
		return "", fmt.Errorf("the file changed on the website: %s has sha256 %s, not %s", got.url, got.sha256, r.sha256)
	}
	return got.sha256, nil
}

// spool makes a directory for one download.
func (p *Provider) spool() (string, error) {
	if err := os.MkdirAll(p.dirs.Spool, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(p.dirs.Spool, "download-*")
}

// namesIn returns what state v has stored, with sizes.
func namesIn(typ string, v cty.Value) map[string]int64 {
	out := map[string]int64{}
	if v.IsNull() {
		return out
	}
	if typ == download {
		n, _ := v.GetAttr("size").AsBigFloat().Int64()
		out[provkit.Str(v, "name")] = n
		return out
	}
	for _, f := range v.GetAttr("files").AsValueSlice() {
		n, _ := f.GetAttr("size").AsBigFloat().Int64()
		out[provkit.Str(v, "name")+"/"+provkit.Str(f, "name")] = n
	}
	return out
}

func keys(m map[string]int64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Apply downloads, or deletes what was downloaded.
func (p *Provider) Apply(ctx context.Context, typ string, prior, planned, _ cty.Value, _ []byte) (tfplugin.StateResult, error) {
	b, err := p.block(typ)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	if planned.IsNull() {
		res := tfplugin.StateResult{State: cty.NullVal(b.ImpliedType())}
		if prior.IsNull() || provkit.IsTrue(prior, "keep_on_destroy") {
			return res, nil
		}
		if provkit.Str(prior, "storage") != p.st.base {
			res.Diagnostics = tfplugin.Diagnostics{{Summary: fmt.Sprintf("%s is not in the storage configured now (%s), so it was left in place", provkit.Str(prior, "location"), p.st.base)}}
			return res, nil
		}
		if err := p.st.remove(ctx, keys(namesIn(typ, prior))); err != nil {
			return tfplugin.StateResult{State: prior}, err
		}
		return res, nil
	}
	if !prior.IsNull() && planned.GetAttr("id").IsKnown() {
		return tfplugin.StateResult{State: planned}, nil // only the record changes
	}
	r, err := requestOf(typ, planned)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	spool, err := p.spool()
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	defer os.RemoveAll(spool)
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	// Everything is downloaded and checked before the storage is touched.
	f := newFetcher(r.url, spool, r.headers, r.maxSize)
	defer f.client.CloseIdleConnections()
	var files []fetched
	var skipped []string
	if typ == download {
		got, _, err := f.get(ctx, r.url)
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		if r.sha256 != "" && got.sha256 != r.sha256 {
			return tfplugin.StateResult{}, fmt.Errorf("%s has sha256 %s, not %s", got.url, got.sha256, r.sha256)
		}
		got.name = r.name
		files = []fetched{got}
	} else {
		if files, skipped, err = r.crawl.run(ctx, f, r.url); err != nil {
			return tfplugin.StateResult{}, err
		}
		if len(files) == 0 {
			return tfplugin.StateResult{}, fmt.Errorf("found no files to store below %s", shown(r.url))
		}
	}

	var size int64
	list := make([]cty.Value, len(files))
	for i := range files {
		x := &files[i]
		size += x.size
		if typ == folder {
			rel := x.name
			x.name = r.name + "/" + rel
			list[i] = cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal(rel), "url": cty.StringVal(x.url), "location": cty.StringVal(p.st.location(x.name)),
				"path": provkit.OrNull(p.st.localPath(x.name)), "size": cty.NumberIntVal(x.size), "sha256": cty.StringVal(x.sha256)})
		}
	}
	old := namesIn(typ, prior)
	if err := p.store(ctx, files, old); err != nil {
		if len(old) == 0 {
			return tfplugin.StateResult{}, err
		}
		// Some old files may be overwritten: have the next apply redo it.
		return tfplugin.StateResult{State: provkit.Set(prior, map[string]cty.Value{"intact": cty.False})}, err
	}
	var diags tfplugin.Diagnostics
	for _, x := range files {
		delete(old, x.name)
	}
	if err := p.st.remove(ctx, keys(old)); err != nil {
		diags = append(diags, tfplugin.Diagnostic{Summary: "files that are no longer part of this resource are still stored: " + err.Error()})
	}

	loc := p.st.location(r.name)
	vals := map[string]cty.Value{"id": cty.StringVal(loc), "location": cty.StringVal(loc), "path": provkit.OrNull(p.st.localPath(r.name)),
		"name": cty.StringVal(r.name), "storage": cty.StringVal(p.st.base), "size": cty.NumberIntVal(size), "intact": cty.True}
	if typ == download {
		vals["sha256"], vals["content_type"] = cty.StringVal(files[0].sha256), provkit.OrNull(files[0].contentType)
		vals["previous_sha256"] = cty.NullVal(cty.String)
		if !prior.IsNull() {
			vals["previous_sha256"] = prior.GetAttr("previous_sha256")
			if was := prior.GetAttr("sha256"); !was.RawEquals(vals["sha256"]) {
				vals["previous_sha256"] = was
			}
		}
	} else {
		sk := make([]cty.Value, len(skipped))
		for i, s := range skipped {
			sk[i] = cty.StringVal(s)
		}
		vals["files"], vals["skipped"] = provkit.ListOf(fileType, list), provkit.ListOf(cty.String, sk)
		if len(skipped) > 0 {
			diags = append(diags, tfplugin.Diagnostic{Summary: fmt.Sprintf("%d links did not work and were skipped, the first: %s", len(skipped), skipped[0])})
		}
	}
	return tfplugin.StateResult{State: provkit.Set(planned, vals), Diagnostics: diags}, nil
}

// store puts files in the storage, replacing only names in old. When it
// fails, new files it already stored are removed again.
func (p *Provider) store(ctx context.Context, files []fetched, old map[string]int64) error {
	for _, x := range files {
		if _, ours := old[x.name]; ours {
			continue
		}
		there, err := p.st.b.Exists(ctx, x.name)
		if err != nil {
			return fmt.Errorf("%s: %w", p.st.location(x.name), err)
		}
		if there {
			return p.st.taken(x.name)
		}
	}
	var added []string
	for _, x := range files {
		_, ours := old[x.name]
		if err := p.st.put(ctx, x.name, x.tmp, x.contentType, !ours); err != nil {
			err = fmt.Errorf("store %s: %w", p.st.location(x.name), err)
			return errors.Join(err, p.st.remove(context.WithoutCancel(ctx), added))
		}
		if !ours {
			added = append(added, x.name)
		}
	}
	return nil
}

// Read checks that what was stored is still there. It does not contact
// the website.
func (p *Provider) Read(ctx context.Context, typ string, current cty.Value, private []byte) (tfplugin.StateResult, error) {
	b, err := p.block(typ)
	if err != nil {
		return tfplugin.StateResult{}, err
	}
	same := tfplugin.StateResult{State: current, Private: private}
	if current.IsNull() || provkit.Str(current, "storage") != p.st.base {
		return same, nil
	}
	want := namesIn(typ, current)
	have := map[string]int64{}
	if typ == download {
		at, err := p.st.b.Attributes(ctx, provkit.Str(current, "name"))
		if err != nil && !notFound(err) {
			return tfplugin.StateResult{}, err
		}
		if err == nil {
			have[provkit.Str(current, "name")] = at.Size
		}
	} else {
		err := p.list(ctx, provkit.Str(current, "name")+"/", func(o *blob.ListObject) error {
			if _, ours := want[o.Key]; ours {
				have[o.Key] = o.Size
			}
			return nil
		})
		if err != nil {
			return tfplugin.StateResult{}, err
		}
	}
	if len(have) == 0 {
		// Drop it from state only if the storage itself still answers.
		if ok, err := p.st.b.IsAccessible(ctx); err != nil || !ok {
			return tfplugin.StateResult{}, errors.Join(fmt.Errorf("%s is not accessible, so what is stored there is unknown", p.st.base), err)
		}
		return tfplugin.StateResult{State: cty.NullVal(b.ImpliedType())}, nil
	}
	for n, size := range want {
		if got, ok := have[n]; !ok || got != size {
			same.State = provkit.Set(current, map[string]cty.Value{"intact": cty.False})
		}
	}
	return same, nil
}

func (p *Provider) list(ctx context.Context, prefix string, fn func(*blob.ListObject) error) error {
	it := p.st.b.List(&blob.ListOptions{Prefix: prefix})
	for {
		o, err := it.Next(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err == nil {
			err = fn(o)
		}
		if err != nil {
			return err
		}
	}
}

// ReadData reads or lists stored files.
func (p *Provider) ReadData(ctx context.Context, typ string, cfg cty.Value) (tfplugin.StateResult, error) {
	if p.st == nil {
		return tfplugin.StateResult{}, errors.New("provider file is not configured")
	}
	switch typ {
	case "file_content":
		name := provkit.Str(cfg, "name")
		if rest, ok := strings.CutPrefix(name, p.st.base); ok {
			if n, err := url.PathUnescape(rest); err == nil {
				name = n
			}
		}
		if err := provkit.CheckName(name); err != nil {
			return tfplugin.StateResult{}, err
		}
		rd, err := p.st.b.NewReader(ctx, name, nil)
		if err != nil {
			return tfplugin.StateResult{}, fmt.Errorf("%s: %w", p.st.location(name), err)
		}
		defer rd.Close()
		if rd.Size() > maxContent {
			return tfplugin.StateResult{}, fmt.Errorf("%s has %d bytes; file_content reads up to %d", p.st.location(name), rd.Size(), maxContent)
		}
		c, err := io.ReadAll(io.LimitReader(rd, maxContent))
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		text := cty.NullVal(cty.String)
		if utf8.Valid(c) {
			text = cty.StringVal(string(c))
		}
		return tfplugin.StateResult{State: provkit.Set(cfg, map[string]cty.Value{"content": text,
			"content_base64": cty.StringVal(base64.StdEncoding.EncodeToString(c)), "size": cty.NumberIntVal(int64(len(c)))})}, nil
	case "file_list":
		prefix := strings.TrimSuffix(provkit.Str(cfg, "folder"), "/")
		if prefix != "" {
			if err := provkit.CheckName(prefix); err != nil {
				return tfplugin.StateResult{}, err
			}
			prefix += "/"
		}
		var out []cty.Value
		err := p.list(ctx, prefix, func(o *blob.ListObject) error {
			if len(out) == maxList {
				return fmt.Errorf("more than %d files; give a folder", maxList)
			}
			out = append(out, cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal(o.Key), "location": cty.StringVal(p.st.location(o.Key)),
				"path": provkit.OrNull(p.st.localPath(o.Key)), "size": cty.NumberIntVal(o.Size)}))
			return nil
		})
		if err != nil {
			return tfplugin.StateResult{}, err
		}
		return tfplugin.StateResult{State: provkit.Set(cfg, map[string]cty.Value{"files": provkit.ListOf(entryType, out)})}, nil
	}
	return tfplugin.StateResult{}, fmt.Errorf("provider file has no data source %q", typ)
}

// Upgrade decodes stored state.
func (p *Provider) Upgrade(_ context.Context, typ string, _ int64, stateJSON []byte) (tfplugin.StateResult, error) {
	s, ok := p.schema.Resources[typ]
	if !ok {
		return tfplugin.StateResult{}, fmt.Errorf("provider file has no resource type %q", typ)
	}
	v, err := tfplugin.ValueFromState(s.Block, stateJSON)
	return tfplugin.StateResult{State: v}, err
}

var _ tfplugin.Interface = (*Provider)(nil)
