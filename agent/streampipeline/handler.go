package streampipeline

import (
	"context"
	"encoding/json"
	"strings"
	"text/template"

	"github.com/ontogisai/oga-kit-sdk/agent"
)

// NewDefaultStreamHandler returns a StreamHandlerFunc that drives the
// shared streampipeline orchestrator. Wire it into DefaultRuntime via
// agent.WithStreamHandler:
//
//	runtime := agent.NewDefaultRuntime(profile, deps,
//	    agent.WithStreamHandler(streampipeline.NewDefaultStreamHandler(streampipeline.DefaultConfig())),
//	)
//
// The streaming path is the agent's REACTIVE surface — interactive operator
// chat and the [Investigate] deep link (Frontier routes the follow-up here as
// a free-text A2A message with intent="investigation"). It selects the planner
// per request:
//
//   - When the inbound message carries concrete investigation entity ids
//     (InvestigationContext seed ids, surfaced in the message metadata), it uses
//     InvestigationLLMPlanner: it front-loads a deterministic kg_get_entity per
//     seed entity (guaranteed grounding) and then lets the agent's full-toolbox
//     LLM planner add question-relevant evidence (SOP, history, trends) — the
//     same dynamic planner the chat path uses.
//   - Otherwise (plain chat) it uses LLMToolPlanner, like the platform's
//     Knowledge Agent: the LLM plans MCP tools dynamically per request.
//
// The profile's proactive_reasoning.grounding_strategy is deliberately NOT
// consulted here. A grounding strategy is a deterministic plan tuned for an
// autonomous proactive event (it references event placeholders like
// {entity_id} that only exist on the proactive event). Running it on the
// reactive path would replay that rigid plan against an interactive query —
// the placeholders pass through literally and tool calls fail. The
// investigation planner above is the reactive analogue: it seeds on CONCRETE
// ids (no placeholders) and reaches the rest of the toolbox via the LLM
// planner. The grounding strategy is consumed exclusively by the proactive
// handler (NewProactiveMessageHandler → runProactiveReasoning).
//
// All MCP tool calls and LLM completions go through deps.Gateway —
// the Platform Access Gateway — for centralised PBAC, audit, rate
// limiting, and tenant attribution.
// handlerConfig holds options applied to the reactive stream handler.
type handlerConfig struct {
	delegations []AgentDelegation
	// investigationInstruction replaces defaultInvestigationInstruction in the
	// investigation block. Empty keeps the default.
	investigationInstruction string
	// factsAsEvidence adds an investigated proposal's reasoning facts to the
	// evidence the answer is checked against.
	factsAsEvidence bool
}

// HandlerOption configures NewDefaultStreamHandler.
type HandlerOption func(*handlerConfig)

// WithInvestigationInstruction replaces the instruction that closes the
// investigation block given to the answering model when an operator
// investigates one of the agent's proposals (defaultInvestigationInstruction:
// brief on whether the proposal is justified). A kit whose proposals follow
// rules of its own (a verdict is right when its evidence meets a stated
// condition) says here how the model is to judge them; the instruction sits
// with the question, where it outweighs the profile's system prompt. Only the
// streaming route applies it: the synchronous message/send route takes no
// options. Empty or blank keeps the default.
func WithInvestigationInstruction(instruction string) HandlerOption {
	return func(hc *handlerConfig) {
		if s := strings.TrimSpace(instruction); s != "" {
			hc.investigationInstruction = s
		}
	}
}

// WithInvestigationFactsAsEvidence makes the answer's evidence check, when an
// operator investigates one of the agent's proposals, accept the proposal's
// reasoning facts as well as the turn's tool results: a quotation or figure
// the answer takes from a fact is not labelled unverified. The model is given
// the facts with the question, so without this a correct restatement of one
// (a condition the proposal was judged by) is labelled.
//
// Declare it only when the kit's code checked every quotation and figure in
// its facts against their sources before proposing, and wrote the rest of
// each fact from data, not from model text. A fact a model wrote unchecked
// would then pass as verified when the answer repeats it. Only the streaming
// route applies it; the synchronous message/send route takes no options.
func WithInvestigationFactsAsEvidence() HandlerOption {
	return func(hc *handlerConfig) { hc.factsAsEvidence = true }
}

