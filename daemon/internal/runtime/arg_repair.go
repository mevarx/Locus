package runtime

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
)

const (
	maxRepairDepth      = 24
	maxSchemaIterations = 128
	maxJSONParseDepth   = 64
)

type schemaOption struct {
	kinds []string
	form  map[string]any
}

// RepairToolArgs decodes JSON-encoded object or array strings inside args strictly
// where the declared JSON Schema expects an object or array (and never where a
// string branch is allowed). Returns the original map unchanged if nothing was repaired.
// Returned paths contain JSON path locations only — never argument values.
func RepairToolArgs(args map[string]any, schema any) (map[string]any, []string) {
	if len(args) == 0 || schema == nil {
		return args, nil
	}
	schemaMap := normalizeSchemaMap(schema)
	if len(schemaMap) == 0 {
		return args, nil
	}
	defs, _ := schemaMap["$defs"].(map[string]any)
	legacyDefs, _ := schemaMap["definitions"].(map[string]any)
	if len(defs) == 0 && len(legacyDefs) > 0 {
		defs = legacyDefs
	}

	var repaired []string
	fixed := decodeArgValue(args, []map[string]any{schemaMap}, "$", 0, defs, legacyDefs, &repaired)
	if len(repaired) == 0 {
		return args, nil
	}
	if out, ok := fixed.(map[string]any); ok {
		return out, repaired
	}
	return args, nil
}

func normalizeSchemaMap(schema any) map[string]any {
	if schema == nil {
		return nil
	}
	if m, ok := schema.(map[string]any); ok {
		return m
	}
	b, err := json.Marshal(schema)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return out
}

func parseStrictJSON(text string) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	val, err := decodeStrictToken(dec, 0)
	if err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return val, true
}

func decodeStrictToken(dec *json.Decoder, depth int) (any, error) {
	if depth > maxJSONParseDepth {
		return nil, fmt.Errorf("json nesting depth exceeded")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := make(map[string]any)
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, fmt.Errorf("non-string object key")
				}
				if _, dup := obj[key]; dup {
					return nil, fmt.Errorf("duplicate key")
				}
				val, err := decodeStrictToken(dec, depth+1)
				if err != nil {
					return nil, err
				}
				obj[key] = val
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim('}') {
				return nil, fmt.Errorf("unterminated object")
			}
			return obj, nil
		case '[':
			arr := make([]any, 0)
			for dec.More() {
				val, err := decodeStrictToken(dec, depth+1)
				if err != nil {
					return nil, err
				}
				arr = append(arr, val)
			}
			endTok, err := dec.Token()
			if err != nil || endTok != json.Delim(']') {
				return nil, fmt.Errorf("unterminated array")
			}
			return arr, nil
		default:
			return nil, fmt.Errorf("unexpected delimiter %v", t)
		}
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return nil, fmt.Errorf("non-finite number")
		}
		return t, nil
	case string, bool, nil:
		return t, nil
	default:
		return nil, fmt.Errorf("unexpected token %T", tok)
	}
}

func resolveLocalRef(ref string, defs, legacyDefs map[string]any) (map[string]any, bool) {
	var name string
	var table map[string]any
	switch {
	case strings.HasPrefix(ref, "#/$defs/"):
		name = strings.TrimPrefix(ref, "#/$defs/")
		table = defs
	case strings.HasPrefix(ref, "#/definitions/"):
		name = strings.TrimPrefix(ref, "#/definitions/")
		table = legacyDefs
	default:
		return nil, false
	}
	if table == nil {
		return nil, false
	}
	raw, ok := table[name]
	if !ok {
		return nil, false
	}
	m, ok := raw.(map[string]any)
	return m, ok
}

func extractSchemaKinds(form map[string]any) []string {
	raw, ok := form["type"]
	if !ok || raw == nil {
		return nil
	}
	switch t := raw.(type) {
	case string:
		if t == "" {
			return nil
		}
		return []string{t}
	case []string:
		if len(t) == 0 {
			return nil
		}
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			s, ok := item.(string)
			if !ok || s == "" {
				return nil
			}
			out = append(out, s)
		}
		return out
	default:
		return nil
	}
}

