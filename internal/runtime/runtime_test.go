package runtime

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/secrets"
	"github.com/rangertaha/mcpd/internal/store"
)

func vault(t *testing.T) (*Vault, *store.Store) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := make([]byte, 32)
	s, _ := secrets.New(key)
	return NewVault(st, s), st
}

func TestVault(t *testing.T) {
	v, _ := vault(t)
	ctx := context.Background()
	if err := v.Set(ctx, "", "token", "global", ""); err != nil {
		t.Fatal(err)
	}
	v.Set(ctx, "gh", "token", "scoped", "for gh")
	if got, _ := v.Lookup(ctx, "gh", "token"); got != "scoped" {
		t.Fatalf("scoped lookup %q", got)
	}
	if got, _ := v.Lookup(ctx, "other", "token"); got != "global" {
		t.Fatalf("global fallback %q", got)
	}
	env, err := v.Env(ctx, store.Plugin{Name: "gh", Env: map[string]string{"A": "secret:token", "B": "plain"}})
	if err != nil || strings.Join(env, ",") != "A=scoped,B=plain" && strings.Join(env, ",") != "B=plain,A=scoped" {
		t.Fatalf("env %v %v", env, err)
	}
	if _, err := v.Env(ctx, store.Plugin{Name: "gh", Env: map[string]string{"A": "secret:missing"}}); err == nil {
		t.Fatal("missing secret accepted")
	}
	list, _ := v.List(ctx, "", true)
	if len(list) != 2 {
		t.Fatalf("list %d", len(list))
	}
	for _, s := range list {
		if len(s.Value) > 0 {
			t.Fatal("list returned a value")
		}
	}
	for _, bad := range []string{"", "a/b/c", "/x", "x/"} {
		if _, _, err := SplitName(bad); err == nil {
			t.Errorf("SplitName(%q) accepted", bad)
		}
	}
	if err := v.Delete(ctx, "gh", "token"); err != nil {
		t.Fatal(err)
	}
	if got, _ := v.Lookup(ctx, "gh", "token"); got != "global" {
		t.Fatalf("after delete %q", got)
	}
}
