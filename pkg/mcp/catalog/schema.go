package catalog

import (
	"strings"
)

// maxSchemaDepth bounds how deep a request schema is inlined; deeper
// objects are left open ({"type": "object"}), which the API still validates.
const maxSchemaDepth = 6

// maxSchemaDescription bounds a property's description.
const maxSchemaDescription = 160

// resolver inlines local $refs (#/components/...) of one spec.
type resolver struct {
	doc map[string]any
}

func (r *resolver) lookup(ref string) (map[string]any, string, bool) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, "", false
	}
	var cur any = r.doc
	for _, part := range strings.Split(ref[2:], "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, "", false
		}
		cur = m[part]
	}
	m, ok := cur.(map[string]any)
	return m, ref[strings.LastIndex(ref, "/")+1:], ok
}

// deref follows $ref chains of a component that is not a schema
// (a parameter, a request body, a response).
func (r *resolver) deref(m map[string]any) map[string]any {
	for i := 0; i < 8 && m != nil; i++ {
		ref, ok := m["$ref"].(string)
		if !ok {
			return m
		}
		next, _, ok := r.lookup(ref)
		if !ok {
			return map[string]any{}
		}
		m = next
	}
	return m
}

// schema returns a self-contained JSON Schema for s: refs inlined (cycles
// and deep nesting left open), OpenAPI-only keywords dropped, read-only
// properties removed (a request never sends them), long descriptions cut.
func (r *resolver) schema(s any, depth int, seen []string) map[string]any {
	m, ok := s.(map[string]any)
	if !ok {
		return map[string]any{}
	}
	if ref, ok := m["$ref"].(string); ok {
		target, name, ok := r.lookup(ref)
		if !ok {
			return map[string]any{}
		}
		for _, n := range seen {
			if n == name {
				return map[string]any{"type": "object", "description": "(recursive " + name + ")"}
			}
		}
		out := r.schema(target, depth, append(seen, name))
		if d, ok := m["description"].(string); ok && d != "" {
			out["description"] = cut(d, maxSchemaDescription)
		}
		return out
	}
	if depth > maxSchemaDepth {
		out := map[string]any{}
		if t, ok := m["type"]; ok {
			out["type"] = t
		}
		if d, ok := m["description"].(string); ok {
			out["description"] = cut(d, maxSchemaDescription)
		}
		return out
	}

	out := map[string]any{}
	for k, v := range m {
		switch k {
		case "example", "examples", "xml", "externalDocs", "discriminator", "deprecated",
			"readOnly", "writeOnly", "nullable", "title", "$schema", "$id":
			continue
		}
		if strings.HasPrefix(k, "x-") {
			continue
		}
		switch k {
		case "description":
			if d, ok := v.(string); ok {
				out[k] = cut(d, maxSchemaDescription)
			}
		case "properties":
			props, ok := v.(map[string]any)
			if !ok {
				continue
			}
			np := map[string]any{}
			for name, ps := range props {
				if isReadOnly(r, ps) {
					continue
				}
				np[name] = r.schema(ps, depth+1, seen)
			}
			out[k] = np
		case "items", "additionalProperties", "not":
			if sub, ok := v.(map[string]any); ok {
				out[k] = r.schema(sub, depth+1, seen)
			} else {
				out[k] = v
			}
		case "allOf", "anyOf", "oneOf", "prefixItems":
			list, ok := v.([]any)
			if !ok {
				continue
			}
			nl := make([]any, 0, len(list))
			for _, sub := range list {
				nl = append(nl, r.schema(sub, depth+1, seen))
			}
			out[k] = nl
		default:
			out[k] = v
		}
	}
	// OpenAPI 3.0's nullable is JSON Schema's type list.
	if n, _ := m["nullable"].(bool); n {
		if t, ok := out["type"].(string); ok {
			out["type"] = []any{t, "null"}
		}
	}
	// Required names of removed (read-only) properties are dropped too.
	if req, ok := out["required"].([]any); ok {
		props, _ := out["properties"].(map[string]any)
		if props != nil {
			kept := make([]any, 0, len(req))
			for _, n := range req {
				if s, ok := n.(string); ok {
					if _, has := props[s]; has {
						kept = append(kept, s)
					}
				}
			}
			if len(kept) == 0 {
				delete(out, "required")
			} else {
				out["required"] = kept
			}
		}
	}
	return out
}

func isReadOnly(r *resolver, s any) bool {
	m, ok := s.(map[string]any)
	if !ok {
		return false
	}
	if ro, _ := m["readOnly"].(bool); ro {
		return true
	}
	if ref, ok := m["$ref"].(string); ok {
		if t, _, ok := r.lookup(ref); ok {
			ro, _ := t["readOnly"].(bool)
			return ro
		}
	}
	return false
}

func cut(s string, n int) string {
	s = strings.TrimSpace(s)
	if len([]rune(s)) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n-1])) + "…"
}
