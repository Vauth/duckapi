package openai

import (
	"encoding/json"
	"fmt"
)

// Upstream built-in tools and the reasoning effort mapping.

// mapReasoning converts the OpenAI reasoning_effort value to the upstream
// field. The upstream service has two gears: "none" (Fast) and "low"
// (Reasoning); every positive OpenAI effort maps to "low".
func mapReasoning(effort string) (string, string) {
	switch effort {
	case "", "none":
		return "none", ""
	case "minimal", "low", "medium", "high", "xhigh":
		return "low", ""
	default:
		return "", fmt.Sprintf("reasoning_effort %q is not a valid value", effort)
	}
}

// splitTools separates function tools from the upstream built-in tool
// declarations (OpenAI built-in tool types "web_search" and
// "image_generation").
func splitTools(tools []Tool) (functions []Tool, hasSearch, hasImage bool) {
	for _, t := range tools {
		switch t.Type {
		case "web_search", "web_search_preview":
			hasSearch = true
		case "image_generation":
			hasImage = true
		default:
			functions = append(functions, t)
		}
	}
	return functions, hasSearch, hasImage
}

// forcedBuiltin reads a tool_choice that names a built-in tool and returns
// the upstream tool to force ("WebSearch" or "GenerateImage"), or "".
func forcedBuiltin(req *ChatRequest) string {
	if len(req.ToolChoice) == 0 {
		return ""
	}
	var obj struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(req.ToolChoice, &obj); err != nil {
		return ""
	}
	switch obj.Type {
	case "web_search", "web_search_preview":
		return "WebSearch"
	case "image_generation":
		return "GenerateImage"
	}
	return ""
}

// imageMarkdown renders a generated image as a markdown image with an
// inline data URI, the form OpenAI clients render in message content.
func imageMarkdown(b64 string) string {
	return "\n\n![Generated image](data:image/jpeg;base64," + b64 + ")"
}
