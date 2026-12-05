// Package duck is a pure-Go client for the DuckDuckGo AI chat service
// (duck.ai). It speaks the service's own REST protocol: a warmup fetch that
// reads the live front-end version, a status call that returns an obfuscated
// JavaScript challenge, an embedded JavaScript solver for that challenge, and
// the streaming chat endpoint. No browser and no external runtime is used.
package duck

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

const (
	Base      = "https://duck.ai"
	StatusURL = Base + "/duckchat/v1/status"
	ChatURL   = Base + "/duckchat/v1/chat"
	ModelsURL = Base + "/duckchat/v1/models"

	sessionResetStatus = 429

	UserAgent    = "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"
	secCHUA      = `"Chromium";v="131", "Google Chrome";v="131", "Not_A Brand";v="24"`
	defaultModel = "gpt-6-luna"
)

var defaultBundle = "entry.duckai.667361b212739f446cbe.js"

var solverProfileBase = map[string]any{
	"platform": "Linux armv8l", "screenW": 390, "screenH": 844,
	"innerW": 390, "innerH": 844, "dpr": 2.625, "touch": 5, "hw": 8, "mem": 4,
}

var headerOrder = []string{
	"x-fe-version", "x-fe-signals", "sec-ch-ua-platform", "Referer",
	"x-duckai-response-id", "sec-ch-ua", "x-ddg-journey-id", "x-vqd-hash-1",
	"sec-ch-ua-mobile", "x-duckai-continuation", "x-duckai-tool-approval",
	"x-duckai-consent-purposes", "User-Agent", "Accept", "Content-Type", "x-vqd-4",
}

var retryStatuses = map[int]bool{
	401: true, 403: true, 418: true,
	500: true, 502: true, 503: true, 504: true,
}

// Message is one conversation turn. Assistant turns are plain text in
// Content. Other turns may carry structured Blocks (text, image and file
// parts); when Blocks is set it takes precedence over Content.
type Message struct {
	Role    string
	Content string
	Blocks  []Block
}

// Block is one content part of a message: a text span, an image given as a
// data URI, or a file (PDF) given as raw base64.
type Block struct {
	Kind     string // "text", "image" or "file"
	Text     string
	MimeType string
	DataURI  string // image parts: "data:<mime>;base64,<...>"
	Base64   string // file parts: raw base64, no data: prefix
	Filename string // file parts
}

