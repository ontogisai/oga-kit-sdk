package streampipeline

import (
	"encoding/json"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// The fixture: two documents (one returned as two consecutive chunks that
// overlap, as the platform's chunker writes them), and a figures query.
const (
	releaseChunk0 = "Revenue was a record $57.0 billion, up 22% from the previous quarter. " +
		"Data Center revenue was a record $51.2 billion, up 25% from the previous quarter. " +
		"Gaming revenue was $4.3 billion. The company returned $12.7 billion to shareholders during the quarter."
	releaseChunk1 = "to shareholders during the quarter. Outlook for the next quarter is revenue of $65.0 billion, plus or minus 2%. " +
		"Full-year revenue was $107.6 billion.\n\n•Expanded the platform to every major cloud this quarter."
	commentary = "Sequential growth was driven by strong demand for our accelerated computing platform."
)

func fixtureResults() []ToolStepResult {
	docs := `{"passages":[` +
		`{"document_id":"d1","document_name":"Q3 earnings release","content":` + jsonString(releaseChunk0) + `,"page":1,"chunk_index":0},` +
		`{"document_id":"d1","document_name":"Q3 earnings release","content":` + jsonString(releaseChunk1) + `,"page":2,"chunk_index":1},` +
		`{"document_id":"d2","document_name":"CFO commentary","content":` + jsonString(commentary) + `,"page":3,"chunk_index":0,"relevance":0.8},` +
		`{"document_id":"d3","document_name":"Annual report","content":"Item one is first.","page":4,"chunk_index":7},` +
		`{"document_id":"d3","document_name":"Annual report","content":"Item two is second, and the risk","page":5,"chunk_index":8},` +
		`{"document_id":"d3","document_name":"Annual report","content":"factors follow in this section.","page":6,"chunk_index":9}` +
		`],"returned_count":6,"total_count":8}`
	figures := `{"results":[` +
		`{"id":"f1","properties":{"value":96221000000,"unit":"USD"}},` +
		`{"id":"f2","properties":{"margin_pct":2.46}},` +
		`{"id":"f3","properties":{"margin_pct":2.54}}` +
		`],"total_count":3}`
	return []ToolStepResult{
		{ToolName: "kg_doc_content", Success: true, Content: docs},
		{ToolName: "kg_query_entities", Success: true, Content: figures},
		{ToolName: "kg_failed", Success: false, Content: `"Never shown in a result that failed."`},
	}
}

func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func checkAnswer(t *testing.T, results []ToolStepResult, answer string) (string, *evidenceChecker) {
	t.Helper()
	c := newEvidenceChecker(EvidenceCheck{}, results, nil, nil)
	return c.feed(answer) + c.close(), c
}

func TestEvidenceCheck_Quotations(t *testing.T) {
	cases := []struct {
		name   string
		answer string
		want   string
	}{
		{
			name:   "verbatim quotation is kept and tagged with its document and page",
			answer: `The release says “Data Center revenue was a record $51.2 billion” this quarter.`,
			want:   `The release says “Data Center revenue was a record $51.2 billion” (Q3 earnings release, p. 1) this quarter.`,
		},
		{
			name:   "ellipsis within one passage, parts in order",
			answer: `“Revenue was a record $57.0 billion … Data Center revenue was a record $51.2 billion”.`,
			want:   `“Revenue was a record $57.0 billion … Data Center revenue was a record $51.2 billion” (Q3 earnings release, p. 1).`,
		},
		{
			name:   "ellipsis joining two documents is not one quotation",
			answer: `“Gaming revenue was $4.3 billion … Sequential growth was driven by strong demand”.`,
			want:   `Gaming revenue was $4.3 billion … Sequential growth was driven by strong demand (unverified).`,
		},
		{
			name:   "sentences of two results joined without an ellipsis",
			answer: `“Gaming revenue was $4.3 billion. Sequential growth was driven by strong demand for our accelerated computing platform.”`,
			want:   `Gaming revenue was $4.3 billion. Sequential growth was driven by strong demand for our accelerated computing platform. (unverified)`,
		},
		{
			name:   "paraphrase in quotation marks",
			answer: `Management said "revenue hit a record $57 billion, up 22%".`,
			want:   `Management said revenue hit a record $57 billion, up 22% (unverified).`,
		},
		{
			name:   "quotation across a chunk boundary of one document",
			answer: `"The company returned $12.7 billion to shareholders during the quarter. Outlook for the next quarter is revenue of $65.0 billion"`,
			want:   `"The company returned $12.7 billion to shareholders during the quarter. Outlook for the next quarter is revenue of $65.0 billion" (Q3 earnings release, pp. 1–2)`,
		},
		{
			name:   "a quotation across two chunks is tagged with those chunks' pages",
			answer: `“Item two is second, and the risk factors follow in this section.”`,
			want:   `“Item two is second, and the risk factors follow in this section.” (Annual report, pp. 5–6)`,
		},
		{
			name:   "case is not folded",
			answer: `“revenue was a record $57.0 billion, up 22%”`,
			want:   `revenue was a record $57.0 billion, up 22% (unverified)`,
		},
		{
			name:   "punctuation inside the closing mark that the source lacks moves after it",
			answer: `“Gaming revenue was $4.3 billion,” the company said.`,
			want:   `“Gaming revenue was $4.3 billion” (Q3 earnings release, p. 1), the company said.`,
		},
		{
			name:   "rendered with the source's characters",
			answer: "“Full-year   revenue was $107.6 billion.”",
			want:   "“Full-year revenue was $107.6 billion.” (Q3 earnings release, p. 2)",
		},
		{
			name:   "a symbol glued to the source sentence is not part of a word",
			answer: `“Expanded the platform to every major cloud this quarter”`,
			want:   `“Expanded the platform to every major cloud this quarter” (Q3 earnings release, p. 2)`,
		},
		{
			name:   "a quotation that starts inside a word of the source",
			answer: `“panded the platform to every major cloud this quarter”`,
			want:   `panded the platform to every major cloud this quarter (unverified)`,
		},
		{
			name:   "single curly quotation marks are checked too",
			answer: `‘Gaming revenue was $4.3 billion’ and ‘the company’s gaming revenue tripled’.`,
			want:   `‘Gaming revenue was $4.3 billion’ (Q3 earnings release, p. 1) and the company’s gaming revenue tripled (unverified).`,
		},
		{
			name:   "a block quote not found as a whole has its inner quotation checked",
			answer: "> \"Gaming revenue was $4.3 billion,\" the release said.\n\nNext.",
			want:   "\"Gaming revenue was $4.3 billion\" (Q3 earnings release, p. 1), the release said.\n\nNext.",
		},
		{
			name:   "short quoted term found keeps its marks, without a tag",
			answer: `The “Data Center” segment.`,
			want:   `The “Data Center” segment.`,
		},
		{
			name:   "short quoted term not found loses its marks, without a label",
			answer: `Demand for "AI factories" grew.`,
			want:   `Demand for AI factories grew.`,
		},
		{
			name:   "text of a failed result is not evidence",
			answer: `"Never shown in a result that failed."`,
			want:   `Never shown in a result that failed. (unverified)`,
		},
		{
			name:   "block quote kept, shown inline",
			answer: "As filed:\n\n> Gaming revenue was $4.3 billion.\n\nNext.",
			want:   "As filed:\n\n“Gaming revenue was $4.3 billion.” (Q3 earnings release, p. 1)\n\nNext.",
		},
		{
			name:   "block quote not found is a plain paragraph, labelled",
			answer: "As filed:\n\n> Gaming revenue tripled to a record.\n\nNext.",
			want:   "As filed:\n\nGaming revenue tripled to a record. (unverified)\n\nNext.",
		},
		{
			name:   "an unclosed quotation is released at the paragraph end",
			answer: "He said \"growth was driven by many new things\n\nNext.",
			want:   "He said growth was driven by many new things (unverified)\n\nNext.",
		},
		{
			name:   "code is not checked",
			answer: "Run `say \"not a real quotation here\" 12.5` now.",
			want:   "Run `say \"not a real quotation here\" 12.5` now.",
		},
		{
			name:   "apostrophes and inch marks do not open quotations",
			answer: `The company's 12" wafer line.`,
			want:   `The company's 12" wafer line.`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := checkAnswer(t, fixtureResults(), tc.answer)
			if got != tc.want {
				t.Errorf("\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

func TestEvidenceCheck_Figures(t *testing.T) {
	cases := []struct {
		name   string
		answer string
		want   string
	}{
		{"exact figure", "Revenue: 96,221,000,000.", "Revenue: 96,221,000,000."},
		{"figure in billions, rounded", "Revenue was $96.2 billion.", "Revenue was $96.2 billion."},
		{"figure in millions with a suffix", "Revenue was $96,221M.", "Revenue was $96,221M."},
		{"bare decimal as written in a text", "Full year: 107.6.", "Full year: 107.6."},
		{"bare decimal not returned", "Full year: 107.9.", "Full year: 107.9 (unverified)."},
		{"calculated percentage", "Data Center was 90% of revenue.", "Data Center was 90% (unverified) of revenue."},
		{"percentage as written", "Revenue grew 22% sequentially.", "Revenue grew 22% sequentially."},
		{"percent of a value in two rows", "Margin was about 2.5%.", "Margin was about 2.5%."},
		{"scale word split from its number", "Outlook: $65.0 billion.", "Outlook: $65.0 billion."},
		{"not figures", "In Q3 FY2026, the 3rd quarter of 2026, 4 segments, v1.18.1, 10-K.", "In Q3 FY2026, the 3rd quarter of 2026, 4 segments, v1.18.1, 10-K."},
		{"a bare letter after an integer is a name", "Like 3M did.", "Like 3M did."},
		{"numbers that locate a passage are not values", "Graphics was 8% of revenue, about 0.8 of it.", "Graphics was 8% (unverified) of revenue, about 0.8 (unverified) of it."},
		{"a URL is not checked", "See https://example.com/files/report-1.5.pdf and 1.5.", "See https://example.com/files/report-1.5.pdf and 1.5 (unverified)."},
		{
			"table figures are marked and explained under the table",
			"| Quarter | Revenue |\n|---|---|\n| Q3 | $57.0 billion |\n| Q4 | $70.1 billion |\n\nDone.",
			"| Quarter | Revenue |\n|---|---|\n| Q3 | $57.0 billion |\n| Q4 | $70.1 billion† |\n\n† not found in the sources of this answer\n\nDone.",
		},
		{
			"a table at the end of the answer",
			"| Q4 | $70.1 billion |",
			"| Q4 | $70.1 billion† |\n\n† not found in the sources of this answer",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := checkAnswer(t, fixtureResults(), tc.answer)
			if got != tc.want {
				t.Errorf("\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

func TestEvidenceCheck_Summary(t *testing.T) {
	answer := `“Data Center revenue was a record $51.2 billion” and “growth was a record in every market” ` +
		`with the “Data Center” and "AI factories" segments; 90% and $57.0 billion.`
	_, c := checkAnswer(t, fixtureResults(), answer)
	s := c.summary()
	if s.Quotations != 2 || s.QuotationsVerified != 1 || s.QuotationsUnverified != 1 {
		t.Errorf("quotations = %+v, want 2 checked, 1 verified, 1 unverified", s)
	}
	if s.ShortQuotes != 2 || s.ShortQuotesUnquoted != 1 {
		t.Errorf("short quotes = %+v, want 2 checked, 1 unquoted", s)
	}
	// $51.2 billion sits inside a kept quotation and is not counted.
	if s.Figures != 2 || s.FiguresVerified != 1 || s.FiguresUnverified != 1 {
		t.Errorf("figures = %+v, want 2 checked, 1 verified, 1 unverified", s)
	}
}

// A sub-agent's answer is not evidence, so text the sub-agent could not
// support stays unsupported in the caller's answer.
func TestEvidenceCheck_DelegatedAnswerIsNotEvidence(t *testing.T) {
	results := []ToolStepResult{{ToolName: "ask_knowledge_agent", Success: true, Content: "Growth was a record in every single market."}}
	c := newEvidenceChecker(EvidenceCheck{}, results, []AgentDelegation{{ToolName: "ask_knowledge_agent", AgentName: "knowledge-agent"}}, nil)
	got := c.feed(`"Growth was a record in every single market."`) + c.close()
	if want := `Growth was a record in every single market. (unverified)`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Texts the caller vouches for (an investigated proposal's checked facts) are
// evidence: a quotation and a figure taken from one pass; without them both
// are labelled.
func TestEvidenceCheck_CallerTextsAreEvidence(t *testing.T) {
	fact := `Catalyst "Demand broadens": contradicts. Condition: segment revenue grows more slowly than the core segment, or falls below $40.0 billion.`
	answer := `"segment revenue grows more slowly than the core segment" below $40.0 billion`
	with := newEvidenceChecker(EvidenceCheck{}, fixtureResults(), nil, []string{fact})
	if got, want := with.feed(answer)+with.close(), answer; got != want {
		t.Errorf("with the fact: got %q, want %q", got, want)
	}
	without := newEvidenceChecker(EvidenceCheck{}, fixtureResults(), nil, nil)
	if got, want := without.feed(answer)+without.close(), `segment revenue grows more slowly than the core segment (unverified) below $40.0 billion (unverified)`; got != want {
		t.Errorf("without the fact: got %q, want %q", got, want)
	}
}

func TestEvidenceCheck_LabelsAreTheCallers(t *testing.T) {
	c := newEvidenceChecker(EvidenceCheck{Labels: EvidenceLabels{Unverified: "(chưa xác minh)", Page: "tr. {page}"}}, fixtureResults(), nil, nil)
	got := c.feed(`“Gaming revenue was $4.3 billion.” 107.9`) + c.close()
	if want := `“Gaming revenue was $4.3 billion.” (Q3 earnings release, tr. 1) 107.9 (chưa xác minh)`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestEvidenceCheck_DisabledIsNil(t *testing.T) {
	if c := newEvidenceChecker(EvidenceCheck{Disabled: true}, fixtureResults(), nil, nil); c != nil {
		t.Fatal("a disabled check must not be built")
	}
}

// How the model's output is split into chunks never changes what is shown.
func TestEvidenceCheck_ChunkingDoesNotChangeTheResult(t *testing.T) {
	answers := []string{
		"The release says “Data Center revenue was a record $51.2 billion” and \"growth was a record in every market\".\n\n" +
			"| Quarter | Revenue |\n|---|---|\n| Q4 | $70.1 billion |\n\n> Gaming revenue was $4.3 billion.\n\nRun `x \"y\" 1.5` and 90% of $96.2 billion, Q3 2026, v1.2.3.",
		"“Revenue was a record $57.0 billion … Data Center revenue was a record $51.2 billion,” it said; 2.5% and 107.9.",
		"```\n\"code\" 12.5\n```\nAfter the fence, \"The company returned $12.7 billion to shareholders during the quarter. Outlook for the next quarter is revenue of $65.0 billion\".",
		"‘Gaming revenue was $4.3 billion’ and ‘the company’s gaming revenue tripled’, see https://example.com/a-1.5.pdf.\n\n> \"Gaming revenue was $4.3 billion,\" the release said.\n",
	}
	rapid.Check(t, func(rt *rapid.T) {
		answer := rapid.SampledFrom(answers).Draw(rt, "answer")
		whole := newEvidenceChecker(EvidenceCheck{}, fixtureResults(), nil, nil)
		want := whole.feed(answer) + whole.close()

		c := newEvidenceChecker(EvidenceCheck{}, fixtureResults(), nil, nil)
		var got strings.Builder
		rest := answer
		for len(rest) > 0 {
			n := rapid.IntRange(1, 12).Draw(rt, "chunk")
			if n > len(rest) {
				n = len(rest)
			}
			// Split on a rune boundary, as a token stream does.
			for n < len(rest) && !utf8RuneStart(rest[n]) {
				n++
			}
			got.WriteString(c.feed(rest[:n]))
			rest = rest[n:]
		}
		got.WriteString(c.close())
		if got.String() != want {
			rt.Fatalf("chunked output differs\n got: %q\nwant: %q", got.String(), want)
		}
		if c.summary() != whole.summary() {
			rt.Fatalf("chunked summary %+v differs from %+v", c.summary(), whole.summary())
		}
	})
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// Plain text is never held back: what the model wrote so far is shown as soon
// as it cannot be part of a quotation, a block quote or a number.
func TestEvidenceCheck_PlainTextStreamsAtOnce(t *testing.T) {
	c := newEvidenceChecker(EvidenceCheck{}, fixtureResults(), nil, nil)
	if got := c.feed("Revenue grew strongly in the quarter "); got != "Revenue grew strongly in the quarter " {
		t.Errorf("plain text held back: shown %q", got)
	}
	if got := c.feed("as demand rose"); got != "as demand rose" {
		t.Errorf("plain text held back: shown %q", got)
	}
}

// An open quotation that can no longer match is released before it closes.
func TestEvidenceCheck_HopelessQuotationIsReleasedEarly(t *testing.T) {
	c := newEvidenceChecker(EvidenceCheck{}, fixtureResults(), nil, nil)
	got := c.feed(`He said "Revenue tripled `)
	if got != `He said Revenue tripled ` {
		t.Errorf("shown %q, want the quotation released without its mark", got)
	}
	got += c.feed(`to a record level."`) + c.close()
	if want := `He said Revenue tripled to a record level. (unverified)`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A quotation that is never closed is held only up to the bound.
func TestEvidenceCheck_HoldIsBounded(t *testing.T) {
	c := newEvidenceChecker(EvidenceCheck{}, []ToolStepResult{{Success: true, Content: strings.Repeat("word ", 1000)}}, nil, nil)
	shown := c.feed(`"` + strings.Repeat("word ", 450))
	if shown == "" {
		t.Fatal("a quotation past the hold bound was not released")
	}
}

// Text a tool returned that looks like markup is shown as text, never
// interpreted.
func TestEvidenceCheck_InsertedTextIsNotInterpreted(t *testing.T) {
	results := []ToolStepResult{{Success: true, Content: `{"passages":[{"document_id":"d","document_name":"Doc","content":"It said \"inner words are here\" and 90% of all."}]}`}}
	c := newEvidenceChecker(EvidenceCheck{}, results, nil, nil)
	got := c.feed(`“It said "inner words are here" and 90% of all.”`) + c.close()
	if want := `“It said "inner words are here" and 90% of all.” (Doc)`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
