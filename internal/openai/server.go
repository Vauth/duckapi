package openai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"duckapi/internal/duck"
)

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Event describes one finished API request, for logging and the terminal UI.
type Event struct {
	Time     time.Time
	Method   string
	Path     string
	Model    string
	Status   int
	Latency  time.Duration
	Stream   bool
	ToolCall bool
	Err      string
}

// Server is the OpenAI-compatible HTTP API.
type Server struct {
	Client  *duck.Client
	APIKey  string
	Version string
	OnEvent func(Event)

	modelMu      sync.Mutex
	modelIDs     []string
	modelFetched time.Time
}

// Handler returns the HTTP handler with all routes mounted.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleRoot)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /v1/models", s.auth(s.handleModels))
	mux.HandleFunc("GET /v1/models/{id}", s.auth(s.handleModel))
	mux.HandleFunc("POST /v1/chat/completions", s.auth(s.handleChat))
	mux.HandleFunc("POST /admin/reset-session", s.auth(s.handleResetSession))
	return cors(mux)
}

func (s *Server) emit(e Event) {
	if s.OnEvent != nil {
		s.OnEvent(e)
	}
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.APIKey != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if got != s.APIKey {
				writeError(w, http.StatusUnauthorized, "invalid API key", "invalid_request_error", "invalid_api_key", "")
				return
			}
		}
		next(w, r)
	}
}

func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message, typ, code, param string) {
	writeJSON(w, status, ErrorResponse{Error: errorDetail(message, typ, code, param)})
}