// WithAgentDelegation enables a reactive-only agent-delegation capability: the
// domain agent's Investigate/chat loop may call ToolName to stream the named
// downstream agent's answer in. Add multiple for several
// delegations. The proactive proposal path never receives these — palette
// purity (Property 5) is preserved by construction (the proactive handler does
// not consult this option).
func WithAgentDelegation(d AgentDelegation) HandlerOption {
	return func(hc *handlerConfig) {
		if d.ToolName != "" && d.AgentName != "" {
			hc.delegations = append(hc.delegations, d)
		}
	}
}

// knowledgeAgentDelegation is the canonical reactive Knowledge Agent delegation
// descriptor. It is enabled per-agent through the profile
// (spec.reactive_delegation.knowledge_agent: true) — see effectiveDelegations —
// rather than a compile-time handler option, so kit authors opt in via config,
// default opt-out.
func knowledgeAgentDelegation() AgentDelegation {
	return AgentDelegation{
		ToolName:    "ask_knowledge_agent",
		AgentName:   "knowledge-agent",
		Description: "Ask the platform Knowledge Agent a knowledge-graph question (entities, relationships, documents, history) and receive a grounded answer. Use for broad KG lookups outside your own tools; pass the question in the \"question\" argument.",
	}
}

// effectiveDelegations merges the explicit handler-option delegations (custom
// downstream agents wired via WithAgentDelegation) with the profile-driven
// Knowledge Agent delegation (spec.reactive_delegation.knowledge_agent). The KA
// delegation is default opt-out: it is added ONLY when the profile enables it,
// and is deduplicated by ToolName so an explicit option for the same tool wins.
func effectiveDelegations(profile *agent.DomainAgentProfile, explicit []AgentDelegation) []AgentDelegation {
	out := append([]AgentDelegation(nil), explicit...)
	if profile != nil && profile.ReactiveDelegation != nil && profile.ReactiveDelegation.KnowledgeAgent {
		ka := knowledgeAgentDelegation()
		dup := false
		for _, d := range out {
			if d.ToolName == ka.ToolName {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, ka)
		}
	}
	return out
}

func NewDefaultStreamHandler(cfg Config, opts ...HandlerOption) agent.StreamHandlerFunc {
	if cfg.ToolTimeout == 0 {
		cfg = DefaultConfig()
	}
	hc := &handlerConfig{}
	for _, opt := range opts {
		opt(hc)
	}
	pipeline := NewPipeline()
	// schemaCache memoizes discovered MCP tool input schemas for the lifetime
	// of this handler so the ReAct planner renders correct tool-argument
	// summaries instead of guessing parameter names.
	schemaCache := newToolSchemaCache()

	return func(ctx context.Context, rt *agent.DefaultRuntime, msg *agent.A2AMessage, stream agent.StreamWriter) error {
		deps := rt.Deps()
		input, planner := buildReactiveRequest(ctx, deps.Gateway, rt, msg, *hc, schemaCache)

		// Bridge: streampipeline emits to a channel; we forward to the
		// StreamWriter. Channel buffered enough to absorb a typical run.
		events := make(chan *agent.StreamEvent, 32)
		runErr := make(chan error, 1)

		pipelineDeps := Deps{
			Gateway: deps.Gateway,
			Config:  cfg,
		}

		go func() {
			err := pipeline.Run(ctx, pipelineDeps, input, planner, events)
			close(events)
			runErr <- err
		}()

		for evt := range events {
			if err := stream.WriteEvent(ctx, evt); err != nil {
				// Drain remaining events to let the goroutine finish.
				for range events {
				}
				<-runErr
				return err
			}
		}

		err := <-runErr
		if closeErr := stream.Close(); err == nil {
			return closeErr
		}
		return err
	}
}

