package openai

import (
	"encoding/json"
	"regexp"
	"strings"
)

var schemaNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// JSON mode emulation: response_format parsing, the instruction, and
// extraction of the model's JSON reply.

// respFormat is a parsed response_format field.
type respFormat struct {
	Type   string
	Name   string
	Schema json.RawMessage
}

func (rf respFormat) active() bool {
	return rf.Type == "json_object" || rf.Type == "json_schema"
}

// parseResponseFormat decodes response_format. The second return value is
// an error message, "" on success.
func parseResponseFormat(raw json.RawMessage) (respFormat, string) {
	if len(raw) == 0 || string(raw) == "null" {
		return respFormat{}, ""
	}
	var wire struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.Type == "" {
		return respFormat{}, "response_format must be an object with a type"
	}
	switch wire.Type {
	case "text":
		return respFormat{}, ""
	case "json_object":
		return respFormat{Type: "json_object"}, ""
	case "json_schema":
		if !schemaNameRe.MatchString(wire.JSONSchema.Name) {
			return respFormat{}, "response_format json_schema name must match ^[a-zA-Z0-9_-]{1,64}$"
		}
		if len(wire.JSONSchema.Schema) == 0 {
			return respFormat{}, "response_format json_schema requires a schema"
		}
		var schemaObj map[string]json.RawMessage
		if json.Unmarshal(wire.JSONSchema.Schema, &schemaObj) != nil {
			return respFormat{}, "response_format json_schema schema must be a JSON object"
		}
		return respFormat{Type: "json_schema", Name: wire.JSONSchema.Name,
			Schema: wire.JSONSchema.Schema}, ""
	}
	return respFormat{}, "unsupported response_format type " + wire.Type
}

// jsonInstruction is the system instruction that emulates JSON mode.
func jsonInstruction(rf respFormat) string {
	if rf.Type == "json_schema" {
		return "Reply with a single JSON value and nothing else — no prose, " +
			"no code fences. The value must conform to this JSON schema:\n" +
			string(rf.Schema)
	}
	return "Reply with a single JSON object and nothing else — no prose, " +
		"no code fences."
}

// extractJSONValue returns the first balanced, valid JSON object or
// array in the text, or "".
func extractJSONValue(text string) string {
	text = strings.TrimSpace(text)
	text = strings.TrimPrefix(text, "```json")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSpace(text)
	for i := 0; i < len(text); i++ {
		if text[i] != '{' && text[i] != '[' {
			continue
		}
		if end := balancedEnd(text, i); end > 0 {
			if chunk := text[i:end]; json.Valid([]byte(chunk)) {
				return chunk
			}
		}
	}
	return ""
}

// validJSONReply extracts and validates the JSON value in a model reply.
func validJSONReply(text string, rf respFormat) (string, bool) {
	cand := extractJSONValue(text)
	if cand == "" {
		return "", false
	}
	if rf.Type == "json_object" && !strings.HasPrefix(cand, "{") {
		return "", false
	}
	return cand, true
}
