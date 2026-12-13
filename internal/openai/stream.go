package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"duckapi/internal/duck"
)

// streamChat serves a streaming chat completion. When function tools are
// active the reply is buffered so it can be classified before anything is
// emitted; otherwise deltas are forwarded live, with upstream citation
// markers converted to annotations and generated images delivered as
// markdown content deltas.
func (s *Server) streamChat(w http.ResponseWriter, r *http.Request, req *ChatRequest, model string, messages []duck.Message, fnTools []Tool, toolsActive bool, mode toolChoiceMode, forced string, opts duck.Options, inputText string, event *Event, rf respFormat, stops []string, maxTok int, count int, parallel, legacy bool) {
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

	jsonMode := rf.active() && !toolsActive
	acquire := func() (*duck.Result, error) {
		switch {
		case jsonMode:
			return s.chatForJSON(r.Context(), model, messages, rf, opts)
		case toolsActive:
			return s.chatForTools(r.Context(), model, messages, fnTools, mode, forced, opts)
		default:
			return s.Client.Chat(r.Context(), model, messages, opts)
		}
	}
	fail := func(err error) {
		status, emsg, typ, code := upstreamError(err)
		event.Status = status
		event.Err = err.Error()
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", strconv.Itoa(secondsToUTCMidnight()))
		}
		writeError(w, status, emsg, typ, code, "")
	}

	if count > 1 {
		results := make([]*duck.Result, 0, count)
		for i := 0; i < count; i++ {
			res, err := acquire()
			if err != nil {
				fail(err)
				return
			}
			results = append(results, res)
		}
		event.Status = http.StatusOK
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		var completionAll strings.Builder
		for i, res := range results {
			c := base()
			c.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{Role: "assistant"}}}
			send(c)
			finish := "stop"
			if calls, ok := parseToolCalls(res.Text, fnTools); ok && toolsActive {
				calls = limitCalls(calls, parallel)
				event.ToolCall = true
				deltas := make([]ChunkToolCall, len(calls))
				for j, call := range calls {
					deltas[j] = ChunkToolCall{Index: j, ID: call.ID, Type: "function", Function: call.Function}
				}
				c := base()
				if legacy {
					fn := calls[0].Function
					c.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{FunctionCall: &fn}}}
					finish = "function_call"
				} else {
					c.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{ToolCalls: deltas}}}
					finish = "tool_calls"
				}
				send(c)
				completionAll.WriteString(mustJSON(calls))
			} else {
				content, anns := applyCitations(res.Text, res.Citations)
				if !jsonMode && (len(stops) > 0 || maxTok > 0) {
					content, finish = shapeText(content, stops, maxTok)
					anns = dropAnnsPast(anns, len([]rune(content)))
				}
				for _, img := range res.Images {
					content += imageMarkdown(img)
				}
				if len(res.Builtins) > 0 {
					event.ToolCall = true
				}
				for _, piece := range splitRunes(content, 80) {
					c := base()
					c.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{Content: piece}}}
					send(c)
				}
				if len(anns) > 0 {
					c := base()
					c.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{Annotations: anns}}}
					send(c)
				}
				completionAll.WriteString(content)
			}
			fin := base()
			fin.Choices = []ChunkChoice{{Index: i, Delta: ChunkDelta{}, FinishReason: &finish}}
			send(fin)
		}
		if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
			u := base()
			u.Choices = []ChunkChoice{}
			u.Usage = usage(completionAll.String())
			send(u)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}

	if jsonMode {
		res, err := acquire()
		if err != nil {
			fail(err)
			return
		}
		event.Status = http.StatusOK
		startStream()
		for _, piece := range splitRunes(res.Text, 80) {
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: piece}}}
			send(c)
		}
		finishStream("stop", usage(res.Text))
		return
	}

	if toolsActive {
		res, err := s.chatForTools(r.Context(), model, messages, fnTools, mode, forced, opts)
		if err != nil {
			fail(err)
			return
		}
		event.Status = http.StatusOK
		startStream()
		if calls, ok := parseToolCalls(res.Text, fnTools); ok {
			calls = limitCalls(calls, parallel)
			event.ToolCall = true
			c := base()
			deltas := make([]ChunkToolCall, len(calls))
			for i, call := range calls {
				deltas[i] = ChunkToolCall{Index: i, ID: call.ID, Type: "function", Function: call.Function}
			}
			if legacy {
				fn := calls[0].Function
				c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{FunctionCall: &fn}}}
			} else {
				c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{ToolCalls: deltas}}}
			}
			send(c)
			finish := "tool_calls"
			if legacy {
				finish = "function_call"
			}
			finishStream(finish, usage(mustJSON(calls)))
			return
		}
		content, anns := applyCitations(res.Text, res.Citations)
		finish := "stop"
		if len(stops) > 0 || maxTok > 0 {
			content, finish = shapeText(content, stops, maxTok)
			anns = dropAnnsPast(anns, len([]rune(content)))
		}
		for _, img := range res.Images {
			content += imageMarkdown(img)
		}
		if len(res.Builtins) > 0 {
			event.ToolCall = true
		}
		for _, piece := range splitRunes(content, 80) {
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: piece}}}
			send(c)
		}
		if len(anns) > 0 {
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Annotations: anns}}}
			send(c)
		}
		finishStream(finish, usage(content))
		return
	}

	started := false
	var emitted strings.Builder
	filter := &citationFilter{}
	shaper := &shapeFilter{stops: stops, maxTok: maxTok}
	opts.OnDelta = func(delta string) {
		if !started {
			started = true
			startStream()
		}
		out := filter.feed(delta)
		out = shaper.feed(out)
		if out == "" {
			return
		}
		emitted.WriteString(out)
		c := base()
		c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: out}}}
		send(c)
	}
	opts.OnImage = func(b64 string) {
		if !started {
			started = true
			startStream()
		}
		md := imageMarkdown(b64)
		emitted.WriteString(md)
		c := base()
		c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: md}}}
		send(c)
	}
	res, err := s.Client.Chat(r.Context(), model, messages, opts)
	if err != nil && !started {
		fail(err)
		return
	}
	if !started {
		startStream()
	}
	if tail := filter.flush(); tail != "" {
		if out := shaper.feed(tail); out != "" {
			emitted.WriteString(out)
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: out}}}
			send(c)
		}
	}
	if tail := shaper.flush(); tail != "" {
		emitted.WriteString(tail)
		c := base()
		c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Content: tail}}}
		send(c)
	}
	if res != nil {
		if anns := dropAnnsPast(filter.annotations(res.Citations), len([]rune(emitted.String()))); len(anns) > 0 {
			c := base()
			c.Choices = []ChunkChoice{{Index: 0, Delta: ChunkDelta{Annotations: anns}}}
			send(c)
		}
		if len(res.Builtins) > 0 {
			event.ToolCall = true
		}
	}
	if err != nil {
		// Mid-stream failure: headers are already sent, so emit an SSE
		// error object instead of a clean stop chunk.
		status, emsg, typ, code := upstreamError(err)
		event.Status = status
		event.Err = err.Error()
		b, _ := json.Marshal(ErrorResponse{Error: errorDetail(emsg, typ, code, "")})
		fmt.Fprintf(w, "data: %s\n\n", b)
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}
	event.Status = http.StatusOK
	finish := "stop"
	if shaper.finish != "" {
		finish = shaper.finish
	}
	finishStream(finish, usage(emitted.String()))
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
