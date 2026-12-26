package main

import (
	"encoding/json"
	"math/big"
)

// acpSchemaRejection checks already parsed batches for opt-in recovery only.
func acpSchemaRejection(calls []openAIToolCall, tools []json.RawMessage) string {
	reason, _ := acpSchemaRejectionAt(calls, tools)
	return reason
}

// acpSchemaRejectionAt also reports the 1-based position of the failing call.
func acpSchemaRejectionAt(calls []openAIToolCall, tools []json.RawMessage) (string, int) {
	type parameters struct {
		Required   []string
		Properties map[string]json.RawMessage
	}
	schemas := make(map[string]parameters, len(tools))
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name       string
				Parameters parameters
			}
		}
		if json.Unmarshal(raw, &tool) == nil && tool.Function.Name != "" {
			schemas[tool.Function.Name] = tool.Function.Parameters
		}
	}
	for index, call := range calls {
		schema, ok := schemas[call.Function.Name]
		if !ok {
			continue
		}
		var args map[string]json.RawMessage
		if json.Unmarshal([]byte(call.Function.Arguments), &args) != nil {
			continue
		}
		for _, key := range schema.Required {
			if _, present := args[key]; !present {
				return "missing_required_parameter", index + 1
			}
		}
		for key, value := range args {
			if property := schema.Properties[key]; property != nil && !acpScalarMatches(property, value) {
				return "invalid_parameter_type", index + 1
			}
		}
	}
	return "", 0
}

func acpScalarMatches(property, value json.RawMessage) bool {
	var schema struct{ Type any }
	if json.Unmarshal(property, &schema) != nil {
		return true
	}
	types, union := schema.Type.([]any)
	if !union {
		types = []any{schema.Type}
	}
	// RawMessage retains the exact number, including fractions that float64 would round.
	first := value[0]
	numeric := first == '-' || first >= '0' && first <= '9'
	for _, kind := range types {
		switch kind {
		case "string":
			if first == '"' {
				return true
			}
		case "boolean":
			if first == 't' || first == 'f' {
				return true
			}
		case "null":
			if first == 'n' {
				return true
			}
		case "number":
			if numeric {
				return true
			}
		case "integer":
			if numeric {
				if n, ok := new(big.Rat).SetString(string(value)); ok && n.IsInt() {
					return true
				}
			}
		default:
			// Leave unspecified, complex and unsupported types to the existing parser.
			return true
		}
	}
	return len(types) == 0
}