func errorDetail(message, typ, code, param string) ErrorDetail {
	d := ErrorDetail{Message: message, Type: typ}
	if code != "" {
		d.Code = &code
	}
	if param != "" {
		d.Param = &param
	}
	return d
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeError(w, http.StatusNotFound, "unknown endpoint", "invalid_request_error", "", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":    "duckapi",
		"version": s.Version,
		"object":  "gateway",
		"endpoints": []string{
			"POST /v1/chat/completions",
			"GET /v1/models",
			"GET /v1/models/{id}",
			"GET /healthz",
			"POST /admin/reset-session",
		},
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleResetSession fully rebuilds the upstream session on the operator's
// request (dashboard key or this endpoint). It is never called
// automatically, in particular not in response to an upstream error.
func (s *Server) handleResetSession(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	gen, err := s.Client.Reset()
	status := http.StatusOK
	if err != nil {
		status = http.StatusInternalServerError
	}
	s.emit(Event{Time: start, Method: "POST", Path: "/admin/reset-session",
		Status: status, Latency: time.Since(start)})
	if err != nil {
		writeError(w, status, "session reset failed: "+err.Error(), "server_error", "", "")
		return
	}
	writeJSON(w, status, map[string]any{"reset": true, "session": gen})
}

// models returns the live model id list, cached for a minute.
func (s *Server) models(ctx context.Context) ([]string, error) {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	if s.modelIDs != nil && time.Since(s.modelFetched) < time.Minute {
		return s.modelIDs, nil
	}
	ids, err := s.Client.Models(ctx)
	if err != nil {
		if s.modelIDs != nil {
			return s.modelIDs, nil
		}
		return nil, err
	}
	s.modelIDs = ids
	s.modelFetched = time.Now()
	return ids, nil
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ids, err := s.models(r.Context())
	if err != nil {
		status, emsg, typ, code := upstreamError(err)
		if status == http.StatusBadGateway {
			emsg = "upstream model list unavailable: " + err.Error()
		}
		s.emit(Event{Time: start, Method: "GET", Path: "/v1/models", Status: status, Latency: time.Since(start), Err: err.Error()})
		writeError(w, status, emsg, typ, code, "")
		return
	}
	list := ModelList{Object: "list", Data: make([]Model, 0, len(ids))}
	for _, id := range ids {
		list.Data = append(list.Data, Model{ID: id, Object: "model", Created: 1704067200, OwnedBy: "duckduckgo"})
	}
	s.emit(Event{Time: start, Method: "GET", Path: "/v1/models", Status: 200, Latency: time.Since(start)})
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleModel(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := r.PathValue("id")
	ids, err := s.models(r.Context())
	if err != nil {
		status, emsg, typ, code := upstreamError(err)
		if status == http.StatusBadGateway {
			emsg = "upstream model list unavailable: " + err.Error()
		}
		s.emit(Event{Time: start, Method: "GET", Path: "/v1/models/" + id, Status: status, Latency: time.Since(start), Err: err.Error()})
		writeError(w, status, emsg, typ, code, "")
		return
	}
	for _, m := range ids {
		if m == id {
			s.emit(Event{Time: start, Method: "GET", Path: "/v1/models/" + id, Status: 200, Latency: time.Since(start)})
			writeJSON(w, http.StatusOK, Model{ID: id, Object: "model", Created: 1704067200, OwnedBy: "duckduckgo"})
			return
		}
	}
	s.emit(Event{Time: start, Method: "GET", Path: "/v1/models/" + id, Status: 404, Latency: time.Since(start), Err: "model not found"})
	writeError(w, http.StatusNotFound, fmt.Sprintf("the model %q does not exist", id), "invalid_request_error", "model_not_found", "model")
}

// upstreamError maps a client error to an HTTP status, a client-facing
// message, and the OpenAI error type and code. Upstream refusals are
// named plainly: 451 means the service does not serve this network, and
// a persistent 429 is the rate limit (the daily limit resets at
// midnight UTC).
func upstreamError(err error) (int, string, string, string) {
	msg := err.Error()
	var de *duck.Error
	if errors.As(err, &de) {
		switch de.Status {
		case 451:
			return 451, "Duck.ai is unavailable from this network: the upstream returned 451 (unavailable for legal reasons), so the service does not serve this region or egress. A proxy or a different network is required.", "api_error", "upstream_unavailable"
		case 429:
			return 429, msg + " — upstream rate limit; if this is the daily limit, it resets at midnight UTC", "rate_limit_error", "rate_limit_exceeded"
		case 404:
			return 404, msg, "invalid_request_error", "model_not_found"
		case 400:
			return 400, msg, "invalid_request_error", ""
		}
	}
	switch {
	case strings.Contains(msg, "returned 429"):
		return 429, msg, "rate_limit_error", "rate_limit_exceeded"
	case strings.Contains(msg, "returned 404"):
		return 404, msg, "invalid_request_error", "model_not_found"
	case strings.Contains(msg, "returned 400"):
		return 400, msg, "invalid_request_error", ""
	}
	return 502, msg, "api_error", ""
}

// secondsToUTCMidnight is the Retry-After value for the daily limit.
func secondsToUTCMidnight() int {
	now := time.Now().UTC()
	next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	return int(time.Until(next).Seconds())
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	event := Event{Time: start, Method: "POST", Path: "/v1/chat/completions"}
	defer func() {
		event.Latency = time.Since(start)
		s.emit(event)
	}()

	var req ChatRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil || json.Unmarshal(body, &req) != nil {
		event.Status = http.StatusBadRequest
		event.Err = "invalid JSON body"
		writeError(w, http.StatusBadRequest, "request body must be valid JSON", "invalid_request_error", "", "")
		return
	}
	event.Stream = req.Stream
	if len(req.Messages) == 0 {
		event.Status = http.StatusBadRequest
		event.Err = "messages missing"
		writeError(w, http.StatusBadRequest, "at least one message is required", "invalid_request_error", "", "messages")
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

	legacy := len(req.Tools) == 0 && len(req.Functions) > 0
	if legacy {
		for _, fn := range req.Functions {
			req.Tools = append(req.Tools, Tool{Type: "function", Function: fn})
		}
		if len(req.ToolChoice) == 0 && len(req.FunctionCall) > 0 {
			var name string
			if json.Unmarshal(req.FunctionCall, &name) == nil {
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
				}
			}
		}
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
	fnTools, hasSearch, hasImage := splitTools(req.Tools)
	forceBuiltin := forcedBuiltin(&req)
	mode, forced := resolveToolChoice(&req)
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
	maxTok := 0
	if req.MaxCompletionTokens != nil {
		maxTok = *req.MaxCompletionTokens
	} else if req.MaxTokens != nil {
		maxTok = *req.MaxTokens
	}
	if maxTok < 0 || (maxTok == 0 && (req.MaxTokens != nil || req.MaxCompletionTokens != nil)) {
		event.Status = http.StatusBadRequest
		event.Err = "max_tokens must be positive"
		writeError(w, http.StatusBadRequest, "max_tokens must be a positive integer", "invalid_request_error", "", "max_tokens")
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
	inputText := sysText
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

// buildCompletion converts an upstream result into a chat completion,
// applying tool-call detection when function tools are active, converting
// web search citations to annotations, and appending generated images to
// the content as markdown.
func buildCompletion(model string, res *duck.Result, tools []Tool, toolsActive bool, inputText string, event *Event, stops []string, maxTok int, parallel, legacy bool) *ChatCompletion {
	id := newID("chatcmpl")
	created := time.Now().Unix()

	msg := ChatMessage{Role: "assistant"}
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
		msg.Annotations = anns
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
			text, _ := m.Text()
			out = append(out, duck.Message{Role: "user", Content: "Tool result for call " + m.ToolCallID + ": " + text})
		case "user":
			blocks, errStr := resolveBlocks(ctx, &m)
			if errStr != "" {
				return nil, "", errStr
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

// streamChat serves a streaming chat completion. When function tools are
// active the reply is buffered so it can be classified before anything is
// emitted; otherwise deltas are forwarded live, with upstream citation
// markers converted to annotations and generated images delivered as
// markdown content deltas.
func (s *Server) streamChat(w http.ResponseWriter, r *http.Request, req *ChatRequest, model string, messages []duck.Message, fnTools []Tool, toolsActive bool, mode toolChoiceMode, forced string, opts duck.Options, inputText string, event *Event, rf respFormat, stops []string, maxTok int, count int, parallel, legacy bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		event.Status = http.StatusInternalServerError
		event.Err = "streaming unsupported"
		writeError(w, http.StatusInternalServerError, "streaming unsupported by this server", "api_error", "", "")
		return
	}
	id := newID("chatcmpl")
	created := time.Now().Unix()

	send := func(chunk ChatChunk) {
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	base := func() ChatChunk {
		return ChatChunk{ID: id, Object: "chat.completion.chunk", Created: created, Model: model}
	}
	startStream := func() {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		c := base()
		c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Role: "assistant"}}}
		send(c)
	}
	finishStream := func(finish string, usage *Usage) {
		c := base()
		c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{}, FinishReason: &finish}}
		send(c)
		if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
			u := base()
			u.Choices = []ChunkChoice{}
			u.Usage = usage
			send(u)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}
	usage := func(completion string) *Usage {
		u := &Usage{
			PromptTokens:     estimateTokens(inputText),
			CompletionTokens: estimateTokens(completion),
		}
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
		return u
	}

	jsonMode := rf.active() && !toolsActive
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
	fail := func(err error) {
		status, emsg, typ, code := upstreamError(err)
		event.Status = status
		event.Err = err.Error()
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", strconv.Itoa(secondsToUTCMidnight()))
		}
		writeError(w, status, emsg, typ, code, "")
	}

	if count > 1 {
		results := make([]*duck.Result, 0, count)
		for i := 0; i < count; i++ {
			res, err := acquire()
			if err != nil {
				fail(err)
				return
			}
			results = append(results, res)
		}
		event.Status = http.StatusOK
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		var completionAll strings.Builder
		for i, res := range results {
			c := base()
			c.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{Role: "assistant"}}}
			send(c)
			finish := "stop"
			if calls, ok := parseToolCalls(res.Text, fnTools); ok && toolsActive {
				calls = limitCalls(calls, parallel)
				event.ToolCall = true
				deltas := make([]ChunkToolCall, len(calls))
				for j, call := range calls {
					deltas[j] = ChunkToolCall{Index: j, ID: call.ID, Type: "function", Function: call.Function}
				}
				c := base()
				c.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{ToolCalls: deltas}}}
				send(c)
				completionAll.WriteString(mustJSON(calls))
				finish = "tool_calls"
			} else {
				content, anns := applyCitations(res.Text, res.Citations)
				if !jsonMode && (len(stops) > 0 || maxTok > 0) {
					content, finish = shapeText(content, stops, maxTok)
					anns = dropAnnsPast(anns, len([]rune(content)))
				}
				for _, img := range res.Images {
					content += imageMarkdown(img)
				}
				if len(res.Builtins) > 0 {
					event.ToolCall = true
				}
				for _, piece := range splitRunes(content, 80) {
					c := base()
					c.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{Content: piece}}}
					send(c)
				}
				if len(anns) > 0 {
					c := base()
					c.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{Annotations: anns}}}
					send(c)
				}
				completionAll.WriteString(content)
			}
			fin := base()
			fin.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{}, FinishReason: &finish}}
			send(fin)
		}
		if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
			u := base()
			u.Choices = []ChunkChoice{}
			u.Usage = usage(completionAll.String())
			send(u)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}

	if jsonMode {
		res, err := acquire()
		if err != nil {
			fail(err)
			return
		}
		event.Status = http.StatusOK
		startStream()
		for _, piece := range splitRunes(res.Text, 80) {
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: piece}}}
			send(c)
		}
		finishStream("stop", usage(res.Text))
		return
	}

	if toolsActive {
		res, err := s.chatForTools(r.Context(), model, messages, fnTools, mode, forced, opts)
		if err != nil {
			fail(err)
			return
		}
		event.Status = http.StatusOK
		startStream()
		if calls, ok := parseToolCalls(res.Text, fnTools); ok {
			calls = limitCalls(calls, parallel)
			event.ToolCall = true
			c := base()
			deltas := make([]ChunkToolCall, len(calls))
			for i, call := range calls {
				deltas[i] = ChunkToolCall{Index: i, ID: call.ID, Type: "function", Function: call.Function}
			}
			if legacy {
				fn := calls[0].Function
				c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{FunctionCall: &fn}}}
			} else {
				c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{ToolCalls: deltas}}}
			}
			send(c)
			finish := "tool_calls"
			if legacy {
				finish = "function_call"
			}
			finishStream(finish, usage(mustJSON(calls)))
			return
		}
		content, anns := applyCitations(res.Text, res.Citations)
		finish := "stop"
		if len(stops) > 0 || maxTok > 0 {
			content, finish = shapeText(content, stops, maxTok)
			anns = dropAnnsPast(anns, len([]rune(content)))
		}
		for _, img := range res.Images {
			content += imageMarkdown(img)
		}
		if len(res.Builtins) > 0 {
			event.ToolCall = true
		}
		for _, piece := range splitRunes(content, 80) {
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: piece}}}
			send(c)
		}
		if len(anns) > 0 {
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Annotations: anns}}}
			send(c)
		}
		finishStream(finish, usage(content))
		return
	}

	started := false
	var emitted strings.Builder
	filter := &citationFilter{}
	shaper := &shapeFilter{stops: stops, maxTok: maxTok}
	opts.OnDelta = func(delta string) {
		if !started {
			started = true
			startStream()
		}
		out := filter.feed(delta)
		out = shaper.feed(out)
		if out == "" {
			return
		}
		emitted.WriteString(out)
		c := base()
		c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: out}}}
		send(c)
	}
	opts.OnImage = func(b64 string) {
		if !started {
			started = true
			startStream()
		}
		md := imageMarkdown(b64)
		emitted.WriteString(md)
		c := base()
		c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: md}}}
		send(c)
	}
	res, err := s.Client.Chat(r.Context(), model, messages, opts)
	if err != nil && !started {
		fail(err)
		return
	}
	if !started {
		startStream()
	}
	if tail := filter.flush(); tail != "" {
		if out := shaper.feed(tail); out != "" {
			emitted.WriteString(out)
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: out}}}
			send(c)
		}
	}
	if tail := shaper.flush(); tail != "" {
		emitted.WriteString(tail)
		c := base()
		c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: tail}}}
		send(c)
	}
	if res != nil {
		if anns := dropAnnsPast(filter.annotations(res.Citations), len([]rune(emitted.String()))); len(anns) > 0 {
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Annotations: anns}}}
			send(c)
		}
		if len(res.Builtins) > 0 {
			event.ToolCall = true
		}
	}
	if err != nil {
		// Mid-stream failure: headers are already sent, so emit an SSE
		// error object instead of a clean stop chunk.
		status, emsg, typ, code := upstreamError(err)
		event.Status = status
		event.Err = err.Error()
		b, _ := json.Marshal(ErrorResponse{Error: errorDetail(emsg, typ, code, "")})
		fmt.Fprintf(w, "data: %s\n\n", b)
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}
	event.Status = http.StatusOK
	finish := "stop"
	if shaper.finish != "" {
		finish = shaper.finish
	}
	finishStream(finish, usage(emitted.String()))
}

func splitRunes(s string, n int) []string {
	runes := []rune(s)
	var out []string
	for i := 0; i < len(runes); i += n {
		end := i + n
		if end > len(runes) {
			end = len(runes)
		}
		out = append(out, string(runes[i:end]))
	}
	return out
}

// NewHTTPServer builds the HTTP server with sane timeouts (no write timeout,
// so long streams are not cut).
func NewHTTPServer(addr string, s *Server) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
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
