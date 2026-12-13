// Package openai implements the OpenAI-compatible HTTP API surface
// (https://platform.openai.com/docs/api-reference) on top of the Duck.ai
// client: chat completions with streaming and tool calling, and the models
// endpoints. Request and response shapes follow the OpenAI reference.
package openai

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

// ChatRequest is the POST /v1/chat/completions request body.
type ChatRequest struct {
	Model               string          `json:"model"`
	Messages            []ChatMessage   `json:"messages"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	N                   *int            `json:"n,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitempty"`
	Stop                json.RawMessage `json:"stop,omitempty"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	PresencePenalty     *float64        `json:"presence_penalty,omitempty"`
	FrequencyPenalty    *float64        `json:"frequency_penalty,omitempty"`
	LogitBias           json.RawMessage `json:"logit_bias,omitempty"`
	Logprobs            bool            `json:"logprobs,omitempty"`
	TopLogprobs         *int            `json:"top_logprobs,omitempty"`
	Seed                *int            `json:"seed,omitempty"`
	Tools               []Tool          `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls,omitempty"`
	Functions           []ToolFunction  `json:"functions,omitempty"`
	FunctionCall        json.RawMessage `json:"function_call,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	ResponseFormat      json.RawMessage `json:"response_format,omitempty"`
	Modalities          []string        `json:"modalities,omitempty"`
	Audio               *AudioParams    `json:"audio,omitempty"`
	Metadata            json.RawMessage `json:"metadata,omitempty"`
	Store               *bool           `json:"store,omitempty"`
	ServiceTier         string          `json:"service_tier,omitempty"`
	Prediction          json.RawMessage `json:"prediction,omitempty"`
	User                string          `json:"user,omitempty"`
	SafetyIdentifier    string          `json:"safety_identifier,omitempty"`
	PromptCacheKey      string          `json:"prompt_cache_key,omitempty"`
	Verbosity           string          `json:"verbosity,omitempty"`
}

// AudioParams is the audio output configuration. The upstream cannot
// produce audio, so the field is accepted and validated, and replies
// carry audio:null (see README).
type AudioParams struct {
	// Voice is a voice name or a custom voice object ({"id": "..."}).
	Voice  json.RawMessage `json:"voice"`
	Format string          `json:"format"`
}

// AudioOutput is the audio payload of an assistant message. It is always
// null from this gateway: the upstream produces text only.
type AudioOutput struct {
	ID         string `json:"id"`
	Data       string `json:"data"`
	ExpiresAt  int64  `json:"expires_at"`
	Transcript string `json:"transcript"`
}

// Logprobs is the log-probability payload of a choice. It is always null
// from this gateway: the upstream does not report token probabilities.
type Logprobs struct {
	Content []TokenLogprob `json:"content"`
	Refusal []TokenLogprob `json:"refusal,omitempty"`
}

// TokenLogprob is one token's log probability entry.
type TokenLogprob struct {
	Token       string       `json:"token"`
	Logprob     float64      `json:"logprob"`
	Bytes       []int        `json:"bytes"`
	TopLogprobs []TopLogprob `json:"top_logprobs"`
}

// TopLogprob is one alternative token entry.
type TopLogprob struct {
	Token   string  `json:"token"`
	Logprob float64 `json:"logprob"`
	Bytes   []int   `json:"bytes"`
}

// StreamOptions controls streaming responses.
type StreamOptions struct {
	IncludeUsage       bool  `json:"include_usage,omitempty"`
	IncludeObfuscation *bool `json:"include_obfuscation,omitempty"`
}

// ChatMessage is one message in a chat request or response.
type ChatMessage struct {
	Role         string            `json:"role"`
	Content      json.RawMessage   `json:"content"`
	Refusal      *string           `json:"refusal"`
	Name         string            `json:"name,omitempty"`
	ToolCalls    []ToolCall        `json:"tool_calls,omitempty"`
	FunctionCall *ToolCallFunction `json:"function_call,omitempty"`
	ToolCallID   string            `json:"tool_call_id,omitempty"`
	Annotations  []Annotation      `json:"annotations"`
	Audio        *AudioOutput      `json:"audio"`
}

// Annotation is a citation attached to an assistant message.
type Annotation struct {
	Type        string      `json:"type"`
	URLCitation URLCitation `json:"url_citation"`
}

// URLCitation is the payload of a url_citation annotation.
type URLCitation struct {
	URL      string `json:"url"`
	Title    string `json:"title"`
	StartIdx int    `json:"start_index"`
	EndIdx   int    `json:"end_index"`
}

// Text returns the message's plain text content. Content may be a JSON
// string or an array of content parts; text parts are concatenated.
// It reports whether the content held a part type this gateway cannot
// forward (anything that is not text).
func (m *ChatMessage) Text() (string, bool) {
	if len(m.Content) == 0 || string(m.Content) == "null" {
		return "", false
	}
	var s string
	if err := json.Unmarshal(m.Content, &s); err == nil {
		return s, false
	}
	var parts []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	}
	if err := json.Unmarshal(m.Content, &parts); err != nil {
		return "", true
	}
	var sb strings.Builder
	unsupported := false
	for _, p := range parts {
		if p.Type == "text" {
			sb.WriteString(p.Text)
		} else if p.Type == "refusal" {
			sb.WriteString(p.Refusal)
		} else {
			unsupported = true
		}
	}
	return sb.String(), unsupported
}

// Tool is one tool definition in a chat request.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction describes a callable function tool.
type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// ToolCall is one tool invocation in an assistant message.
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction carries a tool call's name and JSON-encoded arguments.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ChatCompletion is the non-streaming chat completion response.
type ChatCompletion struct {
	ID                string   `json:"id"`
	Object            string   `json:"object"`
	Created           int64    `json:"created"`
	Model             string   `json:"model"`
	Choices           []Choice `json:"choices"`
	Usage             *Usage   `json:"usage,omitempty"`
	SystemFingerprint string   `json:"system_fingerprint,omitempty"`
}

// Choice is one completion choice.
type Choice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	Logprobs     *Logprobs   `json:"logprobs"`
	FinishReason string      `json:"finish_reason"`
}

// Usage holds estimated token counts (the upstream service does not report
// token usage; counts are estimated from the text, as is standard for
// OpenAI-compatible gateways).
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatChunk is one streaming chunk (object "chat.completion.chunk").
type ChatChunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []ChunkChoice `json:"choices"`
	Usage   *Usage        `json:"usage"`
}

// ChunkChoice is one choice inside a streaming chunk.
type ChunkChoice struct {
	Index        int        `json:"index"`
	Delta        ChunkDelta `json:"delta"`
	Logprobs     *Logprobs  `json:"logprobs"`
	FinishReason *string    `json:"finish_reason"`
}

// ChunkDelta is the incremental content of a streaming chunk.
type ChunkDelta struct {
	Role         string            `json:"role,omitempty"`
	Content      string            `json:"content,omitempty"`
	Refusal      string            `json:"refusal,omitempty"`
	ToolCalls    []ChunkToolCall   `json:"tool_calls,omitempty"`
	FunctionCall *ToolCallFunction `json:"function_call,omitempty"`
	Annotations  []Annotation      `json:"annotations,omitempty"`
	Audio        *AudioOutput      `json:"audio,omitempty"`
}

// ChunkToolCall is a tool call inside a streaming delta.
type ChunkToolCall struct {
	Index    int              `json:"index"`
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function ToolCallFunction `json:"function"`
}

// Model is one entry of the models list.
type Model struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// ModelList is the GET /v1/models response.
type ModelList struct {
	Object string  `json:"object"`
	Data   []Model `json:"data"`
}

// ErrorResponse is the OpenAI error envelope.
type ErrorResponse struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail is the OpenAI error object.
type ErrorDetail struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    *string `json:"code"`
}

// estimateTokens approximates a BPE token count. The word term fits
// English prose; punctuation, CJK and emoji terms correct the cases a
// word count badly undercounts (code, JSON, unspaced scripts). Every
// term is non-decreasing as text grows, which truncateTokens relies on.
func estimateTokens(text string) int {
	n := 0
	for _, w := range strings.Fields(text) {
		n += 1 + (len([]rune(w))-1)/5
	}
	punct, cjk, emoji := 0, 0, 0
	for _, r := range text {
		switch {
		case r >= 0x4e00 && r <= 0x9fff || r >= 0x3040 && r <= 0x30ff ||
			r >= 0xac00 && r <= 0xd7af:
			cjk++
		case r >= 0x1f300:
			emoji++
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			punct++
		}
	}
	n += punct/2 + cjk*2/3 + emoji
	if n == 0 && text != "" {
		return 1
	}
	return n
}

// newID returns an OpenAI-style object id with the given prefix.
func newID(prefix string) string {
	return fmt.Sprintf("%s-%s", prefix, randomHex(12))
}
