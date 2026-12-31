package main

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
)

// Damaged parameter openings seen from Gemini. Each still names the argument
// explicitly; none is accepted by position or for an undeclared key.
var (
	damagedParameterOpen   = regexp.MustCompile(`^<parameter[ \t]+name[ \t]*=[ \t]*(?:"([A-Za-z_][A-Za-z0-9_.-]*)"?|'([A-Za-z_][A-Za-z0-9_.-]*)'?|([A-Za-z_][A-Za-z0-9_.-]*))(?:[ \t]+type[ \t]*=[ \t]*(?:"[^"]*"|'[^']*'|[^\s>]+))*[ \t]*>`)
	shorthandParameterOpen = regexp.MustCompile(`^<([A-Za-z_][A-Za-z0-9_.-]*)">`)
	elementParameterOpen   = regexp.MustCompile(`^<([A-Za-z_][A-Za-z0-9_.-]*)>`)
)

// repairParameterTags rewrites damaged parameter tags in a leading
// <function_calls> block into canonical ones, and collapses a repeated closing
// wrapper. It only touches tags at parameter boundaries, only for arguments the
// invoked tool declares, and only when an explicit closing tag ends the value.
// Values are copied byte for byte. It returns the number of repairs, or zero
// when the block needs anything else; the caller must still parse the result.
func repairParameterTags(response string, tools []json.RawMessage) (string, int) {
	body, ok := strings.CutPrefix(strings.TrimSpace(response), "<function_calls>")
	if !ok {
		return "", 0
	}
	fixes := 0
	body, ok = strings.CutSuffix(body, "</function_calls>")
	if !ok {
		return "", 0
	}
	for {
		inner, again := strings.CutSuffix(strings.TrimRightFunc(body, unicode.IsSpace), "</function_calls>")
		if !again {
			break
		}
		body = inner
		fixes++
	}
	names := toolNamesFromSpecs(tools)
	props := map[string]map[string]json.RawMessage{}
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name       string
				Parameters struct{ Properties map[string]json.RawMessage }
			}
		}
		if json.Unmarshal(raw, &tool) == nil {
			props[tool.Function.Name] = tool.Function.Parameters.Properties
		}
	}
	var b strings.Builder
	b.WriteString("<function_calls>")
	rest := body
	space := func() {
		trimmed := strings.TrimLeftFunc(rest, unicode.IsSpace)
		b.WriteString(rest[:len(rest)-len(trimmed)])
		rest = trimmed
	}
	for space(); rest != ""; space() {
		invoke := invokePattern.FindStringSubmatch(rest)
		if invoke == nil {
			return "", 0
		}
		declared := props[resolveToolName(invoke[1], names)]
		b.WriteString(invoke[0])
		rest = rest[len(invoke[0]):]
		for space(); !strings.HasPrefix(rest, "</invoke>"); space() {
			if m := parameterPattern.FindStringSubmatch(rest); m != nil {
				open := m[0]
				canonKey := m[1]
				if canonKey == "" {
					canonKey = m[2]
				}
				value, after, closed := strings.Cut(rest[len(open):], "</parameter>")
				if !closed || hasMismatchedParameterClose(value, canonKey, declared, parameterSchemaKinds(declared[canonKey])) {
					return "", 0
				}
				b.WriteString(open + value + "</parameter>")
				rest = after
				continue
			}
			key, open, elementClose := "", "", ""
			if m := damagedParameterOpen.FindStringSubmatch(rest); m != nil {
				for _, candidate := range m[1:4] {
					if candidate != "" {
						key = candidate
						break
					}
				}
				open = m[0]
			} else if m := shorthandParameterOpen.FindStringSubmatch(rest); m != nil {
				key, open = m[1], m[0]
			} else if m := elementParameterOpen.FindStringSubmatch(rest); m != nil {
				key, open, elementClose = m[1], m[0], "</"+m[1]+">"
			}
			if _, ok := declared[key]; key == "" || !ok {
				return "", 0
			}
			after := rest[len(open):]
			end, closeLen := strings.Index(after, "</parameter>"), len("</parameter>")
			if elementClose != "" {
				if i := strings.Index(after, elementClose); i >= 0 && (end < 0 || i < end) {
					end, closeLen = i, len(elementClose)
				}
			}
			if end < 0 {
				return "", 0
			}
			value := after[:end]
			for _, marker := range []string{"<invoke", "</invoke", "<parameter", "<function_calls", "</function_calls"} {
				if strings.Contains(value, marker) {
					return "", 0
				}
			}
			if hasMismatchedParameterClose(value, key, declared, parameterSchemaKinds(declared[key])) {
				return "", 0
			}
			b.WriteString(`<parameter name="` + key + `">` + value + "</parameter>")
			rest = after[end+closeLen:]
			fixes++
		}
		b.WriteString("</invoke>")
		rest = rest[len("</invoke>"):]
	}
	if fixes == 0 {
		return "", 0
	}
	b.WriteString("</function_calls>")
	return b.String(), fixes
}
