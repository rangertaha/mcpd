package other

import "encoding/json"

func peek(raw []byte) {
	var s struct {
		Providers map[string]any `json:"providers"`
	}
	_ = json.Unmarshal(raw, &s) // want `decodes a plan spec \(field "providers"\)`
}
