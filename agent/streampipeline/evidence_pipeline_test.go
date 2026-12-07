package streampipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/ontogisai/oga-kit-sdk/agent"
)

const fabricatedQuote = "growth was a record in every single market"

func evidenceGateway(chunks []string) *fakeGateway {
	return &fakeGateway{
		tools: map[string]json.RawMessage{
			"kg_doc_content": json.RawMessage(fixtureResults()[0].Content),
		},
		streamChunks: chunks,
		completion:   strings.Join(chunks, ""),
	}
}

func evidencePlanner() *scriptedPlanner {
	return &scriptedPlanner{steps: []ToolPlanStep{{Name: "read", ToolName: "kg_doc_content", DependsOn: -1}}}
}

func artifactsAndSummary(t *testing.T, events []*agent.StreamEvent) (string, *agent.EvidenceSummaryPayload) {
	t.Helper()
	var text strings.Builder
	var sum *agent.EvidenceSummaryPayload
	artifacts := 0
	for _, e := range events {
		switch p := e.Payload.(type) {
		case *agent.ArtifactPayload:
			if artifacts == 0 && p.Append {
				t.Error("the first artifact of the answer must not append")
			}
			if artifacts > 0 && !p.Append {
				t.Error("an artifact after the first must append, or a collector resets the answer")
			}
			artifacts++
			for _, part := range p.Parts {
				text.WriteString(part.Text)
			}
		case *agent.EvidenceSummaryPayload:
			if sum != nil {
				t.Error("more than one task/evidence_summary")
			}
			sum = p
		}
	}
	return text.String(), sum
}

func TestPipeline_EvidenceCheck_StreamedAnswer(t *testing.T) {
	chunks := []string{"The release says “Data Center revenue was a record ", "$51.2 billion” and \"", fabricatedQuote, "\". It was 9", "0% of revenue."}
	events := runPipelineForTest(t, evidenceGateway(chunks), evidencePlanner(), Input{Query: "q"})
	got, sum := artifactsAndSummary(t, events)
	want := "The release says “Data Center revenue was a record $51.2 billion” (Q3 earnings release, p. 1) and " +
		fabricatedQuote + " (unverified). It was 90% (unverified) of revenue."
	if got != want {
		t.Errorf("answer\n got: %q\nwant: %q", got, want)
	}
	if sum == nil {
		t.Fatal("no task/evidence_summary")
	}
	if sum.Quotations != 2 || sum.QuotationsVerified != 1 || sum.QuotationsUnverified != 1 || sum.FiguresUnverified != 1 {
		t.Errorf("summary = %+v", *sum)
	}
}

// The pipeline hands the input's evidence texts to the check: a quotation
// taken from one is kept as written.
func TestPipeline_EvidenceCheck_InputTextsAreEvidence(t *testing.T) {
	answer := "The condition was \"segment revenue grows more slowly than the core segment\"."
	in := Input{Query: "q", evidenceTexts: []string{"Condition: segment revenue grows more slowly than the core segment."}}
	text, sum := artifactsAndSummary(t, runPipelineForTest(t, evidenceGateway([]string{answer}), evidencePlanner(), in))
	if text != answer || sum == nil || sum.QuotationsUnverified != 0 {
		t.Errorf("answer %q, summary %+v", text, sum)
	}
}

func TestPipeline_EvidenceCheck_SyncFallback(t *testing.T) {
	gw := evidenceGateway([]string{"x"})
	gw.streamErr = context.DeadlineExceeded
	gw.completion = `It said "` + fabricatedQuote + `".`
	events := runPipelineForTest(t, gw, evidencePlanner(), Input{Query: "q"})
	got, sum := artifactsAndSummary(t, events)
	if want := "It said " + fabricatedQuote + " (unverified)."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if sum == nil || sum.QuotationsUnverified != 1 {
		t.Errorf("summary = %+v, want one unverified quotation", sum)
	}
}

func TestPipeline_EvidenceCheck_Disabled(t *testing.T) {
	answer := `It said "` + fabricatedQuote + `" and 90%.`
	events := runPipelineForTest(t, evidenceGateway([]string{answer}), evidencePlanner(), Input{Query: "q", EvidenceCheck: EvidenceCheck{Disabled: true}})
	got, sum := artifactsAndSummary(t, events)
	if got != answer {
		t.Errorf("a disabled check changed the answer: %q", got)
	}
	if sum != nil {
		t.Error("a disabled check emitted task/evidence_summary")
	}
}

// RunSync's answer is JSON to parse: the check stays out of it.
func TestRunSync_EvidenceCheckIsOff(t *testing.T) {
	if in := jsonInput(Input{}, nil, ""); !in.EvidenceCheck.Disabled {
		t.Error("jsonInput left the evidence check on")
	}
}

