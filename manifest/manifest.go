package manifest

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/language"
	"gopkg.in/yaml.v3"
)

// KitManifest is the top-level structure of a domain kit manifest.yaml file.
type KitManifest struct {
	APIVersion string      `yaml:"api_version"`
	Kind       string      `yaml:"kind"`
	Metadata   KitMetadata `yaml:"metadata"`
	Spec       KitSpec     `yaml:"spec"`
}

// KitMetadata contains identifying information about the kit.
type KitMetadata struct {
	// Name is the kit identifier (e.g., "example-kit", "anycompany-maintenance").
	Name string `yaml:"name"`

	// Version is the semantic version of this kit release.
	Version string `yaml:"version"`

	// DisplayName is the human-readable name, keyed by full BCP-47 locale
	// tag (e.g., "en-US", "vi-VN"). Short-form keys ("en", "vi") are
	// rejected by Validate so kit authors can never silently disagree
	// with the platform's locale parsing.
	DisplayName map[string]string `yaml:"display_name"`

	// Description is a detailed description, keyed by full BCP-47 locale
	// tag — same convention as DisplayName.
	//
	// Each locale's value is restricted Markdown (CommonMark), shown on the
	// console's kit cards:
	//   - Allowed: paragraphs, bullet and numbered lists, bold, italic,
	//     inline code and https links.
	//   - Not allowed: raw HTML, images, tables and headings. Validate
	//     rejects a raw HTML tag; the console renders with raw HTML off.
	//   - The first paragraph is the summary the card shows: one or two
	//     sentences, about 300 characters at most. Details go in later
	//     paragraphs or bullets. The length is guidance, not validated.
	//   - Write the value with YAML's literal block style (|). The folded
	//     style (>-) joins lines and breaks lists.
	//
	// A plain-text description is valid Markdown and renders as one paragraph.
	Description map[string]string `yaml:"description"`

	// Authors lists the kit authors.
	Authors []Author `yaml:"authors,omitempty"`
}

// Author identifies a kit author.
type Author struct {
	Name  string `yaml:"name"`
	Email string `yaml:"email,omitempty"`
}

// KitSpec defines the kit's contents and configuration.
type KitSpec struct {
	// PlatformVersion is a semver constraint for platform compatibility.
	PlatformVersion string `yaml:"platform_version"`

	// Dependencies lists other kits that must be installed first.
	Dependencies []Dependency `yaml:"dependencies,omitempty"`

	// OntologyFiles lists paths to ontology YAML files (entity + relationship types).
	OntologyFiles []string `yaml:"ontology_files,omitempty"`

	// ExtensionFiles lists paths to regional extension YAML files.
	ExtensionFiles []string `yaml:"extension_files,omitempty"`
	// EventTypeFiles lists paths to event-type files: documents of kind
	// EventTypeDefinition that declare the kit's entity event types (see
	// EventTypeFile). Event types are declared only in these files.
	EventTypeFiles []string `yaml:"event_type_files,omitempty"`

	// AgentProfiles lists paths to agent profile YAML files.
	AgentProfiles []string `yaml:"agent_profiles,omitempty"`

	// Tools lists paths to MCP tool definition YAML files.
	Tools []string `yaml:"tools,omitempty"`

	// PrivacyAnnotations lists paths to privacy annotation files.
	PrivacyAnnotations []string `yaml:"privacy_annotations,omitempty"`

	// SampleData lists paths to sample data files.
	SampleData []string `yaml:"sample_data,omitempty"`

	// SourceConnectors declares continuous-ingress Source Connectors the
	// platform deploys as sidecars at install time. Replaces the former ingestion_templates field. Each connector
	// serves one or more (external_system, source_type) bindings; the platform
	// owns persistence, resolution, and validation of the records the connector
	// emits via the transfer contract.
	SourceConnectors []SourceConnectorSpec `yaml:"source_connectors,omitempty"`

	// Loaders declares the kit's loader sidecars: kind=ontology loaders that
	// register types at install, and kind=data loaders an operator's import
	// runs. Each names the source system its records come from.
	Loaders []LoaderSpec `yaml:"loaders,omitempty"`

	// EgressSyncs declares egress-sync components the platform deploys as
	// sidecars at install time and then DRIVES: a resumable
	// Day-1 bulk push of the declared entity types plus continuous Day-2 change
	// sync. The OUTBOUND counterpart of SourceConnectors — the component maps
	// entities to an external system of record and returns that system's id per
	// entity; the platform owns reading, ordering, batching, and persisting the
	// correlation.
	EgressSyncs []EgressSyncSpec `yaml:"egress_syncs,omitempty"`

	// GroundingDocuments lists grounding document definitions.
	GroundingDocuments []GroundingDocument `yaml:"grounding_documents,omitempty"`

	// Translations lists paths to i18n translation bundle files.
	Translations []string `yaml:"translations,omitempty"`

	// PromptFragments lists per-tenant LLM prompt fragments that augment
	// platform built-in agents (Frontier, Knowledge). Each entry MUST specify
	// both the target agent and the file path. The platform composes the
	// agent's system prompt from a neutral base + these fragments + dynamic
	// runtime context.
	PromptFragments []PromptFragmentEntry `yaml:"prompt_fragments,omitempty"`

	// Extensibility defines namespace policies for extension kits.
	Extensibility *Extensibility `yaml:"extensibility,omitempty"`

	// Workflows lists workflow configurations.
	Workflows []WorkflowConfig `yaml:"workflows,omitempty"`

	// Policies lists kit-scoped PBAC policies the platform installer
	// registers at install time. Each entry produces one Policy
	// record under the tenant's namespace with the deterministic ID
	//
	//   kit-{kit_id}-{tenant_id}-{id_suffix}
	//
	// Re-installs upsert via the same ID; uninstall archives (does NOT hard-
	// delete) so audit trails survive. The shape mirrors the platform's
	// kit policy declaration exactly so YAML authored against
	// either type round-trips through the other without translation.
	//
	// See the platform's pbac-enhancements design doc (Component K3 —
	// Domain Kit Manifest Schema) for authoring guidance and the full set
	// of CEL activation variables expressions can reference.
	Policies []KitPolicySpec `yaml:"policies,omitempty"`

	// Monitors lists kit-declared time-series anomaly monitors. The
	// anomaly-monitor service runs detection per (tenant, source_id, metric)
	// for the declared (entity_type, metric) pairs and materializes
	// EntityAnomalyEvent triggers. The shape mirrors the platform's
	// monitor configuration exactly so YAML authored against
	// either type round-trips without translation.
	Monitors []MonitorSpec `yaml:"monitors,omitempty"`

	// Modeling opts a kit into the hybrid ontology modeling mode.
	// When absent the kit is
	// "typed" — one physical vertex type per ontology class, exactly as
	// before this field existed (default-off). When mode is "hybrid" the
	// kit declares a small set of materialised functional physical types;
	// fine leaf classes are registered as logical, catalog-only types
	// stored under one of the physical types (no per-leaf DDL). See
	// ModelingSpec for the field-level contract.
	Modeling *ModelingSpec `yaml:"modeling,omitempty"`
}

