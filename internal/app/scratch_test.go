package app

import "testing"

// Scratch plan names don't repeat, even across processes (which a
// per-process counter could not promise).
func TestScratchIDUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := scratchID()
		if seen[id] || len(id) != 16 {
			t.Fatalf("id %q repeated or malformed", id)
		}
		seen[id] = true
	}
}