// buildReactiveRequest builds the pipeline input and the planner for one
// reactive request: interactive chat or an [Investigate] follow-up. The
// streaming handler and the synchronous message/send handler both call it, so
// a question gets the same planner, palette and investigation grounding
// whichever way it arrives. gw is the gateway the persona discovers tool
// schemas from and the planner calls.
func buildReactiveRequest(
	ctx context.Context,
	gw PlatformAccess,
	rt *agent.DefaultRuntime,
	msg *agent.A2AMessage,
	hc handlerConfig,
	schemaCache *toolSchemaCache,
) (Input, Planner) {
	userText := agent.ExtractText(msg.Params.Message.Parts)

	profile := rt.Profile()
	deps := rt.Deps()

	// Effective reactive delegations = explicit handler-option delegations
	// (custom downstream agents) + the profile-driven Knowledge Agent
	// delegation when spec.reactive_delegation.knowledge_agent is true
	// (default opt-out). Reactive-only — proactive palette purity is
	// preserved because the proactive handler never builds this set.
	delegations := effectiveDelegations(profile, hc.delegations)

	// Select the reactive planner per request. When the investigation forward
	// carries an enriched investigation context (built server-side
	// by Frontier), ground deterministically on its seed ids AND
	// anchor the assembly prompt to the original proposal; otherwise plan
	// tools dynamically via the LLM. The proactive grounding strategy is never
	// used here (see the doc comment).
	invCtx, hasInvCtx := investigationContextFromMessage(msg.Params.Message)
	var investigationIDs []string
	// plannerQuery carries a PLANNING framing for the StreamPlanner:
	// the factual proposal context + the operator's question, WITHOUT the
	// assembly-only "ground ONLY in results / do not re-propose" directive
	// that (when fed to a planner) suppresses evidence gathering and yields
	// an empty plan. The assembly still gets the full anchoring via userText.
	var plannerQuery string
	if hasInvCtx {
		investigationIDs = investigationSeedIDs(invCtx)
		plannerQuery = buildInvestigationPlannerQuery(userText, invCtx)
		userText = enrichQueryWithInvestigationContext(userText, invCtx, hc.investigationInstruction)
	}
	var planner Planner
	if len(investigationIDs) > 0 {
		// Guarantee grounding on the proposal's concrete seed entities, then
		// let the agent's full-toolbox LLM planner add question-relevant
		// evidence (SOP, history, trends). The seed fetch is batched into one
		// kg_get_entity call. When the thread already grounded these
		// seeds recently (Frontier sets investigation_seeds_grounded from
		// per-agent history recency + freshness TTL), skip the seed fetch and
		// reason over the injected history instead.
		var invOpts []InvestigationOption
		if seedsAlreadyGrounded(msg.Params.Message) {
			invOpts = append(invOpts, WithSeedsAlreadyGrounded())
		}
		planner = NewInvestigationLLMPlanner(investigationIDs, reactivePlanner(gw, rt), invOpts...)
	} else {
		planner = reactivePlanner(gw, rt)
	}

	// Determine actor identity.
	actor := agent.EventActor{
		Type:        "domain_agent",
		ID:          profile.AgentID,
		DisplayName: profile.Name,
	}

	// Determine assembly prompt from the profile's proactive system prompt.
	assemblyPrompt := ""
	if profile.ProactiveReasoning != nil {
		assemblyPrompt = profile.ProactiveReasoning.SystemPrompt
	}
	// On the investigation path, append the always-on concise-briefing format
	// contract to the ASSEMBLY system prompt (not the planner input). This
	// guarantees a succinct operator-facing verdict on every investigation,
	// independent of how sparse the proposal context was. The planner builds
	// its own system prompt (RequestPlan → PlanningSystemPrompt), so this
	// never affects tool planning.
	if hasInvCtx {
		assemblyPrompt = appendInvestigationBriefingDirective(assemblyPrompt)
	}

	// The resume token (nil on a fresh turn). Parsed once: seeds the
	// planner (SeedFacts) AND gates confirm-before-write (PendingConfirmation).
	pendingActionCtx := pendingActionContextFromMessage(msg.Params.Message)

	input := Input{
		Query:                  userText,
		PlannerQuery:           plannerQuery,
		TenantID:               deps.TenantID,
		PrincipalID:            "", // populated by gateway on outbound calls
		Actor:                  actor,
		AssemblyPrompt:         assemblyPrompt,
		ToolNames:              agent.UniqueTools(profile),
		InvestigationEntityIDs: investigationIDs,
		// Persona + palette for the ReAct planner. Reactive palette is the
		// profile tool union; the domain-agent reactive path ALSO carries the
		// profile grounding strategy as advisory hints so an
		// Investigate session reasons with the same advised tools as the
		// proposal. ask_knowledge_agent delegation is added by profile config
		// (spec.reactive_delegation.knowledge_agent) — default opt-out — and is
		// a reactive-only capability (the proactive handler never reads it).
		Persona:           reactivePersona(ctx, schemaCache, gw, profile, delegations),
		GroundingStrategy: reactiveGroundingHints(profile),
		Delegations:       delegations,
		// Resume: Frontier re-injects pending_action_context after an
		// input-required turn. SeedFacts gives the planner the paused
		// question + partial arguments structurally (not just via history), and
		// PendingConfirmation lets confirm-before-write recognise a now-confirmed
		// mutating call. Both nil/empty on a fresh turn.
		SeedFacts:           resumeSeedFacts(pendingActionCtx),
		PendingConfirmation: pendingActionCtx,
	}
	if hasInvCtx && hc.factsAsEvidence {
		input.evidenceTexts = nonEmptyStrings(invCtx.ReasoningFacts)
	}
	return input, planner
}