// Text returns the message's plain text (its Content, or the concatenation
// of its text blocks).
func (m Message) Text() string {
	if len(m.Blocks) == 0 {
		return m.Content
	}
	var sb strings.Builder
	for _, b := range m.Blocks {
		if b.Kind == "text" {
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// Citation is one web search source the upstream answer drew on.
type Citation struct {
	ID    int
	URL   string
	Title string
}

// Result is the outcome of one chat call: the reply text plus anything the
// upstream built-in tools produced alongside it.
type Result struct {
	Text      string
	Images    []string // generated images, base64 JPEG
	Citations []Citation
	Builtins  []string // built-in tools the upstream invoked ("WebSearch", "GenerateImage")
}

// Options tunes one chat call.
type Options struct {
	// Reasoning is the upstream reasoning effort: "none" (Fast) or "low"
	// (Reasoning). Empty means "none".
	Reasoning string
	// ForceTool forces one upstream built-in tool: "GenerateImage" or
	// "WebSearch". Empty lets the model decide.
	ForceTool string
	// OnDelta, when non-nil, receives each streamed text fragment.
	OnDelta func(string)
	// OnImage, when non-nil, receives each generated image (base64) as it
	// completes.
	OnImage func(string)
}

// Error is the client's structured error type. Status carries the upstream
// HTTP status when the error came from an upstream response.
type Error struct {
	Msg    string
	Status int
}

func (e *Error) Error() string { return e.Msg }

func errf(format string, args ...any) *Error {
	return &Error{Msg: fmt.Sprintf(format, args...)}
}

func errStatus(status int, format string, args ...any) *Error {
	return &Error{Msg: fmt.Sprintf(format, args...), Status: status}
}

func shouldResetSession(err error) bool {
	var upstreamErr *Error
	return errors.As(err, &upstreamErr) && upstreamErr.Status == sessionResetStatus
}

// Client is a Duck.ai session. It is safe for concurrent use; calls are
// serialised because the challenge state is bound to the session.
type Client struct {
	mu         sync.Mutex
	model      string
	proxy      string
	userAgent  string
	http       tls_client.HttpClient
	solver     *solver
	hash1      string
	vqd4       string
	feVersion  string
	bundle     string
	publicKey  jwk
	journeyMs  int64
	csp        string
	sandbox    string
	solveMs    int
	hasJourney bool
	generation int
}

// New creates a client. proxy, when set, applies uniformly to every request
// (http, https or socks5 URL). When proxy is empty, the standard proxy
// environment variables (HTTPS_PROXY, HTTP_PROXY and lowercase forms) are
// honoured, matching the behaviour of the reference client.
func New(model, proxy string) (*Client, error) {
	if model == "" {
		model = defaultModel
	}
	if proxy == "" {
		proxy = envProxy()
	}
	hc, err := newTransport(proxy)
	if err != nil {
		return nil, err
	}
	sv, err := newSolver()
	if err != nil {
		return nil, err
	}
	return &Client{
		model:     model,
		proxy:     proxy,
		userAgent: UserAgent,
		http:      hc,
		solver:    sv,
		bundle:    defaultBundle,
		publicKey: freshPublicKey(),
		solveMs:   30,
	}, nil
}

// fallbackDNS serves lookups when the system nameserver is a loopback
// default — the value Go falls back to when no usable resolv.conf exists,
// as on Android/Termux, where nothing answers there.
var fallbackDNS = []string{"1.1.1.1:53", "8.8.8.8:53"}

// dnsDial connects to the configured nameserver, substituting public DNS
// when that server is 127.0.0.1 or ::1.
func dnsDial(ctx context.Context, network, address string) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	if host, _, err := net.SplitHostPort(address); err == nil && (host == "127.0.0.1" || host == "::1") {
		for _, srv := range fallbackDNS {
			if conn, err := d.DialContext(ctx, network, srv); err == nil {
				return conn, nil
			}
		}
	}
	return d.DialContext(ctx, network, address)
}

var dnsResolver = &net.Resolver{PreferGo: true, Dial: dnsDial}

// newTransport builds the transport for one session: a Chrome-profile TLS
// client with its own empty cookie jar.
func newTransport(proxy string) (tls_client.HttpClient, error) {
	options := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(300),
		tls_client.WithClientProfile(profiles.Chrome_131),
		tls_client.WithCookieJar(tls_client.NewCookieJar()),
		tls_client.WithDialer(net.Dialer{Timeout: 30 * time.Second, Resolver: dnsResolver}),
	}
	if proxy != "" {
		options = append(options, tls_client.WithProxyUrl(proxy))
	}
	hc, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), options...)
	if err != nil {
		return nil, errf("http client: %v", err)
	}
	return hc, nil
}

// Reset fully rebuilds the session in place: fresh transport and cookie
// jar, fresh keypair, and all session state cleared, so the next call
// behaves exactly like a freshly started client.
func (c *Client) Reset() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resetLocked()
}

// resetLocked rebuilds the session. The caller must hold c.mu.
func (c *Client) resetLocked() (int, error) {
	hc, err := newTransport(c.proxy)
	if err != nil {
		return c.generation, err
	}
	c.http = hc
	c.hash1 = ""
	c.vqd4 = ""
	c.feVersion = ""
	c.bundle = defaultBundle
	c.csp = ""
	c.sandbox = ""
	c.publicKey = freshPublicKey()
	c.journeyMs = 0
	c.hasJourney = false
	c.solveMs = 30
	c.generation++
	return c.generation, nil
}

// Model returns the client's default model id.
func (c *Client) Model() string { return c.model }

