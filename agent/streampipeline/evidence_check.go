package streampipeline

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ontogisai/oga-kit-sdk/agent"
)

// EvidenceCheck configures the check of an answer's quotations and figures
// against the tool results the answer was written from (and, on an
// investigation, the proposal's facts when the kit declared them evidence:
// WithInvestigationFactsAsEvidence). The check is on unless Disabled.
//
// While the answer streams, the pipeline holds back only an open quotation, a
// block quote or a number, briefly and with a size limit, and passes all other
// text through at once. Then:
//
//   - A quotation (text of at least four words in double quotation marks, in
//     ‘single curly’ ones, or in a block quote) is kept only when it occurs
//     word for word in one passage of one tool result. The parts of a
//     quotation split by an ellipsis must all occur in that passage, in order.
//     A block quote not found as a whole is checked as ordinary text.
//     A kept quotation is rendered with the passage's own characters, and when
//     the passage is a document's, followed by the document's name and page.
//     Any other quotation loses its quotation marks and is labelled unverified.
//   - Shorter quoted text (a term, a title) keeps its quotation marks when it
//     is found and loses them, without a label, when it is not.
//   - A figure (a number with a currency, a percent sign or a scale, a decimal,
//     or an integer written with thousands separators) is left as written when
//     a returned value reads as it at its precision and scale, and labelled
//     unverified otherwise.
//
// Comparisons normalize Unicode, whitespace, quote and dash variants and
// ellipses, and nothing else: no case folding and no approximate matching.
// Text in code and in URLs is not checked. A delegated sub-agent's answer is
// not evidence, and neither are the numbers that locate a result (pages,
// chunk indexes, counts, relevance). After the answer, the pipeline emits one
// task/evidence_summary event with the counts.
type EvidenceCheck struct {
	// Disabled turns the check off: the answer streams exactly as the model
	// writes it, and no task/evidence_summary is emitted.
	Disabled bool
	// Labels are the texts the check inserts. An empty field takes its
	// default (en-US).
	Labels EvidenceLabels
}

// EvidenceLabels are the texts the check inserts into an answer. Callers that
// serve other languages pass translated texts.
type EvidenceLabels struct {
	// Unverified follows a quotation or figure not found in the tool results,
	// after a space. Default "(unverified)".
	Unverified string
	// UnverifiedFootnote explains the mark † that follows an unverified figure
	// in a table; it is written under the table after "† ". Default "not found
	// in the sources of this answer".
	UnverifiedFootnote string
	// Page names one page of a document; "{page}" is replaced by the page
	// number. Default "p. {page}".
	Page string
	// Pages names a page range; "{from}" and "{to}" are replaced. Default
	// "pp. {from}–{to}".
	Pages string
}

const (
	defaultUnverifiedLabel = "(unverified)"
	defaultUnverifiedNote  = "not found in the sources of this answer"
	defaultPageLabel       = "p. {page}"
	defaultPagesLabel      = "pp. {from}–{to}"

	// footnoteMark follows an unverified figure in a table.
	footnoteMark = "†"

	// maxQuoteHoldBytes bounds the text held back while a quotation or block
	// quote is open. At the bound the quotation is released as unverified.
	maxQuoteHoldBytes = 2048
	// maxNumberHoldBytes bounds the text held back to finish a number token.
	maxNumberHoldBytes = 64
)

func (l EvidenceLabels) withDefaults() EvidenceLabels {
	if l.Unverified == "" {
		l.Unverified = defaultUnverifiedLabel
	}
	if l.UnverifiedFootnote == "" {
		l.UnverifiedFootnote = defaultUnverifiedNote
	}
	if l.Page == "" {
		l.Page = defaultPageLabel
	}
	if l.Pages == "" {
		l.Pages = defaultPagesLabel
	}
	return l
}

type checkState int

const (
	stNormal checkState = iota
	stInlineCode
	stFence
	stQuote
	stDemotedQuote
	stBlockQuote
)

