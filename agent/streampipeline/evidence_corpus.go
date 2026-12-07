package streampipeline

import (
	"bytes"
	"encoding/json"
	"math/big"
	"sort"
	"strings"
	"unicode/utf8"
)

// evidence is what an answer's quotations and figures are checked against: the
// texts and numbers of the turn's successful tool results.
type evidence struct {
	passages []evidencePassage
	values   []evidenceValue
}

// evidencePassage is one text of a tool result a quotation may come from.
type evidencePassage struct {
	text normText
	doc  *passageSource // nil when the text is not a document passage
}

// passageSource is the document a passage belongs to.
type passageSource struct {
	documentID string
	name       string
	page       int
	pageEnd    int
	chunk      int
	hasChunk   bool
}

// evidenceValue is one number of a tool result: a JSON number, or a number
// written in a text.
type evidenceValue struct {
	value    *big.Rat // with its scale applied
	shown    *big.Rat // as written, before its scale word (equal to value for a JSON number)
	percent  bool
	fromText bool
}

const (
	// minQuotationWords is the length from which quoted text is a quotation:
	// checked, tagged with its document, labelled when unsupported. A shorter
	// quoted span (a term, a title) is checked too, but only loses its
	// quotation marks when it is not found.
	minQuotationWords = 4
	// minPartWords is the least number of words of each part of a quotation
	// split by an ellipsis, so two common words cannot make a match.
	minPartWords = 3
	// minChunkOverlap is the shortest suffix/prefix overlap taken as the
	// overlap of two consecutive chunks of one document.
	minChunkOverlap = 20
)

// structuralNumberKeys are the fields of a tool result whose numbers describe
// the result (where a passage is, how many results there are, how relevant)
// rather than the data. They are not values a figure may be read from: a
// calculated "8%" must not pass because a passage has chunk_index 8.
var structuralNumberKeys = map[string]bool{
	"page": true, "page_end": true, "pages": true, "chunk_index": true, "chunk_count": true,
	"relevance": true, "score": true, "distance": true,
	"returned_count": true, "total_count": true, "matched_passage_count": true,
	"page_size": true, "size_bytes": true, "version_no": true, "depth": true,
}

// buildEvidence collects the evidence of a turn: the tool results, and texts
// the caller vouches for (an investigated proposal's checked facts), each one
// passage that is not a document's. Results of agent delegations (exclude) are
// left out: a sub-agent's answer is not a source, and its own unsupported text
// must not support the caller's.
func buildEvidence(results []ToolStepResult, exclude map[string]bool, texts []string) *evidence {
	b := &evidenceBuilder{ev: &evidence{}, seenText: map[string]bool{}, seenChunk: map[string]bool{}}
	for i := range results {
		r := &results[i]
		if !r.Success || r.Skipped || r.Content == "" || exclude[r.ToolName] {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader([]byte(r.Content)))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err == nil && !dec.More() {
			b.addJSON(v, nil)
			continue
		}
		b.addText(r.Content, nil)
	}
	for _, t := range texts {
		b.addText(t, nil)
	}
	b.joinChunks()
	return b.ev
}

type evidenceBuilder struct {
	ev        *evidence
	seenText  map[string]bool
	seenChunk map[string]bool
	docChunks map[string][]docChunk // document id → its passages with a chunk index
	docOrder  []string
}

type docChunk struct {
	text string
	src  passageSource
}