// ModelingMode enumerates the ontology materialization mode a kit runs in.
type ModelingMode = string

// Recognized modeling modes.
const (
	// ModelingModeTyped is the default: one physical vertex type per
	// ontology class (class-as-schema). This is the pre-hybrid behaviour
	// and is what an SDK consumer that declares no spec.modeling gets.
	ModelingModeTyped ModelingMode = "typed"

	// ModelingModeHybrid decouples the logical type from the physical
	// vertex type: fine leaf classes are catalog-only logical types stored
	// under a coarser materialised physical type resolved at write time.
	ModelingModeHybrid ModelingMode = "hybrid"
)

// ModelingSpec is the optional spec.modeling block. It is opt-in and
// default-off: a nil *ModelingSpec (absent block) means the kit runs in
// ModelingModeTyped.
type ModelingSpec struct {
	// Mode is "typed" (default) or "hybrid". An empty Mode is treated as
	// "typed" so that a spec.modeling block that only overrides, say, the
	// physical types without setting mode still parses; Validate rejects
	// any other value.
	Mode string `yaml:"mode,omitempty"`

	// PhysicalTypes is the set of materialised functional physical types
	// the kit registers real DDL for. Required (non-empty) when
	// Mode == hybrid; ignored when typed.
	PhysicalTypes []PhysicalTypeSpec `yaml:"physical_types,omitempty"`

	// DefaultPhysicalType is the physical type a leaf falls back to when
	// its ancestry matches none of the physical types' anchor_roots.
	// Required when Mode == hybrid and MUST name one of PhysicalTypes.
	DefaultPhysicalType string `yaml:"default_physical_type,omitempty"`
}

// PhysicalTypeSpec declares one materialised functional physical type in a
// hybrid kit.
type PhysicalTypeSpec struct {
	// Name is the physical vertex type name (e.g. "Equipment"). The
	// platform tenant-prefixes it at persistence time. Required and unique
	// within the kit.
	Name string `yaml:"name"`

	// AnchorRoots are opaque ontology root type names whose subtree resolves
	// to this physical type. They carry no domain semantics to the SDK — the
	// platform's write-time resolver walks a leaf's ancestry to the first
	// anchor_roots match. Optional: a physical type with no anchor_roots is
	// only reachable as the default_physical_type or by an explicit
	// physical-leaf override.
	AnchorRoots []string `yaml:"anchor_roots,omitempty"`
}

// ModelingMode reports the effective modeling mode for the kit: the declared
// spec.modeling.mode, or ModelingModeTyped when the block is absent or its
// mode is empty. Callers should use this rather than reading Spec.Modeling
// directly so the default-off behaviour is applied uniformly.
func (s *KitSpec) ModelingMode() ModelingMode {
	if s.Modeling == nil || s.Modeling.Mode == "" {
		return ModelingModeTyped
	}
	return s.Modeling.Mode
}

// IsValidModelingMode reports whether s is one of the recognized modeling
// mode values (typed | hybrid).
func IsValidModelingMode(s string) bool {
	return s == ModelingModeTyped || s == ModelingModeHybrid
}

// PromptFragmentEntry declares a prompt fragment file targeting a specific
// platform built-in agent. Both fields are required.
//
// Recognized targets:
//   - "frontier"  — augments the Frontier intent-classification + system prompt
//   - "knowledge" — augments the Knowledge tool planner + assembly prompt
//   - "analytics" — reserved for kit-supplied analytics agents (the platform
//     ships no built-in for this target)
type PromptFragmentEntry struct {
	// Target identifies the built-in agent the fragment augments.
	Target string `yaml:"target"`

	// File is the path (relative to the kit root) of the fragment text file.
	File string `yaml:"file"`
}

// ValidatePromptFragments checks spec.prompt_fragments the way the platform
// does at upload: every entry has a recognized target and a file, and a kit
// declares at most one file per target. The platform keeps one fragment per
// kit and agent, so it refuses a second file for the same target
// (OGA-DKIT-VAL-1022) rather than keep only one of them. Put all of a kit's
// guidance for one agent in one file.
func ValidatePromptFragments(entries []PromptFragmentEntry) error {
	firstForTarget := make(map[string]int, len(entries))
	for i, e := range entries {
		if e.Target == "" {
			return fmt.Errorf("spec.prompt_fragments[%d]: target is required", i)
		}
		if !IsValidPromptFragmentTarget(e.Target) {
			return fmt.Errorf(
				"spec.prompt_fragments[%d]: target %q is not recognized "+
					"(valid: frontier, knowledge, analytics)",
				i, e.Target,
			)
		}
		if e.File == "" {
			return fmt.Errorf("spec.prompt_fragments[%d]: file is required", i)
		}
		if first, dup := firstForTarget[e.Target]; dup {
			return fmt.Errorf(
				"spec.prompt_fragments[%d] (%s) and spec.prompt_fragments[%d] (%s) both target %q; "+
					"a kit has one fragment file per agent",
				first, entries[first].File, i, e.File, e.Target,
			)
		}
		firstForTarget[e.Target] = i
	}
	return nil
}

// PromptFragmentTarget enumerates the recognized values for
// PromptFragmentEntry.Target.
type PromptFragmentTarget = string

// Recognized prompt fragment targets.
const (
	PromptFragmentTargetFrontier  PromptFragmentTarget = "frontier"
	PromptFragmentTargetKnowledge PromptFragmentTarget = "knowledge"
	PromptFragmentTargetAnalytics PromptFragmentTarget = "analytics"
)