// reactiveStreamPlanner returns the StreamPlanner used by the reactive
// streaming path. It ALWAYS returns an LLMToolPlanner — the reactive surface
// (interactive chat + the [Investigate] follow-up) plans tools dynamically per
// request, exactly like the platform Knowledge Agent.
//
// It deliberately ignores profile.ProactiveReasoning.GroundingStrategy: a
// grounding strategy is a deterministic plan tuned for an autonomous proactive
// event and references event placeholders (e.g. {entity_id}) that do not exist
// on a reactive query. The grounding strategy is consumed only by the proactive
// handler (NewProactiveMessageHandler → runProactiveReasoning).
func reactiveStreamPlanner(rt *agent.DefaultRuntime) Planner {
	return reactivePlanner(rt.Deps().Gateway, rt)
}

// reactivePlanner is reactiveStreamPlanner over an explicit gateway.
func reactivePlanner(gw PlatformAccess, rt *agent.DefaultRuntime) Planner {
	return NewLLMToolPlanner(gw, rt.PlannerConfig())
}

// reactivePersona builds the planner persona for the reactive path: the domain
// system prompt (when the profile declares one) plus the profile tool union,
// extended with any agent-delegation capabilities (rendered into the palette so
// the planner can choose them).
//
// The profile's MCP tools are discovered via the gateway (cached) so each tool
// renders with its input-schema argument summary in the decision prompt,
// instead of a bare name the LLM has to guess arguments for. When
// discovery is unavailable the persona degrades to names-only, the
// earlier behavior. Delegation descriptors (name + description, no input schema) are
// merged in after the discovered MCP schemas.
func reactivePersona(ctx context.Context, cache *toolSchemaCache, gw PlatformAccess, profile *agent.DomainAgentProfile, delegations []AgentDelegation) PlannerPersona {
	sys := ""
	if profile != nil && profile.ProactiveReasoning != nil {
		sys = profile.ProactiveReasoning.SystemPrompt
	}
	tools := agent.UniqueTools(profile)
	schemas := cache.schemasFor(ctx, gw, tools)
	var delegationSchemas []agent.ToolSchema
	for _, d := range delegations {
		tools = append(tools, d.ToolName)
		delegationSchemas = append(delegationSchemas, agent.ToolSchema{Name: d.ToolName, Description: d.Description})
	}
	schemas = mergeToolSchemas(schemas, delegationSchemas)
	return PlannerPersona{SystemPrompt: sys, Tools: tools, ToolSchemas: schemas, AllowClarification: true}
}

