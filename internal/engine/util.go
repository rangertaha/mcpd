package engine

import (
	"encoding/json"
	"strings"

	"github.com/rangertaha/mcpd/internal/tfplugin"
)

func joinLines(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "\n" + b
}

func rawJSON(s string) any {
	if s == "" {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return nil
	}
	return v
}

// sensitiveFromView recovers which top-level attributes a stored view
// redacted, so a refresh keeps them redacted.
func sensitiveFromView(view string) map[string]bool {
	out := map[string]bool{}
	m, ok := rawJSON(view).(map[string]any)
	if !ok {
		return out
	}
	for k, v := range m {
		if s, ok := v.(string); ok && strings.EqualFold(s, tfplugin.Sensitive) {
			out[k] = true
		}
	}
	return out
}