// IsValidPromptFragmentTarget reports whether t is one of the recognized
// prompt fragment target values.
func IsValidPromptFragmentTarget(t string) bool {
	switch t {
	case PromptFragmentTargetFrontier,
		PromptFragmentTargetKnowledge,
		PromptFragmentTargetAnalytics:
		return true
	default:
		return false
	}
}

// Dependency declares a required kit dependency.
type Dependency struct {
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
}

// GroundingDocument defines a document to be ingested for agent grounding.
type GroundingDocument struct {
	Path     string                 `yaml:"path"`
	Metadata map[string]interface{} `yaml:"metadata,omitempty"`
}

// Extensibility defines namespace policies for extension kits.
type Extensibility struct {
	AllowCustomEntityTypes   bool      `yaml:"allow_custom_entity_types"`
	AllowCustomRelationships bool      `yaml:"allow_custom_relationships"`
	AllowCustomProperties    bool      `yaml:"allow_custom_properties"`
	ExtensionNamespacePrefix string    `yaml:"extension_namespace_prefix"`
	ProtectedNamespaces      []string  `yaml:"protected_namespaces,omitempty"`
	NamespacePolicy          *NSPolicy `yaml:"namespace_policy,omitempty"`
}

// NSPolicy defines namespace access levels.
type NSPolicy struct {
	Locked     []string `yaml:"locked,omitempty"`
	Extendable []string `yaml:"extendable,omitempty"`
	Open       []string `yaml:"open,omitempty"`
}

// WorkflowConfig defines a workflow configuration for the kit.
type WorkflowConfig struct {
	Name   string         `yaml:"name"`
	Type   string         `yaml:"type"`
	Config map[string]any `yaml:"config,omitempty"`
}

// SourceConnectorSpec declares one continuous-ingress Source Connector the
// platform deploys as a sidecar at install time. The platform stamps tenancy
// from the connector's authenticated workload identity; the connector only
// adapts the external system(s) and emits records via the transfer contract.
type SourceConnectorSpec struct {
	// Name is the connector instance name (unique within the kit; forms the
	// sidecar registry name {tenant}.{name}).
	Name string `yaml:"name"`

	// Image is the container image reference (with digest) for the connector
	// sidecar. DEPRECATED as the declaration site: declare the image under
	// container.image instead, consistent with agents / MCP servers / loaders.
	// This top-level field is still honored as a fallback for kits
	// authored before the convention converged; when both are set,
	// container.image wins. Use EffectiveImage() to resolve.
	Image string `yaml:"image,omitempty"`

	// Bindings are the (external_system, source_type) feeds this connector
	// serves. At least one is required.
	Bindings []SourceBindingSpec `yaml:"bindings"`

	// Container holds the connector's deployment details. container.image is
	// the CANONICAL place to declare the connector image (consistent with
	// agents / MCP servers / loaders); it also carries port,
	// resources, and env. The connector's credentials and per-tenant settings
	// are secret:// env values (see SidecarContainerSpec.Env), e.g.
	//   container:
	//     image: ghcr.io/acme/wo-connector@sha256:...
	//     env:
	//       UPSTREAM_URL: "secret://upstream-url"
	//       UPSTREAM_API_KEY: "secret://upstream-api-key"
	// Mirrors the platform's sidecar container declaration field-for-field.
	Container SidecarContainerSpec `yaml:"container,omitempty"`

	// EdgeCompleteness declares that this connector's artifacts are the COMPLETE
	// edge set for the assets they carry, so a relationship it stops declaring has
	// ended and the platform closes it. Optional: absent means the
	// connector asserts nothing and no edge it omits is ever closed.
	//
	// Declared HERE rather than on each artifact because a connector runs
	// continuously with no operator in the loop — there is no per-run action to hang
	// the assertion off. The platform turns this into a STANDING record at install,
	// keyed on the connector's verified identity, and the connector plays no part in
	// carrying it. That is what lets a connector image built before the feature
	// converge without a rebuild.
	//
	// Replaces the artifact-header assertion that the platform used to read
	// (transfer.Header.edge_completeness, since removed).
	EdgeCompleteness *EdgeCompletenessSpec `yaml:"edge_completeness,omitempty"`

	// ReceivesOutcomeReport opts this connector in to receiving a sync-outcome
	// report for the submissions IT made — what the platform did with each
	// artifact: counts, divergences, and a bounded list of rejected records.
	// The platform POSTs the report to the connector's
	// [outcomereport.Path] endpoint.
	//
	// Receipt is per SIDECAR, not per kit. A kit may run a receiving connector
	// alongside a non-receiving loader, and only the submitter that declares this
	// is fed — so a bulk-load path stays operator-facing while a continuous feed
	// closes the loop with its upstream.
	//
	// A connector that sets this MUST supply a connector.Config.OutcomeReportReceiver.
	// connector.ListenAndServe mounts the route UNCONDITIONALLY — with no receiver
	// it answers 501, which tells the platform the receiver is not implemented so
	// the report is dead-lettered rather than retried. That is deliberate: a route
	// mounted only when a receiver exists would 404 instead, and a 404 is
	// indistinguishable from a misdeployed sidecar.
	//
	// Absent means no report is delivered, and nothing else changes: the platform
	// still records the outcome for `loader.status` and the operator surfaces.
	ReceivesOutcomeReport bool `yaml:"receives_outcome_report,omitempty"`
	// OntologyCleanup opts this connector in to the platform removing the
	// classes it stops publishing (connector class lifecycle). The only accepted
	// value is [OntologyCleanupRemoveEmptyOmitted]; absent or empty is off.
	//
	// When it is set, a platform maintenance job proposes removing an entity
	// type that this connector's source owns, that is absent from the source's
	// last confirmed ontology snapshot, and that no live entity, no remaining
	// type and no active policy uses. The removal is a Change Request on the
	// source's stream, gated and applied like a connector snapshot; it never
	// removes or changes a record.
	//
	// Off by default, which keeps an omitted class: a class missing from a
	// catalogue export is not a statement that its assets are gone. Declare it
	// for a connector whose classes follow a tree the customer edits, so that a
	// renamed or deleted category's class leaves the ontology once it is empty.
	OntologyCleanup string `yaml:"ontology_cleanup,omitempty"`
}

