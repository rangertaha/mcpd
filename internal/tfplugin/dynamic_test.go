package tfplugin

import (
	"testing"

	"github.com/zclconf/go-cty/cty"

	pb5 "github.com/rangertaha/mcpd/internal/tfproto/tfplugin5"
	pb6 "github.com/rangertaha/mcpd/internal/tfproto/tfplugin6"
)

// A value a provider sends as JSON instead of msgpack decodes the same.
func TestDynamicValueJSON(t *testing.T) {
	b := &Block{Attributes: map[string]*Attribute{
		"id":   {Type: cty.String, Computed: true},
		"tags": {Type: cty.Map(cty.String), Optional: true},
	}}
	want := cty.ObjectVal(map[string]cty.Value{"id": cty.StringVal("x"), "tags": cty.MapVal(map[string]cty.Value{"a": cty.StringVal("b")})})
	js := []byte(`{"id":"x","tags":{"a":"b"}}`)
	mp, err := encode(b, want)
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{
		"v5 json":    undv5(&pb5.DynamicValue{Json: js}),
		"v6 json":    undv6(&pb6.DynamicValue{Json: js}),
		"v6 msgpack": undv6(&pb6.DynamicValue{Msgpack: mp}),
	} {
		got, err := decode(b, raw)
		if err != nil || !got.RawEquals(want) {
			t.Errorf("%s: %#v %v", name, got, err)
		}
	}
	if got, err := decode(b, []byte("null")); err != nil || !got.IsNull() {
		t.Errorf("json null: %#v %v", got, err)
	}
}
