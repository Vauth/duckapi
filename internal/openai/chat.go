package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"duckapi/internal/duck"
)

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	event := Event{Time: start, Method: "POST", Path: "/v1/chat/completions"}
	defer func() {
		event.Latency = time.Since(start)
		s.emit(event)
	}()
	// Bound concurrent chat handling so parallel 96 MB bodies and image
	// decodes cannot exhaust memory; excess requests wait, and a client
	// that disconnects while waiting frees its place at once.
	if !s.acquireChat(r.Context()) {
		event.Status = 499
		event.Err = "client disconnected while queued"
		return
	}
	defer s.releaseChat()

	var req ChatRequest
	// The cap fits the documented attachment limits (5 images at 10 MB
	// and 3 files at 5 MB, base64-inflated) with room for the text.
	body, err := io.ReadAll(io.LimitReader(r.Body, (96<<20)+1))
	if err != nil {
		event.Status = http.StatusBadRequest
		event.Err = "body read failed"
		writeError(w, http.StatusBadRequest, "request body could not be read", "invalid_request_error", "", "")
		return
	}
	if len(body) > 96<<20 {
		event.Status = http.StatusRequestEntityTooLarge
		event.Err = "body too large"
		writeError(w, http.StatusRequestEntityTooLarge, "request body is larger than 96 MB", "invalid_request_error", "", "")
		return
	}
	if len(body) == 0 {
		event.Status = http.StatusBadRequest
		event.Err = "empty body"
		writeError(w, http.StatusBadRequest, "request body must be a JSON object", "invalid_request_error", "", "")
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		event.Status = http.StatusBadRequest
		event.Err = "invalid JSON body"
		param := ""
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) && typeErr.Field != "" {
			param = typeErr.Field
		}
		writeError(w, http.StatusBadRequest, "request body must be valid JSON matching the chat completions schema", "invalid_request_error", "", param)
		return
	}
	event.Stream = req.Stream
	if len(req.Messages) == 0 {
		event.Status = http.StatusBadRequest
		event.Err = "messages missing"
		writeError(w, http.StatusBadRequest, "at least one message is required", "invalid_request_error", "", "messages")
		return
	}
	if msg, param := validateRequest(&req); msg != "" {
		event.Status = http.StatusBadRequest
		event.Err = msg
		writeError(w, http.StatusBadRequest, msg, "invalid_request_error", "", param)
		return
	}
	model := req.Model
	if model == "" {
		model = s.Client.Model()
	}
	event.Model = model

	reasoning, reasonErr := mapReasoning(req.ReasoningEffort)
	if reasonErr != "" {
		event.Status = http.StatusBadRequest
		event.Err = reasonErr
		writeError(w, http.StatusBadRequest, reasonErr, "invalid_request_error", "", "reasoning_effort")
		return
	}

	messages, sysText, errMsg := convertMessages(r.Context(), req.Messages)
	if errMsg != "" {
		event.Status = http.StatusBadRequest
		event.Err = errMsg
		writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error", "", "messages")
		return
	}

	// Legacy functions merge into tools (never silently dropped when
	// both are sent); the legacy response shape applies only when the
	// request used functions alone.
	legacy := len(req.Tools) == 0 && len(req.Functions) > 0
	if len(req.Functions) > 0 {
		for _, fn := range req.Functions {
			req.Tools = append(req.Tools, Tool{Type: "function", Function: fn})
		}
		if len(req.ToolChoice) == 0 && len(req.FunctionCall) > 0 {
			var name string
			if json.Unmarshal(req.FunctionCall, &name) == nil && name != "" {
				switch name {
				case "none", "auto":
					req.ToolChoice = jsonString(name)
				default:
					req.ToolChoice = json.RawMessage(`{"type":"function","function":{"name":` + string(jsonString(name)) + `}}`)
				}
			} else {
				var obj struct {
					Name string `json:"name"`
				}
				if json.Unmarshal(req.FunctionCall, &obj) == nil && obj.Name != "" {
					req.ToolChoice = json.RawMessage(`{"type":"function","function":{"name":` + string(jsonString(obj.Name)) + `}}`)
				} else {
					event.Status = http.StatusBadRequest
					event.Err = "function_call malformed"
					writeError(w, http.StatusBadRequest, "function_call must be \"none\", \"auto\" or an object naming a function", "invalid_request_error", "", "function_call")
					return
				}
			}
		}
	}
	if len(req.Functions) == 0 && len(req.FunctionCall) > 0 && string(req.FunctionCall) != "null" {
		event.Status = http.StatusBadRequest
		event.Err = "function_call without functions"
		writeError(w, http.StatusBadRequest, "function_call requires at least one function", "invalid_request_error", "", "function_call")
		return
	}
	parallel := req.ParallelToolCalls == nil || *req.ParallelToolCalls
	if legacy {
		parallel = false
	}
	// Function tools are emulated at the gateway (see tools.go); the
	// upstream built-in tools (web search, image generation) are declared
	// with OpenAI built-in tool types and can be forced with tool_choice.
	for _, tool := range req.Tools {
		if tool.Type != "function" && tool.Type != "web_search" && tool.Type != "web_search_preview" && tool.Type != "image_generation" {
			event.Status = http.StatusBadRequest
			event.Err = "unsupported tool type"
			writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported tool type %q", tool.Type), "invalid_request_error", "", "tools")
			return
		}
		if tool.Type == "function" && tool.Function.Name == "" {
			event.Status = http.StatusBadRequest
			event.Err = "tool name missing"
			writeError(w, http.StatusBadRequest, "function tools require a name", "invalid_request_error", "", "tools")
			return
		}
	}
	if msg := validateTools(req.Tools); msg != "" {
		event.Status = http.StatusBadRequest
		event.Err = msg
		writeError(w, http.StatusBadRequest, msg, "invalid_request_error", "", "tools")
		return
	}
	fnTools, hasSearch, hasImage := splitTools(req.Tools)
	forceBuiltin := forcedBuiltin(&req)
	if (forceBuiltin == "WebSearch" && !hasSearch) || (forceBuiltin == "GenerateImage" && !hasImage) {
		event.Status = http.StatusBadRequest
		event.Err = "forced built-in not declared"
		writeError(w, http.StatusBadRequest, "tool_choice names a built-in tool that is not declared in tools", "invalid_request_error", "", "tool_choice")
		return
	}
	mode, forced, choiceErr := resolveToolChoice(&req)
	if choiceErr != "" {
		event.Status = http.StatusBadRequest
		event.Err = choiceErr
		writeError(w, http.StatusBadRequest, choiceErr, "invalid_request_error", "", "tool_choice")
		return
	}
	if mode == choiceRequired && len(fnTools) == 0 && forceBuiltin == "" {
		// Required with one declared built-in forces that built-in;
		// with both declared the model chooses between them.
		switch {
		case hasSearch && !hasImage:
			forceBuiltin = "WebSearch"
		case hasImage && !hasSearch:
			forceBuiltin = "GenerateImage"
		case !hasSearch && !hasImage:
			event.Status = http.StatusBadRequest
			event.Err = "tool_choice without tools"
			writeError(w, http.StatusBadRequest, "tool_choice requires at least one tool", "invalid_request_error", "", "tool_choice")
			return
		}
	}
	if mode == choiceForced && len(fnTools) == 0 {
		event.Status = http.StatusBadRequest
		event.Err = "tool_choice without tools"
		writeError(w, http.StatusBadRequest, "tool_choice requires at least one function tool", "invalid_request_error", "", "tool_choice")
		return
	}
	if mode == choiceForced {
		found := false
		for _, tool := range fnTools {
			if tool.Function.Name == forced {
				found = true
			}
		}
		if !found {
			event.Status = http.StatusBadRequest
			event.Err = "forced tool not found"
			writeError(w, http.StatusBadRequest, fmt.Sprintf("tool_choice names unknown tool %q", forced), "invalid_request_error", "", "tool_choice")
			return
		}
	}
	toolsActive := len(fnTools) > 0 && mode != choiceNone && forceBuiltin == ""
	if toolsActive {
		instr := toolInstructions(fnTools, mode, forced)
		if sysText != "" {
			sysText += "\n\n" + instr
		} else {
			sysText = instr
		}
	}
	stops, stopErr := parseStops(req.Stop)
	if stopErr != "" {
		event.Status = http.StatusBadRequest
		event.Err = stopErr
		writeError(w, http.StatusBadRequest, stopErr, "invalid_request_error", "", "stop")
		return
	}
	rf, rfErr := parseResponseFormat(req.ResponseFormat)
	if rfErr != "" {
		event.Status = http.StatusBadRequest
		event.Err = rfErr
		writeError(w, http.StatusBadRequest, rfErr, "invalid_request_error", "", "response_format")
		return
	}
	maxTok, maxParam := 0, "max_tokens"
	if req.MaxCompletionTokens != nil {
		maxTok, maxParam = *req.MaxCompletionTokens, "max_completion_tokens"
	} else if req.MaxTokens != nil {
		maxTok = *req.MaxTokens
	}
	if maxTok < 0 || (maxTok == 0 && (req.MaxTokens != nil || req.MaxCompletionTokens != nil)) {
		event.Status = http.StatusBadRequest
		event.Err = "max_tokens must be positive"
		writeError(w, http.StatusBadRequest, maxParam+" must be a positive integer", "invalid_request_error", "", maxParam)
		return
	}
	count := 1
	if req.N != nil {
		count = *req.N
	}
	if count < 1 || count > 5 {
		event.Status = http.StatusBadRequest
		event.Err = "n out of range"
		writeError(w, http.StatusBadRequest, "n must be between 1 and 5", "invalid_request_error", "", "n")
		return
	}
	// JSON mode is emulated like tool calling (see chatForJSON); function
	// tools take precedence when both are requested.
	jsonMode := rf.active() && !toolsActive
	if jsonMode {
		instr := jsonInstruction(rf)
		if sysText != "" {
			sysText += "\n\n" + instr
		} else {
			sysText = instr
		}
	}
	if sysText != "" {
		messages = applySystem(sysText, messages)
	}
	if toolsActive {
		messages = appendToolReminder(messages, mode, forced)
	}

	opts := duck.Options{Reasoning: reasoning, ForceTool: forceBuiltin,
		NoBuiltins: forceBuiltin == "" && !hasSearch && !hasImage && (toolsActive || mode == choiceNone || rf.active())}
	inputText := ""
	for _, m := range messages {
		inputText += m.Text()
	}

	if req.Stream {
		s.streamChat(w, r, &req, model, messages, fnTools, toolsActive, mode, forced, opts, inputText, &event, rf, stops, maxTok, count, parallel, legacy)
		return
	}

	acquire := func() (*duck.Result, error) {
		switch {
		case jsonMode:
			return s.chatForJSON(r.Context(), model, messages, rf, opts)
		case toolsActive:
			return s.chatForTools(r.Context(), model, messages, fnTools, mode, forced, opts)
		default:
			return s.Client.Chat(r.Context(), model, messages, opts)
		}
	}
	// JSON replies are never shaped: cutting one would break the JSON.
	shapeStops, shapeMax := stops, maxTok
	if jsonMode {
		shapeStops, shapeMax = nil, 0
	}
	var choices []Choice
	var total Usage
	for i := 0; i < count; i++ {
		res, err := acquire()
		if err != nil {
			status, emsg, typ, code := upstreamError(err)
			event.Status = status
			event.Err = err.Error()
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", strconv.Itoa(secondsToUTCMidnight()))
			}
			writeError(w, status, emsg, typ, code, "")
			return
		}
		one := buildCompletion(model, res, fnTools, toolsActive, inputText, &event, shapeStops, shapeMax, parallel, legacy)
		choice := one.Choices[0]
		choice.Index = i
		choices = append(choices, choice)
		// The prompt is shared by every choice: count it once, and sum
		// only the completion tokens.
		total.PromptTokens = one.Usage.PromptTokens
		total.CompletionTokens += one.Usage.CompletionTokens
	}
	event.Status = http.StatusOK
	total.TotalTokens = total.PromptTokens + total.CompletionTokens
	writeJSON(w, http.StatusOK, &ChatCompletion{
		ID:      newID("chatcmpl"),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: choices,
		Usage:   &total,
	})
}

