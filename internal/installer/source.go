// Package installer installs Terraform providers and MCP servers from
// GitHub releases, the Terraform Registry or a local path, verifying
// checksums before anything is put in place.
package installer

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rangertaha/mcpd/internal/store"
)

// Source kinds.
const (
	FromGitHub   = "github"
	FromRegistry = "registry"
	FromLocal    = "local"
)

// Source is a parsed install source.
type Source struct {
	Kind    string // github, registry or local
	Owner   string // GitHub owner or registry namespace
	Repo    string // GitHub repo or registry provider type
	Version string // tag or version; empty for latest
	Path    string // local path
	Host    string // registry host
}

var ownerRepo = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// ParseSource parses owner/repo[@tag], github.com/owner/repo[@tag],
// registry.terraform.io/ns/name[@version], tf:ns/name[@version] or a path.
// ProviderAddress parses a Terraform provider source address as written
// in a plan: NAMESPACE/TYPE (registry.terraform.io) or
// HOSTNAME/NAMESPACE/TYPE, as Terraform's required_providers does.
// tf:, tofu: and registry URLs are accepted too.
func ProviderAddress(addr, constraint string) (Source, error) {
	addr = strings.TrimSpace(addr)
	if strings.HasPrefix(addr, "tf:") || strings.HasPrefix(addr, "tofu:") || strings.HasPrefix(addr, "https://") {
		src, err := ParseSource(addr)
		if err == nil && src.Kind != FromRegistry {
			err = fmt.Errorf("provider source %q is not a registry address", addr)
		}
		if constraint != "" {
			src.Version = constraint
		}
		return src, err
	}
	parts := strings.Split(addr, "/")
	src := Source{Kind: FromRegistry, Host: "registry.terraform.io", Version: constraint}
	switch len(parts) {
	case 2:
		src.Owner, src.Repo = parts[0], parts[1]
	case 3:
		src.Host, src.Owner, src.Repo = strings.ToLower(parts[0]), parts[1], parts[2]
	default:
		return Source{}, fmt.Errorf("provider source %q: want NAMESPACE/TYPE or HOSTNAME/NAMESPACE/TYPE", addr)
	}
	if !ownerRepo.MatchString(src.Owner+"/"+src.Repo) || !strings.Contains(src.Host, ".") {
		return Source{}, fmt.Errorf("provider source %q: want NAMESPACE/TYPE or HOSTNAME/NAMESPACE/TYPE", addr)
	}
	return src, nil
}

// ParseSource parses an install source given on the command line.
func ParseSource(s string) (Source, error) {
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, "~/") {
		return Source{Kind: FromLocal, Path: s}, nil
	}
	if u, ok := strings.CutPrefix(s, "https://"); ok && (strings.HasPrefix(u, "registry.terraform.io/providers/") || strings.HasPrefix(u, "registry.opentofu.org/providers/")) {
		// A provider page URL: https://registry.terraform.io/providers/NS/TYPE[/VERSION[/docs...]]
		host, rest, _ := strings.Cut(u, "/providers/")
		parts := strings.Split(strings.Trim(rest, "/"), "/")
		if len(parts) < 2 {
			return Source{}, fmt.Errorf("source %q: want .../providers/NAMESPACE/TYPE", s)
		}
		src := Source{Kind: FromRegistry, Host: host, Owner: parts[0], Repo: parts[1]}
		if len(parts) > 2 && parts[2] != "latest" {
			src.Version = parts[2]
		}
		return src, nil
	}
	spec, version, _ := strings.Cut(s, "@")
	src := Source{Version: version}
	switch {
	case strings.HasPrefix(spec, "tf:"):
		src.Kind, src.Host, spec = FromRegistry, "registry.terraform.io", strings.TrimPrefix(spec, "tf:")
	case strings.HasPrefix(spec, "tofu:"):
		src.Kind, src.Host, spec = FromRegistry, "registry.opentofu.org", strings.TrimPrefix(spec, "tofu:")
	case strings.HasPrefix(spec, "registry.terraform.io/"), strings.HasPrefix(spec, "registry.opentofu.org/"):
		var host string
		host, spec, _ = strings.Cut(spec, "/")
		src.Kind, src.Host = FromRegistry, host
	case strings.HasPrefix(spec, "github.com/"):
		src.Kind, spec = FromGitHub, strings.TrimPrefix(spec, "github.com/")
	case strings.HasPrefix(spec, "https://github.com/"):
		src.Kind, spec = FromGitHub, strings.TrimSuffix(strings.TrimPrefix(spec, "https://github.com/"), ".git")
	case strings.Count(spec, "/") == 2 && strings.Contains(spec[:strings.Index(spec, "/")], "."):
		// HOSTNAME/NAMESPACE/TYPE on another registry, as plans may give
		// it (and as it is recorded once installed).
		var host string
		host, spec, _ = strings.Cut(spec, "/")
		src.Kind, src.Host = FromRegistry, strings.ToLower(host)
	default:
		src.Kind = FromGitHub
	}
	if !ownerRepo.MatchString(spec) {
		return Source{}, fmt.Errorf("source %q: want owner/repo[@tag], tf:namespace/name[@version] or a path", s)
	}
	src.Owner, src.Repo, _ = strings.Cut(spec, "/")
	return src, nil
}

func (s Source) String() string {
	var out string
	switch s.Kind {
	case FromLocal:
		return s.Path
	case FromRegistry:
		out = s.Host + "/" + s.Owner + "/" + s.Repo
	default:
		out = s.Owner + "/" + s.Repo
	}
	if s.Version != "" {
		out += "@" + s.Version
	}
	return out
}

// GuessKind says whether a source is a Terraform provider or an MCP server.
func (s Source) GuessKind() string {
	base := s.Repo
	if s.Kind == FromLocal {
		base = filepath.Base(s.Path)
	}
	if s.Kind == FromRegistry || strings.HasPrefix(base, "terraform-provider-") {
		return store.KindTerraform
	}
	return store.KindMCP
}

// GuessName is the default plugin name: the provider type for providers
// (terraform-provider-aws -> aws), the server's short name for MCP
// servers (github-mcp-server -> github).
func (s Source) GuessName() string {
	base := s.Repo
	if s.Kind == FromLocal {
		base = filepath.Base(s.Path)
		base, _, _ = strings.Cut(base, "_")
	}
	if s.Kind == FromRegistry {
		return base
	}
	if n, ok := strings.CutPrefix(base, "terraform-provider-"); ok {
		return n
	}
	for _, affix := range []string{"-mcp-server", "-mcp", "mcp-server-", "mcp-"} {
		if strings.HasSuffix(affix, "-") {
			if n, ok := strings.CutPrefix(base, affix); ok && n != "" {
				return n
			}
		} else if n, ok := strings.CutSuffix(base, affix); ok && n != "" {
			return n
		}
	}
	return base
}
