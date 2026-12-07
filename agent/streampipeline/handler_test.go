package streampipeline

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/ontogisai/oga-kit-sdk/agent"
)

// newTestRuntime builds a minimal DefaultRuntime for planner-selection tests.
// The gateway client is constructed but never dialed — reactiveStreamPlanner
// only needs it to hand to NewLLMToolPlanner; it makes no network call.
func newTestRuntime(t *testing.T, profile *agent.DomainAgentProfile) *agent.DefaultRuntime {
	t.Helper()
	deps, err := agent.ConnectRuntimeDeps(context.Background(), &agent.RuntimeDepsConfig{
		GatewayURL: "http://localhost:0",
		TenantID:   "test-tenant",
		AgentID:    "test-agent",
	})
	if err != nil {
		t.Fatalf("ConnectRuntimeDeps: %v", err)
	}
	return agent.NewDefaultRuntime(profile, deps)
}

// TestReactiveStreamPlanner_AlwaysLLM is the regression guard: the
// reactive streaming path must use LLM-driven planning (like the Knowledge
// Agent) regardless of whether the profile declares a proactive grounding
// strategy. Running the grounding strategy on the reactive path replays a
// rigid plan with unsubstituted event placeholders (e.g. {entity_id}) and
// breaks both interactive chat and the [Investigate] follow-up.
func TestReactiveStreamPlanner_AlwaysLLM(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		profile *agent.DomainAgentProfile
	}{
		{
			name: "no grounding strategy",
			profile: &agent.DomainAgentProfile{
				Name:    "Knowledge-style Agent",
				AgentID: "ka-style",
			},
		},
		{
			name: "with grounding strategy (proactive-only)",
			profile: &agent.DomainAgentProfile{
				Name:    "FM Operations Agent",
				AgentID: "fm-operations-agent",
				ProactiveReasoning: &agent.ProactiveConfig{
					GroundingStrategy: []agent.GroundingStep{
						{Name: "trigger_entity", Tool: "kg_get_entity", Required: true,
							Arguments: map[string]any{"entity_id": "{entity_id}"}},
						{Name: "history", Tool: "kg_query_entities",
							Arguments: map[string]any{"entity_type": "WorkOrder"}},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rt := newTestRuntime(t, tt.profile)
			planner := reactiveStreamPlanner(rt)
			if _, ok := planner.(*LLMToolPlanner); !ok {
				t.Fatalf("reactive planner = %T, want *LLMToolPlanner — the grounding strategy must stay advisory hints, not a deterministic planner", planner)
			}
		})
	}
}

// TestBuildReactiveRequest_InvestigationInstruction drives the request builder
// the streaming handler uses: an investigation forward with a kit instruction
// reaches the assembly query in place of the default, and without one the
// default stays.
func TestBuildReactiveRequest_InvestigationInstruction(t *testing.T) {
	rt := newTestRuntime(t, &agent.DomainAgentProfile{Name: "Review Agent", AgentID: "review-agent"})
	msg := &agent.A2AMessage{Params: &agent.MessageParams{Message: &agent.Message{
		Role:  "user",
		Parts: []agent.Part{{Text: "Is the verdict right?"}},
		Metadata: map[string]any{
			"intent":                "investigation",
			"investigation_context": `{"action_type":"record_review","target_entity_id":"ev-1","reasoning_facts":["Condition: X. Quote: \"Y\""]}`,
		},
	}}}
	const kit = "Judge each verdict by the condition its line names."
	for _, tc := range []struct {
		name, instruction, want, notWant string
	}{
		{"kit instruction", kit, kit, "whether THIS proposal is justified"},
		{"default", "", "whether THIS proposal is justified", kit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hc handlerConfig
			WithInvestigationInstruction(tc.instruction)(&hc)
			input, _ := buildReactiveRequest(t.Context(), rt.Deps().Gateway, rt, msg, hc, newToolSchemaCache())
			if !strings.Contains(input.Query, tc.want) || strings.Contains(input.Query, tc.notWant) {
				t.Errorf("query:\n%s", input.Query)
			}
		})
	}
}

// TestBuildReactiveRequest_InvestigationFactsAsEvidence: the option makes an
// investigation's facts evidence for the answer's check; without the option, or
// on a turn that is not an investigation, there are none.
func TestBuildReactiveRequest_InvestigationFactsAsEvidence(t *testing.T) {
	rt := newTestRuntime(t, &agent.DomainAgentProfile{Name: "Review Agent", AgentID: "review-agent"})
	inv := map[string]any{
		"intent":                "investigation",
		"investigation_context": `{"action_type":"record_review","target_entity_id":"ev-1","reasoning_facts":["Condition: X grows.", ""]}`,
	}
	msg := func(md map[string]any) *agent.A2AMessage {
		return &agent.A2AMessage{Params: &agent.MessageParams{Message: &agent.Message{
			Role: "user", Parts: []agent.Part{{Text: "Is the verdict right?"}}, Metadata: md,
		}}}
	}
	for _, tc := range []struct {
		name   string
		opts   []HandlerOption
		md     map[string]any
		expect []string
	}{
		{"declared", []HandlerOption{WithInvestigationFactsAsEvidence()}, inv, []string{"Condition: X grows."}},
		{"not declared", nil, inv, nil},
		{"not an investigation", []HandlerOption{WithInvestigationFactsAsEvidence()}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hc handlerConfig
			for _, o := range tc.opts {
				o(&hc)
			}
			input, _ := buildReactiveRequest(t.Context(), rt.Deps().Gateway, rt, msg(tc.md), hc, newToolSchemaCache())
			if !slices.Equal(input.evidenceTexts, tc.expect) {
				t.Errorf("evidence texts = %q, want %q", input.evidenceTexts, tc.expect)
			}
		})
	}
}