func (b *evidenceBuilder) addJSON(v any, doc *passageSource) {
	switch x := v.(type) {
	case map[string]any:
		if content, ok := x["content"].(string); ok && (doc != nil || isString(x["document_id"]) || isString(x["document_name"])) {
			src := passageFromObject(x, doc)
			b.addText(content, &src)
			for _, k := range sortedKeys(x) {
				if _, isNumber := x[k].(json.Number); k == "content" || (isNumber && structuralNumberKeys[k]) {
					continue
				}
				b.addJSON(x[k], nil)
			}
			return
		}
		var childDoc *passageSource
		if _, ok := x["matched_passages"]; ok {
			childDoc = &passageSource{documentID: stringField(x, "id"), name: firstNonEmpty(stringField(x, "title"), stringField(x, "filename"))}
		}
		for _, k := range sortedKeys(x) {
			if k == "matched_passages" {
				b.addJSON(x[k], childDoc)
				continue
			}
			if _, isNumber := x[k].(json.Number); isNumber && structuralNumberKeys[k] {
				continue
			}
			b.addJSON(x[k], nil)
		}
	case []any:
		for _, item := range x {
			b.addJSON(item, doc)
		}
	case string:
		b.addText(x, nil)
	case json.Number:
		if r, ok := new(big.Rat).SetString(x.String()); ok {
			b.ev.values = append(b.ev.values, evidenceValue{value: r, shown: r})
		}
	}
}

// addText adds a text as a passage, and its numbers as values.
func (b *evidenceBuilder) addText(s string, src *passageSource) {
	if strings.TrimSpace(s) == "" {
		return
	}
	if src != nil && src.hasChunk && src.documentID != "" {
		key := src.documentID + "\x00" + itoa(src.chunk)
		if b.seenChunk[key] {
			return
		}
		b.seenChunk[key] = true
		if b.docChunks == nil {
			b.docChunks = map[string][]docChunk{}
		}
		if _, ok := b.docChunks[src.documentID]; !ok {
			b.docOrder = append(b.docOrder, src.documentID)
		}
		b.docChunks[src.documentID] = append(b.docChunks[src.documentID], docChunk{text: s, src: *src})
	} else if src == nil {
		if b.seenText[s] {
			return
		}
		b.seenText[s] = true
	}
	b.ev.passages = append(b.ev.passages, evidencePassage{text: normalizeText(s), doc: src})
	for _, tok := range scanNumbers(s) {
		b.ev.values = append(b.ev.values, evidenceValue{value: tok.value(), shown: tok.shown, percent: tok.percent, fromText: true})
	}
}

// joinChunks adds, for each two consecutive chunks of one document, their
// joined text (the chunker's overlap removed), so a quotation across a chunk
// boundary matches, and its page tag names the pages of those two chunks. A
// quotation longer than a chunk and spanning three is not matched.
func (b *evidenceBuilder) joinChunks() {
	for _, id := range b.docOrder {
		chunks := b.docChunks[id]
		sort.Slice(chunks, func(i, j int) bool { return chunks[i].src.chunk < chunks[j].src.chunk })
		for i := 0; i+1 < len(chunks); i++ {
			first, second := chunks[i], chunks[i+1]
			if second.src.chunk != first.src.chunk+1 {
				continue
			}
			src := first.src
			src.pageEnd = maxInt(second.src.page, second.src.pageEnd)
			if src.pageEnd == src.page {
				src.pageEnd = 0
			}
			text := mergeOverlap(first.text, second.text)
			b.ev.passages = append(b.ev.passages, evidencePassage{text: normalizeText(text), doc: &src})
		}
	}
}

// mergeOverlap joins two consecutive chunks, dropping the longest suffix of a
// that b starts with (the chunker's sliding-window overlap).
func mergeOverlap(a, b string) string {
	maxK := len(a)
	if len(b) < maxK {
		maxK = len(b)
	}
	for k := maxK; k >= minChunkOverlap; k-- {
		if strings.HasSuffix(a, b[:k]) {
			return a + b[k:]
		}
	}
	return a + " " + b
}

func passageFromObject(x map[string]any, doc *passageSource) passageSource {
	var src passageSource
	if doc != nil {
		src = *doc
	}
	if id := stringField(x, "document_id"); id != "" {
		src.documentID = id
	}
	if name := stringField(x, "document_name"); name != "" {
		src.name = name
	}
	if n, ok := intField(x, "page"); ok {
		src.page = n
	}
	if n, ok := intField(x, "page_end"); ok && n != src.page {
		src.pageEnd = n
	}
	if n, ok := intField(x, "chunk_index"); ok {
		src.chunk, src.hasChunk = n, true
	}
	return src
}

