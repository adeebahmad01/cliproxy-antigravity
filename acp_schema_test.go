package main

import (
	"encoding/json"
	"testing"
)

func TestACPSchemaRejection(t *testing.T) {
	tools := []json.RawMessage{
		json.RawMessage(`{"function":{"name":"read","parameters":{
			"required":["path","offset"],
			"properties":{
				"path":{"type":"string"}, "offset":{"type":"integer"},
				"verbose":{"type":"boolean"}, "scale":{"type":"number"},
				"limit":{"type":["integer","null"]}, "empty":{"type":"null"}
			}
		}}}`),
		json.RawMessage(`{"function":{"name":"loose","parameters":{"properties":{
			"value":{}, "mode":{"oneOf":[{"type":"string"}]},
			"options":{"type":"object","required":["nested"]},
			"items":{"type":"array","items":{"type":"integer"}},
			"mixed":{"type":["string","object"]}
		}}}}`),
		json.RawMessage(`{"function":{"name":"noop"}}`),
	}
	call := func(name, args string) openAIToolCall {
		return openAIToolCall{Function: openAIFunctionCallDesc{Name: name, Arguments: args}}
	}
	const invalid = "invalid_parameter_type"
	for _, tc := range []struct {
		name, args, want string
	}{
		{"required before types", `{"path":false}`, "missing_required_parameter"},
		{"zero values and omitted optional", `{"path":"","offset":0}`, ""},
		{"present null is not missing", `{"path":null,"offset":0}`, invalid},
		{"boolean is not integer", `{"path":"a","offset":true}`, invalid},
		{"fraction", `{"path":"a","offset":1.5}`, invalid},
		{"numeric string", `{"path":"a","offset":"1"}`, invalid},
		{"integer is not boolean", `{"path":"a","offset":1,"verbose":0}`, invalid},
		{"boolean is not number", `{"path":"a","offset":1,"scale":false}`, invalid},
		{"scalar values", `{"path":"a","offset":1.0,"verbose":false,"scale":0.5,"empty":null}`, ""},
		{"integer exponent syntax", `{"path":"a","offset":1.5e1}`, ""},
		{"negative integer exponent", `{"path":"a","offset":1e-1000000}`, invalid},
		{"huge integer exponent", `{"path":"a","offset":1e1000000}`, ""},
		{"padded zero fraction exponent", `{"path":"a","offset":1.5e0000000000000000000}`, invalid},
		{"padded zero integer exponent", `{"path":"a","offset":1e-0000000000000000000}`, ""},
		{"trailing zero fraction exponent", `{"path":"a","offset":100e-2}`, ""},
		{"nonzero fraction exponent", `{"path":"a","offset":1e-2}`, invalid},
		{"null only", `{"path":"a","offset":1,"empty":"null"}`, invalid},
		{"union null", `{"path":"a","offset":1,"limit":null}`, ""},
		{"union integer", `{"path":"a","offset":1,"limit":2}`, ""},
		{"union mismatch", `{"path":"a","offset":1,"limit":"2"}`, invalid},
		{"object is not string", `{"path":{},"offset":1}`, invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := []openAIToolCall{call("noop", `{}`), call("read", tc.args)}
			if got := acpSchemaRejection(calls, tools); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("unspecified and complex schemas", func(t *testing.T) {
		calls := []openAIToolCall{call("loose", `{"value":false,"mode":1,"options":{},"items":[true],"mixed":{}}`)}
		if got := acpSchemaRejection(calls, tools); got != "" {
			t.Fatalf("unexpected rejection: %s", got)
		}
	})
}
