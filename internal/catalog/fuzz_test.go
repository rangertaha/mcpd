package catalog

import (
	"testing"
	"time"
)

func FuzzShorthand(f *testing.F) {
	for _, s := range []string{"a]", "Tags=[x}]", "[{A=1}}]", "K={", "[", "a,,b", `"unterminated`, "K=V,K2={A=B},K3=[a,b]", "[{A=1},{B=2}]", "x(a,b)", "}", "]]", "A={B=[}]}"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			for _, top := range []string{"object", "list", "value"} {
				_, _ = parseShorthand(s, top)
			}
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("parseShorthand(%q) hangs", s)
		}
	})
}
