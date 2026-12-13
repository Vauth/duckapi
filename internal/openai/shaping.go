package openai

import (
	"encoding/json"
	"strings"
)

// Reply shaping: stop sequences and the token cap, for finished replies
// and live streams.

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
			// cut may trim trailing space off the emitted prefix at a
			// word boundary; never re-emit what already went out.
			if strings.HasPrefix(cut, f.emitted) {
				out = cut[len(f.emitted):]
			} else {
				out = ""
			}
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