// OntologyCleanupRemoveEmptyOmitted is the one accepted
// [SourceConnectorSpec.OntologyCleanup] value: remove a class the source no
// longer publishes once nothing uses it.
const OntologyCleanupRemoveEmptyOmitted = "remove_empty_omitted"

// EdgeCompletenessSpec is a continuous feed's standing declaration that it submits
// complete edge sets, and the vocabulary that declaration covers.
//
// Mirrors the platform's edge-completeness declaration field-for-field, so the
// block a local manifest.Parse accepts is the block an install accepts.
//
// The mode and the vocabulary are ONE block because neither is meaningful alone: a
// mode with no vocabulary licenses nothing, and a vocabulary with no mode is inert.
// The platform does not refuse a half-declaration (an unknown mode, no file, an
// unreadable or empty file): the install proceeds, records no assertion for the
// connector and logs a WARN, so the feed closes nothing.
type EdgeCompletenessSpec struct {
	// Mode is the completeness claim. The only accepted value is "per_source": for
	// each asset the artifact carries, the edges it declares under the governed
	// predicates are ALL of that asset's edges under them.
	//
	// Spelled exactly as the retired artifact-header wire value ("per_source"), so
	// moving off the header is a relocation rather than a rename.
	Mode string `yaml:"mode"`

	// GovernedPredicatesFile is a bundle-relative path to the predicate list this
	// feed owns, generated by the kit's build from its own predicate map — the same
	// convention as an ontology-types file.
	//
	// A FILE rather than an inline list because a hand-maintained list drifts
	// silently in the UNSAFE direction: a predicate still listed but no longer
	// emitted becomes a predicate the platform will close. Accepts a flat JSON array
	// or {"predicates": [...]}.
	GovernedPredicatesFile string `yaml:"governed_predicates_file,omitempty"`
	// RemoveUnlinkedRecords declares that a record this feed wrote and no longer
	// carries has been deleted at the source once nothing links to it.
	// The platform then removes such a record when one of this feed's artifacts
	// leaves it with no live edge: the feed owns it, the artifact neither carries
	// nor names it, and no edge in either direction, under any predicate, reaches
	// it. Removal is soft and recoverable, like a source-asserted removal.
	//
	// Off by default. Declare it only for a source that deletes records without
	// telling you, so that a record's absence from the export IS its deletion. A
	// source that marks removals explicitly (transfer.LifecycleRemoved) must not
	// declare it: a record missing from its export is an export defect, and this
	// would delete it.
	RemoveUnlinkedRecords bool `yaml:"remove_unlinked_records,omitempty"`
}

// EffectiveImage returns the connector's container image, preferring the
// canonical Container.Image and falling back to the deprecated top-level Image
// for backward-compatibility. Kit authors should declare the image
// under container.image; validate + the platform both resolve through here.
func (c *SourceConnectorSpec) EffectiveImage() string {
	if c.Container.Image != "" {
		return c.Container.Image
	}
	return c.Image
}

// SidecarContainerSpec holds optional deployment overrides for a sidecar the
// platform deploys from a kit manifest declaration. It mirrors the platform's
// sidecar container declaration field-for-field so a kit author gets
// the same parse result locally as at install time.
type SidecarContainerSpec struct {
	// Image overrides the image reference (specs that declare image at the
	// top level leave this empty).
	Image string `yaml:"image,omitempty"`

	// Port overrides the container port; zero lets the platform allocate from
	// the sidecar role's range.
	Port int `yaml:"port,omitempty"`

	// Resources is the canonical home for memory + CPU limits. When absent the
	// flat MemoryMB / CPUMilli fields are used as fallbacks.
	Resources SidecarResourceSpec `yaml:"resources,omitempty"`

	// MemoryMB / CPUMilli are legacy flat aliases for the Resources block.
	MemoryMB int `yaml:"memory_mb,omitempty"`
	CPUMilli int `yaml:"cpu_milli,omitempty"`

	// Env injects additional environment variables into the container. A value
	// of the form "secret://<name>" is resolved by the platform to the
	// tenant-scoped SecretStore secret <name> each time it renders the sidecar,
	// so a rotated secret reaches the running sidecar; on Kubernetes the value
	// is delivered from the sidecar's own Secret, not the Deployment. An
	// unprovisioned secret renders as an empty value. This is the one way a kit
	// receives a credential or a per-tenant setting. Any other value is
	// injected verbatim.
	Env map[string]string `yaml:"env,omitempty"`
}

// SidecarResourceSpec is the nested resources: block of a SidecarContainerSpec.
type SidecarResourceSpec struct {
	MemoryMB int `yaml:"memory_mb,omitempty"`
	CPUMilli int `yaml:"cpu_milli,omitempty"`
}

// LoaderKind is a loader's role: LoaderKindOntology or LoaderKindData (the
// default when a manifest leaves kind out).
type LoaderKind string

const (
	// LoaderKindOntology registers entity and relationship types at install.
	LoaderKindOntology LoaderKind = "ontology"
	// LoaderKindData ingests records when an operator's import runs it.
	LoaderKindData LoaderKind = "data"
)

// LoaderSpec is one loader sidecar. It mirrors the platform's
// loader declaration field for field, so a kit author gets the same parse
// result locally as at install.
type LoaderSpec struct {
	// Name is the loader's name within the kit.
	Name string `yaml:"name"`
	// Kind is the loader's role; empty means data.
	Kind LoaderKind `yaml:"kind,omitempty"`
	// Description is a plain string or a locale map.
	Description any `yaml:"description,omitempty"`
	// Container holds the image, port, resources and env.
	Container SidecarContainerSpec `yaml:"container,omitempty"`
	// ExternalSystem names the source system the loader's records or types come
	// from. Required: the platform owns what the loader writes as
	// {kit}/{external_system} (record ownership). A loader and a source
	// connector fed by the same source declare the same value.
	ExternalSystem string `yaml:"external_system"`
	// Format and Formats name the data formats the loader reads.
	Format  string   `yaml:"format,omitempty"`
	Formats []string `yaml:"formats,omitempty"`
	// DataPath is the kit-relative file an ontology loader reads at install.
	DataPath string `yaml:"data_path,omitempty"`
	// OntologyTypesFile lists the type names an ontology loader registers.
	OntologyTypesFile string `yaml:"ontology_types_file,omitempty"`
	// GovernedPredicatesFile lists the predicates a data loader's feed owns.
	GovernedPredicatesFile string `yaml:"governed_predicates_file,omitempty"`
}

