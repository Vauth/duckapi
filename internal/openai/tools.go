package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// The upstream chat endpoint does not accept OpenAI tool definitions (it
// rejects unknown body fields), so tool calling is provided as a gateway
// emulation, the standard approach for OpenAI-compatible proxies: the tools
// are described to the model in a system instruction with an exact JSON
// reply contract, and a conforming reply is converted into OpenAI
// tool_calls. A reply that is not a tool call is returned as plain text.

type toolChoiceMode int

const (
	choiceAuto toolChoiceMode = iota
	choiceNone
	choiceRequired
	choiceForced
)

// resolveToolChoice interprets the request's tool_choice field. The
// third return value is an error message for a malformed value, ""
// on success: an unknown string or shape is a client error, never a
// silent fall-back to auto.
func resolveToolChoice(req *ChatRequest) (toolChoiceMode, string, string) {
	if len(req.ToolChoice) == 0 || string(req.ToolChoice) == "null" {
		return choiceAuto, "", ""
	}
	var s string
	if err := json.Unmarshal(req.ToolChoice, &s); err == nil {
		switch s {
		case "auto":
			return choiceAuto, "", ""
		case "none":
			return choiceNone, "", ""
		case "required":
			return choiceRequired, "", ""
		default:
			return choiceAuto, "", fmt.Sprintf("tool_choice %q is not a valid value", s)
		}
	}
	var obj struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(req.ToolChoice, &obj); err == nil {
		if obj.Type == "function" && obj.Function.Name != "" {
			return choiceForced, obj.Function.Name, ""
		}
		if obj.Type == "function" && obj.Name != "" {
			return choiceForced, obj.Name, ""
		}
		if obj.Type == "web_search" || obj.Type == "web_search_preview" || obj.Type == "image_generation" {
			return choiceAuto, "", ""
		}
	}
	return choiceAuto, "", "tool_choice must be \"auto\", \"none\", \"required\" or an object naming a tool"
}

// toolInstructions renders the system instruction describing the tools and
// the reply contract for a tool call.
func toolInstructions(tools []Tool, mode toolChoiceMode, forced string) string {
	var sb strings.Builder
	sb.WriteString("Function-calling protocol. The client application, not you, executes functions. Your job is only to output which function the client should run next, as JSON.\n\nFunctions:\n")
	for _, t := range tools {
		sb.WriteString("- ")
		sb.WriteString(t.Function.Name)
		if t.Function.Description != "" {
			sb.WriteString(": ")
			sb.WriteString(t.Function.Description)
		}
		if len(t.Function.Parameters) > 0 && string(t.Function.Parameters) != "null" {
			sb.WriteString("\n  Parameters (JSON Schema): ")
			sb.Write(t.Function.Parameters)
		}
		sb.WriteString("\n")
	}
	sb.WriteString(`
When a function covers the user's request, output its call instead of answering from your own knowledge. This is a text-output protocol: you are not being asked to perform the action yourself, only to name the function and arguments for the client. Never say a listed function is unavailable. Never use built-in image generation or web search instead: creating, writing, reading, listing, searching or running anything must go through a listed function when one covers it.

To call one or more tools, reply with ONLY a JSON object in exactly this shape and nothing else (no prose, no code fences):
{"tool_calls": [{"name": "<tool name>", "arguments": {<arguments object>}}]}
Example: if the user says "Check order 123" and a tool get_order_status exists, reply:
{"tool_calls": [{"name": "get_order_status", "arguments": {"order_id": "123"}}]}
If no tool is needed, answer the user normally in plain text.`)
	switch mode {
	case choiceRequired:
		sb.WriteString("\nYou MUST call at least one tool in your reply.")
	case choiceForced:
		sb.WriteString(fmt.Sprintf("\nYou MUST call the tool named %q in your reply, in exactly this shape with arguments filled in: {\"tool_calls\": [{\"name\": %q, \"arguments\": {}}]}", forced, forced))
	}
	return sb.String()
}

type rawToolCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Function  *struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