// evidenceChecker checks one answer as it streams. feed takes each chunk of
// the model's output and returns the text to show now; close returns the rest.
type evidenceChecker struct {
	ev     *evidence
	labels EvidenceLabels
	sum    agent.EvidenceSummaryPayload

	buf   string // input not yet decided
	state checkState

	atLineStart bool
	prevRune    rune
	prevRune2   rune // the rune before prevRune, in plain text
	inURL       bool // inside a URL: nothing in it is checked
	inTable     bool
	tableMarks  bool

	codeTicks  int    // backticks of the open code span
	fence      string // marker of the open code block
	quoteOpen  string
	quoteClose []string
	held       strings.Builder // the open quotation's text, or the block quote's
}

// newEvidenceChecker returns a checker for an answer written from results and
// the caller's own evidence texts, or nil when the check is disabled.
func newEvidenceChecker(cfg EvidenceCheck, results []ToolStepResult, delegations []AgentDelegation, texts []string) *evidenceChecker {
	if cfg.Disabled {
		return nil
	}
	exclude := make(map[string]bool, len(delegations))
	for _, d := range delegations {
		exclude[d.ToolName] = true
	}
	return &evidenceChecker{
		ev:          buildEvidence(results, exclude, texts),
		labels:      cfg.Labels.withDefaults(),
		atLineStart: true,
		prevRune:    '\n',
	}
}

func (c *evidenceChecker) feed(s string) string {
	c.buf += s
	return c.run(false)
}

func (c *evidenceChecker) close() string {
	out := c.run(true)
	return out + c.finish()
}

func (c *evidenceChecker) summary() agent.EvidenceSummaryPayload { return c.sum }

// run decides as much of buf as it can.
func (c *evidenceChecker) run(final bool) string {
	var out strings.Builder
	for len(c.buf) > 0 {
		before, beforeState, beforeLine := len(c.buf), c.state, c.atLineStart
		n, emitted, wait := c.step(final)
		out.WriteString(emitted)
		c.buf = c.buf[n:]
		if wait {
			break
		}
		if n == 0 && c.state == beforeState && c.atLineStart == beforeLine && len(c.buf) == before && emitted == "" {
			// No progress: never spin. Pass one rune through.
			_, sz := utf8.DecodeRuneInString(c.buf)
			out.WriteString(c.buf[:sz])
			c.buf = c.buf[sz:]
		}
	}
	return out.String()
}

func (c *evidenceChecker) step(final bool) (n int, emitted string, wait bool) {
	switch c.state {
	case stInlineCode:
		return c.stepInlineCode(final)
	case stFence:
		return c.stepFence(final)
	case stQuote:
		return c.stepQuote(final)
	case stDemotedQuote:
		return c.stepDemotedQuote(final)
	case stBlockQuote:
		return c.stepBlockQuote(final)
	}
	if c.atLineStart {
		return c.stepLineStart(final)
	}
	return c.stepNormal(final)
}

// stepLineStart decides what a new line is: a block quote, a code block, a
// table row, or text (which ends a table).
func (c *evidenceChecker) stepLineStart(final bool) (int, string, bool) {
	b := c.buf
	i := 0
	for i < len(b) && i < 3 && b[i] == ' ' {
		i++
	}
	if !final && (i == len(b) || ((b[i] == '`' || b[i] == '~') && len(b)-i < 3)) {
		// Only spaces so far, or what may still become a code fence.
		return 0, "", true
	}
	rest := b[i:]
	legend := ""
	isTableRow := strings.HasPrefix(rest, "|")
	if c.inTable && !isTableRow {
		legend = c.tableLegend()
		c.inTable, c.tableMarks = false, false
	}
	c.atLineStart = false
	switch {
	case strings.HasPrefix(rest, ">"):
		n := i + 1
		if n < len(b) && b[n] == ' ' {
			n++
		}
		c.state = stBlockQuote
		c.held.Reset()
		return n, legend, false
	case strings.HasPrefix(rest, "```") || strings.HasPrefix(rest, "~~~"):
		c.state = stFence
		c.fence = rest[:3]
		return i + 3, legend + b[:i+3], false
	case isTableRow:
		c.inTable = true
	}
	return 0, legend, false
}

func (c *evidenceChecker) tableLegend() string {
	if !c.tableMarks {
		return ""
	}
	return "\n" + footnoteMark + " " + c.labels.UnverifiedFootnote + "\n"
}

