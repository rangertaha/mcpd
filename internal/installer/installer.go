package installer

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"time"

	"github.com/rangertaha/mcpd/internal/store"
)

// Installer downloads and unpacks plugins into Dir.
type Installer struct {
	Dir         string // plugins directory
	Cache       string // download cache directory
	GitHubAPI   string // default https://api.github.com
	GitHubToken string
	HTTP        *http.Client
	OS, Arch    string // default: this machine
	// Insecure allows installing when a release publishes no checksums.
	Insecure bool
}

// Result describes an installed plugin binary.
type Result struct {
	Kind    string
	Name    string
	Version string
	Path    string
	Source  string
	SHA256  string
}

func (in *Installer) client() *http.Client {
	if in.HTTP != nil {
		return in.HTTP
	}
	return &http.Client{Timeout: 10 * time.Minute}
}

func (in *Installer) platform() (string, string) {
	o, a := in.OS, in.Arch
	if o == "" {
		o = goruntime.GOOS
	}
	if a == "" {
		a = goruntime.GOARCH
	}
	return o, a
}

// Install installs src as plugin name of kind (empty: guessed).
func (in *Installer) Install(ctx context.Context, src Source, kind, name string) (*Result, error) {
	if kind == "" {
		kind = src.GuessKind()
	}
	if name == "" {
		name = src.GuessName()
	}
	if !nameOK(name) {
		return nil, fmt.Errorf("plugin name %q: use letters, digits, '_' and '-'", name)
	}
	switch src.Kind {
	case FromLocal:
		return in.installLocal(src, kind, name)
	case FromRegistry:
		return in.installRegistry(ctx, src, kind, name)
	default:
		res, err := in.installGitHub(ctx, src, kind, name)
		if errors.Is(err, errNoAsset) && kind == store.KindTerraform && strings.HasPrefix(src.Repo, "terraform-provider-") {
			// HashiCorp-style providers publish binaries only to the registry.
			reg := Source{Kind: FromRegistry, Host: "registry.terraform.io", Owner: src.Owner,
				Repo: strings.TrimPrefix(src.Repo, "terraform-provider-"), Version: strings.TrimPrefix(src.Version, "v")}
			return in.installRegistry(ctx, reg, kind, name)
		}
		return res, err
	}
}

func nameOK(n string) bool {
	if n == "" || len(n) > 64 {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func (in *Installer) installLocal(src Source, kind, name string) (*Result, error) {
	p := src.Path
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		p = filepath.Join(home, p[2:])
	}
	p, err := filepath.Abs(p)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return nil, fmt.Errorf("%s is not an executable file", p)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dst, sum, err := in.place(name, "local", filepath.Base(p), f)
	if err != nil {
		return nil, err
	}
	return &Result{Kind: kind, Name: name, Version: "local", Path: dst, Source: p, SHA256: sum}, nil
}

// place copies an executable into Dir/name/version/file atomically.
func (in *Installer) place(name, version, file string, r io.Reader) (string, string, error) {
	dir := filepath.Join(in.Dir, name, sanitize(version))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	tmp, err := os.CreateTemp(dir, ".install-*")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), r); err != nil {
		tmp.Close()
		return "", "", err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return "", "", err
	}
	if err := tmp.Close(); err != nil {
		return "", "", err
	}
	dst := filepath.Join(dir, sanitize(file))
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return "", "", err
	}
	return dst, hex.EncodeToString(h.Sum(nil)), nil
}

func sanitize(s string) string {
	s = filepath.Base(filepath.Clean("/" + s))
	if s == "/" || s == "." || s == "" {
		return "_"
	}
	return s
}