// envProxy returns the first set proxy environment variable, or "".
func envProxy() string {
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}

func (c *Client) baseHeaders() http.Header {
	h := http.Header{}
	h.Set("User-Agent", c.userAgent)
	h.Set("Accept-Language", "en-US,en;q=0.9")
	h.Set("Referer", Base+"/")
	h.Set("Origin", Base)
	h.Set("sec-ch-ua", secCHUA)
	h.Set("sec-ch-ua-mobile", "?1")
	h.Set("sec-ch-ua-platform", `"Android"`)
	h.Set("sec-fetch-dest", "empty")
	h.Set("sec-fetch-mode", "cors")
	h.Set("sec-fetch-site", "same-origin")
	return h
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errf("request failed: %v", err)
	}
	return resp, nil
}

func (c *Client) get(ctx context.Context, url string, headers http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errf("request build: %v", err)
	}
	req.Header = headers
	return c.do(req)
}

var (
	reVersionTag = regexp.MustCompile(`data-version-tag="([^"]+)"`)
	reVersionSHA = regexp.MustCompile(`data-version-sha="([^"]+)"`)
	reBundle     = regexp.MustCompile(`entry\.duckai\.[a-f0-9]+\.js`)
	reCSP        = regexp.MustCompile(`default-src[^"\\]*`)
	reSandbox    = regexp.MustCompile(`allow-scripts[^"\\]*`)
)

// warmup reads the live front-end version and the challenge environment
// strings from the site's own bundle. Failures are non-fatal except for a
// 429 response, which requires rebuilding the session.
func (c *Client) warmup(ctx context.Context) error {
	if c.feVersion != "" {
		return nil
	}
	h := c.baseHeaders()
	h.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	h.Set("sec-fetch-dest", "document")
	h.Set("sec-fetch-mode", "navigate")
	h.Set("sec-fetch-site", "none")
	resp, err := c.get(ctx, Base+"/", h)
	if err != nil {
		return nil
	}
	if resp.StatusCode == sessionResetStatus {
		resp.Body.Close()
		return errStatus(resp.StatusCode, "warmup endpoint returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil
	}
	html := string(body)
	if m := reVersionTag.FindStringSubmatch(html); m != nil {
		if s := reVersionSHA.FindStringSubmatch(html); s != nil {
			c.feVersion = m[1] + "-" + s[1]
		}
	}
	if b := reBundle.FindString(html); b != "" {
		c.bundle = b
	}

	h = c.baseHeaders()
	h.Set("Accept", "*/*")
	h.Set("sec-fetch-dest", "script")
	h.Set("sec-fetch-mode", "no-cors")
	h.Set("sec-fetch-site", "same-origin")
	resp, err = c.get(ctx, Base+"/dist/duckai-dist/"+c.bundle, h)
	if err != nil {
		return nil
	}
	if resp.StatusCode == sessionResetStatus {
		resp.Body.Close()
		return errStatus(resp.StatusCode, "warmup bundle endpoint returned %d", resp.StatusCode)
	}
	body, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 {
		return nil
	}
	if m := reCSP.FindString(string(body)); m != "" {
		c.csp = m
	}
	if m := reSandbox.FindString(string(body)); m != "" {
		c.sandbox = m
	}
	return nil
}

// refresh fetches a fresh challenge from the status endpoint and solves it.
func (c *Client) refresh(ctx context.Context) error {
	if !c.hasJourney {
		c.journeyMs = time.Now().UnixMilli()
		c.hasJourney = true
	}
	h := c.baseHeaders()
	h.Set("x-vqd-accept", "1")
	h.Set("Cache-Control", "no-store")
	h.Set("Accept", "*/*")
	h.Set("x-ddg-journey-id", uuidHex())
	resp, err := c.get(ctx, StatusURL, h)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return errStatus(resp.StatusCode, "status endpoint returned %d", resp.StatusCode)
	}
	if v := resp.Header.Get("x-vqd-4"); v != "" {
		c.vqd4 = v
	}
	challenge := resp.Header.Get("x-vqd-hash-1")
	if challenge == "" {
		return nil
	}
	profile := map[string]any{}
	for k, v := range solverProfileBase {
		profile[k] = v
	}
	if c.feVersion != "" {
		if i := strings.LastIndex(c.feVersion, "-"); i > 0 {
			profile["feTag"] = c.feVersion[:i]
			profile["feSha"] = c.feVersion[i+1:]
		}
	}
	if c.csp != "" {
		profile["csp"] = c.csp
	}
	if c.sandbox != "" {
		profile["sandbox"] = c.sandbox
	}
	result, ms, err := c.solver.solve(challenge, c.userAgent, profile)
	if err != nil {
		return err
	}
	c.solveMs = ms

	clientHashes := make([]string, len(result.ClientHashes))
	for i, x := range result.ClientHashes {
		sum := sha256.Sum256([]byte(x))
		clientHashes[i] = base64.StdEncoding.EncodeToString(sum[:])
	}
	meta := map[string]any{}
	for k, v := range result.Meta {
		meta[k] = v
	}
	meta["origin"] = "https://duck.ai"
	meta["stack"] = "Error\nat l (https://duck.ai/dist/duckai-dist/" + c.bundle +
		":2:2394244)\nat async https://duck.ai/dist/duckai-dist/" + c.bundle + ":2:2028261"
	meta["duration"] = fmt.Sprintf("%d", c.solveMs)
	payload := map[string]any{
		"server_hashes": result.ServerHashes,
		"client_hashes": clientHashes,
		"signals":       result.Signals,
		"meta":          meta,
	}
	raw, err := jsonCompact(payload)
	if err != nil {
		return err
	}
	c.hash1 = base64.StdEncoding.EncodeToString(raw)
	return nil
}

