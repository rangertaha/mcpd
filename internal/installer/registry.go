package installer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/ProtonMail/go-crypto/openpgp"
	"io"
	"os"
	"sort"
	"strings"

	version "github.com/hashicorp/go-version"

	"github.com/rangertaha/mcpd/internal/store"
)

type regVersions struct {
	Versions []struct {
		Version   string   `json:"version"`
		Protocols []string `json:"protocols"`
		Platforms []struct {
			OS   string `json:"os"`
			Arch string `json:"arch"`
		} `json:"platforms"`
	} `json:"versions"`
}

type regDownload struct {
	Filename            string `json:"filename"`
	URL                 string `json:"download_url"`
	SHASum              string `json:"shasum"`
	SHASumsURL          string `json:"shasums_url"`
	SHASumsSignatureURL string `json:"shasums_signature_url"`
	SigningKeys         struct {
		GPGPublicKeys []struct {
			KeyID      string `json:"key_id"`
			ASCIIArmor string `json:"ascii_armor"`
		} `json:"gpg_public_keys"`
	} `json:"signing_keys"`
}

// RegistryBase maps a registry host to its providers API base URL. Tests
// override it.
var RegistryBase = func(host string) string { return "https://" + host + "/v1/providers" }

func (in *Installer) installRegistry(ctx context.Context, src Source, kind, name string) (*Result, error) {
	if kind != store.KindTerraform {
		return nil, fmt.Errorf("%s: the registry only serves Terraform providers", src)
	}
	base := fmt.Sprintf("%s/%s/%s", RegistryBase(src.Host), src.Owner, src.Repo)
	goos, goarch := in.platform()
	version, err := in.ResolveVersion(ctx, src)
	if err != nil {
		return nil, err
	}
	var dl regDownload
	if err := in.getJSON(ctx, fmt.Sprintf("%s/%s/download/%s/%s", base, version, goos, goarch), false, &dl); err != nil {
		return nil, err
	}
	// As Terraform does: the release's SHA256SUMS must be signed by one
	// of the provider's signing keys and list this archive's checksum.
	if err := in.verifyRegistrySums(ctx, &dl); err != nil {
		if !in.Insecure {
			return nil, fmt.Errorf("%s %s: %w; refusing to install", src, version, err)
		}
	}
	file, sum, err := in.download(ctx, dl.URL, false, "")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file)
	if dl.SHASum == "" && !in.Insecure {
		return nil, fmt.Errorf("%s %s: registry gives no checksum; refusing to install", src, version)
	}
	if dl.SHASum != "" && !strings.EqualFold(dl.SHASum, sum) {
		return nil, fmt.Errorf("%s: checksum mismatch: got %s, registry says %s", dl.Filename, sum, dl.SHASum)
	}
	bin, binSum, err := in.extract(file, dl.Filename, name, "v"+version, func(b string) bool { return strings.HasPrefix(b, "terraform-provider-") })
	if err != nil {
		return nil, err
	}
	return &Result{Kind: kind, Name: name, Version: "v" + version, Path: bin, Source: Source{Kind: FromRegistry, Host: src.Host, Owner: src.Owner, Repo: src.Repo}.String(), SHA256: binSum}, nil
}

// ResolveVersion picks the newest registry release of src that matches
// its version constraint (Terraform syntax: "6.2.0", "~> 6.0",
// ">= 5.1, < 7"), has a build for this platform and speaks plugin
// protocol 5 or 6. Pre-releases match only when named exactly.
func (in *Installer) ResolveVersion(ctx context.Context, src Source) (string, error) {
	want := strings.TrimSpace(strings.TrimPrefix(src.Version, "v"))
	var cons version.Constraints
	if want != "" {
		var err error
		if cons, err = version.NewConstraint(want); err != nil {
			return "", fmt.Errorf("%s: version %q: %w", src, src.Version, err)
		}
	}
	base := fmt.Sprintf("%s/%s/%s", RegistryBase(src.Host), src.Owner, src.Repo)
	var vs regVersions
	if err := in.getJSON(ctx, base+"/versions", false, &vs); err != nil {
		return "", err
	}
	goos, goarch := in.platform()
	var found []*version.Version
	for _, v := range vs.Versions {
		ver, err := version.NewVersion(v.Version)
		if err != nil {
			continue
		}
		if ver.Prerelease() != "" && want != v.Version {
			continue
		}
		if cons != nil && !cons.Check(ver) {
			continue
		}
		proto := len(v.Protocols) == 0
		for _, p := range v.Protocols {
			proto = proto || strings.HasPrefix(p, "5") || strings.HasPrefix(p, "6")
		}
		plat := false
		for _, p := range v.Platforms {
			plat = plat || p.OS == goos && p.Arch == goarch
		}
		if proto && plat {
			found = append(found, ver)
		}
	}
	if len(found) == 0 {
		if want != "" {
			return "", fmt.Errorf("%s: no release matches %q for %s/%s", src, want, goos, goarch)
		}
		return "", fmt.Errorf("%s: no release for %s/%s", src, goos, goarch)
	}
	sort.Sort(version.Collection(found))
	return found[len(found)-1].Original(), nil
}

// semverLess compares dotted numeric versions (pre-releases excluded).
func semverLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			fmt.Sscanf(pa[i], "%d", &x)
		}
		if i < len(pb) {
			fmt.Sscanf(pb[i], "%d", &y)
		}
		if x != y {
			return x < y
		}
	}
	return false
}

// verifyRegistrySums checks that the release's SHA256SUMS file is signed
// by one of the signing keys the registry lists for the provider, and
// that it gives dl.SHASum for dl.Filename.
func (in *Installer) verifyRegistrySums(ctx context.Context, dl *regDownload) error {
	if dl.SHASumsURL == "" || dl.SHASumsSignatureURL == "" || len(dl.SigningKeys.GPGPublicKeys) == 0 {
		return errors.New("registry gives no signed checksums")
	}
	var keys openpgp.EntityList
	for _, k := range dl.SigningKeys.GPGPublicKeys {
		el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(k.ASCIIArmor))
		if err != nil {
			return fmt.Errorf("signing key %s: %w", k.KeyID, err)
		}
		keys = append(keys, el...)
	}
	sums, err := in.fetch(ctx, dl.SHASumsURL, 1<<20)
	if err != nil {
		return fmt.Errorf("checksums: %w", err)
	}
	sig, err := in.fetch(ctx, dl.SHASumsSignatureURL, 64<<10)
	if err != nil {
		return fmt.Errorf("checksums signature: %w", err)
	}
	if _, err := openpgp.CheckDetachedSignature(keys, bytes.NewReader(sums), bytes.NewReader(sig), nil); err != nil {
		return fmt.Errorf("checksums signature does not verify: %w", err)
	}
	want, ok := parseSums(sums)[dl.Filename]
	if !ok {
		return fmt.Errorf("signed checksums do not list %s", dl.Filename)
	}
	if dl.SHASum == "" {
		dl.SHASum = want
	} else if !strings.EqualFold(want, dl.SHASum) {
		return fmt.Errorf("registry checksum for %s differs from the signed one", dl.Filename)
	}
	return nil
}

// fetch downloads a small file into memory.
func (in *Installer) fetch(ctx context.Context, url string, max int64) ([]byte, error) {
	file, _, err := in.download(ctx, url, false, "")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file)
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", url, max)
	}
	return b, nil
}
