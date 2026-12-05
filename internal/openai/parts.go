package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
	"image/png": true, "image/jpeg": true, "image/webp": true, "image/gif": true,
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
	for _, p := range parts {
		switch p.Type {
		case "text":
			blocks = append(blocks, duck.Block{Kind: "text", Text: p.Text})
		case "image_url":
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
	if strings.HasPrefix(url, "data:") {
		mime, b64, ok := splitDataURI(url)
		if !ok || !imageMimes[mime] {
			return duck.Block{}, "image data URI must be png, jpeg, webp or gif"
		}
		if err := checkBase64Size(b64); err != "" {
			return duck.Block{}, err
		}
		return duck.Block{Kind: "image", MimeType: mime, DataURI: url}, ""
	}
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return duck.Block{}, "image_url must be an http(s) URL or a data URI"
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return duck.Block{}, "image_url could not be fetched"
	}
	resp, err := http.DefaultClient.Do(req)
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
	mime := resp.Header.Get("Content-Type")
	if i := strings.Index(mime, ";"); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	if !imageMimes[mime] {
		mime = http.DetectContentType(data)
	}
	if !imageMimes[mime] {
		return duck.Block{}, "image_url did not return a png, jpeg, webp or gif image"
	}
	uri := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
	return duck.Block{Kind: "image", MimeType: mime, DataURI: uri}, ""
}

func resolveFile(filename, fileData string) (duck.Block, string) {
	b64 := fileData
	if strings.HasPrefix(fileData, "data:") {
		_, rest, ok := splitDataURI(fileData)
		if !ok {
			return duck.Block{}, "file_data data URI is malformed"
		}
		b64 = rest
	}
	if err := checkBase64Size(b64); err != "" {
		return duck.Block{}, err
	}
	if _, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64)); err != nil {
		return duck.Block{}, "file_data must be base64-encoded"
	}
	if filename == "" {
		filename = "document.pdf"
	}
	return duck.Block{Kind: "file", MimeType: "application/pdf", Base64: b64, Filename: filename}, ""
}

func splitDataURI(uri string) (mime, b64 string, ok bool) {
	rest, found := strings.CutPrefix(uri, "data:")
	if !found {
		return "", "", false
	}
	head, data, found := strings.Cut(rest, ",")
	if !found || !strings.HasSuffix(head, ";base64") {
		return "", "", false
	}
	return strings.TrimSuffix(head, ";base64"), data, true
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
	case "minimal", "low", "medium", "high":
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
	if len(anns) == 0 {
		return text, nil
	}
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