// chatForTools runs a tools-active chat, retrying if the model declines
// an offered tool or an undeclared built-in tool hijacks the reply.
func (s *Server) chatForTools(ctx context.Context, model string, messages []duck.Message, tools []Tool, mode toolChoiceMode, forced string, opts duck.Options) (*duck.Result, error) {
	msgs := messages
	var last *duck.Result
	for attempt := 0; attempt < 4; attempt++ {
		res, err := s.Client.Chat(ctx, model, msgs, opts)
		if err != nil {
			if last != nil && strings.TrimSpace(last.Text) != "" {
				return stripBuiltins(last, opts.NoBuiltins), nil
			}
			return nil, err
		}
		last = res
		if _, ok := parseToolCalls(res.Text, tools); ok {
			return stripBuiltins(res, opts.NoBuiltins), nil
		}
		hijack := opts.NoBuiltins && builtinHijack(len(res.Images), len(res.Citations), len(res.Builtins))
		mustCall := mode == choiceRequired || mode == choiceForced
		if !hijack && !mustCall && !looksLikeRefusal(res.Text) {
			return stripBuiltins(res, opts.NoBuiltins), nil
		}
		if attempt == 3 {
			break
		}
		nudge := "This is a function-calling protocol: the client executes functions, you only output JSON naming the next function. Do not use built-in image generation or web search, and do not say a listed function is unavailable. Reply with ONLY the tool call JSON object in the required shape, with no other text."
		if forced != "" {
			nudge += " You MUST call the tool named " + forced + ". Reply in exactly this shape, filling in the arguments: {\"tool_calls\": [{\"name\": \"" + forced + "\", \"arguments\": {}}]}"
		} else if !mustCall {
			nudge += " If truly no listed tool covers the request, answer in plain text instead."
		}
		// Fresh retry: refusal history anchors the model, so restart
		// from the original messages with the reminder last.
		next := make([]duck.Message, 0, len(messages)+1)
		next = append(next, messages...)
		next = append(next, duck.Message{Role: "user", Content: nudge})
		msgs = next
	}
	last = stripBuiltins(last, opts.NoBuiltins)
	if _, ok := parseToolCalls(last.Text, tools); !ok && strings.TrimSpace(last.Text) == "" {
		return nil, errors.New("the model did not return a tool call or text reply")
	}
	return last, nil
}