// findQuotation finds where a quotation occurs: every part between ellipses
// in one passage, in order, at word boundaries. partial is true while the
// quotation is still being written: its last part may be a prefix and may be
// shorter than minPartWords.
func (e *evidence) findQuotation(q string, partial bool) (*evidencePassage, [][2]int, bool) {
	parts := quotationParts(q)
	if len(parts) == 0 {
		return nil, nil, false
	}
	if len(parts) > 1 {
		for i, p := range parts {
			if partial && i == len(parts)-1 {
				continue
			}
			if len(strings.Fields(p)) < minPartWords {
				return nil, nil, false
			}
		}
	}
	for i := range e.passages {
		p := &e.passages[i]
		if ranges, ok := findParts(p.text.s, parts, partial); ok {
			return p, ranges, true
		}
	}
	return nil, nil, false
}

// quotationParts splits a normalized quotation at its ellipses.
func quotationParts(q string) []string {
	n := normalizeQuote(q)
	n = strings.ReplaceAll(n, "[...]", "...")
	n = strings.ReplaceAll(n, "(...)", "...")
	var parts []string
	for i, p := range strings.Split(n, "...") {
		if i > 0 {
			p = strings.TrimLeft(p, ".")
		}
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

// findParts finds each part in s, in order, each at word boundaries (the last
// one only at its start when partial).
func findParts(s string, parts []string, partial bool) ([][2]int, bool) {
	ranges := make([][2]int, 0, len(parts))
	pos := 0
	for i, part := range parts {
		requireEnd := !partial || i != len(parts)-1
		at := indexAtBoundaries(s, part, pos, requireEnd)
		if at < 0 {
			return nil, false
		}
		ranges = append(ranges, [2]int{at, at + len(part)})
		pos = at + len(part)
	}
	return ranges, true
}

// indexAtBoundaries is the first index of part in s at or after from, where it
// does not start (or, with requireEnd, end) inside a word.
func indexAtBoundaries(s, part string, from int, requireEnd bool) int {
	for from <= len(s) {
		i := strings.Index(s[from:], part)
		if i < 0 {
			return -1
		}
		at := from + i
		end := at + len(part)
		startOK := at == 0 || !isWordRune(lastRune(s[:at])) || !isWordRune(firstRune(part))
		endOK := !requireEnd || end == len(s) || !isWordRune(firstRune(s[end:])) || !isWordRune(lastRune(part))
		if startOK && endOK {
			return at
		}
		_, sz := utf8.DecodeRuneInString(s[at:])
		from = at + sz
	}
	return -1
}

func firstRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

func lastRune(s string) rune {
	r, _ := utf8.DecodeLastRuneInString(s)
	return r
}

// supportsFigure reports whether a figure of the answer is a value of the
// evidence: the value, read at the figure's precision and scale, is the
// figure; or, for a number written in a text, its digits as written are.
func (e *evidence) supportsFigure(tok numberToken) bool {
	for _, v := range e.values {
		if tok.percent {
			if (v.percent || !v.fromText) && roundEqual(v.shown, tok.shown, tok.decimals) {
				return true
			}
			continue
		}
		if v.percent {
			continue
		}
		scaled := new(big.Rat).Quo(v.value, tok.scale)
		if roundEqual(scaled, tok.shown, tok.decimals) {
			return true
		}
		if v.fromText && roundEqual(v.shown, tok.shown, tok.decimals) {
			return true
		}
	}
	return false
}

func isString(v any) bool { _, ok := v.(string); return ok }

func stringField(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func intField(m map[string]any, k string) (int, bool) {
	n, ok := m[k].(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil {
		return 0, false
	}
	return int(i), true
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
