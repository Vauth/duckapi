package openai

import (
	"context"
	"encoding/json"
	"testing"

	"duckapi/internal/duck"
)

var testTools = []Tool{{
	Type: "function",
	Function: ToolFunction{
		Name:       "get_order_status",
		Parameters: json.RawMessage(`{"type":"object","properties":{"order_id":{"type":"string"}}}`),
	},
}}

func TestParseToolCalls(t *testing.T) {
	cases := []struct {
		name string
		text string
		ok   bool
	}{
		{"contracted", `{"tool_calls": [{"name": "get_order_status", "arguments": {"order_id": "8451"}}]}`, true},
		{"compact", `{"tool_calls":[{"name":"get_order_status","arguments":{"order_id":"777"}}]}`, true},
		{"prose around", "I'll look that up.\n\n{\"tool_calls\": [{\"name\": \"get_order_status\", \"arguments\": {\"order_id\": \"1\"}}]}", true},
		{"fenced", "```json\n{\"tool_calls\": [{\"name\": \"get_order_status\", \"arguments\": {\"order_id\": \"2\"}}]}\n```", true},
		{"unknown tool", `{"tool_calls": [{"name": "delete_all", "arguments": {}}]}`, false},
		{"plain text", `Your order is on its way.`, false},
		{"empty", ``, false},
	}
	for _, c := range cases {
		calls, ok := parseToolCalls(c.text, testTools)
		if ok != c.ok {
			t.Errorf("%s: ok = %v, want %v", c.name, ok, c.ok)
			continue
		}
		if ok {
			if calls[0].Function.Name != "get_order_status" {
				t.Errorf("%s: wrong tool %q", c.name, calls[0].Function.Name)
			}
			if !json.Valid([]byte(calls[0].Function.Arguments)) {
				t.Errorf("%s: arguments not valid JSON: %q", c.name, calls[0].Function.Arguments)
			}
		}
	}
}

func TestNormaliseArguments(t *testing.T) {
	if got := normaliseArguments(json.RawMessage(`{"a": 1}`)); got != `{"a":1}` {
		t.Errorf("object: got %s", got)
	}
	if got := normaliseArguments(json.RawMessage(`"{\"a\": 1}"`)); got != `{"a":1}` {
		t.Errorf("string json: got %s", got)
	}
	if got := normaliseArguments(nil); got != "{}" {
		t.Errorf("empty: got %s", got)
	}
}

func TestLooksLikeRefusal(t *testing.T) {
	if !looksLikeRefusal("I can’t access that order system here.") {
		t.Error("curly apostrophe refusal not detected")
	}
	if !looksLikeRefusal("I don't have access to that tool.") {
		t.Error("ascii refusal not detected")
	}
	if looksLikeRefusal("Your order 8451 shipped yesterday and arrives Thursday.") {
		t.Error("normal answer flagged as refusal")
	}
}

func TestConvertMessages(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "system", Content: json.RawMessage(`"Be brief."`)},
		{Role: "user", Content: json.RawMessage(`"My name is Rian."`)},
		{Role: "assistant", Content: json.RawMessage(`"Hello Rian."`)},
		{Role: "user", Content: json.RawMessage(`"What is my name?"`)},
	}
	out, sysText, errMsg := convertMessages(context.Background(), msgs)
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if sysText != "Be brief." {
		t.Errorf("sysText = %q", sysText)
	}
	if len(out) != 3 || out[0].Text() != "My name is Rian." || out[1].Role != "assistant" || out[2].Text() != "What is my name?" {
		t.Errorf("messages = %+v", out)
	}
}

func TestConvertToolRoundTrip(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"Check order 8451."`)},
		{Role: "assistant", ToolCalls: []ToolCall{{
			ID: "call-1", Type: "function",
			Function: ToolCallFunction{Name: "get_order_status", Arguments: `{"order_id":"8451"}`},
		}}},
		{Role: "tool", ToolCallID: "call-1", Content: json.RawMessage(`"shipped"`)},
		{Role: "user", Content: json.RawMessage(`"When does it arrive?"`)},
	}
	out, _, errMsg := convertMessages(context.Background(), msgs)
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if len(out) != 4 {
		t.Fatalf("messages len = %d", len(out))
	}
	if out[2].Role != "user" || out[2].Content != "Tool result for call call-1: shipped" {
		t.Errorf("tool message = %+v", out[2])
	}
}

func TestStripBuiltins(t *testing.T) {
	res := &duck.Result{Text: `answer<citation src="1"></citation>`, Images: []string{"x"},
		Citations: []duck.Citation{{ID: 1}}, Builtins: []string{"GenerateImage"}}
	got := stripBuiltins(res, true)
	if len(got.Images) != 0 || len(got.Citations) != 0 || len(got.Builtins) != 0 {
		t.Errorf("artifacts kept: %+v", got)
	}
	if got.Text != "answer" {
		t.Errorf("text = %q", got.Text)
	}
	if !builtinHijack(1, 0, 0) || builtinHijack(0, 0, 0) {
		t.Error("hijack detection wrong")
	}
}
