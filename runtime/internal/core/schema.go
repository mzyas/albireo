package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

const maxSchemaDepth = 16

// ValidateToolInput parses raw JSON arguments (or validates an already-decoded map)
// against a tool's JSON Schema, applying defaults and returning the normalized object map.
func ValidateToolInput(schema map[string]any, raw json.RawMessage) (map[string]any, error) {
	var parsed any
	if len(bytes.TrimSpace(raw)) == 0 {
		parsed = map[string]any{}
	} else {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&parsed); err != nil {
			return nil, fmt.Errorf("input must be valid JSON")
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			return nil, fmt.Errorf("input contains trailing JSON data")
		}
	}
	return ValidateToolInputMap(schema, parsed)
}

// ValidateToolInputMap validates a decoded value against a root object JSON Schema.
func ValidateToolInputMap(schema map[string]any, val any) (map[string]any, error) {
	obj, ok := val.(map[string]any)
	if !ok || obj == nil {
		return nil, fmt.Errorf("expected object")
	}
	if bad, hasInvalid := obj["__invalid_json"]; hasInvalid {
		return nil, fmt.Errorf("malformed tool JSON arguments: %v", bad)
	}
	if schema == nil {
		return cloneInputMap(obj), nil
	}
	norm, err := validateValue(schema, obj, "$", 0)
	if err != nil {
		return nil, err
	}
	normObj, ok := norm.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected object")
	}
	return normObj, nil
}

// SanitizeToolJsonSchema produces a clean JSON Schema object suitable for LLM tool specs
// from untrusted remote tool metadata (always normalized to an object schema without $schema).
func SanitizeToolJsonSchema(raw map[string]any) map[string]any {
	if raw == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	cloned, _ := cloneSchemaValue(raw).(map[string]any)
	if cloned == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	delete(cloned, "$schema")
	if _, hasType := cloned["type"]; !hasType {
		cloned["type"] = "object"
	}
	if typ, ok := cloned["type"].(string); ok && typ == "object" {
		if props, ok := cloned["properties"].(map[string]any); !ok || props == nil {
			cloned["properties"] = map[string]any{}
		}
	}
	return cloned
}

func cloneSchemaValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cloneSchemaValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cloneSchemaValue(item)
		}
		return out
	case []string:
		out := make([]string, len(x))
		copy(out, x)
		return out
	default:
		return v
	}
}