// SourceBindingSpec is one (external_system, source_type) feed of a connector.
type SourceBindingSpec struct {
	// ID is the connector-unique binding identifier (stable; used in the
	// internal webhook path and the platform IngressToken mapping).
	ID string `yaml:"id"`

	// ExternalSystem is the system of record (e.g. "contract_wo_mgmt").
	ExternalSystem string `yaml:"external_system"`

	// SourceType selects the record class (e.g. "wo_status_feed").
	SourceType string `yaml:"source_type"`

	// Modes declares ingress modes for this binding: "poll" and/or "webhook".
	// Empty defaults to poll.
	Modes []string `yaml:"modes,omitempty"`

	// TimeseriesMapping is the per-binding template for timeseries bindings:
	// tag→metric/unit conventions and how entity_id is derived. Concrete
	// source_id→entity_id bindings are per-tenant config, not kit-baked.
	TimeseriesMapping *TimeseriesMappingSpec `yaml:"timeseries_mapping,omitempty"`

	// RetentionPolicy names a timeseries retention/downsampling policy for the
	// binding's points (optional).
	RetentionPolicy string `yaml:"retention_policy,omitempty"`
}

// TimeseriesMappingSpec is the kit-authored template for mapping a timeseries
// source's tags onto the universal TimeSeriesPoint shape.
type TimeseriesMappingSpec struct {
	// EntityIDFrom names how to derive the bound entity_id (e.g. "source_id"
	// or a tag name). Concrete bindings are resolved/overridden per tenant.
	EntityIDFrom string `yaml:"entity_id_from,omitempty"`

	// MetricTag / UnitTag name the source tags carrying the metric and unit.
	MetricTag string `yaml:"metric_tag,omitempty"`
	UnitTag   string `yaml:"unit_tag,omitempty"`
}

// Recognized source-connector binding ingress modes.
const (
	SourceModePoll    = "poll"
	SourceModeWebhook = "webhook"
)

func isValidSourceMode(m string) bool {
	return m == SourceModePoll || m == SourceModeWebhook
}

// KitPolicySpec declares one PBAC policy that the platform installer should
// register at install time. The shape mirrors the platform's
// kit policy declaration exactly, plus the same Level field, so a
// single YAML body works for both routing-level and data-level policies.
//
// Required fields: IDSuffix, Level, Name, Expression.
//
// All Target* fields are optional and follow the matcher semantics
// implemented by the platform's PBAC engine — empty list = match all.
//
// At install time the deterministic policy ID is computed as
//
//	kit-{kit_id}-{tenant_id}-{id_suffix}
//
// (as the platform builds it). The "kit-" prefix lets
// operator tooling distinguish kit-installed policies from operator-authored
// ones (no prefix) and platform tenant defaults (which use "tenant-default-").
type KitPolicySpec struct {
	// IDSuffix is the kebab-case unique identifier within this kit's
	// policy set. Combined with the kit ID and tenant ID at install time
	// to produce the policy's deterministic ID. Must match the regex
	// ^[a-z][a-z0-9-]{1,40}[a-z0-9]$.
	IDSuffix string `yaml:"id_suffix"`

	// Level controls which evaluation tier the policy participates in:
	//   - "routing" — agent invocation gate (Level 1). The AccessRequest's
	//     Resource.EntityType is set to "agent" and EntityID to the target
	//     agent_id; resource_classification / resource_h3_* are empty.
	//   - "data" — entity access gate (Level 2). The AccessRequest carries
	//     real entity properties (classification, h3_cells, valid_from/to)
	//     populated by the MCP handler's loadResourceContext.
	Level string `yaml:"level"`

	// Name is a short human-readable label shown in operator tooling.
	Name string `yaml:"name"`

	// Description is a longer rationale explaining what the policy gates
	// and why. Optional but strongly recommended for operator clarity.
	Description string `yaml:"description"`

	// Priority orders policy evaluation: lower values evaluate first. The
	// first applicable DENY wins; otherwise the first applicable PERMIT
	// decides. Tenant-default policies typically use 100..300; kit
	// policies usually slot below the tenant defaults (e.g., 30..200).
	Priority int `yaml:"priority"`

	// Expression is the CEL boolean expression evaluated against the
	// request. It must evaluate to TRUE for access to be granted (kit
	// policies are permit-by-default). Available activation variables —
	// see the platform's pbac-enhancements design doc for the full list:
	//   principal_id           string
	//   principal_roles        list<string>
	//   principal_clearance    string
	//   principal_h3_cells     list<string>
	//   resource_entity_type   string
	//   resource_entity_id     string
	//   resource_classification string
	//   resource_h3_cell       string
	//   resource_h3_cells      list<string>
	//   resource_valid_from    timestamp
	//   resource_valid_to      timestamp
	//   action                 string  ("read"|"write"|"delete"|"traverse"|"invoke")
	Expression string `yaml:"expression"`

	// TargetRoles, TargetAgentIDs, TargetEntityTypes, TargetActions are
	// optional scope filters. An empty list matches all values; otherwise
	// the policy applies only when the request's corresponding field
	// intersects the list. Compile-time syntax + type-check of Expression
	// is left for the engine's CreatePolicy call at install time so the
	// SDK manifest validator does not need to import cel-go.
	//
	// TargetEntityTypes also covers subclasses: the policy
	// applies to a resource whose class, or an ancestor of it in the tenant's
	// ontology of record, is listed. The ancestors are the parent_type chain the
	// ontology states, so a policy covers exactly the classes the ontology places
	// below the one it names, including classes added after the kit was
	// released. A class the ontology does not define, and a non-KG resource such
	// as "agent", matches by exact name.
	TargetRoles       []string `yaml:"target_roles,omitempty"`
	TargetAgentIDs    []string `yaml:"target_agent_ids,omitempty"`
	TargetEntityTypes []string `yaml:"target_entity_types,omitempty"`
	TargetActions     []string `yaml:"target_actions,omitempty"`
}

// PolicyLevelRouting and PolicyLevelData are the recognized values of
// KitPolicySpec.Level. Mirrors the platform's
// policy levels.
const (
	PolicyLevelRouting = "routing"
	PolicyLevelData    = "data"
)

