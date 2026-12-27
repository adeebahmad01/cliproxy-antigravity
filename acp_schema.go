package main

import (
	"encoding/json"
	"strconv"
	"strings"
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
			if numeric && jsonNumberIsInteger(string(value)) {
				return true
			}
		default:
			// Leave unspecified, complex and unsupported types to the existing parser.
			return true
		}
	}
	return len(types) == 0
}

// jsonNumberIsInteger checks JSON number syntax without expanding an exponent
// into a giant integer (for example 1e1000000).
func jsonNumberIsInteger(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if s[0] == '-' {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	mantissa, expPart := s, ""
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mantissa, expPart = s[:i], s[i+1:]
	}
	exp := int64(0)
	if expPart != "" {
		sign := int64(1)
		if expPart[0] == '+' {
			expPart = expPart[1:]
		} else if expPart[0] == '-' {
			sign = -1
			expPart = expPart[1:]
		}
		if expPart == "" || !allDigits(expPart) {
			return false
		}
		expPart = strings.TrimLeft(expPart, "0")
		if expPart != "" {
			magnitude := int64(1 << 60)
			if len(expPart) <= 18 {
				n, err := strconv.ParseInt(expPart, 10, 64)
				if err != nil {
					return false
				}
				magnitude = n
			}
			exp = sign * magnitude
		}
	}
	intPart, fracPart := mantissa, ""
	if i := strings.IndexByte(mantissa, '.'); i >= 0 {
		intPart, fracPart = mantissa[:i], mantissa[i+1:]
		if fracPart == "" || !allDigits(fracPart) {
			return false
		}
	}
	if intPart == "" || !allDigits(intPart) {
		return false
	}
	digits := strings.TrimLeft(intPart+fracPart, "0")
	if digits == "" {
		return true
	}
	trailing := len(digits) - len(strings.TrimRight(digits, "0"))
	return exp+int64(trailing) >= int64(len(fracPart))
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