// stepNormal passes plain text through, up to the next construct the check
// decides: a code span, a quotation, a number, or a line end.
func (c *evidenceChecker) stepNormal(final bool) (int, string, bool) {
	b := c.buf
	i := 0
	for i < len(b) {
		ch := b[i]
		if ch == '\n' {
			c.prevRune = '\n'
			c.inURL = false
			c.atLineStart = true
			return i + 1, b[:i+1], false
		}
		r, sz := utf8.DecodeRuneInString(b[i:])
		if unicode.IsSpace(r) || r == ')' || r == ']' || r == '>' {
			c.inURL = false
		}
		special := !c.inURL && (ch == '`' || c.isQuoteOpener(r) || isCurrencySymbol(r) || (isASCIIDigit(ch) && startsNumber(c.prevRune)))
		if !special {
			if r == '/' && c.prevRune == '/' && c.prevRune2 == ':' {
				// "://": a URL, to the next space. A label inserted into it
				// would break the link.
				c.inURL = true
			}
			c.prevRune2, c.prevRune = c.prevRune, r
			i += sz
			continue
		}
		if i > 0 {
			return i, b[:i], false
		}
		switch {
		case ch == '`':
			m := 0
			for m < len(b) && b[m] == '`' {
				m++
			}
			if m == len(b) && !final {
				return 0, "", true
			}
			c.state = stInlineCode
			c.codeTicks = m
			c.prevRune = '`'
			return m, b[:m], false
		case c.isQuoteOpener(r):
			c.state = stQuote
			c.quoteOpen = b[:sz]
			c.quoteClose = quoteClosers(r)
			c.held.Reset()
			return sz, "", false
		default:
			return c.stepNumber(final)
		}
	}
	return i, b[:i], false
}

// stepNumber decides a number token at the start of buf.
func (c *evidenceChecker) stepNumber(final bool) (int, string, bool) {
	b := c.buf
	tok, st := scanNumber(b, 0, final)
	if st == scanNeedMore {
		if len(b) <= maxNumberHoldBytes {
			return 0, "", true
		}
		tok, st = scanNumber(b, 0, true)
	}
	if st != scanOK || tok.end == 0 {
		r, sz := utf8.DecodeRuneInString(b)
		c.prevRune = r
		return sz, b[:sz], false
	}
	text := b[:tok.end]
	r, _ := utf8.DecodeLastRuneInString(text)
	c.prevRune = r
	if !tok.isFigure() {
		return tok.end, text, false
	}
	c.sum.Figures++
	if c.ev.supportsFigure(tok) {
		c.sum.FiguresVerified++
		return tok.end, text, false
	}
	c.sum.FiguresUnverified++
	if c.inTable {
		c.tableMarks = true
		return tok.end, text + footnoteMark, false
	}
	return tok.end, text + " " + c.labels.Unverified, false
}

func (c *evidenceChecker) stepInlineCode(final bool) (int, string, bool) {
	b := c.buf
	for i := 0; i < len(b); {
		switch {
		case b[i] == '`':
			m := i
			for m < len(b) && b[m] == '`' {
				m++
			}
			if m == len(b) && !final {
				if i > 0 {
					return i, b[:i], false
				}
				return 0, "", true
			}
			if m-i == c.codeTicks {
				c.state = stNormal
				c.prevRune = '`'
				return m, b[:m], false
			}
			i = m
		case strings.HasPrefix(b[i:], "\n\n"):
			// A code span does not cross a paragraph.
			c.state = stNormal
			return i, b[:i], false
		default:
			i++
		}
	}
	if strings.HasSuffix(b, "\n") && !final {
		return len(b) - 1, b[:len(b)-1], true
	}
	return len(b), b, false
}

func (c *evidenceChecker) stepFence(final bool) (int, string, bool) {
	b := c.buf
	if c.atLineStart {
		i := 0
		for i < len(b) && i < 3 && b[i] == ' ' {
			i++
		}
		if len(b)-i < 3 && !strings.Contains(b[i:], "\n") && !final {
			return 0, "", true
		}
		c.atLineStart = false
		if strings.HasPrefix(b[i:], c.fence) {
			c.state = stNormal
			return i + 3, b[:i+3], false
		}
	}
	if j := strings.IndexByte(b, '\n'); j >= 0 {
		c.atLineStart = true
		return j + 1, b[:j+1], false
	}
	return len(b), b, false
}