func (c *Client) feSignals() string {
	now := time.Now().UnixMilli()
	start := now
	if c.hasJourney {
		start = c.journeyMs
	}
	end := now - start
	if end < 0 {
		end = 0
	}
	raw, _ := jsonCompact(map[string]any{"start": start, "events": []any{}, "end": end})
	return base64.StdEncoding.EncodeToString(raw)
}

type wireBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Image    string `json:"image,omitempty"`
	Content  string `json:"content,omitempty"`
	Encoding string `json:"encoding,omitempty"`
	Filename string `json:"filename,omitempty"`
}

func toWire(m Message) wireMessage {
	if m.Role == "assistant" {
		return wireMessage{Role: m.Role, Content: m.Text()}
	}
	if len(m.Blocks) == 0 {
		return wireMessage{Role: m.Role, Content: []wireBlock{{Type: "text", Text: m.Content}}}
	}
	blocks := make([]wireBlock, 0, len(m.Blocks))
	for _, b := range m.Blocks {
		switch b.Kind {
		case "image":
			blocks = append(blocks, wireBlock{Type: "image", MimeType: b.MimeType, Image: b.DataURI})
		case "file":
			blocks = append(blocks, wireBlock{Type: "file", Content: b.Base64, Encoding: "base64", MimeType: b.MimeType, Filename: b.Filename})
		default:
			blocks = append(blocks, wireBlock{Type: "text", Text: b.Text})
		}
	}
	return wireMessage{Role: m.Role, Content: blocks}
}

type wireMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type durableStream struct {
	MessageID      string `json:"messageId"`
	ConversationID string `json:"conversationId"`
	PublicKey      jwk    `json:"publicKey"`
}

type chatBody struct {
	Model                      string         `json:"model"`
	Messages                   []wireMessage  `json:"messages"`
	Metadata                   map[string]any `json:"metadata,omitempty"`
	CanUseTools                bool           `json:"canUseTools"`
	ReasoningEffort            string         `json:"reasoningEffort"`
	CanUseApproxLocation       any            `json:"canUseApproxLocation"`
	CanDelegateImageGeneration any            `json:"canDelegateImageGeneration"`
	ReplySuggestionsVersion    int            `json:"replySuggestionsVersion"`
	CanShowGreeting            bool           `json:"canShowGreeting"`
	DurableStream              durableStream  `json:"durableStream"`
}

