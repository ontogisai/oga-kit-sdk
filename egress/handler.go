package egress

import "context"

// Component is the interface a kit author implements to expose an egress
// behavior over the egress HTTP contract. [ListenAndServe] wraps an
// implementation, taking care of the routes, request decoding, response
// construction, and graceful shutdown.
//
// Implementations must be safe for concurrent calls: the platform may push
// several batches of a non-hierarchical type in parallel (the manifest's
// max_in_flight), and each arrives on its own HTTP goroutine. A component that
// keeps shared state must serialize access to it.
type Component interface {
	// Connect establishes credentials and verifies connectivity to the external
	// system. Called ONCE at startup, AFTER the HTTP server (including
	// /livez and /healthz) has already started listening.
	//
	// Returning an error no longer aborts the process — it marks the
	// component's initial health state as degraded, and the HTTP server keeps
	// serving regardless. A component that returns an error here MUST ensure
	// its Health(ctx) method reflects that failure (or a subsequent recovery)
	// so the platform's monitor and the console can observe it; the SDK does
	// not synthesize a health state on the component's behalf beyond serving
	// whatever Health(ctx) last reported. An external system being
	// unreachable at boot is an expected, transient condition — not a reason
	// to crash-loop the container.
	//
	// Sync is never called before this returns: the SDK answers 503 on every
	// push and withdrawal lane until the initial Connect attempt has completed,
	// so a component still holds the guarantee it had when Connect ran before
	// the listener was bound — it will not be handed a batch without having had
	// its chance to establish credentials.
	//
	// ⚠️ Connect is called ONCE when it SUCCEEDS, but is RETRIED on an
	// exponential backoff when it fails, until it succeeds or the process ends
	// (Config.DisableConnectRetry opts out). So an implementation MUST be
	// idempotent: re-establishing credentials or a session on a later call has
	// to be safe, and must not leak the resources of a previous attempt. This
	// is what lets a component recover from a transient outage on its own
	// instead of staying degraded until an operator intervenes — a component
	// whose Connect succeeds first time sees no change at all.
	Connect(ctx context.Context) error

	// Sync pushes one homogeneous batch to the external system and records a
	// verdict per entity on b.
	//
	// Return nil when the batch was PROCESSED, even if some entities failed —
	// per-entity failures belong on b (b.Failed), and returning nil is what lets
	// the platform persist the correlations of the entities that succeeded.
	//
	// Return an error ONLY for a batch-wide fault (the external system is down,
	// authentication expired, the whole request was rejected). That fails the
	// batch as a unit and the platform retries it with the SAME batch_id, so any
	// work already done must be deduplicable — see SyncRequest.BatchID.
	Sync(ctx context.Context, req *SyncRequest, b *Batch) error

	// Health reports whether the component can currently reach its external
	// system. The platform's sidecar health monitor probes GET /healthz and
	// removes an unhealthy component from routing, so report honestly: claiming
	// health while the external system is unreachable converts a visible outage
	// into a run that fails every entity.
	Health(ctx context.Context) Health
}

// OntologyTypeSyncer is implemented by a component that also serves the ONTOLOGY
// lane — pushing the tenant's ontology TYPE records into the external system's
// reference tables, so an entity's own type has an external identifier to
// reference before the entity is pushed.
//
// It is OPTIONAL and separate from [Component] on purpose. A kit whose manifest
// declares no ontology_sync block has no catalogue to push, and forcing every
// component to implement a method it will never serve — returning an error, or
// worse, silently doing nothing — is a weaker statement than not implementing it.
// Implementing this interface IS the statement "this component serves that lane".
//
// # The record kind is the ENDPOINT, never an inference
//
// Type records arrive at POST /egress/ontology-sync and entities at
// POST /egress/sync. The two payloads are otherwise the same shape, and their
// batch labels legitimately COLLIDE: a kit that declares the anchor Equipment in
// both lanes sends both under entity_type "Equipment", which is the intended
// declaration (a kit pushes the Equipment catalogue and the Equipment instances).
// Before this split a component had to recover the kind from the batch's content,
// and misreading it writes into the customer's system of record — type records
// into the asset register, or instances into the classification table. Routing
// answers the question instead, which also makes a MIXED batch unrepresentable:
// the kind cannot vary per entity when it is a property of the URL.
//
// # Pin the method signature at compile time
//
// This is a runtime type assertion, so a typo in the signature does not fail to
// compile — it silently means "not implemented", and the server answers 501. Add
// the standard assertion next to the implementation so the compiler catches it:
//
//	var _ egress.OntologyTypeSyncer = (*myComponent)(nil)
type OntologyTypeSyncer interface {
	// SyncOntologyTypes pushes one homogeneous batch of ontology type records and
	// records a verdict per record on b.
	//
	// The verdict rules are [Component.Sync]'s, unchanged: nil when the batch was
	// PROCESSED (per-record failures belong on b), an error only for a batch-wide
	// fault, and a [ThrottleError] to pass an external system's backpressure
	// through. The platform persists each returned identifier onto the type
	// record itself, which is what makes a re-run an update rather than a
	// duplicate create.
	//
	// req.EntityType is the batch's ANCHOR — the storage type whose catalogue
	// this batch belongs to — not the record's own name. A record's own name is
	// its business key for the external system and travels as a property, because
	// that is the value the external system stores and matches on.
	SyncOntologyTypes(ctx context.Context, req *SyncRequest, b *Batch) error
}

