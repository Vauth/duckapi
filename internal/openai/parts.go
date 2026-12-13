package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"mime"
	"net"
	"net/http"
	neturl "net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"duckapi/internal/duck"
)

// This file holds the mappings between the OpenAI shapes and the upstream
// wire protocol for the features beyond plain text: image and file content
// parts, the reasoning effort field, the upstream built-in tools (web
// search and image generation), and web search citations.

var imageMimes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/jpg": true,
	"image/webp": true, "image/gif": true,
}

const maxPartBytes = 10 << 20

type rawPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url"`
	File *struct {
		Filename string `json:"filename"`
		FileData string `json:"file_data"`
	} `json:"file"`
}

// resolveBlocks converts one message's content into upstream blocks. Plain
// string content becomes a single text block. Image URLs are fetched and
// inlined, matching how the upstream service takes attachments (embedded,
// never linked).
func resolveBlocks(ctx context.Context, m *ChatMessage) ([]duck.Block, string) {
	if len(m.Content) == 0 || string(m.Content) == "null" {
		return nil, ""
	}
	var s string
	if err := json.Unmarshal(m.Content, &s); err == nil {
		if s == "" {
			return nil, ""
		}
		return []duck.Block{{Kind: "text", Text: s}}, ""
	}
	var parts []rawPart
	if err := json.Unmarshal(m.Content, &parts); err != nil {
		return nil, "content must be a string or an array of content parts"
	}
	blocks := make([]duck.Block, 0, len(parts))
	images := 0
	for _, p := range parts {
		switch p.Type {
		case "text":
			blocks = append(blocks, duck.Block{Kind: "text", Text: p.Text})
		case "image_url":
			images++
			if images > 3 {
				return nil, "a message can carry at most 3 images (upstream limit)"
			}
			if p.ImageURL == nil || p.ImageURL.URL == "" {
				return nil, "image_url part is missing its url"
			}
			b, errMsg := resolveImage(ctx, p.ImageURL.URL)
			if errMsg != "" {
				return nil, errMsg
			}
			blocks = append(blocks, b)
		case "file":
			if p.File == nil || p.File.FileData == "" {
				return nil, "file part is missing its file_data"
			}
			b, errMsg := resolveFile(p.File.Filename, p.File.FileData)
			if errMsg != "" {
				return nil, errMsg
			}
			blocks = append(blocks, b)
		default:
			return nil, fmt.Sprintf("content part type %q is not supported (text, image_url and file are)", p.Type)
		}
	}
	return blocks, ""
}

func resolveImage(ctx context.Context, url string) (duck.Block, string) {
	if len(url) >= 5 && strings.EqualFold(url[:5], "data:") {
		mt, b64, ok := splitDataURI(url)
		if !ok || !imageMimes[mt] {
			return duck.Block{}, "image data URI must be png, jpeg, webp or gif"
		}
		data, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return duck.Block{}, "image data URI is not valid base64"
		}
		if len(data) > maxPartBytes {
			return duck.Block{}, "attachment is larger than 10 MB"
		}
		return imageBlock(mt, data)
	}
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return duck.Block{}, "image_url must be an http(s) URL or a data URI"
	}
	if u, err := neturl.Parse(url); err != nil || u.Host == "" {
		return duck.Block{}, "image_url is not a valid URL"
	} else if ip := net.ParseIP(u.Hostname()); ip != nil && !isPublicIP(ip) {
		return duck.Block{}, "image_url must not point to a private or loopback address"
	} else if h := strings.ToLower(u.Hostname()); h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") {
		return duck.Block{}, "image_url must not point to a private or loopback address"
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return duck.Block{}, "image_url could not be fetched"
	}
	resp, err := safeImageClient.Do(req)
	if err != nil {
		return duck.Block{}, "image_url could not be fetched: " + err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return duck.Block{}, fmt.Sprintf("image_url fetch returned %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPartBytes+1))
	if err != nil || len(data) > maxPartBytes {
		return duck.Block{}, "image is larger than 10 MB or could not be read"
	}
	mt := strings.ToLower(resp.Header.Get("Content-Type"))
	if i := strings.Index(mt, ";"); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	if !imageMimes[mt] {
		mt = http.DetectContentType(data)
	}
	if !imageMimes[mt] {
		return duck.Block{}, "image_url did not return a png, jpeg, webp or gif image"
	}
	return imageBlock(mt, data)
}

// imageBlock builds the upstream image block. The upstream accepts only
// png and webp — its own web client converts every attached image to one
// of those before sending — so jpeg and gif are transcoded to png here,
// mirroring that conversion.
func imageBlock(mt string, data []byte) (duck.Block, string) {
	if mt == "image/jpg" {
		mt = "image/jpeg"
	}
	switch mt {
	case "image/png", "image/webp":
		uri := "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString(data)
		return duck.Block{Kind: "image", MimeType: mt, DataURI: uri}, ""
	case "image/jpeg", "image/gif":
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return duck.Block{}, "image could not be decoded"
		}
		if cfg.Width > 16384 || cfg.Height > 16384 || int64(cfg.Width)*int64(cfg.Height) > 64<<20 {
			return duck.Block{}, "image dimensions are too large"
		}
		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return duck.Block{}, "image could not be decoded"
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return duck.Block{}, "image could not be converted to png"
		}
		uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
		return duck.Block{Kind: "image", MimeType: "image/png", DataURI: uri}, ""
	}
	return duck.Block{}, "image must be png, jpeg, webp or gif"
}

