package duck

import (
	"context"
	"io"
	"strings"

	http "github.com/bogdanfinn/fhttp"
)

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
// upstream built-in tools produced. A single automatic retry with a fresh
// challenge covers transient rejections and server errors, as long as no
// output was streamed yet.
func (c *Client) Chat(ctx context.Context, model string, messages []Message, opts Options) (*Result, error) {
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.sem }()

	if model == "" {
		model = c.model
	}
	reasoning := opts.Reasoning
	if reasoning == "" {
		reasoning = "none"
	}
	c.hasJourney = false
	c.warmup(ctx)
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
		CanUseTools:             !opts.NoBuiltins,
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
		if !opts.NoBuiltins {
			h.Set("x-duckai-tool-approval", "web-search")
			h.Set("x-duckai-consent-purposes", "user-location,image-generation,web-search")
		}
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
			return nil, errWrap(err, "request failed: %s", c.scrub(err.Error()))
		}
		if retryStatuses[resp.StatusCode] && attempt == 0 && !streamed {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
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