// kitPolicyIDSuffixPattern is the canonical id_suffix shape: kebab-case,
// 3-42 characters, lowercase letters/digits/hyphens, must start with a
// letter and end with a letter or digit. Mirrors the platform's
// rule exactly.
const kitPolicyIDSuffixPattern = `^[a-z][a-z0-9-]{1,40}[a-z0-9]$`

var kitPolicyIDSuffixRegex = regexp.MustCompile(kitPolicyIDSuffixPattern)

// IsValidPolicyLevel reports whether s is one of the recognized policy
// level values (routing | data).
func IsValidPolicyLevel(s string) bool {
	return s == PolicyLevelRouting || s == PolicyLevelData
}

// Parse reads and parses a manifest from the given reader.
func Parse(r io.Reader) (*KitManifest, error) {
	var m KitManifest
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	return &m, nil
}

// ParseFile reads and parses a manifest from the given file path.
func ParseFile(path string) (*KitManifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open manifest %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	return Parse(f)
}

// Validate checks the manifest for structural correctness.
func Validate(m *KitManifest) error {
	if m.APIVersion == "" {
		return fmt.Errorf("api_version is required")
	}
	if m.Kind == "" {
		return fmt.Errorf("kind is required")
	}
	if m.Kind != "DomainKitManifest" {
		return fmt.Errorf("kind must be DomainKitManifest, got %q", m.Kind)
	}
	if m.Metadata.Name == "" {
		return fmt.Errorf("metadata.name is required")
	}
	if m.Metadata.Version == "" {
		return fmt.Errorf("metadata.version is required")
	}
	if err := validateLocaleKeys("metadata.display_name", m.Metadata.DisplayName); err != nil {
		return err
	}
	if err := validateLocaleKeys("metadata.description", m.Metadata.Description); err != nil {
		return err
	}
	if err := validateNoRawHTML("metadata.description", m.Metadata.Description); err != nil {
		return err
	}
	if m.Spec.PlatformVersion == "" {
		return fmt.Errorf("spec.platform_version is required")
	}
	if err := ValidatePromptFragments(m.Spec.PromptFragments); err != nil {
		return err
	}
	if err := validateKitPolicies(m.Spec.Policies); err != nil {
		return err
	}
	if err := validateSourceConnectors(m.Spec.SourceConnectors); err != nil {
		return err
	}
	if err := validateLoaders(m.Spec.Loaders); err != nil {
		return err
	}
	if err := validateEgressSyncs(m.Spec.EgressSyncs); err != nil {
		return err
	}
	if err := validateMonitors(m.Spec.Monitors); err != nil {
		return err
	}
	if err := validateModeling(m.Spec.Modeling); err != nil {
		return err
	}
	return nil
}

// validateModeling enforces the spec.modeling contract. An absent
// block (nil) is valid — the kit defaults to typed. When present:
//   - mode must be "" (treated as typed), "typed", or "hybrid".
//   - when mode == hybrid: physical_types must be non-empty, each physical
//     type must have a name, names must be unique, and default_physical_type
//     is required and must name one of the declared physical types.
//
// anchor_roots are opaque ontology root type names — the SDK does not
// interpret them, so they are not validated beyond being carried through.
func validateModeling(md *ModelingSpec) error {
	if md == nil {
		return nil
	}
	if md.Mode != "" && !IsValidModelingMode(md.Mode) {
		return fmt.Errorf(
			"spec.modeling: mode = %q is invalid; must be %q or %q",
			md.Mode, ModelingModeTyped, ModelingModeHybrid,
		)
	}
	// typed (or empty ⇒ typed) has no further requirements; physical_types /
	// default_physical_type are ignored.
	if md.Mode != ModelingModeHybrid {
		return nil
	}
	if len(md.PhysicalTypes) == 0 {
		return fmt.Errorf("spec.modeling: physical_types must be non-empty when mode is %q", ModelingModeHybrid)
	}
	seen := make(map[string]int, len(md.PhysicalTypes))
	for i := range md.PhysicalTypes {
		pt := &md.PhysicalTypes[i]
		if pt.Name == "" {
			return fmt.Errorf("spec.modeling.physical_types[%d]: name is required", i)
		}
		if prev, ok := seen[pt.Name]; ok {
			return fmt.Errorf(
				"spec.modeling.physical_types[%d]: name = %q duplicates spec.modeling.physical_types[%d]",
				i, pt.Name, prev,
			)
		}
		seen[pt.Name] = i
	}
	if md.DefaultPhysicalType == "" {
		return fmt.Errorf("spec.modeling: default_physical_type is required when mode is %q", ModelingModeHybrid)
	}
	if _, ok := seen[md.DefaultPhysicalType]; !ok {
		return fmt.Errorf(
			"spec.modeling: default_physical_type = %q must be one of physical_types",
			md.DefaultPhysicalType,
		)
	}
	return nil
}

// ValidateLocaleKeys reports whether every key in m is a valid full
// BCP-47 language tag (e.g., "en-US", "vi-VN", "zh-CN"). Short-form
// language-only tags ("en", "vi") are rejected — kit manifests must
// use the full form so the platform's locale parser cannot silently
// disagree on which tag the kit means.
//
// The fieldName argument prefixes any error returned so the kit
// author can find the offending map quickly. An empty or nil map is
// always valid.
//
// This is the kit-facing entry point for validating any locale-keyed
// map a kit author maintains (display names on entity types, property
// descriptions, etc.). The transfer package re-exports the same
// helper as transfer.ValidateLocaleKeys so kit code that does not
// import manifest still has access.
func ValidateLocaleKeys(fieldName string, m map[string]string) error {
	return validateLocaleKeys(fieldName, m)
}

