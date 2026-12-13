package openai

import (
	"fmt"
	"regexp"
	"strings"

	"duckapi/internal/duck"
)

// Web search citations: upstream markers become OpenAI url_citation
// annotations, in finished replies and in streams.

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
