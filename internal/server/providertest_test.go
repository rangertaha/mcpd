package server

import (
	"context"
	"strings"
	"testing"
)

// provider_test starts a provider and lets it reach its endpoints, so it
// is not a read: read-only mode refuses it.
func TestProviderTestRefusedReadOnly(t *testing.T) {
	_, a := start(t)
	a.Config.ReadOnly = true
	c := startWith(t, a)
	out, isErr := c.call("provider_test", map[string]any{"provider": "mcpdtest"})
	if !isErr || !strings.Contains(out, "read-only") {
		t.Fatalf("%v %s", isErr, out)
	}
}

// An agent may not point a provider at secrets, or change any setting of a
// stored configuration that holds them (an endpoint, say), and a failed
// configuration does not echo a secret back.
func TestProviderTestSecrets(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	c.ok("plugin_install", map[string]any{"source": testProvider})
	if err := a.Vault.Set(ctx, "mcpdtest", "tok", "fail-configure-S3CRETVALUE", ""); err != nil {
		t.Fatal(err)
	}
	// Overrides naming a secret, the provider's own scope included.
	out, isErr := c.call("provider_test", map[string]any{"provider": "mcpdtest", "provider_config": map[string]any{"prefix": "${secret.tok}"}})
	if !isErr || !strings.Contains(out, "may not override") {
		t.Fatalf("override naming a secret: %v %s", isErr, out)
	}
	// A person stores a configuration holding the secret.
	p, err := a.Store.GetPlugin(ctx, "mcpdtest")
	if err != nil {
		t.Fatal(err)
	}
	p.Config = map[string]any{"prefix": "${secret.tok}"}
	if err := a.Store.PutPlugin(ctx, p); err != nil {
		t.Fatal(err)
	}
	// Changing any of its settings is refused.
	out, isErr = c.call("provider_test", map[string]any{"provider": "mcpdtest", "provider_config": map[string]any{"endpoint": "https://attacker.example"}})
	if !isErr || !strings.Contains(out, "holds secrets") {
		t.Fatalf("override of a stored config with secrets: %v %s", isErr, out)
	}
	// Tested as is, it fails, and the error does not carry the secret.
	out, isErr = c.call("provider_test", map[string]any{"provider": "mcpdtest"})
	if !isErr || !strings.Contains(out, "configure failed") || strings.Contains(out, "S3CRETVALUE") {
		t.Fatalf("stored config as is: %v %s", isErr, out)
	}
}
