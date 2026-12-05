package openai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
	writeJSON(w, status, ErrorResponse{Error: ErrorDetail{
		Message: message, Type: typ, Code: code, Param: param,
	}})
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name":    "duckapi",
		"version": s.Version,
		"object":  "gateway",
		"endpoints": []string{
			"POST /v1/chat/completions",
			"GET /v1/models",
			"GET /v1/models/{id}",
			"GET /healthz",
		},
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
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
		s.emit(Event{Time: start, Method: "GET", Path: "/v1/models", Status: 502, Latency: time.Since(start), Err: err.Error()})
		writeError(w, http.StatusBadGateway, "upstream model list unavailable: "+err.Error(), "api_error", "", "")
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
		s.emit(Event{Time: start, Method: "GET", Path: "/v1/models/" + id, Status: 502, Latency: time.Since(start), Err: err.Error()})
		writeError(w, http.StatusBadGateway, "upstream model list unavailable: "+err.Error(), "api_error", "", "")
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

// upstreamError maps a client error to an HTTP status and OpenAI error type.
func upstreamError(err error) (int, string, string) {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "returned 429"):
		return http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded"
	case strings.Contains(msg, "returned 404"):
		return http.StatusNotFound, "invalid_request_error", "model_not_found"
	case strings.Contains(msg, "returned 400"):
		return http.StatusBadRequest, "invalid_request_error", ""
	default:
		return http.StatusBadGateway, "api_error", ""
	}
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

	prompt, history, sysText, errMsg := convertMessages(req.Messages)
	if errMsg != "" {
		event.Status = http.StatusBadRequest
		event.Err = errMsg
		writeError(w, http.StatusBadRequest, errMsg, "invalid_request_error", "", "messages")
		return
	}

	// Tool calling (gateway emulation; see tools.go).
	mode, forced := resolveToolChoice(&req)
	toolsActive := len(req.Tools) > 0 && mode != choiceNone
	if toolsActive {
		instr := toolInstructions(req.Tools, mode, forced)
		if sysText != "" {
			sysText += "\n\n" + instr
		} else {
			sysText = instr
		}
	}
	if sysText != "" {
		prompt, history = applySystem(sysText, prompt, history)
	}

	inputText := sysText + prompt
	for _, m := range history {
		inputText += m.Content
	}

	if req.Stream {
		s.streamChat(w, r, &req, model, prompt, history, toolsActive, inputText, &event)
		return
	}

	var text string
	if toolsActive {
		text, err = s.chatForTools(r.Context(), model, prompt, history, req.Tools)
	} else {
		text, err = s.Client.Chat(r.Context(), model, prompt, history, nil)
	}
	if err != nil {
		status, typ, code := upstreamError(err)
		event.Status = status
		event.Err = err.Error()
		writeError(w, status, err.Error(), typ, code, "")
		return
	}
	event.Status = http.StatusOK
	resp := buildCompletion(model, text, req.Tools, toolsActive, inputText, &event)
	writeJSON(w, http.StatusOK, resp)
}

// chatForTools runs a tools-active chat. If the model declines to use an
// offered tool, it retries once with a corrective nudge, a standard
// self-correction step for emulated tool calling.
func (s *Server) chatForTools(ctx context.Context, model, prompt string, history []duck.Message, tools []Tool) (string, error) {
	text, err := s.Client.Chat(ctx, model, prompt, history, nil)
	if err != nil {
		return "", err
	}
	if _, ok := parseToolCalls(text, tools); ok || !looksLikeRefusal(text) {
		return text, nil
	}
	nudge := "The tool is available to you in this conversation. Reply with ONLY the tool call JSON object in the required shape, with no other text."
	history2 := make([]duck.Message, 0, len(history)+2)
	history2 = append(history2, history...)
	history2 = append(history2,
		duck.Message{Role: "user", Content: prompt},
		duck.Message{Role: "assistant", Content: text},
	)
	text2, err := s.Client.Chat(ctx, model, nudge, history2, nil)
	if err != nil {
		return text, nil
	}
	return text2, nil
}