// Chat sends the conversation and returns the reply with anything the
// upstream built-in tools produced. A 429 response triggers one full session
// reset and operation retry. Other transient rejections and server errors get
// one retry with a fresh challenge, as long as no output was streamed yet.
func (c *Client) Chat(ctx context.Context, model string, messages []Message, opts Options) (*Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	res, err := c.chatLocked(ctx, model, messages, opts)
	if !shouldResetSession(err) {
		return res, err
	}
	if _, resetErr := c.resetLocked(); resetErr != nil {
		return nil, fmt.Errorf("session reset failed after upstream error: %w", errors.Join(err, resetErr))
	}
	return c.chatLocked(ctx, model, messages, opts)
}

func (c *Client) chatLocked(ctx context.Context, model string, messages []Message, opts Options) (*Result, error) {
	if model == "" {
		model = c.model
	}
	reasoning := opts.Reasoning
	if reasoning == "" {
		reasoning = "none"
	}
	c.hasJourney = false
	if err := c.warmup(ctx); err != nil {
		return nil, err
	}
	if err := c.refresh(ctx); err != nil {
		return nil, err
	}

	wire := make([]wireMessage, 0, len(messages))
	for _, m := range messages {
		wire = append(wire, toWire(m))
	}
	body := chatBody{
		Model:                   model,
		Messages:                wire,
		CanUseTools:             true,
		ReasoningEffort:         reasoning,
		ReplySuggestionsVersion: 1,
	}
	if opts.ForceTool != "" {
		body.Metadata = map[string]any{"toolChoice": map[string]any{opts.ForceTool: true}}
	}
	conversationID := uuid4()

	streamed := false
	onDelta := opts.OnDelta
	if onDelta != nil {
		inner := onDelta
		onDelta = func(s string) {
			streamed = true
			inner(s)
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		body.DurableStream = durableStream{
			MessageID:      uuid4(),
			ConversationID: conversationID,
			PublicKey:      c.publicKey,
		}
		raw, err := jsonCompact(body)
		if err != nil {
			return nil, err
		}
		h := c.baseHeaders()
		h.Set("Accept", "text/event-stream")
		h.Set("Content-Type", "application/json")
		h.Set("x-fe-version", c.feVersion)
		h.Set("x-fe-signals", c.feSignals())
		h.Set("x-duckai-response-id", uuid4())
		h.Set("x-ddg-journey-id", uuidHex())
		h.Set("x-duckai-continuation", "resubmit-context")
		h.Set("x-duckai-tool-approval", "web-search")
		h.Set("x-duckai-consent-purposes", "user-location,image-generation,web-search")
		if c.hash1 != "" {
			h.Set("x-vqd-hash-1", c.hash1)
		}
		if c.vqd4 != "" {
			h.Set("x-vqd-4", c.vqd4)
		}
		h[http.HeaderOrderKey] = headerOrder

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ChatURL, strings.NewReader(string(raw)))
		if err != nil {
			return nil, errf("request build: %v", err)
		}
		req.Header = h
		resp, err := c.http.Do(req)
		if err != nil {
			if attempt == 0 && !streamed {
				if rerr := c.retryRefresh(ctx); rerr != nil {
					return nil, rerr
				}
				continue
			}
			return nil, errf("request failed: %v", err)
		}
		if retryStatuses[resp.StatusCode] && attempt == 0 && !streamed {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if rerr := c.retryRefresh(ctx); rerr != nil {
				return nil, rerr
			}
			continue
		}
		if resp.StatusCode != 200 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			return nil, errStatus(resp.StatusCode, "chat endpoint returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}
		if v := resp.Header.Get("x-vqd-4"); v != "" {
			c.vqd4 = v
		}
		res, perr := parseSSE(resp.Body, onDelta, opts.OnImage)
		resp.Body.Close()
		if perr != nil {
			return res, perr
		}
		return res, nil
	}
	return nil, errf("chat failed after retry")
}

func (c *Client) retryRefresh(ctx context.Context) error {
	c.hash1 = ""
	if c.feVersion == "" {
		if err := c.warmup(ctx); err != nil {
			return err
		}
	}
	return c.refresh(ctx)
}

// parseSSE reads the chat event stream. Text fragments go to onDelta and
// accumulate into Result.Text; built-in tool activity is collected into the
// Result (generated images, search citations, invoked tool names).
func parseSSE(r io.Reader, onDelta func(string), onImage func(string)) (*Result, error) {
	res := &Result{}
	var out strings.Builder
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(line[len("data:"):])
		if data == "" || data == "[DONE]" || strings.HasPrefix(data, "[") {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(data), &obj); err != nil {
			continue
		}
		switch {
		case obj["role"] == "tool-invocation" && obj["state"] == "call":
			if name, _ := obj["toolName"].(string); name != "" {
				res.Builtins = append(res.Builtins, name)
			}
		case obj["role"] == "tool-invocation" && obj["state"] == "result":
			if d, ok := obj["data"].(map[string]any); ok {
				res.Citations = append(res.Citations, parseCitations(d)...)
			}
		case obj["role"] == "ui-component" && obj["name"] == "generate-image":
			if d, ok := obj["data"].(map[string]any); ok {
				if b64, _ := d["b64Image"].(string); b64 != "" {
					res.Images = append(res.Images, b64)
					if onImage != nil {
						onImage(b64)
					}
				}
			}
		}
		msg, _ := obj["message"].(string)
		if msg == "" {
			switch v := obj["content"].(type) {
			case string:
				msg = v
			case []any:
				var sb strings.Builder
				for _, b := range v {
					if bm, ok := b.(map[string]any); ok {
						if t, ok := bm["text"].(string); ok {
							sb.WriteString(t)
						}
					}
				}
				msg = sb.String()
			}
		}
		if msg != "" {
			out.WriteString(msg)
			if onDelta != nil {
				onDelta(msg)
			}
		}
	}
	res.Text = out.String()
	if err := scanner.Err(); err != nil {
		return res, errf("stream read: %v", err)
	}
	return res, nil
}