// stepQuote holds an open quotation until it closes, can no longer match, or
// reaches its bound.
func (c *evidenceChecker) stepQuote(final bool) (int, string, bool) {
	b := c.buf
	closeAt, closeLen, undecided := c.findCloser(b, final)
	para := strings.Index(b, "\n\n")
	if undecided && (para < 0 || closeAt < para) {
		// A ’ at the end of what has arrived: a closing mark, or an
		// apostrophe ("company’s"). Wait for the next character.
		c.held.WriteString(b[:closeAt])
		return closeAt, "", true
	}
	if closeAt >= 0 && (para < 0 || closeAt < para) {
		c.held.WriteString(b[:closeAt])
		closer := b[closeAt : closeAt+closeLen]
		c.state = stNormal
		r, _ := utf8.DecodeRuneInString(closer)
		c.prevRune = r
		return closeAt + closeLen, c.decideQuotation(c.held.String(), c.quoteOpen, closer), false
	}
	if para >= 0 {
		// A quotation does not cross a paragraph: it was never closed.
		c.held.WriteString(b[:para])
		c.state = stNormal
		return para, c.releaseUnverified(c.held.String()), false
	}
	c.held.WriteString(b)
	if final {
		c.state = stNormal
		return len(b), c.releaseUnverified(c.held.String()), false
	}
	if c.held.Len() > maxQuoteHoldBytes || !c.canStillMatch(c.held.String()) {
		// Released now, without its quotation marks; the label follows when
		// it closes.
		c.state = stDemotedQuote
		return len(b), c.held.String(), false
	}
	return len(b), "", false
}

// stepDemotedQuote passes the rest of a released quotation through, drops its
// closing mark, and labels it.
func (c *evidenceChecker) stepDemotedQuote(final bool) (int, string, bool) {
	b := c.buf
	closeAt, closeLen, undecided := c.findCloser(b, final)
	para := strings.Index(b, "\n\n")
	if undecided && (para < 0 || closeAt < para) {
		c.held.WriteString(b[:closeAt])
		return closeAt, b[:closeAt], true
	}
	end, consumed := len(b), len(b)
	closed := false
	switch {
	case closeAt >= 0 && (para < 0 || closeAt < para):
		end, consumed, closed = closeAt, closeAt+closeLen, true
	case para >= 0:
		end, consumed, closed = para, para, true
	}
	c.held.WriteString(b[:end])
	out := b[:end]
	if closed {
		c.state = stNormal
		out += c.demotedLabel(c.held.String())
	}
	return consumed, out, false
}

func (c *evidenceChecker) demotedLabel(text string) string {
	if len(strings.Fields(text)) >= minQuotationWords {
		c.sum.Quotations++
		c.sum.QuotationsUnverified++
		return " " + c.labels.Unverified
	}
	c.sum.ShortQuotes++
	c.sum.ShortQuotesUnquoted++
	return ""
}

// releaseUnverified shows a quotation that cannot be kept: without its
// quotation marks, labelled when it is long enough to be a quotation.
func (c *evidenceChecker) releaseUnverified(text string) string {
	if strings.TrimSpace(text) == "" {
		return c.quoteOpen + text
	}
	return text + c.demotedLabel(text)
}

// canStillMatch reports whether an open quotation may still occur in the
// evidence once it is complete.
func (c *evidenceChecker) canStillMatch(text string) bool {
	t := strings.TrimRight(normalizeQuote(text), " .,;:!?")
	if t == "" {
		return true
	}
	_, _, ok := c.ev.findQuotation(t, true)
	return ok
}