// reactiveGroundingHints returns the profile grounding strategy so the reactive
// Investigate path reasons with the same advised tools as the proactive path.
// Hints are advisory under the ReAct loop — never a forced chain.
func reactiveGroundingHints(profile *agent.DomainAgentProfile) []agent.GroundingStep {
	if profile == nil || profile.ProactiveReasoning == nil {
		return nil
	}
	return profile.ProactiveReasoning.GroundingStrategy
}

// Metadata key carrying the enriched investigation context on an inbound A2A
// message (set by Frontier when it force-routes an [Investigate] follow-up).
// Mirrors the platform's stateless-investigation contract
// by value.
const metadataKeyInvestigationContext = "investigation_context"

// metadataKeyPendingActionContext carries the pending_action_context
// that Frontier re-injects on the turn AFTER an input-required pause, so the
// resuming agent's confirm-before-write recognises the now-confirmed action.
// Aliased to the agent-package constant so the body key and the serve.go header
// fallback (HeaderPendingActionContext) stay in lockstep.
const metadataKeyPendingActionContext = agent.MetadataKeyPendingActionContext

// pendingActionContextFromMessage parses the pending_action_context JSON from an
// inbound A2A message's metadata. Frontier persists the
// ClarificationPayload emitted on an input-required turn and re-injects it here.
// Returns nil when absent or unparseable — fail-safe: a missing/garbled token
// degrades to a fresh reactive turn (the agent re-asks), never a stale write.
func pendingActionContextFromMessage(m *agent.Message) *agent.ClarificationPayload {
	if m == nil || m.Metadata == nil {
		return nil
	}
	raw, ok := m.Metadata[metadataKeyPendingActionContext]
	if !ok {
		return nil
	}
	s, isStr := raw.(string)
	if !isStr || s == "" {
		return nil
	}
	var pc agent.ClarificationPayload
	if err := json.Unmarshal([]byte(s), &pc); err != nil {
		return nil
	}
	return &pc
}

// metadataKeySeedsGrounded is the boolean flag Frontier sets on a forwarded
// investigation message when this conversation thread already grounded the
// proposal's seed entities recently (within the freshness window, decided from
// per-agent history recency). When set, the reactive investigation planner
// skips the deterministic seed fetch and reasons over the injected per-agent
// history instead. Accepts bool true or the string "true".
const metadataKeySeedsGrounded = "investigation_seeds_grounded"

// seedsAlreadyGrounded reports whether the inbound message carries the
// investigation_seeds_grounded flag (set by Frontier). Absent/false → the seed
// fetch runs as normal; the flag is a pure optimization signal, so any parse
// ambiguity fails safe to "not grounded" (re-seed).
func seedsAlreadyGrounded(m *agent.Message) bool {
	if m == nil || m.Metadata == nil {
		return false
	}
	switch v := m.Metadata[metadataKeySeedsGrounded].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	default:
		return false
	}
}

// investigationContext is the local struct used to unmarshal the ENRICHED
// investigation_context JSON Frontier forwards.
// This is the fat, server-resolved shape — distinct from the thin wire handle
// gateway.InvestigationContextPayload (which no longer carries these fields).
// Reading it via a local struct keeps the SDK decoupled from the enriched
// shape's evolution; older payloads that lack proposal-anchoring fields degrade
// gracefully (zero-value strings are omitted from the prompt).
type investigationContext struct {
	ReasoningFacts   []string `json:"reasoning_facts"`
	TargetEntityID   string   `json:"target_entity_id"`
	TargetEventID    string   `json:"target_event_id"`
	TriggerEntityIDs []string `json:"trigger_entity_ids"`
	TriggerEventIDs  []string `json:"trigger_event_ids"`
	Description      string   `json:"description"`
	ActionType       string   `json:"action_type"`
	ExpectedOutcome  string   `json:"expected_outcome"`
	RiskLevel        string   `json:"risk_level"`
}

