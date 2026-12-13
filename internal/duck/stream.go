package duck

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
)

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
		if e, ok := obj["error"]; ok && e != nil {
			res.Text = out.String()
			return res, errf("upstream stream error: %v", e)
		}
		switch {
		case obj["role"] == "tool-invocation" && obj["state"] == "call":
			if name, _ := obj["toolName"].(string); name != "" && len(res.Builtins) < 16 {
				res.Builtins = append(res.Builtins, name)
			}
		case obj["role"] == "tool-invocation" && obj["state"] == "result":
			if d, ok := obj["data"].(map[string]any); ok && len(res.Citations) < 128 {
				res.Citations = append(res.Citations, parseCitations(d)...)
				if len(res.Citations) > 128 {
					res.Citations = res.Citations[:128]
				}
			}
		case obj["role"] == "ui-component" && obj["name"] == "generate-image":
			if d, ok := obj["data"].(map[string]any); ok {
				if b64, _ := d["b64Image"].(string); b64 != "" && len(res.Images) < 8 && len(b64) <= 32<<20 {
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
			if out.Len()+len(msg) > 16<<20 {
				res.Text = out.String()
				return res, errf("stream exceeded size limit")
			}
			out.WriteString(msg)
			if onDelta != nil {
				onDelta(msg)
			}
		}
	}
	res.Text = out.String()
	if err := scanner.Err(); err != nil {
		return res, errWrap(err, "stream read: %v", err)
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