func resolveSchemaOptions(forms []map[string]any, defs, legacyDefs map[string]any) []schemaOption {
	pending := make([]map[string]any, len(forms))
	copy(pending, forms)
	options := make([]schemaOption, 0, len(forms))

	for i := 0; i < maxSchemaIterations; i++ {
		if len(pending) == 0 {
			return options
		}
		form := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if form == nil {
			return nil
		}
		if refRaw, hasRef := form["$ref"]; hasRef {
			ref, ok := refRaw.(string)
			if !ok {
				return nil
			}
			target, ok := resolveLocalRef(ref, defs, legacyDefs)
			if !ok {
				return nil
			}
			pending = append(pending, target)
			continue
		}
		if branchesRaw, ok := form["anyOf"]; ok {
			if !appendBranchForms(&pending, branchesRaw) {
				return nil
			}
			continue
		}
		if branchesRaw, ok := form["oneOf"]; ok {
			if !appendBranchForms(&pending, branchesRaw) {
				return nil
			}
			continue
		}
		kinds := extractSchemaKinds(form)
		if len(kinds) == 0 {
			return nil
		}
		options = append(options, schemaOption{kinds: kinds, form: form})
	}
	// Exceeded iteration bound (e.g. cyclic $ref): fail closed without repairing.
	return nil
}

func appendBranchForms(pending *[]map[string]any, raw any) bool {
	branches, ok := raw.([]any)
	if !ok || len(branches) == 0 {
		return false
	}
	for _, b := range branches {
		bm, ok := b.(map[string]any)
		if !ok {
			return false
		}
		*pending = append(*pending, bm)
	}
	return true
}

func containsKind(kinds []string, want string) bool {
	for _, k := range kinds {
		if k == want {
			return true
		}
	}
	return false
}

func decodeArgValue(
	value any,
	forms []map[string]any,
	path string,
	depth int,
	defs, legacyDefs map[string]any,
	repaired *[]string,
) any {
	if depth > maxRepairDepth || len(forms) == 0 {
		return value
	}
	options := resolveSchemaOptions(forms, defs, legacyDefs)
	if len(options) == 0 {
		return value
	}

	if s, ok := value.(string); ok {
		trimmed := strings.TrimLeft(s, " \t\r\n")
		if trimmed == "" {
			return value
		}
		var expected string
		switch trimmed[0] {
		case '{':
			expected = "object"
		case '[':
			expected = "array"
		default:
			return value
		}
		allowsExpected := false
		for _, opt := range options {
			if containsKind(opt.kinds, "string") {
				return value
			}
			if containsKind(opt.kinds, expected) {
				allowsExpected = true
			}
		}
		if !allowsExpected {
			return value
		}
		parsed, ok := parseStrictJSON(s)
		if !ok {
			return value
		}
		switch expected {
		case "object":
			if _, ok := parsed.(map[string]any); !ok {
				return value
			}
		case "array":
			if _, ok := parsed.([]any); !ok {
				return value
			}
		}
		value = parsed
		*repaired = append(*repaired, path)
	}

	switch typed := value.(type) {
	case []any:
		arrayForms := make([]map[string]any, 0, len(options))
		itemForms := make([]map[string]any, 0, len(options))
		for _, opt := range options {
			if !containsKind(opt.kinds, "array") {
				continue
			}
			if _, hasPrefix := opt.form["prefixItems"]; hasPrefix {
				return value
			}
			arrayForms = append(arrayForms, opt.form)
			if itemMap, ok := opt.form["items"].(map[string]any); ok {
				itemForms = append(itemForms, itemMap)
			} else {
				return value
			}
		}
		if len(arrayForms) == 0 || len(itemForms) == 0 {
			return value
		}
		out := make([]any, len(typed))
		for i, elem := range typed {
			out[i] = decodeArgValue(elem, itemForms, fmt.Sprintf("%s[%d]", path, i), depth+1, defs, legacyDefs, repaired)
		}
		return out

	case map[string]any:
		objForms := make([]map[string]any, 0, len(options))
		for _, opt := range options {
			if containsKind(opt.kinds, "object") {
				objForms = append(objForms, opt.form)
			}
		}
		if len(objForms) == 0 {
			return value
		}
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			out[k] = v
			fieldForms := make([]map[string]any, 0, len(objForms))
			openBranch := false
			for _, obj := range objForms {
				if props, ok := obj["properties"].(map[string]any); ok {
					if propSchema, hasProp := props[k]; hasProp {
						if pm, ok := propSchema.(map[string]any); ok {
							fieldForms = append(fieldForms, pm)
							continue
						}
						openBranch = true
						break
					}
				}
				addProps, hasAdd := obj["additionalProperties"]
				_, hasPat := obj["patternProperties"]
				addFalse := hasAdd && addProps == false
				if !addFalse || hasPat {
					openBranch = true
					break
				}
			}
			if !openBranch && len(fieldForms) > 0 {
				out[k] = decodeArgValue(v, fieldForms, path+"."+k, depth+1, defs, legacyDefs, repaired)
			}
		}
		return out

	default:
		return value
	}
}