// parseCitations extracts the citation list from a web search result event.
func parseCitations(data map[string]any) []Citation {
	raw, ok := data["citations"].([]any)
	if !ok {
		return nil
	}
	out := make([]Citation, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		c := Citation{URL: strOf(m["url"]), Title: strOf(m["title"])}
		if f, ok := m["id"].(float64); ok {
			c.ID = int(f)
		}
		if c.URL != "" {
			out = append(out, c)
		}
	}
	return out
}

func strOf(v any) string {
	s, _ := v.(string)
	return s
}

// Models returns the live model ids offered by the service.
func (c *Client) Models(ctx context.Context) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.modelsLocked(ctx)
}

func (c *Client) modelsLocked(ctx context.Context) ([]string, error) {
	h := c.baseHeaders()
	h.Set("Accept", "application/json")
	resp, err := c.get(ctx, ModelsURL, h)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errStatus(resp.StatusCode, "models endpoint returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return parseModelList(body)
}

func parseModelList(body []byte) ([]string, error) {
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errf("models response: %v", err)
	}
	var items []any
	switch v := raw.(type) {
	case []any:
		items = v
	case map[string]any:
		for _, key := range []string{"models", "data", "results"} {
			if arr, ok := v[key].([]any); ok {
				items = arr
				break
			}
		}
	}
	ids := []string{}
	for _, item := range items {
		switch v := item.(type) {
		case string:
			ids = append(ids, v)
		case map[string]any:
			for _, key := range []string{"id", "model", "name"} {
				if s, ok := v[key].(string); ok && s != "" {
					ids = append(ids, s)
					break
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil, errf("models response held no model ids")
	}
	return ids, nil
}