func validateValue(schema map[string]any, val any, path string, depth int) (any, error) {
	if depth > maxSchemaDepth {
		return val, nil
	}
	if schema == nil {
		return val, nil
	}
	// Intentionally ignore "pattern" regexes to uphold ReDoS immunity.

	if branches, hasAny := toAnySlice(schema["anyOf"]); hasAny && len(branches) > 0 {
		for _, br := range branches {
			sub, _ := br.(map[string]any)
			if norm, err := validateValue(sub, val, path, depth+1); err == nil {
				return norm, nil
			}
		}
		return nil, fmt.Errorf("%s: value does not match anyOf schema", path)
	}
	if branches, hasOne := toAnySlice(schema["oneOf"]); hasOne && len(branches) > 0 {
		for _, br := range branches {
			sub, _ := br.(map[string]any)
			if norm, err := validateValue(sub, val, path, depth+1); err == nil {
				return norm, nil
			}
		}
		return nil, fmt.Errorf("%s: value does not match oneOf schema", path)
	}
	if constVal, hasConst := schema["const"]; hasConst {
		if !jsonEqual(val, constVal) {
			return nil, fmt.Errorf("%s: value must equal const", path)
		}
		return val, nil
	}

	// Check explicit or inferred type.
	if rawType, hasType := schema["type"]; hasType {
		if err := checkType(rawType, val, path); err != nil {
			return nil, err
		}
	} else if props, hasProps := schema["properties"].(map[string]any); hasProps && props != nil {
		if err := checkType("object", val, path); err != nil {
			return nil, err
		}
	} else if _, hasItems := schema["items"]; hasItems {
		if err := checkType("array", val, path); err != nil {
			return nil, err
		}
	}

	// Check enum
	if enumSlice, hasEnum := toAnySlice(schema["enum"]); hasEnum {
		matched := false
		for _, candidate := range enumSlice {
			if jsonEqual(val, candidate) {
				matched = true
				break
			}
		}
		if !matched {
			return nil, fmt.Errorf("%s: value must match one of the allowed enum values", path)
		}
	}

	switch v := val.(type) {
	case string:
		runeLen := len([]rune(v))
		if minLen, ok := asSchemaInt(schema["minLength"]); ok && runeLen < minLen {
			return nil, fmt.Errorf("%s: string length %d is less than minLength %d", path, runeLen, minLen)
		}
		if maxLen, ok := asSchemaInt(schema["maxLength"]); ok && runeLen > maxLen {
			return nil, fmt.Errorf("%s: string length %d exceeds maxLength %d", path, runeLen, maxLen)
		}
		return v, nil

	case json.Number, float64, int, int64:
		f, ok := toFloat64(v)
		if !ok {
			return nil, fmt.Errorf("%s: expected number", path)
		}
		if minVal, ok := toFloat64(schema["minimum"]); ok && f < minVal {
			return nil, fmt.Errorf("%s: value %v is less than minimum %v", path, f, minVal)
		}
		if maxVal, ok := toFloat64(schema["maximum"]); ok && f > maxVal {
			return nil, fmt.Errorf("%s: value %v exceeds maximum %v", path, f, maxVal)
		}
		if exMin, ok := toFloat64(schema["exclusiveMinimum"]); ok && f <= exMin {
			return nil, fmt.Errorf("%s: value %v must be > %v", path, f, exMin)
		}
		if exMax, ok := toFloat64(schema["exclusiveMaximum"]); ok && f >= exMax {
			return nil, fmt.Errorf("%s: value %v must be < %v", path, f, exMax)
		}
		// Normalize json.Number to int64 when integral else float64
		if num, isNum := v.(json.Number); isNum {
			if !strings.ContainsAny(num.String(), ".eE") {
				if i, err := num.Int64(); err == nil {
					return i, nil
				}
			}
			return f, nil
		}
		return v, nil

	case []any:
		if minItems, ok := asSchemaInt(schema["minItems"]); ok && len(v) < minItems {
			return nil, fmt.Errorf("%s: array length %d is less than minItems %d", path, len(v), minItems)
		}
		if maxItems, ok := asSchemaInt(schema["maxItems"]); ok && len(v) > maxItems {
			return nil, fmt.Errorf("%s: array length %d exceeds maxItems %d", path, len(v), maxItems)
		}
		itemSchema, _ := schema["items"].(map[string]any)
		out := make([]any, len(v))
		for i, elem := range v {
			normElem, err := validateValue(itemSchema, elem, fmt.Sprintf("%s[%d]", path, i), depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = normElem
		}
		return out, nil

	case map[string]any:
		out := make(map[string]any, len(v))
		props, _ := schema["properties"].(map[string]any)
		for k, propVal := range v {
			var propSchema map[string]any
			if props != nil {
				propSchema, _ = props[k].(map[string]any)
			}
			if propSchema == nil {
				if addProp, hasAdd := schema["additionalProperties"].(bool); hasAdd && !addProp {
					return nil, fmt.Errorf("%s: unrecognized property %q", path, k)
				}
				if addSchema, ok := schema["additionalProperties"].(map[string]any); ok {
					propSchema = addSchema
				}
			}
			normProp, err := validateValue(propSchema, propVal, path+"."+k, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = normProp
		}

		// Apply schema defaults for omitted properties
		if props != nil {
			for k, rawPropSchema := range props {
				if _, present := out[k]; present {
					continue
				}
				propSchema, ok := rawPropSchema.(map[string]any)
				if !ok || propSchema == nil {
					continue
				}
				if defVal, hasDef := propSchema["default"]; hasDef {
					out[k] = defVal
				}
			}
		}

		// Check required fields
		if reqSlice, ok := toStringSlice(schema["required"]); ok {
			for _, reqName := range reqSlice {
				if _, present := out[reqName]; !present {
					return nil, fmt.Errorf("%s: missing required property %q", path, reqName)
				}
			}
		}
		return out, nil

	default:
		return val, nil
	}
}

func checkType(rawType any, val any, path string) error {
	var allowed []string
	switch t := rawType.(type) {
	case string:
		allowed = []string{t}
	case []string:
		allowed = t
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok {
				allowed = append(allowed, s)
			}
		}
	default:
		return nil
	}
	for _, typ := range allowed {
		if matchesJSONType(typ, val) {
			return nil
		}
	}
	return fmt.Errorf("%s: expected %s", path, strings.Join(allowed, " | "))
}

func matchesJSONType(typ string, val any) bool {
	switch typ {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "object":
		m, ok := val.(map[string]any)
		return ok && m != nil
	case "array":
		switch val.(type) {
		case []any, []string:
			return true
		default:
			return false
		}
	case "number":
		_, ok := toFloat64(val)
		return ok
	case "integer":
		switch x := val.(type) {
		case int, int64:
			return true
		case float64:
			return !math.IsNaN(x) && !math.IsInf(x, 0) && math.Trunc(x) == x
		case json.Number:
			if _, err := x.Int64(); err == nil {
				return true
			}
			if f, err := x.Float64(); err == nil {
				return !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
			}
			return false
		default:
			return false
		}
	default:
		return true
	}
}

func toFloat64(val any) (float64, bool) {
	switch x := val.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func asSchemaInt(val any) (int, bool) {
	switch x := val.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if math.Trunc(x) == x {
			return int(x), true
		}
		return 0, false
	case json.Number:
		if i, err := strconv.Atoi(x.String()); err == nil {
			return i, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func toAnySlice(val any) ([]any, bool) {
	switch s := val.(type) {
	case []any:
		return s, true
	case []string:
		out := make([]any, len(s))
		for i, v := range s {
			out[i] = v
		}
		return out, true
	default:
		return nil, false
	}
}

func toStringSlice(val any) ([]string, bool) {
	switch s := val.(type) {
	case []string:
		return s, true
	case []any:
		out := make([]string, 0, len(s))
		for _, v := range s {
			if str, ok := v.(string); ok {
				out = append(out, str)
			}
		}
		return out, true
	default:
		return nil, false
	}
}

func jsonEqual(a, b any) bool {
	if fa, okA := toFloat64(a); okA {
		if fb, okB := toFloat64(b); okB {
			return fa == fb
		}
	}
	return fmt.Sprintf("%T:%v", a, a) == fmt.Sprintf("%T:%v", b, b)
}

func cloneInputMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