// validateLocaleKeys is the package-internal implementation behind
// the public ValidateLocaleKeys. Iteration order is sorted so error
// messages are stable across map random ordering.
func validateLocaleKeys(fieldName string, m map[string]string) error {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == "" {
			return fmt.Errorf(
				"%s: locale key is empty (use full BCP-47 like \"en-US\", \"vi-VN\")",
				fieldName,
			)
		}
		if _, err := language.Parse(k); err != nil {
			return fmt.Errorf(
				"%s: locale key %q is not a valid BCP-47 tag: %w",
				fieldName, k, err,
			)
		}
		// Reject short-form language-only tags. golang.org/x/text/language
		// will happily *infer* a likely region for "en" / "vi" with Low
		// confidence — that's useful at runtime but unsafe for a
		// declarative manifest. Kit authors must spell out the region
		// (en-US vs en-GB; vi-VN vs zh-Hant-VN; etc.) so the kit's
		// intent is unambiguous when the supported-locale list grows.
		// Reject anything missing a "-" since every full BCP-47 tag has
		// at least one subtag separator (language-region or
		// language-script-region). Anything more nuanced is overkill —
		// the platform also enforces the same constraint at lookup time.
		if !strings.Contains(k, "-") {
			return fmt.Errorf(
				"%s: locale key %q must be a full BCP-47 tag with a region "+
					"(e.g., %q-US, %q-GB) — short-form language-only tags are rejected",
				fieldName, k, k, k,
			)
		}
	}
	return nil
}

// rawHTMLPattern matches the starts of CommonMark raw HTML: an open tag
// (<div>, <br/>, <a href="x">), a closing tag (</div>), a comment (<!--),
// a processing instruction (<?), a declaration (<!DOCTYPE) or CDATA.
// Autolinks (<https://example.com>, <a@b.example>) and a bare "<" in text
// ("x < 5") do not match.
var rawHTMLPattern = regexp.MustCompile(
	`<(?:[A-Za-z][A-Za-z0-9-]*(?:\s[^<>]*)?/?>|/[A-Za-z][A-Za-z0-9-]*\s*>|!--|\?|![A-Za-z]|!\[CDATA\[)`,
)

// validateNoRawHTML rejects a locale value that contains a raw HTML tag
// (see KitMetadata.Description). Text inside a code span and a
// backslash-escaped "<" are Markdown text, not HTML, so they pass.
// Iteration order is sorted so the error is stable.
func validateNoRawHTML(fieldName string, m map[string]string) error {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if tag := rawHTMLPattern.FindString(markdownOutsideCode(m[k])); tag != "" {
			// Name the tag, never its attributes: they are kit content.
			if i := strings.IndexFunc(tag, unicode.IsSpace); i > 0 {
				tag = tag[:i] + " …>"
			}
			if r := []rune(tag); len(r) > 40 {
				tag = string(r[:40]) + "…"
			}
			return fmt.Errorf(
				"%s: locale %q contains raw HTML %q; write the description in Markdown "+
					"(paragraphs, lists, bold, italic, inline code, https links)",
				fieldName, k, tag,
			)
		}
	}
	return nil
}

// markdownOutsideCode returns s with every CommonMark code span and every
// backslash escape replaced by a space, so only text the renderer could
// treat as HTML remains. A code span opens with a run of n backticks and
// closes at the next run of exactly n; an unclosed run is literal text.
func markdownOutsideCode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]) {
			b.WriteByte(' ')
			i += 2
			continue
		}
		if c != '`' {
			b.WriteByte(c)
			i++
			continue
		}
		n := backtickRun(s, i)
		end := -1
		for j := i + n; j < len(s); {
			if s[j] != '`' {
				j++
				continue
			}
			r := backtickRun(s, j)
			if r == n {
				end = j + r
				break
			}
			j += r
		}
		if end < 0 {
			b.WriteString(s[i : i+n])
			i += n
			continue
		}
		b.WriteByte(' ')
		i = end
	}
	return b.String()
}

// backtickRun returns the length of the run of backticks starting at s[i].
func backtickRun(s string, i int) int {
	n := 0
	for i+n < len(s) && s[i+n] == '`' {
		n++
	}
	return n
}

// isASCIIPunct reports whether c is ASCII punctuation, the set CommonMark
// lets a backslash escape.
func isASCIIPunct(c byte) bool {
	return strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", c) >= 0
}

// validateKitPolicies enforces the per-entry rules of spec.policies:
// id_suffix matches the canonical regex, level is "routing" or "data", name
// and expression are non-empty, and id_suffix is unique within the kit.
//
// The CEL expression's syntax + type-check is left for the platform
// installer's CreatePolicy call at install time so we don't pull cel-go
// into the SDK's manifest-only path.
//
// Mirrors the platform's install-time policy validation exactly so
// kit authors get the same field-level error messages whether they validate
// locally with this SDK or fail at install time on a tenant's platform.
func validateKitPolicies(entries []KitPolicySpec) error {
	if len(entries) == 0 {
		return nil
	}
	seen := make(map[string]int, len(entries))
	for i := range entries {
		e := &entries[i]
		if e.IDSuffix == "" {
			return fmt.Errorf("spec.policies[%d]: id_suffix is required", i)
		}
		if !kitPolicyIDSuffixRegex.MatchString(e.IDSuffix) {
			return fmt.Errorf(
				"spec.policies[%d]: id_suffix = %q does not match %s",
				i, e.IDSuffix, kitPolicyIDSuffixPattern,
			)
		}
		if prev, ok := seen[e.IDSuffix]; ok {
			return fmt.Errorf(
				"spec.policies[%d]: id_suffix = %q duplicates spec.policies[%d]",
				i, e.IDSuffix, prev,
			)
		}
		seen[e.IDSuffix] = i

		switch e.Level {
		case PolicyLevelRouting, PolicyLevelData:
		case "":
			return fmt.Errorf("spec.policies[%d]: level is required", i)
		default:
			return fmt.Errorf(
				"spec.policies[%d]: level = %q is invalid; must be %q or %q",
				i, e.Level, PolicyLevelRouting, PolicyLevelData,
			)
		}

		if e.Name == "" {
			return fmt.Errorf("spec.policies[%d]: name is required", i)
		}
		if e.Expression == "" {
			return fmt.Errorf("spec.policies[%d]: expression is required", i)
		}
	}
	return nil
}

// Monitor detection methods. Supported: zscore + threshold;
// forecast-based detection is deferred.
const (
	MonitorMethodZScore    = "zscore"
	MonitorMethodThreshold = "threshold"
)

