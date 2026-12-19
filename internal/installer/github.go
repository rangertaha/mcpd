package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/rangertaha/mcpd/internal/store"
)

var errNoAsset = errors.New("no release asset for this platform")

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name string `json:"name"`
	URL  string `json:"url"` // API URL; download with Accept: application/octet-stream
	Size int64  `json:"size"`
}

var (
	osAliases = map[string][]string{
		"linux":   {"linux"},
		"darwin":  {"darwin", "macos", "mac", "osx", "apple"},
		"windows": {"windows", "win"},
	}
	archAliases = map[string][]string{
		"amd64": {"amd64", "x86_64", "x64", "64bit"},
		"arm64": {"arm64", "aarch64"},
		"386":   {"386", "i386", "x86", "32bit"},
		"arm":   {"armv7", "armv6", "arm"},
	}
	archiveExt = regexp.MustCompile(`(?i)\.(tar\.gz|tgz|zip)$`)
	skipExt    = regexp.MustCompile(`(?i)(\.(sha256|sha512|sig|asc|pem|sbom|json|txt|deb|rpm|apk|msi|pkg|dmg)|checksums?|sums)$`)
)

func hasToken(name string, alts []string) bool {
	lower := strings.ToLower(name)
	for _, a := range alts {
		re := regexp.MustCompile(`(^|[^a-z0-9])` + regexp.QuoteMeta(a) + `([^a-z0-9]|$)`)
		if re.MatchString(lower) {
			return true
		}
	}
	return false
}

// pickAsset chooses the release asset for os/arch.
func pickAsset(assets []ghAsset, goos, goarch string) (ghAsset, bool) {
	var cands []ghAsset
	for _, a := range assets {
		if skipExt.MatchString(a.Name) {
			continue
		}
		if hasToken(a.Name, osAliases[goos]) && hasToken(a.Name, archAliases[goarch]) {
			cands = append(cands, a)
		}
	}
	if len(cands) == 0 {
		return ghAsset{}, false
	}
	// Prefer archives, then the shortest name (fewest variants like -musl).
	best := cands[0]
	for _, c := range cands[1:] {
		ca, ba := archiveExt.MatchString(c.Name), archiveExt.MatchString(best.Name)
		if ca && !ba || ca == ba && len(c.Name) < len(best.Name) {
			best = c
		}
	}
	return best, true
}

func (in *Installer) api() string {
	if in.GitHubAPI != "" {
		return strings.TrimSuffix(in.GitHubAPI, "/")
	}
	return "https://api.github.com"
}

func (in *Installer) installGitHub(ctx context.Context, src Source, kind, name string) (*Result, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/releases/latest", in.api(), src.Owner, src.Repo)
	if src.Version != "" {
		url = fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", in.api(), src.Owner, src.Repo, src.Version)
	}
	var rel ghRelease
	if err := in.getJSON(ctx, url, true, &rel); err != nil {
		return nil, err
	}
	goos, goarch := in.platform()
	asset, ok := pickAsset(rel.Assets, goos, goarch)
	if !ok {
		return nil, fmt.Errorf("%s %s: %w (%s/%s)", src, rel.TagName, errNoAsset, goos, goarch)
	}
	var sums map[string]string
	for _, a := range rel.Assets {
		if !sumsFile(a.Name) {
			continue
		}
		file, _, err := in.download(ctx, a.URL, true, "application/octet-stream")
		if err != nil {
			return nil, err
		}
		b, err := os.ReadFile(file)
		os.Remove(file)
		if err != nil {
			return nil, err
		}
		if _, ok := parseSums(b)[asset.Name]; ok {
			sums = parseSums(b)
			break
		}
	}
	file, sum, err := in.download(ctx, asset.URL, true, "application/octet-stream")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file)
	want, ok := sums[asset.Name]
	switch {
	case ok && want != sum:
		return nil, fmt.Errorf("%s: checksum mismatch: got %s, release says %s", asset.Name, sum, want)
	case !ok && !in.Insecure:
		return nil, fmt.Errorf("%s %s publishes no checksum for %s; refusing to install (use --insecure to override)", src, rel.TagName, asset.Name)
	}
	pick := func(base string) bool {
		if kind == store.KindTerraform {
			return strings.HasPrefix(base, "terraform-provider-")
		}
		l := strings.ToLower(base)
		return !strings.HasSuffix(l, ".md") && !strings.HasPrefix(l, "license") && !strings.HasPrefix(l, "readme") &&
			!strings.HasSuffix(l, ".txt") && !strings.HasSuffix(l, ".json")
	}
	bin, binSum, err := in.extract(file, asset.Name, name, rel.TagName, pick)
	if err != nil {
		return nil, err
	}
	return &Result{Kind: kind, Name: name, Version: rel.TagName, Path: bin, Source: Source{Kind: FromGitHub, Owner: src.Owner, Repo: src.Repo}.String(), SHA256: binSum}, nil
}

// sumsFile reports whether a release asset is a checksums list (not its
// signature or certificate).
func sumsFile(name string) bool {
	l := strings.ToLower(name)
	for _, ext := range []string{".sig", ".asc", ".pem", ".crt", ".bundle", ".sbom", ".json", ".intoto.jsonl"} {
		if strings.HasSuffix(l, ext) {
			return false
		}
	}
	return strings.Contains(l, "checksums") || strings.HasSuffix(l, "sha256sums") || strings.HasSuffix(l, ".sha256sum")
}
