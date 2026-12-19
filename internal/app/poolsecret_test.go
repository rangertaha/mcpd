package app

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/rangertaha/mcpd/internal/store"
)

// A warm provider started with a secret in its env is not reused once the
// secret is rotated or revoked, or the plugin is reconfigured or
// disabled, from this process or another sharing the state (the CLI
// while the daemon runs).
func TestPoolDropsProviderWithChangedSettings(t *testing.T) {
	base := t.TempDir()
	daemon, cli := openAt(t, base), openAt(t, base)
	ctx := context.Background()
	bin := filepath.Join(t.TempDir(), "tp")
	if out, err := exec.Command("go", "build", "-o", bin, "../testprovider").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	if _, err := cli.Install(ctx, bin, store.KindTerraform, "mcpdtest"); err != nil {
		t.Fatal(err)
	}
	p, err := cli.Store.GetPlugin(ctx, "mcpdtest")
	if err != nil {
		t.Fatal(err)
	}
	p.Env = map[string]string{"MCPDTEST_TOKEN": "secret:tok"}
	if err := cli.Store.PutPlugin(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := cli.Vault.Set(ctx, "", "tok", "old", ""); err != nil {
		t.Fatal(err)
	}
	read := func() (string, error) {
		m, err := daemon.DataRead(ctx, ResourceRequest{Provider: "mcpdtest", Type: "mcpdtest_echo", Attrs: map[string]any{"input": "env:MCPDTEST_TOKEN"}})
		if err != nil {
			return "", err
		}
		s, _ := m["output"].(string)
		return s, nil
	}
	if got, err := read(); err != nil || got != "old" {
		t.Fatalf("first read: %q %v", got, err)
	}
	// An unrelated change keeps the warm provider.
	size := daemon.Pool.Size()
	if err := cli.Vault.Set(ctx, "", "unrelated", "x", ""); err != nil {
		t.Fatal(err)
	}
	if got, err := read(); err != nil || got != "old" || daemon.Pool.Size() != size {
		t.Fatalf("after an unrelated change: %q %v, pool %d -> %d", got, err, size, daemon.Pool.Size())
	}
	if err := cli.Vault.Set(ctx, "", "tok", "new", ""); err != nil {
		t.Fatal(err)
	}
	if got, err := read(); err != nil || got != "new" {
		t.Fatalf("after rotation the provider has %q (%v)", got, err)
	}
	if err := cli.Vault.Delete(ctx, "", "tok"); err != nil {
		t.Fatal(err)
	}
	if got, err := read(); err == nil {
		t.Fatalf("read worked on a revoked secret: %q", got)
	}
	_ = cli.Vault.Set(ctx, "", "tok", "back", "")
	if _, err := read(); err != nil {
		t.Fatal(err)
	}
	p.Enabled = false
	if err := cli.Store.PutPlugin(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := read(); err == nil {
		t.Fatal("disabled provider still used")
	}
}