// investigationContextFromMessage parses the enriched investigation_context JSON
// from an inbound A2A message's metadata. Frontier, when it
// force-routes an [Investigate] follow-up to the proposing agent, injects the
// context it built. Returns (nil, false) when absent or unparseable — the
// caller then falls back to the LLM planner (plain chat).
func investigationContextFromMessage(m *agent.Message) (*investigationContext, bool) {
	if m == nil || m.Metadata == nil {
		return nil, false
	}
	raw, ok := m.Metadata[metadataKeyInvestigationContext]
	if !ok {
		return nil, false
	}
	s, isStr := raw.(string)
	if !isStr || s == "" {
		return nil, false
	}
	var ic investigationContext
	if err := json.Unmarshal([]byte(s), &ic); err != nil {
		return nil, false
	}
	return &ic, true
}

// investigationSeedIDs returns the deduplicated grounding seed set for the
// investigation grounding planner: the union of the singular target ids and the
// plural trigger sets. For a simple proactive proposal these collapse to one
// entity + one event; for a convergence proposal they expand to the
// system-level target plus the N correlated individuals. Falls back to the
// direct metadata array shape only when the enriched context yields nothing.
func investigationSeedIDs(ic *investigationContext) []string {
	if ic == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(id string) {
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	add(ic.TargetEntityID)
	add(ic.TargetEventID)
	for _, id := range ic.TriggerEntityIDs {
		add(id)
	}
	for _, id := range ic.TriggerEventIDs {
		add(id)
	}
	return out
}

// investigationPromptData is the view model rendered into the assembly prompt
// by investigationContextTemplate.
type investigationPromptData struct {
	ActionType      string
	Description     string
	ExpectedOutcome string
	RiskLevel       string
	ReasoningFacts  []string
	Instruction     string
	UserQuery       string
}

// investigationContextTemplate is the proposal-anchoring block prepended to the
// user's question. Sections render only when their field is
// non-empty; the trailing instruction (defaultInvestigationInstruction, or the
// kit's own from WithInvestigationInstruction) tells the assembly LLM how to
// brief on the original proposal rather than re-propose.
const investigationContextTemplate = `[Investigation context{{if .ActionType}} — the proposing agent recommended: "{{.ActionType}}"{{end}}
{{- if .Description}}
Description: {{.Description}}
{{- end}}
{{- if .ExpectedOutcome}}
Expected outcome: {{.ExpectedOutcome}}
{{- end}}
{{- if .RiskLevel}}
Risk level: {{.RiskLevel}}
{{- end}}
{{- if .ReasoningFacts}}

The proposal was raised because:
{{- range .ReasoningFacts}}
• {{.}}
{{- end}}
{{- end}}

{{.Instruction}}]

{{.UserQuery}}`

// defaultInvestigationInstruction closes the investigation block unless the kit
// replaces it (WithInvestigationInstruction).
const defaultInvestigationInstruction = `Brief the operator on whether THIS proposal is justified, grounded ONLY in the
evidence from the tool results. Do not propose a different action.`

var investigationContextTmpl = template.Must(
	template.New("investigation_context").Parse(investigationContextTemplate),
)

// enrichQueryWithInvestigationContext prepends a proposal-anchoring block to the
// user's question so the assembly LLM briefs on THE ORIGINAL proposal rather
// than re-proposing from scratch. It renders
// investigationContextTemplate with the non-empty proposal fields; when no
// anchoring fields are present (or the template fails) the query is returned
// unchanged — enrichment is best-effort and never blocks the query.
func enrichQueryWithInvestigationContext(userText string, ic *investigationContext, instruction string) string {
	if ic == nil {
		return userText
	}
	facts := nonEmptyStrings(ic.ReasoningFacts)
	if ic.ActionType == "" && ic.Description == "" && ic.ExpectedOutcome == "" && len(facts) == 0 {
		return userText
	}
	data := investigationPromptData{
		ActionType:      ic.ActionType,
		Description:     ic.Description,
		ExpectedOutcome: ic.ExpectedOutcome,
		RiskLevel:       ic.RiskLevel,
		ReasoningFacts:  facts,
		Instruction:     defaultInvestigationInstruction,
		UserQuery:       userText,
	}
	if instruction != "" {
		data.Instruction = instruction
	}
	var b strings.Builder
	if err := investigationContextTmpl.Execute(&b, data); err != nil {
		return userText
	}
	return b.String()
}

// investigationPlannerTemplate is the PLANNING-framed proposal context handed
// to the StreamPlanner. Unlike investigationContextTemplate (which
// instructs the ASSEMBLY LLM to "ground ONLY in the tool results" and "not
// propose a different action"), this template asks the planner to GATHER the
// evidence needed to assess the proposal — it deliberately omits those
// assembly-only constraints, which otherwise read to a planner as "use what
// you have, don't fetch more" and produce an empty plan. The detailed
// evidence-class hints (SOP / trend / history) are appended by the
// InvestigationLLMPlanner (augmentInvestigationQuery), which also knows the
// seed entities are already being fetched.
const investigationPlannerTemplate = `[Investigation — assess a proactive proposal{{if .ActionType}}; the proposing agent recommended: "{{.ActionType}}"{{end}}.
{{- if .Description}}
What it proposes: {{.Description}}
{{- end}}
{{- if .RiskLevel}}
Risk level: {{.RiskLevel}}
{{- end}}
{{- if .ReasoningFacts}}
It was raised because:
{{- range .ReasoningFacts}}
• {{.}}
{{- end}}
{{- end}}

Plan the tool calls that gather the evidence needed to assess this proposal and
answer the operator's question.]

{{.UserQuery}}`

var investigationPlannerTmpl = template.Must(
	template.New("investigation_planner").Parse(investigationPlannerTemplate),
)

// buildInvestigationPlannerQuery renders the planner-framed investigation query.
// It carries the factual proposal context + the operator's question
// but NONE of the assembly-only directives. When no anchoring fields are
// present it returns the user text unchanged (the planner still gets the raw
// question + the InvestigationLLMPlanner's evidence-class augmentation).
func buildInvestigationPlannerQuery(userText string, ic *investigationContext) string {
	if ic == nil {
		return userText
	}
	facts := nonEmptyStrings(ic.ReasoningFacts)
	if ic.ActionType == "" && ic.Description == "" && len(facts) == 0 {
		return userText
	}
	data := investigationPromptData{
		ActionType:     ic.ActionType,
		Description:    ic.Description,
		RiskLevel:      ic.RiskLevel,
		ReasoningFacts: facts,
		UserQuery:      userText,
	}
	var b strings.Builder
	if err := investigationPlannerTmpl.Execute(&b, data); err != nil {
		return userText
	}
	return b.String()
}

// investigationBriefingDirective is the always-applied output-format contract
// for the reactive [Investigate] briefing. It is decoupled from
// investigationContextTemplate (which renders proposal context only when
// anchoring fields are present) so that conciseness is enforced on EVERY
// investigation briefing — even when the enriched context is sparse. It is
// appended to the ASSEMBLY system prompt (consumed only by the final assembly
// LLM call in pipeline.streamAssembly), so it constrains the operator-facing
// briefing without affecting tool planning (the planner builds its own system
// prompt via RequestPlan → PlanningSystemPrompt).
const investigationBriefingDirective = `

Keep the reply concise, succinct, and direct — at most ~200 words. Lead with a
direct answer to the operator's question (for an approve/justify question, a
one-line verdict first). Choose the format that communicates fastest — e.g. a
compact table for sensor readings, a short labelled section for a distinct topic,
brief bullets or a sentence or two otherwise. Ground every statement in the tool
results; do not speculate about evidence you were not given, and say so plainly
when it is insufficient.`

// appendInvestigationBriefingDirective appends the always-on briefing format
// contract to the assembly system prompt. Applied on every reactive
// investigation regardless of how sparse the proposal context is, so the final
// briefing is concise even when investigationContextTemplate rendered nothing.
func appendInvestigationBriefingDirective(systemPrompt string) string {
	return systemPrompt + investigationBriefingDirective
}

// nonEmptyStrings returns a copy of in with empty elements dropped.
func nonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}
