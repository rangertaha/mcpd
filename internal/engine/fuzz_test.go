package engine

import (
	"testing"

	"github.com/zclconf/go-cty/cty"
)

func FuzzSpec(f *testing.F) {
	f.Add([]byte(`{"resources":{"a":{"type":"x_y","config":{"v":"${var.n}"}}},"variables":{"n":"1"}}`))
	f.Add([]byte(`{"resources":{"a":{"type":"x_y","depends_on":["resource.b"]},"b":{"type":"x_y","config":{"v":"${resource.a.id}"}}}}`))
	f.Add([]byte(`{"modules":{"m":{"plan":"p","inputs":{"a":"${context.s.k}"}}},"outputs":{"o":"${module.m.x}"}}`))
	f.Add([]byte(`{"resources":{"a":{"type":"x_y","lifecycle":{"ignore_changes":["a.b"],"replace_triggered_by":["resource.a"]}}}}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		s, err := Parse(raw)
		if err != nil || s == nil {
			return
		}
		_, _ = s.Graph()
	})
}

func FuzzEval(f *testing.F) {
	for _, s := range []string{"${var.a}", "x${var.a}y${resource.b.c[0].d}", "${", "$${var.a}", "${secret.x}", "${context.a.b.c}", `${data.x.y.z["k"]}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, _ = parseRef(s)
		_, _ = Eval(map[string]any{"k": []any{s, 1.0, true, nil}}, func(Ref) (cty.Value, error) { return cty.StringVal("v"), nil })
	})
}
