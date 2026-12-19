package catalog

// JSONSchema describes a type's input for agents: settable attributes,
// with computed ones listed separately. Sensitive attributes take a
// secret reference, never a value.
func JSONSchema(attrs []*Attr) map[string]any {
	props := map[string]any{}
	var required, computed []string
	for _, a := range attrs {
		if !a.Settable() {
			computed = append(computed, a.Name)
			continue
		}
		props[a.Name] = attrSchema(a)
		if a.Required {
			required = append(required, a.Name)
		}
	}
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	if len(computed) > 0 {
		s["x-computed"] = computed
	}
	return s
}

func scalarSchema(kind string) map[string]any {
	switch kind {
	case KindNumber:
		return map[string]any{"type": "number"}
	case KindBool:
		return map[string]any{"type": "boolean"}
	}
	return map[string]any{"type": "string"}
}

func attrSchema(a *Attr) map[string]any {
	var s map[string]any
	switch a.Kind {
	case KindString, KindNumber, KindBool:
		s = scalarSchema(a.Kind)
	case KindList:
		s = map[string]any{"type": "array", "items": scalarSchema(a.Elem)}
	case KindMap:
		s = map[string]any{"type": "object", "additionalProperties": scalarSchema(a.Elem)}
	case KindObject:
		s = JSONSchema(a.Attrs)
	case KindObjects:
		s = map[string]any{"type": "array", "items": JSONSchema(a.Attrs)}
		if a.MaxItems > 0 {
			s["maxItems"] = a.MaxItems
		}
	default:
		s = map[string]any{}
	}
	desc := a.Description
	if a.Sensitive {
		desc += " Sensitive: give ${secret.NAME}, never the value."
		s["type"] = "string"
		s["pattern"] = `^\$\{secret\.[^}]+\}$`
	}
	if a.Unsupported != "" {
		desc += " (" + a.Unsupported + ")"
	}
	if desc != "" {
		s["description"] = desc
	}
	return s
}