// A plain answer (no tool ran) has no evidence: every quotation and figure in
// it is unverified.
func TestPipeline_EvidenceCheck_PlainAnswerHasNoEvidence(t *testing.T) {
	gw := &fakeGateway{streamChunks: []string{`"Revenue was a record $57.0 billion, up 22%" and 22%.`}}
	events := runPipelineForTest(t, gw, &scriptedPlanner{}, Input{Query: "q"})
	got, _ := artifactsAndSummary(t, events)
	if want := `Revenue was a record $57.0 billion, up 22% (unverified) and 22% (unverified).`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Nothing the answer says reaches a log line: the check logs nothing, and the
// summary carries counts only.
func TestPipeline_EvidenceCheck_AnswerTextIsNotLogged(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pipeline := NewPipeline()
	events := make(chan *agent.StreamEvent, 64)
	done := make(chan struct{})
	var collected []*agent.StreamEvent
	go func() {
		for e := range events {
			collected = append(collected, e)
		}
		close(done)
	}()
	gw := evidenceGateway([]string{`It said "` + fabricatedQuote + `" and 90%.`})
	_ = pipeline.runInternal(context.Background(), Deps{Config: DefaultConfig(), Logger: logger}, Input{Query: "q"}, evidencePlanner(), events, gw)
	close(events)
	<-done
	logDrainedEvents(t, logger, collected)
	if strings.Contains(buf.String(), fabricatedQuote) || strings.Contains(buf.String(), "90%") {
		t.Errorf("answer text reached the log: %s", buf.String())
	}
}

// logDrainedEvents runs the stream-collect logger over the events, as a
// collecting caller with the proactive log on would.
func logDrainedEvents(t *testing.T, logger *slog.Logger, events []*agent.StreamEvent) {
	t.Helper()
	for _, e := range events {
		logDrainedEvent(context.Background(), logger, Input{Actor: agent.EventActor{ID: "a"}}, e, DefaultConfig())
	}
}

// The non-streaming entry point returns the answer's evidence counts with
// its text, so a caller that does not read the stream can record them.
func TestRunAnswer_ReturnsTheEvidenceCounts(t *testing.T) {
	gw := evidenceGateway([]string{`It said "` + fabricatedQuote + `" and 90%.`})
	a, err := RunAnswer(context.Background(), nil, Deps{Gateway: gw, Config: DefaultConfig()}, Input{Query: "q"}, evidencePlanner())
	if err != nil {
		t.Fatalf("RunAnswer: %v", err)
	}
	if want := "It said " + fabricatedQuote + " (unverified) and 90% (unverified)."; a.Text != want {
		t.Errorf("text = %q, want %q", a.Text, want)
	}
	if a.Evidence == nil {
		t.Fatal("no evidence counts")
	}
	if a.Evidence.Quotations != 1 || a.Evidence.QuotationsUnverified != 1 || a.Evidence.FiguresUnverified != 1 {
		t.Errorf("evidence = %+v", *a.Evidence)
	}
	text, _, err := RunText(context.Background(), nil, Deps{Gateway: evidenceGateway([]string{`It said "` + fabricatedQuote + `".`}), Config: DefaultConfig()}, Input{Query: "q"}, evidencePlanner())
	if err != nil || text != "It said "+fabricatedQuote+" (unverified)." {
		t.Errorf("RunText = %q, %v: it must return the checked text too", text, err)
	}
}

func TestRunAnswer_DisabledHasNoEvidence(t *testing.T) {
	gw := evidenceGateway([]string{"Plain answer, 90%."})
	a, err := RunAnswer(context.Background(), nil, Deps{Gateway: gw, Config: DefaultConfig()}, Input{Query: "q", EvidenceCheck: EvidenceCheck{Disabled: true}}, evidencePlanner())
	if err != nil {
		t.Fatalf("RunAnswer: %v", err)
	}
	if a.Evidence != nil || a.Text != "Plain answer, 90%." {
		t.Errorf("disabled check: text %q, evidence %+v", a.Text, a.Evidence)
	}
}

// A delegated sub-agent's own counts, forwarded nested under its call, are not
// the answer's.
func TestRunAnswer_SubAgentCountsAreNotTheAnswers(t *testing.T) {
	gw := &fakeGateway{
		streamChunks: []string{"Final answer with 90%."},
		delegateRaw: []string{
			subEvent(t, agent.EventTypeArtifact, map[string]any{"parts": []map[string]any{{"text": "Sub-agent answer."}}}),
			subEvent(t, agent.EventTypeEvidenceSummary, map[string]any{"quotations": 7, "quotations_unverified": 7}),
			subEvent(t, agent.EventTypeStatus, map[string]any{"state": "completed"}),
		},
	}
	planner := &scriptedPlanner{steps: []ToolPlanStep{{Name: "ask", ToolName: "ask_knowledge_agent", Arguments: map[string]any{"question": "q"}}}}
	a, err := RunAnswer(context.Background(), nil, Deps{Gateway: gw, Config: DefaultConfig()}, Input{
		Query:       "q",
		Delegations: []AgentDelegation{{ToolName: "ask_knowledge_agent", AgentName: "knowledge-agent"}},
	}, planner)
	if err != nil {
		t.Fatalf("RunAnswer: %v", err)
	}
	if a.Evidence == nil || a.Evidence.Quotations != 0 || a.Evidence.FiguresUnverified != 1 {
		t.Errorf("evidence = %+v, want the answer's own counts (0 quotations, 1 unverified figure)", a.Evidence)
	}
}