// stripBuiltins drops undeclared built-in artifacts from a result.
func stripBuiltins(res *duck.Result, strip bool) *duck.Result {
	if !strip || res == nil {
		return res
	}
	res.Images = nil
	res.Citations = nil
	res.Builtins = nil
	res.Text = citationRe.ReplaceAllString(res.Text, "")
	return res
}

// chatForJSON runs a JSON-mode chat. The upstream has no JSON mode, so
// it is emulated like tool calling: an instruction asks for a bare JSON
// reply, the reply is validated, and the model gets one corrective
// retry before the gateway reports the failure.
func (s *Server) chatForJSON(ctx context.Context, model string, messages []duck.Message, rf respFormat, opts duck.Options) (*duck.Result, error) {
	res, err := s.Client.Chat(ctx, model, messages, opts)
	if err != nil {
		return nil, err
	}
	if cand, ok := jsonReplyOf(res, rf); ok {
		res.Text = cand
		res.Citations = nil
		res.Images = nil
		return res, nil
	}
	nudge := "Your previous reply was not valid JSON. Reply with ONLY the JSON value and no other text."
	messages2 := make([]duck.Message, 0, len(messages)+2)
	messages2 = append(messages2, messages...)
	messages2 = append(messages2,
		duck.Message{Role: "assistant", Content: res.Text},
		duck.Message{Role: "user", Content: nudge},
	)
	res2, err := s.Client.Chat(ctx, model, messages2, opts)
	if err != nil {
		return nil, err
	}
	if cand, ok := jsonReplyOf(res2, rf); ok {
		res2.Text = cand
		res2.Citations = nil
		res2.Images = nil
		return res2, nil
	}
	return nil, errors.New("the model did not return valid JSON after a retry")
}

// jsonReplyOf extracts the validated JSON value from a result, with any
// citation markers stripped first.
func jsonReplyOf(res *duck.Result, rf respFormat) (string, bool) {
	text, _ := applyCitations(res.Text, res.Citations)
	return validJSONReply(text, rf)
}
