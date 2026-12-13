package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"duckapi/internal/duck"
)

// buildCompletion converts an upstream result into a chat completion,
// applying tool-call detection when function tools are active, converting
// web search citations to annotations, and appending generated images to
// the content as markdown.
func buildCompletion(model string, res *duck.Result, tools []Tool, toolsActive bool, inputText string, event *Event, stops []string, maxTok int, parallel, legacy bool) *ChatCompletion {
	id := newID("chatcmpl")
	created := time.Now().Unix()

	msg := ChatMessage{Role: "assistant", Annotations: []Annotation{}}
	finish := "stop"
	content := ""
	if toolsActive {
		if calls, ok := parseToolCalls(res.Text, tools); ok {
			calls = limitCalls(calls, parallel)
			if legacy {
				fn := calls[0].Function
				msg.FunctionCall = &fn
				finish = "function_call"
			} else {
				msg.ToolCalls = calls
				finish = "tool_calls"
			}
			event.ToolCall = true
			content = mustJSON(calls)
		}
	}
	if finish != "tool_calls" && finish != "function_call" {
		text, anns := applyCitations(res.Text, res.Citations)
		if len(stops) > 0 || maxTok > 0 {
			var fr string
			text, fr = shapeText(text, stops, maxTok)
			finish = fr
			anns = dropAnnsPast(anns, len([]rune(text)))
		}
		content = text
		for _, img := range res.Images {
			content += imageMarkdown(img)
		}
		msg.Content = jsonString(content)
		if anns != nil {
			msg.Annotations = anns
		}
		if len(res.Builtins) > 0 {
			event.ToolCall = true
		}
	}
	usage := &Usage{
		PromptTokens:     estimateTokens(inputText),
		CompletionTokens: estimateTokens(content),
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return &ChatCompletion{
		ID:      id,
		Object:  "chat.completion",
		Created: created,
		Model:   model,
		Choices: []Choice{{Index: 0, Message: msg, FinishReason: finish}},
		Usage:   usage,
	}
}

func jsonString(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// convertMessages converts an OpenAI message list into upstream messages.
// System and developer texts are returned separately for folding into the
// conversation head. User messages keep their content parts (text, images,
// files); assistant tool calls and tool results are serialised as text,
// the form the upstream conversation takes.
func convertMessages(ctx context.Context, msgs []ChatMessage) (out []duck.Message, sysText string, errMsg string) {
	var systems []string
	totalImages := 0
	totalFiles := 0
	for _, m := range msgs {
		switch m.Role {
		case "system", "developer":
			text, unsupported := m.Text()
			if unsupported {
				return nil, "", "only text content is supported in system messages"
			}
			if text != "" {
				systems = append(systems, text)
			}
		case "assistant":
			text, _ := m.Text()
			if m.Refusal != nil && *m.Refusal != "" && text == "" {
				text = *m.Refusal
			}
			for _, c := range m.ToolCalls {
				if c.Function.Name == "" || (c.Type != "" && c.Type != "function") {
					return nil, "", "assistant tool_calls require a function name and type \"function\""
				}
			}
			if m.FunctionCall != nil {
				call := "[Called tool " + m.FunctionCall.Name + " with arguments " + m.FunctionCall.Arguments + "]"
				if text != "" {
					text += "\n" + call
				} else {
					text = call
				}
			}
			if len(m.ToolCalls) > 0 {
				calls := serialiseToolCalls(m.ToolCalls)
				if text != "" {
					text += "\n" + calls
				} else {
					text = calls
				}
			}
			out = append(out, duck.Message{Role: "assistant", Content: text})
		case "tool":
			if m.ToolCallID == "" {
				return nil, "", "tool messages require tool_call_id"
			}
			text, _ := m.Text()
			out = append(out, duck.Message{Role: "user", Content: "Tool result for call " + m.ToolCallID + ": " + text})
		case "function":
			if m.Name == "" {
				return nil, "", "function messages require name"
			}
			text, _ := m.Text()
			out = append(out, duck.Message{Role: "user", Content: "Function result for " + m.Name + ": " + text})
		case "user":
			blocks, errStr := resolveBlocks(ctx, &m)
			if errStr != "" {
				return nil, "", errStr
			}
			if len(blocks) == 0 {
				return nil, "", "user messages require content"
			}
			for _, b := range blocks {
				if b.Kind == "image" {
					totalImages++
				}
				if b.Kind == "file" {
					totalFiles++
				}
			}
			if totalFiles > 3 {
				return nil, "", "a conversation can carry at most 3 files in total (upstream limit)"
			}
			if totalImages > 5 {
				return nil, "", "a conversation can carry at most 5 images in total (upstream limit)"
			}
			out = append(out, duck.Message{Role: "user", Blocks: blocks})
		default:
			return nil, "", fmt.Sprintf("unsupported message role %q", m.Role)
		}
	}
	if len(out) == 0 {
		return nil, "", "at least one non-system message is required"
	}
	return out, strings.Join(systems, "\n\n"), ""
}

// applySystem prepends the system text to the first user turn.
func applySystem(sysText string, messages []duck.Message) []duck.Message {
	for i, m := range messages {
		if m.Role != "user" {
			continue
		}
		if len(m.Blocks) > 0 {
			blocks := make([]duck.Block, 0, len(m.Blocks)+1)
			blocks = append(blocks, duck.Block{Kind: "text", Text: sysText + "\n\n"})
			messages[i].Blocks = append(blocks, m.Blocks...)
		} else {
			messages[i].Content = sysText + "\n\n" + m.Content
		}
		return messages
	}
	return append([]duck.Message{{Role: "user", Content: sysText}}, messages...)
}

// appendToolReminder puts the tool contract next to the latest request.
func appendToolReminder(messages []duck.Message, mode toolChoiceMode, forced string) []duck.Message {
	reminder := "\n\n[Function-calling protocol: the client executes functions, you only output JSON naming the next function. If a listed function covers this request, reply with ONLY the tool call JSON object. Never say a listed function is unavailable, and never use built-in image generation or web search instead."
	if forced != "" {
		reminder += " You MUST call " + forced + "."
	} else if mode == choiceRequired {
		reminder += " You MUST call at least one listed tool."
	}
	reminder += "]"
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		if len(messages[i].Blocks) > 0 {
			messages[i].Blocks = append(messages[i].Blocks, duck.Block{Kind: "text", Text: reminder})
		} else {
			messages[i].Content += reminder
		}
		return messages
	}
	return messages
}

func limitCalls(calls []ToolCall, parallel bool) []ToolCall {
	if !parallel && len(calls) > 1 {
		return calls[:1]
	}
	return calls
}