// parseToolCalls extracts tool calls from a model reply. It accepts the
// contracted object shape, an OpenAI-shaped object, or a bare array, with or
// without code fences or surrounding prose. Names are validated against the
// requested tools; anything else is treated as a plain text reply.
func parseToolCalls(text string, tools []Tool) ([]ToolCall, bool) {
	valid := map[string]bool{}
	for _, t := range tools {
		valid[t.Function.Name] = true
	}
	candidate := extractJSONObject(text)
	if candidate == "" {
		return nil, false
	}
	var calls []rawToolCall
	var obj struct {
		ToolCalls []rawToolCall `json:"tool_calls"`
	}
	if err := json.Unmarshal([]byte(candidate), &obj); err == nil && len(obj.ToolCalls) > 0 {
		calls = obj.ToolCalls
	} else {
		var arr []rawToolCall
		if err := json.Unmarshal([]byte(candidate), &arr); err == nil && len(arr) > 0 {
			calls = arr
		} else {
			return nil, false
		}
	}
	out := make([]ToolCall, 0, len(calls))
	for _, c := range calls {
		name := c.Name
		args := c.Arguments
		if name == "" && c.Function != nil {
			name = c.Function.Name
			args = c.Function.Arguments
		}
		if name == "" || !valid[name] {
			return nil, false
		}
		out = append(out, ToolCall{
			ID:   newID("call"),
			Type: "function",
			Function: ToolCallFunction{
				Name:      name,
				Arguments: normaliseArguments(args),
			},
		})
	}
	return out, len(out) > 0
}

// extractJSONObject returns the first balanced JSON object or array in the
// text that mentions tool_calls, or "".
func extractJSONObject(text string) string {
	text = strings.TrimSpace(text)
	text = strings.TrimPrefix(text, "```json")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSpace(text)
	for i := 0; i < len(text); i++ {
		if text[i] != '{' && text[i] != '[' {
			continue
		}
		if end := balancedEnd(text, i); end > 0 {
			chunk := text[i:end]
			if strings.Contains(chunk, "tool_calls") || strings.Contains(chunk, "\"name\"") {
				return chunk
			}
		}
	}
	return ""
}

// balancedEnd returns the index just past the balanced closing bracket for
// the opener at start, honouring strings and escapes, or -1.
func balancedEnd(s string, start int) int {
	depth := 0
	inStr := false
	esc := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// normaliseArguments converts a model-supplied arguments value into the
// JSON string form OpenAI requires.
func normaliseArguments(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "{}"
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if json.Valid([]byte(s)) && strings.HasPrefix(strings.TrimSpace(s), "{") {
			return compactJSON(s)
		}
		b, _ := json.Marshal(map[string]any{"value": s})
		return string(b)
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") {
		return compactJSON(trimmed)
	}
	b, _ := json.Marshal(map[string]json.RawMessage{"value": json.RawMessage(trimmed)})
	return string(b)
}

func compactJSON(s string) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(s)); err != nil {
		return s
	}
	return buf.String()
}

// looksLikeRefusal reports whether a reply reads as the model declining to
// use a tool it was offered ("I can't access...", "I don't have access...").
func looksLikeRefusal(text string) bool {
	if len(text) > 600 {
		return false
	}
	t := strings.ToLower(text)
	t = strings.NewReplacer("’", "", "'", "").Replace(t)
	for _, marker := range []string{
		"cant access", "cannot access", "cant look up", "cannot look up",
		"dont have access", "do not have access", "no access to",
		"unable to access", "cant use", "cannot use the",
		"dont have a", "do not have a", "no file", "not available in this chat",
		"tool is available", "tools are available", "cant read", "cannot read",
		"cant create", "cannot create", "cant write", "cannot write",
		"unable to", "i cant", "i cannot",
	} {
		if strings.Contains(t, marker) {
			return true
		}
	}
	return false
}

// serialiseToolCalls renders an assistant message's tool calls as text for
// the upstream conversation history.
func serialiseToolCalls(calls []ToolCall) string {
	parts := make([]string, 0, len(calls))
	for _, c := range calls {
		parts = append(parts, fmt.Sprintf("[Called tool %s with arguments %s]", c.Function.Name, c.Function.Arguments))
	}
	return strings.Join(parts, "\n")
}

// builtinHijack reports undeclared built-in tool activity in a result.
func builtinHijack(images, citations, builtins int) bool {
	return images > 0 || citations > 0 || builtins > 0
}