// decideQuotation renders a closed quotation: kept with the source's own
// characters (and its document), or released without its quotation marks.
func (c *evidenceChecker) decideQuotation(text, open, closer string) string {
	words := len(strings.Fields(normalizeQuote(text)))
	if words == 0 {
		return open + text + closer
	}
	long := words >= minQuotationWords
	rendered, moved, src, ok := c.matchQuotation(text)
	if !ok {
		return c.releaseUnverified(text)
	}
	if long {
		c.sum.Quotations++
		c.sum.QuotationsVerified++
	} else {
		c.sum.ShortQuotes++
	}
	tag := ""
	if long {
		tag = c.sourceTag(src)
	}
	return open + rendered + closer + tag + moved
}

// matchQuotation finds a quotation in the evidence and renders it with the
// source's characters. Punctuation the model put before the closing mark that
// the source does not have is returned in moved, to follow the closing mark.
func (c *evidenceChecker) matchQuotation(text string) (rendered, moved string, src *passageSource, ok bool) {
	try := func(t string) (string, *passageSource, bool) {
		p, ranges, found := c.ev.findQuotation(t, false)
		if !found {
			return "", nil, false
		}
		segs := make([]string, len(ranges))
		for i, r := range ranges {
			segs[i] = p.text.render(r[0], r[1])
		}
		out := strings.Join(segs, " … ")
		n := normalizeQuote(t)
		if strings.HasPrefix(n, "...") {
			out = "… " + out
		}
		if strings.HasSuffix(n, "...") {
			out += " …"
		}
		return out, p.doc, true
	}
	if r, s, found := try(text); found {
		return r, "", s, true
	}
	trimmed := strings.TrimRight(text, ".,;:!?")
	if trimmed != text {
		if r, s, found := try(trimmed); found {
			return r, text[len(trimmed):], s, true
		}
	}
	return "", "", nil, false
}

// sourceTag names the document a kept quotation is from, with its page.
func (c *evidenceChecker) sourceTag(src *passageSource) string {
	if src == nil || strings.TrimSpace(src.name) == "" {
		return ""
	}
	switch {
	case src.page > 0 && src.pageEnd > src.page:
		pages := strings.NewReplacer("{from}", itoa(src.page), "{to}", itoa(src.pageEnd)).Replace(c.labels.Pages)
		return " (" + src.name + ", " + pages + ")"
	case src.page > 0:
		return " (" + src.name + ", " + strings.ReplaceAll(c.labels.Page, "{page}", itoa(src.page)) + ")"
	}
	return " (" + src.name + ")"
}

// stepBlockQuote collects a block quote's lines, then decides it as one
// quotation, shown inline as a paragraph.
func (c *evidenceChecker) stepBlockQuote(final bool) (int, string, bool) {
	b := c.buf
	j := strings.IndexByte(b, '\n')
	if j < 0 {
		if final || c.held.Len()+len(b) > maxQuoteHoldBytes {
			c.held.WriteString(b)
			c.state = stNormal
			return len(b), c.decideBlock(), false
		}
		return 0, "", true
	}
	// The line, then what the next line starts with.
	next := b[j+1:]
	k := 0
	for k < len(next) && k < 3 && next[k] == ' ' {
		k++
	}
	if k == len(next) && !final {
		return 0, "", true
	}
	if c.held.Len() > 0 {
		c.held.WriteByte(' ')
	}
	c.held.WriteString(b[:j])
	if k < len(next) && next[k] == '>' && c.held.Len() <= maxQuoteHoldBytes {
		n := j + 1 + k + 1
		if n < len(b) && b[n] == ' ' {
			n++
		}
		return n, "", false
	}
	c.state = stNormal
	c.atLineStart = true
	c.prevRune = '\n'
	return j + 1, c.decideBlock() + "\n", false
}

