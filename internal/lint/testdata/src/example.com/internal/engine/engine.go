package engine

import "encoding/json"

// Spec is the plan document; the engine may decode it.
type Spec struct {
	Modules map[string]any `json:"modules"`
}

func Parse(raw []byte) (*Spec, error) {
	var s Spec
	return &s, json.Unmarshal(raw, &s)
}