// Remove deletes every installed version of plugin name.
func (in *Installer) Remove(name string) error {
	if !nameOK(name) {
		return fmt.Errorf("plugin name %q is invalid", name)
	}
	// Only the installed versions go: the .lock file stays, since another
	// process may hold or be waiting on it, and a new file at the same
	// path would not be the lock they hold. Call it holding Lock(name).
	entries, err := os.ReadDir(filepath.Join(in.Dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == ".lock" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(in.Dir, name, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// Prune removes a plugin's installed versions except those in keep.
func (in *Installer) Prune(name string, keep ...string) error {
	entries, err := os.ReadDir(filepath.Join(in.Dir, name))
	if err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, k := range keep {
		kept[sanitize(k)] = true
	}
	for _, e := range entries {
		if e.IsDir() && !kept[e.Name()] {
			if err := os.RemoveAll(filepath.Join(in.Dir, name, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// --- downloads ---

func (in *Installer) get(ctx context.Context, url string, auth bool, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if auth && in.GitHubToken != "" {
		req.Header.Set("Authorization", "Bearer "+in.GitHubToken)
	}
	resp, err := in.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s: %s", url, resp.Status, strings.TrimSpace(string(body)))
	}
	return resp, nil
}

func (in *Installer) getJSON(ctx context.Context, url string, auth bool, v any) error {
	resp, err := in.get(ctx, url, auth, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(v)
}

// download fetches url into the cache and returns the file and its sha256.
func (in *Installer) download(ctx context.Context, url string, auth bool, accept string) (string, string, error) {
	if err := os.MkdirAll(in.Cache, 0o700); err != nil {
		return "", "", err
	}
	resp, err := in.get(ctx, url, auth, accept)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	f, err := os.CreateTemp(in.Cache, "dl-*")
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, 2<<30)); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", "", err
	}
	return f.Name(), hex.EncodeToString(h.Sum(nil)), nil
}

// parseSums reads a SHA256SUMS-style file: "<hex>  <name>" per line.
func parseSums(b []byte) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && len(f[0]) == 64 {
			out[strings.TrimPrefix(f[len(f)-1], "*")] = strings.ToLower(f[0])
		}
	}
	return out
}

// extract finds the plugin executable in an archive (or a bare binary)
// and installs it. want picks the executable among the archive's files.
func (in *Installer) extract(archive, assetName, name, version string, want func(string) bool) (string, string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	lower := strings.ToLower(assetName)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		fi, err := f.Stat()
		if err != nil {
			return "", "", err
		}
		zr, err := zip.NewReader(f, fi.Size())
		if err != nil {
			return "", "", err
		}
		var cands []*zip.File
		for _, zf := range zr.File {
			if !zf.FileInfo().IsDir() && want(path.Base(zf.Name)) {
				cands = append(cands, zf)
			}
		}
		if len(cands) == 0 {
			return "", "", fmt.Errorf("%s: no plugin executable inside", assetName)
		}
		sort.Slice(cands, func(i, j int) bool { return cands[i].UncompressedSize64 > cands[j].UncompressedSize64 })
		rc, err := cands[0].Open()
		if err != nil {
			return "", "", err
		}
		defer rc.Close()
		return in.place(name, version, path.Base(cands[0].Name), io.LimitReader(rc, 2<<30))
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		gz, err := gzip.NewReader(f)
		if err != nil {
			return "", "", err
		}
		tr := tar.NewReader(gz)
		type cand struct {
			name string
			size int64
		}
		var best *cand
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return "", "", err
			}
			if h.Typeflag == tar.TypeReg && want(path.Base(h.Name)) && (best == nil || h.Size > best.size) {
				best = &cand{h.Name, h.Size}
			}
		}
		if best == nil {
			return "", "", fmt.Errorf("%s: no plugin executable inside", assetName)
		}
		// Second pass to copy the chosen file.
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", "", err
		}
		gz, err = gzip.NewReader(f)
		if err != nil {
			return "", "", err
		}
		tr = tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err != nil {
				return "", "", err
			}
			if h.Name == best.name {
				return in.place(name, version, path.Base(h.Name), io.LimitReader(tr, 2<<30))
			}
		}
	default:
		return in.place(name, version, assetName, f)
	}
}

// VersionPath returns the binary of an installed version of a provider,
// or an error if that version is not on disk.
func (in *Installer) VersionPath(name, version string) (string, error) {
	dir := filepath.Join(in.Dir, name, sanitize(version))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("%s %s is not installed", name, version)
	}
	for _, e := range entries {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			return filepath.Join(dir, e.Name()), nil
		}
	}
	return "", fmt.Errorf("%s %s is not installed", name, version)
}

// Platform is the OS_ARCH binaries are installed for, such as linux_amd64.
func (in *Installer) Platform() string {
	goos, goarch := in.platform()
	return goos + "_" + goarch
}