// EntityWithdrawer is implemented by a component that retracts entity records
// from its external system when the platform withdraws them — the entity lane's
// withdrawal verb, reached at POST /egress/withdraw.
//
// The platform withdraws an entity when it has been TOMBSTONED in the knowledge
// graph while still carrying this component's correlation: the external system
// holds a record for something the graph no longer holds. Relationships have
// their own verb, [RelationshipWithdrawer].
//
// It is OPTIONAL and separate from [Component], on the same reasoning as
// [OntologyTypeSyncer]: implementing it IS the statement "this component
// retracts records", and the kit's manifest declares it with
// withdrawal.entities. Without it the route answers 501.
//
// # Pin the method signature at compile time
//
// This is a runtime type assertion, so a signature typo silently means "not
// implemented" and surfaces as a 501 against a manifest that declares the lane:
//
//	var _ egress.EntityWithdrawer = (*myComponent)(nil)
type EntityWithdrawer interface {
	// WithdrawEntities retracts one homogeneous batch of records and records a
	// verdict per entity on b.
	//
	// Each entity carries its id, its entity_type and its [Entity.Correlation] —
	// the record to retract — and no properties. Route by entity type exactly as
	// Sync does, and retract by the correlation's external record id, never by a
	// name or business key: those can have changed since the record was pushed.
	//
	// It also carries [Entity.Version], the TOMBSTONE's stamp. Apply the same
	// rule as an update before retracting ([IsStale] against the stamp the record
	// holds), and when the external system retires a record rather than deleting
	// it, write the stamp with the retirement. A stale push still in flight then
	// finds the newer stamp and cannot revive the record.
	//
	// A stale withdrawal is a skip with [ReasonStaleVersion], and it is the one
	// skip the platform does NOT treat as final: it keeps the correlation and asks
	// again on its next run with the stamp the entity holds then. A newer stamp on
	// the record means the entity was written after this tombstone (revived, and
	// perhaps removed again), so the platform's current view decides, not this
	// delivery.
	//
	// Verdicts, and what the platform does with each:
	//
	//   - [Batch.Withdrawn]: the record was retracted. The platform releases the
	//     correlation and never asks again.
	//   - [Batch.Skipped] / [Batch.SkippedReason]: nothing further to do — the
	//     record was already absent, or is a kind this component cannot retract
	//     (give a stable reason code). The platform releases the correlation too,
	//     so never skip anything that should be retried. The one exception is
	//     [ReasonStaleVersion], above.
	//   - [Batch.Failed] / [Batch.FailedReason] (and the classified
	//     [Batch.FailedTransient] / [Batch.FailedPermanent]): keep and retry on a
	//     later pass.
	//     This includes a record the external system refuses because other
	//     records still depend on it; the platform withdraws dependents first, so
	//     a retry converges.
	//
	// created and updated are not valid here and are normalized to failures.
	// Batch-wide faults and [ThrottleError] follow [Component.Sync]'s rules
	// unchanged.
	//
	// The batch_id is stable across retries of one withdrawal batch, but the
	// platform does not promise batch ids unique across lanes. Keep this lane's
	// redelivery dedup window separate from the push lanes', or a withdrawal
	// could replay a push's verdicts.
	WithdrawEntities(ctx context.Context, req *SyncRequest, b *Batch) error
}

// Prober is implemented by a Component whose Health(ctx) may serve a cached
// verdict. TestConnection forces a fresh check against the external system,
// bypassing any cache/throttle, and returns the resulting Health.
//
// Optional: a Component that does not implement this is probed via
// a plain Health(ctx) call instead by the server's POST /egress/test-connection
// handler — best-effort, since the SDK cannot force a cache bypass it was
// never told how to perform. A component with a throttled re-probe pattern
// (cache a verdict, re-probe on a timer) should implement this so an
// operator's explicit "Test Connection" click is never answered with a stale
// cached failure.
type Prober interface {
	TestConnection(ctx context.Context) Health
}

// Health is a component's health report, served as the JSON body of
// GET /healthz. The platform's monitor keys on the HTTP status only, so the
// fields are for the operator reading the response.
type Health struct {
	// OK is true when the component is connected and able to push. False makes
	// /healthz answer 503.
	OK bool `json:"ok"`

	// Message is an optional human-readable detail — the reason when not OK, or
	// progress information when OK.
	Message string `json:"message,omitempty"`
}
