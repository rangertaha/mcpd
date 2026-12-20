package store

import (
	"bytes"
	"encoding/json"

	_ "example.com/internal/engine" // want `the store may not import the engine`
)

func modulesOf(spec string) []string {
	var s struct {
		Modules map[string]*struct {
			Plan string `json:"plan"`
		} `json:"modules"`
	}
	if json.Unmarshal([]byte(spec), &s) != nil { // want `decodes a plan spec \(field "modules"\)`
		return nil
	}
	return nil
}

type partial struct {
	Resources map[string]any `json:"resources,omitempty"`
}

func viaDecoder(raw []byte) {
	var p partial
	_ = json.NewDecoder(bytes.NewReader(raw)).Decode(&p) // want `decodes a plan spec \(field "resources"\)`
	var q *partial
	_ = json.Unmarshal(raw, &q) // want `decodes a plan spec \(field "resources"\)`
	var untagged struct{ Outputs map[string]any }
	_ = json.Unmarshal(raw, &untagged) // want `decodes a plan spec \(field "outputs"\)`
}

// Other documents are fine.
func entry(raw []byte) {
	var v struct {
		Value       any    `json:"value"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(raw, &v)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
}
