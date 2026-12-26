package store

import (
	"bytes"
	"encoding/json"

	_ "example.com/internal/engine" // want `the store may not import the engine`
)

// The store decodes no JSON at all, whatever the destination.
func modulesOf(spec string) []string {
	var s struct {
		Modules map[string]*struct {
			Plan string `json:"plan"`
		} `json:"modules"`
	}
	if json.Unmarshal([]byte(spec), &s) != nil { // want `the store decodes no JSON \(json.Unmarshal\)`
		return nil
	}
	return nil
}

type partial struct {
	Resources map[string]any `json:"resources,omitempty"`
}

type wrapper struct {
	partial // promoted resources
}

func bypasses(raw []byte) {
	var p partial
	_ = json.NewDecoder(bytes.NewReader(raw)).Decode(&p) // want `the store decodes no JSON \(json.NewDecoder\)` `the store decodes no JSON \(json.Decode\)`
	var w wrapper
	_ = json.Unmarshal(raw, &w) // want `the store decodes no JSON \(json.Unmarshal\)`
	var m map[string]any
	_ = json.Unmarshal(raw, &m) // want `the store decodes no JSON \(json.Unmarshal\)`
	_ = m["modules"]
	var r map[string]json.RawMessage
	_ = json.Unmarshal(raw, &r) // want `the store decodes no JSON \(json.Unmarshal\)`
	var v any = &partial{}
	_ = json.Unmarshal(raw, v) // want `the store decodes no JSON \(json.Unmarshal\)`
}

// Encoding is fine: the store writes JSON it was given.
func encode(v any) ([]byte, error) { return json.Marshal(v) }