func resolveFile(filename, fileData string) (duck.Block, string) {
	b64 := fileData
	mt := ""
	if strings.HasPrefix(fileData, "data:") {
		declared, rest, ok := splitDataURI(fileData)
		if !ok {
			return duck.Block{}, "file_data data URI is malformed"
		}
		b64, mt = rest, declared
	}
	if err := checkBase64Size(b64); err != "" {
		return duck.Block{}, err
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return duck.Block{}, "file_data must be base64-encoded"
	}
	if filename == "" {
		filename = "document.pdf"
	}
	// The upstream takes the file's true type, as the web client sends
	// it: the declared data-URI type wins, then the filename extension.
	if mt == "" {
		mt = mime.TypeByExtension(path.Ext(filename))
		if i := strings.Index(mt, ";"); i >= 0 {
			mt = strings.TrimSpace(mt[:i])
		}
	}
	// The upstream's file support is PDF only (5 MB, free tier), which
	// its own client enforces at the picker; gate it here with a clear
	// message instead of forwarding a cryptic upstream rejection.
	if mt != "application/pdf" {
		return duck.Block{}, "file attachments must be PDF — the upstream supports only PDF files"
	}
	if len(data) > 5<<20 {
		return duck.Block{}, "file is larger than the upstream's 5 MB limit"
	}
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return duck.Block{}, "file is not a valid PDF"
	}
	return duck.Block{Kind: "file", MimeType: mt, Base64: base64.StdEncoding.EncodeToString(data), Filename: filename}, ""
}

func splitDataURI(uri string) (mime, b64 string, ok bool) {
	if len(uri) < 5 || !strings.EqualFold(uri[:5], "data:") {
		return "", "", false
	}
	rest := uri[5:]
	head, data, found := strings.Cut(rest, ",")
	if !found || !strings.HasSuffix(strings.ToLower(head), ";base64") {
		return "", "", false
	}
	mt := strings.TrimSuffix(head, head[len(head)-len(";base64"):])
	if i := strings.Index(mt, ";"); i >= 0 {
		mt = mt[:i]
	}
	return strings.ToLower(strings.TrimSpace(mt)), data, true
}

func checkBase64Size(b64 string) string {
	if len(b64) > (maxPartBytes*4/3 + 1024) {
		return "attachment is larger than 10 MB"
	}
	return ""
}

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

var citationRe = regexp.MustCompile(`<citation src="([\d,]+)"></citation>`)

