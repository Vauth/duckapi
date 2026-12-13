// Package duck is a pure-Go client for the DuckDuckGo AI chat service
// (duck.ai). It speaks the service's own REST protocol: a warmup fetch that
// reads the live front-end version, a status call that returns an obfuscated
// JavaScript challenge, an embedded JavaScript solver for that challenge, and
// the streaming chat endpoint. No browser and no external runtime is used.
package duck

import (
	"context"
	"os"
	"strings"

	tls_client "github.com/bogdanfinn/tls-client"
)

const (
	Base      = "https://duck.ai"
	StatusURL = Base + "/duckchat/v1/status"
	ChatURL   = Base + "/duckchat/v1/chat"
	ModelsURL = Base + "/duckchat/v1/models"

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
	401: true, 403: true, 418: true, 429: true,
	500: true, 502: true, 503: true, 504: true,
}

// Client is a Duck.ai session. It is safe for concurrent use; calls are
// serialised because the challenge state is bound to the session.
type Client struct {
	// sem serialises session use (one upstream session); acquisition is
	// context-aware so a queued call whose client disconnects leaves
	// the queue instead of spending upstream budget later.
	sem        chan struct{}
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
		sem:       make(chan struct{}, 1),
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

// Reset fully rebuilds the session in place: fresh transport and cookie
// jar, fresh keypair, and all session state cleared, so the next call
// behaves exactly like a freshly started client. Manual only — nothing
// in the client calls it in response to an upstream error. It queues
// behind an in-flight chat like every session use; a caller whose
// context ends while queued leaves the queue instead of resetting late.
func (c *Client) Reset(ctx context.Context) (int, error) {
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return c.generation, ctx.Err()
	}
	defer func() { <-c.sem }()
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
// NO_PROXY / no_proxy naming duck.ai (or a parent domain, or "*")
// disables the proxy, matching the standard proxy environment rules.
func envProxy() string {
	if noProxyFor("duck.ai") {
		return ""
	}
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}

func noProxyFor(host string) bool {
	for _, key := range []string{"NO_PROXY", "no_proxy"} {
		for _, entry := range strings.Split(os.Getenv(key), ",") {
			entry = strings.TrimSpace(strings.ToLower(entry))
			entry = strings.TrimPrefix(entry, ".")
			if entry == "*" || entry == host || strings.HasSuffix(host, "."+entry) && entry != "" {
				return true
			}
		}
	}
	return false
}