// decideBlock decides a block quote. Found as a whole, it is a quotation,
// shown inline. Not found, it is checked as ordinary text, so quotation marks
// and figures inside it are checked on their own; when it has no quotation
// marks inside, the block itself was the quotation, and is labeled.
func (c *evidenceChecker) decideBlock() string {
	whole := strings.TrimSpace(c.held.String())
	c.held.Reset()
	if whole == "" {
		return ""
	}
	text, open, closer := whole, "“", "”"
	if r, sz := utf8.DecodeRuneInString(whole); c.isQuoteOpenerAt(r) {
		for _, cl := range quoteClosers(r) {
			if strings.HasSuffix(whole, cl) && len(whole) > sz+len(cl) {
				open, closer = whole[:sz], cl
				text = whole[sz : len(whole)-len(cl)]
				break
			}
		}
	}
	c.quoteOpen = open
	if words := len(strings.Fields(normalizeQuote(text))); words > 0 {
		if _, _, _, ok := c.matchQuotation(text); ok {
			return c.decideQuotation(text, open, closer)
		}
	}
	sub := &evidenceChecker{ev: c.ev, labels: c.labels, prevRune: '\n'}
	out := sub.feed(whole) + sub.close()
	if sub.sum.Quotations+sub.sum.ShortQuotes == 0 {
		// No quotation marks inside: the block itself was the quotation.
		return whole + c.demotedLabel(text)
	}
	c.sum.Quotations += sub.sum.Quotations
	c.sum.QuotationsVerified += sub.sum.QuotationsVerified
	c.sum.QuotationsUnverified += sub.sum.QuotationsUnverified
	c.sum.ShortQuotes += sub.sum.ShortQuotes
	c.sum.ShortQuotesUnquoted += sub.sum.ShortQuotesUnquoted
	c.sum.Figures += sub.sum.Figures
	c.sum.FiguresVerified += sub.sum.FiguresVerified
	c.sum.FiguresUnverified += sub.sum.FiguresUnverified
	return out
}

func (c *evidenceChecker) finish() string {
	var out string
	switch c.state {
	case stQuote:
		out = c.releaseUnverified(c.held.String())
	case stDemotedQuote:
		out = c.demotedLabel(c.held.String())
	case stBlockQuote:
		out = c.decideBlock()
	}
	c.state = stNormal
	if c.inTable && c.tableMarks {
		out += "\n\n" + footnoteMark + " " + c.labels.UnverifiedFootnote
		c.inTable, c.tableMarks = false, false
	}
	return out
}

// isQuoteOpener reports whether r opens a quotation here. A straight double
// quote opens one only at the start of a word (not after a digit: 12" is a
// measure). Of single quotes only ‘ opens one: a straight ' is an apostrophe
// as often as a quotation mark.
func (c *evidenceChecker) isQuoteOpener(r rune) bool {
	if r == '"' {
		return !isWordRune(c.prevRune)
	}
	return c.isQuoteOpenerAt(r)
}

func (c *evidenceChecker) isQuoteOpenerAt(r rune) bool {
	switch r {
	case '"', '“', '„', '«', '「', '『', '‘':
		return true
	}
	return false
}

// findCloser finds the first mark in b that closes the open quotation. A ’
// closes a quotation opened by ‘ only when no letter follows it: "company’s"
// is an apostrophe. A ’ at the end of b is undecided until final.
func (c *evidenceChecker) findCloser(b string, final bool) (at, size int, undecided bool) {
	at = -1
	for _, cl := range c.quoteClose {
		from := 0
		for {
			j := strings.Index(b[from:], cl)
			if j < 0 {
				break
			}
			j += from
			if cl == "’" {
				next := j + len(cl)
				if next == len(b) && !final {
					if at < 0 || j < at {
						at, size, undecided = j, len(cl), true
					}
					break
				}
				if next < len(b) && unicode.IsLetter(firstRune(b[next:])) {
					from = next
					continue
				}
			}
			if at < 0 || j < at {
				at, size, undecided = j, len(cl), false
			}
			break
		}
	}
	return at, size, undecided
}

// quoteClosers are the marks that close a quotation opened by r.
func quoteClosers(r rune) []string {
	switch r {
	case '‘':
		return []string{"’"}
	case '“':
		return []string{"”"}
	case '„':
		return []string{"“", "”"}
	case '«':
		return []string{"»"}
	case '「':
		return []string{"」"}
	case '『':
		return []string{"』"}
	}
	return []string{`"`}
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// startsNumber reports whether a digit after prev starts a number, rather than
// continuing a word ("Q3"), a number or a dotted name ("v1.18.1").
func startsNumber(prev rune) bool { return !isWordRune(prev) && prev != '.' && prev != ',' }
