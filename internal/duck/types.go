package duck

import (
	"fmt"
	"strings"
)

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
	// NoBuiltins disables upstream built-in tools for this call.
	NoBuiltins bool
	// OnDelta, when non-nil, receives each streamed text fragment.
	OnDelta func(string)
	// OnImage, when non-nil, receives each generated image (base64) as it
	// completes.
	OnImage func(string)
}

// Error is the only error type the client returns. Status carries the
// upstream HTTP status when the error came from an upstream response.
// Cause keeps the wrapped error reachable with errors.Is, so a client
// disconnect still reads as context.Canceled through the wrapping.
type Error struct {
	Msg    string
	Status int
	Cause  error
}

func (e *Error) Error() string { return e.Msg }

func (e *Error) Unwrap() error { return e.Cause }

func errf(format string, args ...any) *Error {
	return &Error{Msg: fmt.Sprintf(format, args...)}
}

// errWrap is errf with the underlying cause attached.
func errWrap(cause error, format string, args ...any) *Error {
	return &Error{Msg: fmt.Sprintf(format, args...), Cause: cause}
}

func errStatus(status int, format string, args ...any) *Error {
	return &Error{Msg: fmt.Sprintf(format, args...), Status: status}
}