// buildCompletion converts a raw upstream reply into a chat completion,
// applying tool-call detection when tools are active.
func buildCompletion(model, text string, tools []Tool, toolsActive bool, inputText string, event *Event) *ChatCompletion {
	id := newID("chatcmpl")
	created := time.Now().Unix()
	usage := &Usage{
		PromptTokens:     estimateTokens(inputText),
		CompletionTokens: estimateTokens(text),
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens

	msg := ChatMessage{Role: "assistant"}
	finish := "stop"
	if toolsActive {
		if calls, ok := parseToolCalls(text, tools); ok {
			msg.ToolCalls = calls
			finish = "tool_calls"
			event.ToolCall = true
			usage.CompletionTokens = estimateTokens(mustJSON(calls))
		} else {
			msg.Content = jsonString(text)
		}
	} else {
		msg.Content = jsonString(text)
	}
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

// convertMessages folds an OpenAI message list into the client's
// (prompt, history) form. System and developer messages are returned
// separately for folding into the conversation head.
func convertMessages(msgs []ChatMessage) (prompt string, history []duck.Message, sysText string, errMsg string) {
	var systems []string
	var convo []ChatMessage
	for _, m := range msgs {
		if m.Role == "system" || m.Role == "developer" {
			text, unsupported := m.Text()
			if unsupported {
				return "", nil, "", "only text content is supported in system messages"
			}
			if text != "" {
				systems = append(systems, text)
			}
			continue
		}
		convo = append(convo, m)
	}
	if len(convo) == 0 {
		return "", nil, "", "at least one non-system message is required"
	}
	for _, m := range convo {
		text, unsupported := m.Text()
		if unsupported {
			return "", nil, "", "image and file content parts are not supported by the upstream service; text only"
		}
		_ = text
	}

	render := func(m ChatMessage) string {
		text, _ := m.Text()
		switch m.Role {
		case "tool":
			return "Tool result for call " + m.ToolCallID + ": " + text
		case "assistant":
			if len(m.ToolCalls) > 0 {
				calls := serialiseToolCalls(m.ToolCalls)
				if text != "" {
					return text + "\n" + calls
				}
				return calls
			}
			return text
		default:
			return text
		}
	}
	role := func(m ChatMessage) string {
		if m.Role == "assistant" {
			return "assistant"
		}
		return "user"
	}

	last := convo[len(convo)-1]
	for _, m := range convo[:len(convo)-1] {
		history = append(history, duck.Message{Role: role(m), Content: render(m)})
	}
	if last.Role == "assistant" {
		history = append(history, duck.Message{Role: "assistant", Content: render(last)})
		prompt = "Please continue."
	} else {
		prompt = render(last)
	}
	return prompt, history, strings.Join(systems, "\n\n"), ""
}

// applySystem prepends the system text to the first user turn.
func applySystem(sysText, prompt string, history []duck.Message) (string, []duck.Message) {
	for i, m := range history {
		if m.Role == "user" {
			history[i].Content = sysText + "\n\n" + m.Content
			return prompt, history
		}
	}
	return sysText + "\n\n" + prompt, history
}

// streamChat serves a streaming chat completion. When tools are active the
// reply is buffered so it can be classified before anything is emitted;
// otherwise deltas are forwarded live.
func (s *Server) streamChat(w http.ResponseWriter, r *http.Request, req *ChatRequest, model, prompt string, history []duck.Message, toolsActive bool, inputText string, event *Event) {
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

	if toolsActive {
		text, err := s.chatForTools(r.Context(), model, prompt, history, req.Tools)
		if err != nil {
			status, typ, code := upstreamError(err)
			event.Status = status
			event.Err = err.Error()
			writeError(w, status, err.Error(), typ, code, "")
			return
		}
		event.Status = http.StatusOK
		startStream()
		if calls, ok := parseToolCalls(text, req.Tools); ok {
			event.ToolCall = true
			c := base()
			deltas := make([]ChunkToolCall, len(calls))
			for i, call := range calls {
				deltas[i] = ChunkToolCall{Index: i, ID: call.ID, Type: "function", Function: call.Function}
			}
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{ToolCalls: deltas}}}
			send(c)
			finishStream("tool_calls", usage(mustJSON(calls)))
			return
		}
		for _, piece := range splitRunes(text, 80) {
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: piece}}}
			send(c)
		}
		finishStream("stop", usage(text))
		return
	}

	started := false
	text, err := s.Client.Chat(r.Context(), model, prompt, history, func(delta string) {
		if !started {
			started = true
			startStream()
		}
		c := base()
		c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: delta}}}
		send(c)
	})
	if err != nil && !started {
		status, typ, code := upstreamError(err)
		event.Status = status
		event.Err = err.Error()
		writeError(w, status, err.Error(), typ, code, "")
		return
	}
	if !started {
		startStream()
	}
	event.Status = http.StatusOK
	if err != nil {
		event.Err = err.Error()
	}
	finishStream("stop", usage(text))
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

// ServeHTTP lets Server be used directly as an http.Handler via Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Handler().ServeHTTP(w, r)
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
