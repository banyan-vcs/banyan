package api_test

// The contract's oracle: a validator for the JSON Schema subset the
// generator emits, strict about one thing a library would let pass. A
// schema of type object admits only the properties it declares, so a field
// the server answers and the IDL does not name fails the test. That drift
// is what the contract tests exist to catch.
//
// The subset is $ref, type, enum, properties, required, items and
// additionalProperties, plus the byte and binary formats.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// validate checks value against schema and returns every problem it finds,
// each prefixed by where it is.
func validate(schemas map[string]any, schema, value any, where string) []string {
	if m, ok := schema.(map[string]any); ok {
		if ref, ok := m["$ref"].(string); ok {
			name := strings.TrimPrefix(ref, "#/components/schemas/")
			target, ok := schemas[name]
			if !ok {
				return []string{where + ": $ref " + ref + " does not resolve"}
			}
			return validate(schemas, target, value, where)
		}
	}
	m, _ := schema.(map[string]any)
	if m == nil {
		return nil // free-form
	}
	if enum, ok := isList(m["enum"]); ok {
		for _, e := range enum {
			if fmt.Sprint(e) == fmt.Sprint(value) {
				return nil
			}
		}
		return []string{fmt.Sprintf("%s: %v is not one of %v", where, value, enum)}
	}
	if typ, _ := m["type"].(string); typ != "" {
		if value == nil || !hasType(typ, value) {
			return []string{fmt.Sprintf("%s: %s, want %s", where, typeOf(value), typ)}
		}
	}
	if raw, ok := value.(string); ok {
		switch m["format"] {
		case "byte":
			if _, err := base64.StdEncoding.DecodeString(raw); err != nil {
				return []string{where + ": not base64 (" + m["format"].(string) + ")"}
			}
		case "int64":
			if _, err := json.Number(raw).Int64(); err != nil {
				return []string{where + ": not an int64 string"}
			}
		}
	}
	switch v := value.(type) {
	case map[string]any:
		props, _ := m["properties"].(map[string]any)
		additional, hasAdditional := m["additionalProperties"]
		if len(props) == 0 && !hasAdditional {
			return nil // free-form object
		}
		var problems []string
		for _, name := range listOfKeys(m["required"]) {
			if _, ok := v[name]; !ok {
				problems = append(problems, where+": missing required property "+name)
			}
		}
		for _, name := range sortedKeysOf(v) {
			prop, declared := props[name]
			if !declared {
				if !hasAdditional || additional == false {
					problems = append(problems, where+": undeclared property "+name)
					continue
				}
				prop = additional
			}
			problems = append(problems, validate(schemas, prop, v[name], where+"."+name)...)
		}
		return problems
	case []any:
		var problems []string
		for i, e := range v {
			problems = append(problems, validate(schemas, m["items"], e, fmt.Sprintf("%s[%d]", where, i))...)
		}
		return problems
	}
	return nil
}

func hasType(typ string, v any) bool {
	switch typ {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number", "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		if typ == "number" {
			_, err := n.Float64()
			return err == nil
		}
		_, err := n.Int64()
		return err == nil
	}
	return false
}

func typeOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

func isList(v any) ([]any, bool) {
	l, ok := v.([]any)
	return l, ok
}

// list answers v as a slice, empty when it is not one.
func list(v any) []any {
	l, _ := v.([]any)
	return l
}

func listOfKeys(v any) []string {
	var out []string
	for _, e := range list(v) {
		out = append(out, e.(string))
	}
	return out
}

func sortedKeysOf(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestValidatorCatchesWhatItExistsFor(t *testing.T) {
	// The server's shape decoded the way the tests decode it.
	decode := func(s string) any {
		var v any
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	schemas := map[string]any{
		"Ref": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}},
		"X": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"a":  map[string]any{"type": "string"},
				"n":  map[string]any{"type": "integer", "format": "int64"},
				"e":  map[string]any{"enum": []any{"read", "write"}},
				"r":  map[string]any{"$ref": "#/components/schemas/Ref"},
				"l":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"m":  map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"b":  map[string]any{"type": "string", "format": "byte"},
				"ff": map[string]any{"type": "object"},
			},
			"required": []any{"a", "n"},
		},
	}
	good := decode(`{"a":"x","n":9007199254740993,"e":"read","r":{"name":"n"},"l":["p"],"m":{"k":"v"},"b":"eA==","ff":{"any":1}}`)
	if problems := validate(schemas, map[string]any{"$ref": "#/components/schemas/X"}, good, "body"); len(problems) != 0 {
		t.Errorf("a conforming value failed: %v", problems)
	}
	bad := []struct {
		name  string
		value string
		want  string
	}{
		{"undeclared field", `{"a":"x","n":1,"extra":true}`, "undeclared property extra"},
		{"missing required", `{"n":1}`, "missing required property a"},
		{"wrong type", `{"a":1,"n":1}`, "body.a: number, want string"},
		{"fractional integer", `{"a":"x","n":1.5}`, "body.n: number, want integer"},
		{"bad enum", `{"a":"x","n":1,"e":"admin"}`, "not one of"},
		{"null array", `{"a":"x","n":1,"l":null}`, "body.l: null, want array"},
		{"array item", `{"a":"x","n":1,"l":[1]}`, "body.l[0]: number, want string"},
		{"map value", `{"a":"x","n":1,"m":{"k":1}}`, "body.m.k: number, want string"},
		{"ref member", `{"a":"x","n":1,"r":{"name":1}}`, "body.r.name: number, want string"},
		{"ref extra member", `{"a":"x","n":1,"r":{"nope":1}}`, "body.r: undeclared property nope"},
		{"not base64", `{"a":"x","n":1,"b":"***"}`, "not base64"},
		{"not an object", `[]`, "body: array, want object"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			problems := validate(schemas, map[string]any{"$ref": "#/components/schemas/X"}, decode(tc.value), "body")
			if len(problems) != 1 || !strings.Contains(problems[0], tc.want) {
				t.Fatalf("problems = %v, want one containing %q", problems, tc.want)
			}
		})
	}
	if problems := validate(schemas, map[string]any{"$ref": "#/components/schemas/Missing"}, good, "body"); len(problems) != 1 {
		t.Errorf("a dangling $ref must be one problem, got %v", problems)
	}
}
