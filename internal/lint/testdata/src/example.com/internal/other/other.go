package other

import "encoding/json"

func peek(raw []byte) {
	var s struct {
		Providers map[string]any `json:"providers"`
	}
	_ = json.Unmarshal(raw, &s) // want `decodes a plan spec \(field "providers"\)`
}

type inner struct {
	Modules map[string]any `json:"modules"`
}

type outer struct {
	inner // promoted modules
}

func promoted(raw []byte) {
	var o outer
	_ = json.Unmarshal(raw, &o) // want `decodes a plan spec \(field "modules"\)`
	var other struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(raw, &other)
}
