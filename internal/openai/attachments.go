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
	"strings"
	"time"

	"duckapi/internal/duck"
)

// Content-part resolution: image and file parts from the request become
// upstream attachment blocks.

var imageMimes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/jpg": true,
	"image/webp": true, "image/gif": true,
}

const maxPartBytes = 10 << 20

type rawPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL    string `json:"url"`
		Detail string `json:"detail"`
	} `json:"image_url"`
	File *struct {
		Filename string `json:"filename"`
		FileData string `json:"file_data"`
		FileID   string `json:"file_id"`
	} `json:"file"`
	InputAudio *struct {
		Data   string `json:"data"`
		Format string `json:"format"`
	} `json:"input_audio"`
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
			if p.Text != "" {
				blocks = append(blocks, duck.Block{Kind: "text", Text: p.Text})
			}
		case "image_url":
			images++
			if images > 3 {
				return nil, "a message can carry at most 3 images (upstream limit)"
			}
			if p.ImageURL == nil || p.ImageURL.URL == "" {
				return nil, "image_url part is missing its url"
			}
			switch p.ImageURL.Detail {
			case "", "auto", "low", "high":
			default:
				return nil, "image_url detail must be auto, low or high"
			}
			b, errMsg := resolveImage(ctx, p.ImageURL.URL)
			if errMsg != "" {
				return nil, errMsg
			}
			blocks = append(blocks, b)
		case "input_audio":
			return nil, "input_audio parts are not supported (the upstream takes text, image and PDF file parts)"
		case "file":
			if p.File != nil && p.File.FileData == "" && p.File.FileID != "" {
				return nil, "file_id parts are not supported; send the file inline as file_data"
			}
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
		if errMsg := checkBase64Size(b64); errMsg != "" {
			return duck.Block{}, errMsg
		}
		data, err := base64.StdEncoding.DecodeString(stripSpace(b64))
		if err != nil {
			return duck.Block{}, "image data URI is not valid base64"
		}
		if len(data) > maxPartBytes {
			return duck.Block{}, "attachment is larger than 10 MB"
		}
		return imageBlock(mt, data)
	}
	if lower := strings.ToLower(url); !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") {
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
		return duck.Block{}, "image_url could not be fetched"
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
	if !imageMagicOK(mt, data) {
		return duck.Block{}, "image bytes do not match the declared image type"
	}
	switch mt {
	case "image/png":
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return duck.Block{}, "image could not be decoded"
		}
		if cfg.Width > 16384 || cfg.Height > 16384 || int64(cfg.Width)*int64(cfg.Height) > 64<<20 {
			return duck.Block{}, "image dimensions are too large"
		}
		uri := "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString(data)
		return duck.Block{Kind: "image", MimeType: mt, DataURI: uri}, ""
	case "image/webp":
		uri := "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString(data)
		return duck.Block{Kind: "image", MimeType: mt, DataURI: uri}, ""
	case "image/jpeg", "image/gif":
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return duck.Block{}, "image could not be decoded"
		}
		if cfg.Width > 16384 || cfg.Height > 16384 || int64(cfg.Width)*int64(cfg.Height) > 32<<20 {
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
		if buf.Len() > maxPartBytes {
			return duck.Block{}, "image is larger than 10 MB after conversion to png"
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
	data, err := base64.StdEncoding.DecodeString(stripSpace(b64))
	if err != nil {
		return duck.Block{}, "file_data must be base64-encoded"
	}
	filename = path.Base(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, filename))
	if filename == "" || filename == "." || filename == ".." || filename == "/" {
		filename = "document.pdf"
	}
	if r := []rune(filename); len(r) > 255 {
		filename = string(r[:255])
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

// stripSpace removes whitespace some clients wrap base64 payloads with.
func stripSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, s)
}

func checkBase64Size(b64 string) string {
	if len(b64) > (maxPartBytes*4/3 + 1024) {
		return "attachment is larger than 10 MB"
	}
	return ""
}

// imageMagicOK verifies the leading bytes match the declared type, so a
// mislabelled payload is rejected here instead of upstream.
func imageMagicOK(mt string, data []byte) bool {
	switch mt {
	case "image/png":
		return bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	case "image/jpeg":
		return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
	case "image/gif":
		return bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))
	case "image/webp":
		return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	}
	return false
}
