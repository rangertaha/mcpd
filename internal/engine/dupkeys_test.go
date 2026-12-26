package engine

import (
	"errors"
	"testing"
)

// Keys equal but for case are duplicates where encoding/json decodes
// into a struct (it matches field names case-insensitively); in a map,
// such as a resource's config or a module's inputs, they are different
// keys.
func TestDuplicateKeysCaseFolding(t *testing.T) {
	for name, body := range map[string]string{
		"top level":        `{"modules":{},"Modules":{}}`,
		"outputs":          `{"outputs":{},"OUTPUTS":{}}`,
		"node field":       `{"resources":{"r":{"type":"x_y","Type":"x_z"}}}`,
		"module field":     `{"modules":{"m":{"plan":"a","PLAN":"b"}}}`,
		"exact, in a map":  `{"resources":{"r":{"type":"x_y","config":{"k":1,"k":2}}}}`,
		"exact, map names": `{"resources":{"r":{"type":"x_y"},"r":{"type":"x_z"}}}`,
	} {
		if err := noDuplicateKeys([]byte(body)); !errors.Is(err, ErrDuplicateKey) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, body := range map[string]string{
		"config keys differing in case": `{"resources":{"r":{"type":"x_y","config":{"Name":"a","name":"b"}}}}`,
		"input keys differing in case":  `{"modules":{"m":{"plan":"a","inputs":{"Region":"x","region":"y"}}}}`,
		"resource names in case":        `{"resources":{"web":{"type":"x_y"},"Web":{"type":"x_y"}}}`,
		"nested list of objects":        `{"resources":{"r":{"type":"x_y","config":{"l":[{"a":1},{"a":2}]}}}}`,
	} {
		if err := noDuplicateKeys([]byte(body)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