// MonitorSpec is a kit-declared time-series anomaly monitor (spec.monitors[]).
// It mirrors the platform's monitor configuration field-for-
// field (and YAML-tag-for-tag) so a manifest authored against this SDK type
// validates identically at platform install time.
//
// entity_type + metric select which entities' series to watch; method selects
// the detector. The damping/cadence fields are optional — the platform fills
// any unset field from configs/anomaly-monitor.yaml defaults.
type MonitorSpec struct {
	EntityType           string   `yaml:"entity_type"`
	Metric               string   `yaml:"metric"`
	Method               string   `yaml:"method"`
	Sensitivity          float64  `yaml:"sensitivity,omitempty"`
	Upper                *float64 `yaml:"upper,omitempty"`
	Lower                *float64 `yaml:"lower,omitempty"`
	MinDuration          string   `yaml:"min_duration,omitempty"`
	MinConsecutive       int      `yaml:"min_consecutive,omitempty"`
	ClearAfter           string   `yaml:"clear_after,omitempty"`
	Cooldown             string   `yaml:"cooldown,omitempty"`
	Cadence              string   `yaml:"cadence,omitempty"`
	ReescalateOnSeverity bool     `yaml:"reescalate_on_severity,omitempty"`
	ReescalateCooldown   string   `yaml:"reescalate_cooldown,omitempty"`
}

// validateSourceConnectors checks each kit-declared Source Connector
// (spec.source_connectors[]): name + image present, at least one binding, each
// binding has id + external_system + source_type with valid modes, binding
// IDs are unique within the connector, and ontology_cleanup, when set, is the
// one accepted mode. Connector names must be unique within the kit. Mirrors the
// field-level rules the platform installer applies so kit authors get the same
// errors locally as at install time.
func validateSourceConnectors(conns []SourceConnectorSpec) error {
	if len(conns) == 0 {
		return nil
	}
	seenConn := make(map[string]int, len(conns))
	for i := range conns {
		c := &conns[i]
		if c.Name == "" {
			return fmt.Errorf("spec.source_connectors[%d]: name is required", i)
		}
		if prev, ok := seenConn[c.Name]; ok {
			return fmt.Errorf(
				"spec.source_connectors[%d]: name = %q duplicates spec.source_connectors[%d]",
				i, c.Name, prev,
			)
		}
		seenConn[c.Name] = i
		if c.EffectiveImage() == "" {
			return fmt.Errorf("spec.source_connectors[%d]: image is required (declare it under container.image)", i)
		}
		if len(c.Bindings) == 0 {
			return fmt.Errorf("spec.source_connectors[%d]: at least one binding is required", i)
		}
		if c.OntologyCleanup != "" && c.OntologyCleanup != OntologyCleanupRemoveEmptyOmitted {
			return fmt.Errorf("spec.source_connectors[%d]: ontology_cleanup = %q is invalid; the only accepted value is %q",
				i, c.OntologyCleanup, OntologyCleanupRemoveEmptyOmitted)
		}
		seenBind := make(map[string]int, len(c.Bindings))
		system := ""
		for j := range c.Bindings {
			b := &c.Bindings[j]
			if b.ID == "" {
				return fmt.Errorf("spec.source_connectors[%d].bindings[%d]: id is required", i, j)
			}
			if prev, ok := seenBind[b.ID]; ok {
				return fmt.Errorf(
					"spec.source_connectors[%d].bindings[%d]: id = %q duplicates bindings[%d]",
					i, j, b.ID, prev,
				)
			}
			seenBind[b.ID] = j
			if strings.TrimSpace(b.ExternalSystem) == "" {
				return fmt.Errorf("spec.source_connectors[%d].bindings[%d]: external_system is required", i, j)
			}
			// One connector is one source system: the platform owns what it
			// writes as {kit}/{external_system}, so two would leave its records
			// with no single owner.
			if bs := strings.TrimSpace(b.ExternalSystem); system == "" {
				system = bs
			} else if bs != system {
				return fmt.Errorf(
					"spec.source_connectors[%d].bindings[%d]: external_system = %q, but the connector's other bindings name %q; a connector serves one source system",
					i, j, strings.TrimSpace(b.ExternalSystem), system,
				)
			}
			if b.SourceType == "" {
				return fmt.Errorf("spec.source_connectors[%d].bindings[%d]: source_type is required", i, j)
			}
			for _, mode := range b.Modes {
				if !isValidSourceMode(mode) {
					return fmt.Errorf(
						"spec.source_connectors[%d].bindings[%d]: mode = %q is invalid; must be %q or %q",
						i, j, mode, SourceModePoll, SourceModeWebhook,
					)
				}
			}
		}
	}
	return nil
}

// validateLoaders checks that each loader names the source system it writes
// for, as the platform's install and upgrade do (record ownership).
func validateLoaders(loaders []LoaderSpec) error {
	for i := range loaders {
		if strings.TrimSpace(loaders[i].ExternalSystem) == "" {
			return fmt.Errorf("spec.loaders[%d] (%s): external_system is required", i, loaders[i].Name)
		}
	}
	return nil
}

// validateMonitors checks each kit-declared anomaly monitor. Mirrors the
// platform's install-time monitor validation so
// kit authors get the same field-level errors locally as at install time.
func validateMonitors(monitors []MonitorSpec) error {
	for i := range monitors {
		m := &monitors[i]
		if m.EntityType == "" || m.Metric == "" {
			return fmt.Errorf("spec.monitors[%d]: entity_type and metric are required", i)
		}
		method := m.Method
		if method == "" {
			method = MonitorMethodZScore
		}
		if method != MonitorMethodZScore && method != MonitorMethodThreshold {
			return fmt.Errorf(
				"spec.monitors[%d]: method = %q is invalid; must be %q or %q",
				i, m.Method, MonitorMethodZScore, MonitorMethodThreshold,
			)
		}
		if method == MonitorMethodThreshold && m.Upper == nil && m.Lower == nil {
			return fmt.Errorf("spec.monitors[%d]: threshold monitor requires at least one of upper/lower", i)
		}
		for field, val := range map[string]string{
			"min_duration":        m.MinDuration,
			"clear_after":         m.ClearAfter,
			"cooldown":            m.Cooldown,
			"cadence":             m.Cadence,
			"reescalate_cooldown": m.ReescalateCooldown,
		} {
			if val == "" {
				continue
			}
			if _, err := time.ParseDuration(val); err != nil {
				return fmt.Errorf("spec.monitors[%d]: %s = %q is not a valid duration", i, field, val)
			}
		}
	}
	return nil
}
