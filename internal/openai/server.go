package openai

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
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

	chatOnce sync.Once
	chatSem  chan struct{}
}

// acquireChat takes one of the bounded chat-handling slots, or reports
// false when the client disconnects while waiting.
func (s *Server) acquireChat(ctx context.Context) bool {
	s.chatOnce.Do(func() { s.chatSem = make(chan struct{}, 8) })
	select {
	case s.chatSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Server) releaseChat() { <-s.chatSem }

// Handler returns the HTTP handler with all routes mounted.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleRoot)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /v1/models", s.auth(s.handleModels))
	mux.HandleFunc("GET /v1/models/{id}", s.auth(s.handleModel))
	mux.HandleFunc("POST /v1/chat/completions", s.auth(s.handleChat))
	mux.HandleFunc("POST /admin/reset-session", s.auth(s.handleResetSession))
	mux.HandleFunc("/", s.handleFallback)
	return recoverJSON(requestID(cors(mux)))
}

// handleFallback answers every unmatched route with the OpenAI error
// envelope: 405 for a known path with the wrong method, 404 otherwise.
func (s *Server) handleFallback(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/", "/healthz", "/v1/models":
		w.Header().Set("Allow", "GET")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed for this endpoint", "invalid_request_error", "", "")
	case "/v1/chat/completions", "/admin/reset-session":
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed for this endpoint", "invalid_request_error", "", "")
	default:
		if strings.HasPrefix(r.URL.Path, "/v1/models/") {
			w.Header().Set("Allow", "GET")
			writeError(w, http.StatusMethodNotAllowed, "method not allowed for this endpoint", "invalid_request_error", "", "")
			return
		}
		writeError(w, http.StatusNotFound, "unknown endpoint", "invalid_request_error", "", "")
	}
}

// requestID stamps every response with an x-request-id header, as the
// OpenAI API does.
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "req_"+randomHex(12))
		next.ServeHTTP(w, r)
	})
}

// statusWriter records whether headers were sent, so panic recovery
// never appends a JSON error to a stream that already started. Flush is
// forwarded so streaming handlers keep their http.Flusher.
type statusWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *statusWriter) WriteHeader(status int) {
	w.wrote = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		w.wrote = true
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recoverJSON turns a handler panic into a JSON 500 instead of a dropped
// connection. A panic after headers were sent cannot change the status;
// the stream simply ends.
func recoverJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			if recover() != nil && !sw.wrote {
				writeError(sw, http.StatusInternalServerError, "internal server error", "server_error", "", "")
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

func (s *Server) emit(e Event) {
	if s.OnEvent != nil {
		s.OnEvent(e)
	}
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.APIKey != "" {
			got := r.Header.Get("Authorization")
			if len(got) > 7 && strings.EqualFold(got[:7], "Bearer ") {
				got = strings.TrimSpace(got[7:])
			} else {
				got = ""
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.APIKey)) != 1 {
				s.emit(Event{Time: time.Now(), Method: r.Method, Path: r.URL.Path,
					Status: http.StatusUnauthorized, Err: "invalid API key"})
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
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, OpenAI-Beta, OpenAI-Organization, OpenAI-Project, X-Request-Id")
		w.Header().Set("Access-Control-Expose-Headers", "X-Request-Id, Retry-After")
		w.Header().Set("Access-Control-Max-Age", "86400")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		s.handleFallback(w, r)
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
	gen, err := s.Client.Reset(r.Context())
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
	fetchCtx := ctx
	if s.modelIDs != nil {
		// A stale list beats blocking behind a long chat: bound the
		// refresh and fall back to the cache on any failure.
		var cancel context.CancelFunc
		fetchCtx, cancel = context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
	}
	ids, err := s.Client.Models(fetchCtx)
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

// NewHTTPServer builds the HTTP server with sane timeouts (no write timeout,
// so long streams are not cut).
func NewHTTPServer(addr string, s *Server) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       120 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}