// applyCitations converts the upstream answer's inline citation markers
// into OpenAI url_citation annotations, removing the markers from the text
// and computing indices against the cleaned text. One marker may cite
// several sources ("3,4"); each becomes its own annotation at the same
// position.
func applyCitations(text string, citations []duck.Citation) (string, []Annotation) {
	if len(citations) == 0 || !strings.Contains(text, "<citation") {
		return text, nil
	}
	byID := map[int]duck.Citation{}
	for _, c := range citations {
		byID[c.ID] = c
	}
	var out strings.Builder
	var anns []Annotation
	last := 0
	for _, m := range citationRe.FindAllStringSubmatchIndex(text, -1) {
		out.WriteString(text[last:m[0]])
		pos := len([]rune(out.String()))
		for _, id := range parseIDList(text[m[2]:m[3]]) {
			if c, ok := byID[id]; ok {
				anns = append(anns, Annotation{
					Type: "url_citation",
					URLCitation: URLCitation{
						URL: c.URL, Title: c.Title, StartIdx: pos, EndIdx: pos,
					},
				})
			}
		}
		last = m[1]
	}
	out.WriteString(text[last:])
	return out.String(), anns
}

// parseIDList parses a citation marker's source list ("3,4") into ids.
func parseIDList(s string) []int {
	var ids []int
	for _, part := range strings.Split(s, ",") {
		var id int
		if _, err := fmt.Sscanf(part, "%d", &id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// imageMarkdown renders a generated image as a markdown image with an
// inline data URI, the form OpenAI clients render in message content.
func imageMarkdown(b64 string) string {
	return "\n\n![Generated image](data:image/jpeg;base64," + b64 + ")"
}

type citationMark struct {
	id  int
	pos int
}

// citationFilter strips upstream citation markers from streamed text. It
// holds back a trailing partial marker so a marker split across deltas is
// still recognised, and records the emitted-text position of each marker.
type citationFilter struct {
	pending string
	emitted int
	marks   []citationMark
}

func (f *citationFilter) feed(s string) string {
	f.pending += s
	var out strings.Builder
	for {
		i := strings.Index(f.pending, "<citation")
		if i < 0 {
			hold := 0
			for k := 1; k < len("<citation") && k <= len(f.pending); k++ {
				if strings.HasSuffix(f.pending, "<citation"[:k]) {
					hold = k
				}
			}
			emit := f.pending[:len(f.pending)-hold]
			out.WriteString(emit)
			f.emitted += len([]rune(emit))
			f.pending = f.pending[len(f.pending)-hold:]
			break
		}
		rest := f.pending[i:]
		if loc := citationRe.FindStringSubmatchIndex(rest); loc != nil && loc[0] == 0 {
			emit := f.pending[:i]
			out.WriteString(emit)
			f.emitted += len([]rune(emit))
			for _, id := range parseIDList(rest[loc[2]:loc[3]]) {
				f.marks = append(f.marks, citationMark{id: id, pos: f.emitted})
			}
			f.pending = rest[loc[1]:]
			continue
		}
		if couldBeMarkerPrefix(rest) {
			emit := f.pending[:i]
			out.WriteString(emit)
			f.emitted += len([]rune(emit))
			f.pending = rest
			break
		}
		emit := f.pending[:i+len("<citation")]
		out.WriteString(emit)
		f.emitted += len([]rune(emit))
		f.pending = f.pending[i+len("<citation"):]
	}
	return out.String()
}

// flush returns any held-back text at the end of the stream.
func (f *citationFilter) flush() string {
	s := f.pending
	f.pending = ""
	f.emitted += len([]rune(s))
	return s
}

// annotations converts the recorded marks into OpenAI annotations.
func (f *citationFilter) annotations(citations []duck.Citation) []Annotation {
	if len(f.marks) == 0 || len(citations) == 0 {
		return nil
	}
	byID := map[int]duck.Citation{}
	for _, c := range citations {
		byID[c.ID] = c
	}
	var anns []Annotation
	for _, m := range f.marks {
		c, ok := byID[m.id]
		if !ok {
			continue
		}
		anns = append(anns, Annotation{
			Type:        "url_citation",
			URLCitation: URLCitation{URL: c.URL, Title: c.Title, StartIdx: m.pos, EndIdx: m.pos},
		})
	}
	return anns
}

func couldBeMarkerPrefix(s string) bool {
	const open = `<citation src="`
	if len(s) <= len(open) {
		return strings.HasPrefix(open, s)
	}
	if !strings.HasPrefix(s, open) {
		return false
	}
	rest := s[len(open):]
	i := 0
	for i < len(rest) && (rest[i] >= '0' && rest[i] <= '9' || rest[i] == ',') {
		i++
	}
	const closeTag = `"></citation>`
	return strings.HasPrefix(closeTag, rest[i:])
}

// parseStops decodes the stop field: a single string or an array of
// strings. The second return value is an error message, "" on success.
func parseStops(raw json.RawMessage) ([]string, string) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, ""
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		if one == "" {
			return nil, ""
		}
		return []string{one}, ""
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		if len(many) > 4 {
			return nil, "stop can carry at most 4 sequences"
		}
		out := make([]string, 0, len(many))
		for _, s := range many {
			if s != "" {
				out = append(out, s)
			}
		}
		return out, ""
	}
	return nil, "stop must be a string or an array of strings"
}

// applyStops cuts the text at the earliest stop sequence.
func applyStops(text string, stops []string) (string, bool) {
	cut := -1
	for _, s := range stops {
		if i := strings.Index(text, s); i >= 0 && (cut < 0 || i < cut) {
			cut = i
		}
	}
	if cut < 0 {
		return text, false
	}
	return text[:cut], true
}

// truncateTokens cuts the text at a word boundary so its estimated token
// count does not exceed max.
func truncateTokens(text string, max int) (string, bool) {
	if max <= 0 || estimateTokens(text) <= max {
		return text, false
	}
	runes := []rune(text)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if estimateTokens(string(runes[:mid])) <= max {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	cut := lo
	for cut > 0 && runes[cut-1] != ' ' && runes[cut-1] != '\n' && runes[cut-1] != '\t' {
		cut--
	}
	if cut == 0 {
		cut = lo
	}
	return strings.TrimRight(string(runes[:cut]), " \n\t"), true
}

// shapeText applies stop sequences and then the token cap to a finished
// reply, reporting the finish reason the shaping produced.
func shapeText(text string, stops []string, maxTok int) (string, string) {
	finish := "stop"
	if out, hit := applyStops(text, stops); hit {
		return out, finish
	}
	if out, cut := truncateTokens(text, maxTok); cut {
		return out, "length"
	}
	return text, finish
}

// respFormat is a parsed response_format field.
type respFormat struct {
	Type   string
	Name   string
	Schema json.RawMessage
}

func (rf respFormat) active() bool {
	return rf.Type == "json_object" || rf.Type == "json_schema"
}

// parseResponseFormat decodes response_format. The second return value is
// an error message, "" on success.
func parseResponseFormat(raw json.RawMessage) (respFormat, string) {
	if len(raw) == 0 || string(raw) == "null" {
		return respFormat{}, ""
	}
	var wire struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.Type == "" {
		return respFormat{}, "response_format must be an object with a type"
	}
	switch wire.Type {
	case "text":
		return respFormat{}, ""
	case "json_object":
		return respFormat{Type: "json_object"}, ""
	case "json_schema":
		if wire.JSONSchema.Name == "" {
			return respFormat{}, "response_format json_schema requires a name"
		}
		if len(wire.JSONSchema.Schema) == 0 {
			return respFormat{}, "response_format json_schema requires a schema"
		}
		var schemaObj map[string]json.RawMessage
		if json.Unmarshal(wire.JSONSchema.Schema, &schemaObj) != nil {
			return respFormat{}, "response_format json_schema schema must be a JSON object"
		}
		return respFormat{Type: "json_schema", Name: wire.JSONSchema.Name,
			Schema: wire.JSONSchema.Schema}, ""
	}
	return respFormat{}, "unsupported response_format type " + wire.Type
}

// jsonInstruction is the system instruction that emulates JSON mode.
func jsonInstruction(rf respFormat) string {
	if rf.Type == "json_schema" {
		return "Reply with a single JSON value and nothing else — no prose, " +
			"no code fences. The value must conform to this JSON schema:\n" +
			string(rf.Schema)
	}
	return "Reply with a single JSON object and nothing else — no prose, " +
		"no code fences."
}

// extractJSONValue returns the first balanced, valid JSON object or
// array in the text, or "".
func extractJSONValue(text string) string {
	text = strings.TrimSpace(text)
	text = strings.TrimPrefix(text, "```json")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSpace(text)
	for i := 0; i < len(text); i++ {
		if text[i] != '{' && text[i] != '[' {
			continue
		}
		if end := balancedEnd(text, i); end > 0 {
			if chunk := text[i:end]; json.Valid([]byte(chunk)) {
				return chunk
			}
		}
	}
	return ""
}

// validJSONReply extracts and validates the JSON value in a model reply.
func validJSONReply(text string, rf respFormat) (string, bool) {
	cand := extractJSONValue(text)
	if cand == "" {
		return "", false
	}
	if rf.Type == "json_object" && !strings.HasPrefix(cand, "{") {
		return "", false
	}
	return cand, true
}

// shapeFilter shapes a live text stream: it applies stop sequences (with
// a holdback so a stop split across deltas is still caught) and the
// token cap, mirroring the citation filter's feed/flush shape.
type shapeFilter struct {
	stops   []string
	maxTok  int
	pending string
	emitted string
	done    bool
	finish  string
}

func (f *shapeFilter) holdback() int {
	max := 0
	for _, s := range f.stops {
		if n := len([]rune(s)) - 1; n > max {
			max = n
		}
	}
	return max
}

func (f *shapeFilter) feed(delta string) string {
	if f.done {
		return ""
	}
	f.pending += delta
	if out, hit := applyStops(f.pending, f.stops); hit {
		f.pending = ""
		out = f.emit(out)
		if !f.done {
			f.done, f.finish = true, "stop"
		}
		return out
	}
	keep := f.holdback()
	runes := []rune(f.pending)
	if len(runes) <= keep {
		return ""
	}
	out := string(runes[:len(runes)-keep])
	f.pending = string(runes[len(runes)-keep:])
	return f.emit(out)
}

func (f *shapeFilter) flush() string {
	if f.done {
		return ""
	}
	out := f.pending
	f.pending = ""
	return f.emit(out)
}

// emit applies the token cap to one piece of output.
func (f *shapeFilter) emit(out string) string {
	if f.maxTok > 0 {
		room := f.maxTok - estimateTokens(f.emitted)
		if room <= 0 {
			f.done, f.finish = true, "length"
			return ""
		}
		if estimateTokens(out) > room {
			cut, _ := truncateTokens(f.emitted+out, f.maxTok)
			out = strings.TrimPrefix(cut, f.emitted)
			f.done, f.finish = true, "length"
		}
	}
	f.emitted += out
	return out
}

// dropAnnsPast removes annotations that point past runeLen runes, for
// use after a reply has been truncated by shaping.
func dropAnnsPast(anns []Annotation, runeLen int) []Annotation {
	kept := make([]Annotation, 0, len(anns))
	for _, a := range anns {
		if a.URLCitation.EndIdx <= runeLen {
			kept = append(kept, a)
		}
	}
	return kept
}

// isPublicIP reports whether ip is a globally routable unicast address.
func isPublicIP(ip net.IP) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate()
}

// safeImageClient fetches image URLs with DNS-rebinding protection: the
// host is resolved at dial time, every resolved address must be public,
// and the connection goes to a validated address. Redirects re-enter the
// same dialer, so each hop is checked.
var safeImageClient = &http.Client{
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			var ips []net.IP
			if ip := net.ParseIP(host); ip != nil {
				ips = []net.IP{ip}
			} else {
				addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				for _, a := range addrs {
					ips = append(ips, a.IP)
				}
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no addresses for %s", host)
			}
			for _, ip := range ips {
				if !isPublicIP(ip) {
					return nil, fmt.Errorf("image_url resolves to a non-public address")
				}
			}
			d := net.Dialer{Timeout: 10 * time.Second}
			var lastErr error
			for _, ip := range ips {
				conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many redirects")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("redirect to unsupported scheme")
		}
		return nil
	},
}
