# oga-kit-sdk

Domain-agnostic SDK for ONTOGIS AI Platform kit development.

[![CI](https://github.com/ontogisai/oga-kit-sdk/actions/workflows/ci.yml/badge.svg)](https://github.com/ontogisai/oga-kit-sdk/actions/workflows/ci.yml)

## Overview

`oga-kit-sdk` is the public contract for all domain kit development on the ONTOGIS AI Platform. It contains:

- **Loader contract** for ontology + data loaders (HTTP sidecars on `kind: ontology|data`)
- **Source connector contract** (`connector/`) for continuous inbound ingress — poll and/or webhook sidecars that keep the graph current
- **Egress contract** (`egress/`) for outbound sync — sidecars that push graph entities to an external system of record and report its record id, and optionally retract a record when the graph stops holding it (`EntityWithdrawer`, `RelationshipWithdrawer`)
- **Streaming transfer pipeline** (`transfer.Writer`) for shipping load artifacts to the platform via presigned-URL handoff
- **Ontology registrar** convenience layer for kit authors who think in "register a batch of types" terms
- **Agent runtime chassis** (A2A-compliant HTTP server with LLM + MCP tool access)
- **Platform Gateway client** (single endpoint for all platform services)
- **Workload-token authentication** (`auth/`): the sidecar's platform token, minted from the bootstrap identity the platform gives it and renewed in memory (see [Authenticating to the platform](#authenticating-to-the-platform))
- **Testing utilities** (mock MCP server, mock loader sidecar, fake commit client)

Kit developers depend only on this module, which imports no platform code.

## Installation

```bash
go get github.com/ontogisai/oga-kit-sdk@latest
```

## Authenticating to the platform

A kit sidecar authenticates to the Platform Gateway with a **workload token** that the SDK mints from a
bootstrap identity the platform gives the sidecar. The kit never handles a credential itself: it calls
the entry point for its role ([below](#which-entry-point-by-role)) and treats an error from it as fatal.

1. **The platform provisions the identity.** When it deploys the sidecar, the platform sets:

   | Variable | Value |
   |---|---|
   | `PLATFORM_GATEWAY_URL` | The Platform Gateway's base URL |
   | `OGA_TENANT_ID` | The tenant the sidecar serves |
   | `AGENT_REGISTRATION_ID` | The sidecar's identity, `{tenant}.{name}` |
   | `AGENT_BOOTSTRAP_KIND` | `k8s_sa` on Kubernetes, `secret` elsewhere (the Docker runtime) |
   | `AGENT_SA_TOKEN_PATH` | With `k8s_sa`: the projected ServiceAccount token, `/var/run/secrets/oga/sa-token/token`. Kubernetes rotates it; the SDK re-reads it on every renewal. |
   | `AGENT_BOOTSTRAP_SECRET` | With `secret`: the sidecar's bootstrap secret |

2. **The SDK mints a workload token:** `POST {PLATFORM_GATEWAY_URL}/auth/token/issue` with
   `bootstrap_kind` and `agent_registration_id` in a JSON body. A `k8s_sa` token travels in the body
   as `bootstrap_token`; a `secret` travels in `Authorization: Bearer`, never in the body. The gateway
   checks that the identity belongs to the requested registration id and answers
   `{"token": "...", "expires_at": "..."}`. Treat the token as opaque: the SDK schedules renewal from
   `expires_at`, and by default a token is valid for 12 hours.

3. **The token lives in memory only.** At 50% of its lifetime (about 6 hours by default) the SDK mints again,
   re-reading the bootstrap identity each time, so a rotated ServiceAccount token is picked up. Each
   mint is tried up to 5 times, waiting 1, 2, 4 and 8 seconds between attempts. Nothing is read from
   or written to disk, and the previous token is never presented, so an expired token cannot block
   renewal. Renewal runs until the entry point is closed or the context passed to it ends, so pass a
   context that lives as long as the sidecar; when the context ends the SDK logs
   `token renewal stopped: context done` and the token is not renewed again.

4. **Every gateway call carries `Authorization: Bearer <workload token>`.** The gateway verifies the
   token and authorizes each call against the identity it carries. The SDK clients also send
   `X-Tenant-ID`, set to `OGA_TENANT_ID`; leave it as the sidecar's own tenant. The gateway
   permits a tool or a loader operation only when the sidecar is granted it: a
   loader or a source connector by its kind (the three loader operations), an agent or an MCP server
   by what its kit declares ([Tool grants](#tool-grants-what-your-agent-and-mcp-server-may-call)).

5. **Failure is loud.** With a bootstrap identity configured, a failed first mint is returned as an
   error, and the sidecar must exit rather than serve. The mint endpoint answers:

   | Status | Code | Meaning |
   |---|---|---|
   | 401 | `OGA-AGNT-AUTH-4601` | The bootstrap identity was rejected |
   | 403 | `OGA-AGNT-AUTH-4602` | The identity is valid but bound to another sidecar |
   | 400 | `OGA-AGNT-AUTH-4603` | Malformed request: missing or malformed registration id, unknown kind |
   | 403 | `OGA-AGNT-AUTH-4604` | The sidecar's grant could not be resolved |
   | 503 | `OGA-AGNT-AUTH-4605` | Token minting is not configured on this gateway |
   | 500 | `OGA-AGNT-AUTH-4606` | The gateway could not issue the token |

   The error the SDK returns names the status and quotes at most 512 bytes of the answer. An
   `AGENT_BOOTSTRAP_KIND` the SDK does not know, or one whose credential variable is unset, is an
   error too. With no bootstrap identity (`AGENT_BOOTSTRAP_KIND` unset, for example a sidecar run
   outside the platform), the SDK mints nothing and sends no `Authorization` header, and the gateway
   answers 401: there is no tokenless mode.

### Which entry point, by role

Each one reads the environment above, mints, and renews until it is closed or the context passed to it
ends. Pass a context that lives as long as the sidecar.

| Role | Entry point |
|---|---|
| Agent | `agent.ConnectRuntimeDeps`, which wires the gateway client. `RuntimeDeps.Close` stops renewal. |
| MCP tool server | `mcptools.NewRuntimeFromEnv`. `Runtime.Close` (called by `ListenAndServe` on shutdown) stops renewal. |
| Any other code that calls the gateway | `gateway.NewClientFromEnv`. The returned `io.Closer` stops renewal. |
| Loader or source connector on `transfer.HTTPCommitClient` | `auth.WorkloadTokenProviderFromEnv`, passed with `transfer.WithTokenProvider`. |

A source connector that writes time series with `connector.NewHTTPTimeseriesSink(baseURL, tp)`
authenticates the same way, with `tp` returning the same provider's token. Its base URL is the
platform's time-series intake, which your kit's configuration supplies; it is not
`PLATFORM_GATEWAY_URL`.

```go
provider, stop, err := auth.WorkloadTokenProviderFromEnv(ctx, gatewayURL)
if err != nil {
    // A configured identity the gateway refused: do not serve.
    slog.Error("workload token", "error", err)
    os.Exit(1)
}
defer stop()

// With no bootstrap identity, provider is nil and WithTokenProvider ignores it.
cc, err := transfer.NewHTTPCommitClient(gatewayURL, tenantID, "my-kit",
    transfer.WithTokenProvider(provider))
if err != nil {
    slog.Error("commit client", "error", err)
    os.Exit(1)
}

// Only for a connector that writes time series. intakeURL is the time-series
// intake's base URL, from your kit's configuration.
var tp connector.TokenProvider
if provider != nil {
    tp = func(context.Context) (string, error) { return provider(), nil }
}
sink := connector.NewHTTPTimeseriesSink(intakeURL, tp)
```

## Loader sidecars

Loader sidecars run as containers inside a kit's tar.gz bundle. The platform calls them over HTTP using the contract in `loader/`. The platform recognises **two kinds** of loaders, distinguished by the `kind:` field on the loader spec in your kit's `manifest.yaml`:

| Kind | When invoked | Produces |
|------|-------------|----------|
| `ontology` | When the kit is installed or upgraded, and when an operator refreshes the kit's ontology | Entity and relationship type definitions |
| `data` | When an operator imports data | Entities (vertices) and relationships (edges) |

The HTTP contract is identical for both kinds — the same `LoaderHandler` interface, the same `POST /load` and `GET /jobs/{id}` endpoints. The kind only changes **when** the platform calls the loader and **what kind of work** the kit author is expected to do inside the handler.

When the field is missing from a kit manifest, the platform defaults to `data`. Always set it explicitly on new kits.

## How records reach the platform

Loaders never write to the knowledge graph directly. Records flow through a streaming `transfer.Writer` that handles upload + commit:

```
Loader sidecar                         Platform gateway              Object storage
─────────────────                      ────────────────              ──────────────
WriteVertex/WriteEntityType/...   →    (in memory ≤ 700 KiB, else spooled to TMPDIR)
                                       (writer chooses transport)
                  ┌────────────────────────────────────────────────────────────┐
                  │ Inline path (artifact ≤ 700 KiB):                          │
Close()           │   loader.complete  with inline_body  ────────────►         │
                  │   (single call)                                            │
                  ├────────────────────────────────────────────────────────────┤
                  │ Presigned path (artifact > 700 KiB, read from the spool):  │
Close()           │   loader.prepare_upload  ────►  (issues presigned URL)     │
                  │   PUT bytes  ──────────────────────────────────────►       │
                  │   loader.complete  with upload_token  ────────►            │
                  └────────────────────────────────────────────────────────────┘

Returns:  receipt (job_id, content_hash, mode)
```

`transfer.HTTPCommitClient` sends each operation to the Platform Gateway as `POST /loader/v1/{prepare_upload|complete|status}`, with the operation's arguments as the JSON body and the sidecar's workload token as the bearer. A 2xx body is the result; any status of 400 or more is returned as a `*transfer.HTTPError` carrying the body as the platform answered: the loader endpoint's structured error payload when the operation ran, or the gateway's own refusal (unauthorized, `tool_not_allowed`, rate-limited, temporarily unavailable) when it did not. The body is read up to 64 KiB, and the error's text quotes at most 512 bytes of it, so log the error rather than its `Body` field. Releases before v0.102.0-beta sent the operations as tool calls to `/mcp/tools/call`; the gateway still accepts that shape from older images for a transition period. A gateway that predates the loader route answers v0.102.0-beta and later with 404, so roll the platform out before images built on this release.

The platform tracks each committed artifact as a job. Ontology and data loads are both asynchronous: the platform follows each job through `loader.status` until it ends.

The platform writes each committed artifact on its own, in no order relative to the sidecar's other artifacts. When one artifact must be written before the next is sent, for example the parents the next artifact's edges point at, wait for its job:

```go
receipt, err := parents.Close(ctx)
if err != nil {
    return err
}
// cc is the *transfer.HTTPCommitClient the writers commit through.
if _, err := transfer.WaitForJob(ctx, cc, receipt, transfer.WaitOptions{}); err != nil {
    return err // the job failed (transfer.ErrJobFailed) or did not finish in time (transfer.ErrJobWaitTimeout)
}
// Now write and Close the children.
```

`WaitForJob` asks `loader.status` at once and then every second (`WaitOptions.PollInterval`), for up to 45 minutes (`WaitOptions.Timeout`), the longest a job can take with the platform's default bounds. A status call refused with `429`, `502`, `503` or `504`, or one that never reached the platform, is asked again; any other refusal ends the wait, a `500` included, which the platform answers for a job it does not have. The platform answers a job's status only to the sidecar that committed it. Nothing waits unless the kit calls it. A source connector asks for the same wait per page with `SyncResult.WaitForCommit` ([Ordering pages](#ordering-pages-wait-for-a-commit)).

### Full-snapshot feeds: asserting edge completeness

By default an artifact's edges are a **partial batch** — the platform never infers that a relationship ended because your artifact stopped carrying it. That is right for an incremental loader, and wrong for a feed whose export is the system of record for the assets it carries: a relationship you drop would survive in the graph forever.

A feed can instead be licensed to assert: *for every vertex this artifact carries, the edges it carries from that vertex under the governed predicates are the complete set — including the empty set.* The platform then closes a live edge whose source is one of those vertices, whose predicate is governed, and which the artifact does not carry. Closure is soft: the edge is ended, not erased, so a query as of a time before the publish still finds it.

**You do not set anything on the writer or in the loader.** The platform holds the assertion itself, for the sidecar that submits (identified by its workload token), and applies it when that sidecar's artifact arrives. You declare it in the kit manifest, so it works with any image built on this SDK:

```yaml
spec:
  source_connectors:
    - name: example-sync
      edge_completeness:                 # a continuous feed: every artifact asserts
        mode: per_source                 # the only accepted value
        governed_predicates_file: generated/example-sync-predicates.json
  loaders:
    - name: example-data-loader
      kind: data
      external_system: upstream          # see "The source system"
      governed_predicates_file: generated/example-loader-predicates.json
```

- **A connector** declares `edge_completeness`. At install the platform records a standing assertion for it, so every artifact the connector publishes asserts. A connector that ever publishes a partial artifact must not declare it.
- **A loader** declares only its vocabulary. Whether a given import is complete is the operator's call, made per run (the import's full-snapshot option): the platform records the assertion at submit and applies it to what the loader commits during that import. The same loader serves a complete export one day and a partial top-up the next.

The governed-predicates file is a JSON array (`["feeds", "hasLocation", "hasPoint"]`) or an object with a `predicates` key. It bounds the assertion and is **required**: a source routinely also carries edges written by another feed, the MCP tools, or the platform itself, and those are only left alone because they are not in your vocabulary. A loader whose list is empty or missing has a full-snapshot import refused at submit. A connector whose declaration is unusable (an unknown mode, no file, an empty list) gets no record and a WARN at install, so it closes nothing.

- **Generate the file, do not hand-write it.** Build it from whatever already defines your feed's vocabulary and add a CI check that regenerates and diffs it. A predicate you emit but do not list is silently ungoverned — its stale edges are never closed, and the platform reports it as predicate drift. A predicate you list but no longer emit is worse: the platform will close its edges.
- **An operator can narrow the list for one run, never widen it.** A run's list that names a predicate the loader does not declare is refused.

**Removing what the source deleted.** A connector whose source deletes records without saying so can also declare `remove_unlinked_records: true` in its `edge_completeness` block. When one of its artifacts leaves a record it wrote with no live edge, and the artifact neither carries nor names that record, the platform removes it, as softly as a source-asserted removal; carrying it again revives it. The volume guard counts these removals with the closures, and the tenant's switch for removals stops them. Leave it off for a source that marks removals explicitly (`transfer.LifecycleRemoved`): for that source a missing record is an export defect, not a deletion.

⚠ **Two obligations the platform cannot verify.**

1. **Collapse inverse pairs before you emit.** If the upstream declares a relationship from both ends (`feeds` on the damper, `isFedBy` on the AHU), that is *one* canonical edge. Emit it under a single canonical source whichever end declared it — the platform honours the submitted set verbatim and never re-derives an owner from the declaring asset. Without the collapse, you will close edges the other endpoint still declares.
2. **One artifact per snapshot.** A source's edges must be in the *same* artifact as its vertex. Every artifact a licensed sidecar commits asserts on its own, so splitting one export across two artifacts makes each one's vertex set partial, and the first would close the edges the second carries. A loader that writes one import as several artifacts must not have its imports marked full-snapshot.

The platform applies a **volume guard**: a publish that would close an implausible number of edges is refused whole (nothing applied) and alerts an operator. For a genuinely large removal, the operator raises the tenant's guard, lets the feed publish, then restores it. Expect a refused sync if your export truncates.

Earlier releases asserted through the artifact header (`transfer.WithEdgeCompleteness`) and a loader option (`loader.WithGovernedPredicates`, reading `oga.full_snapshot` config keys). Both were removed when the platform took over the assertion; an artifact header that still carries `edge_completeness` is ignored with a WARN.

## Single-pass loader (most kits)

For source files under 5 MiB or formats that don't need cross-pass state, implement `loader.LoaderHandler` and stream every record in one pass:

```go
package main

import (
    "context"
    "encoding/json"
    "log"
    "os"
    "strings"

    "github.com/ontogisai/oga-kit-sdk/auth"
    "github.com/ontogisai/oga-kit-sdk/loader"
    "github.com/ontogisai/oga-kit-sdk/transfer"
)

type myDataLoader struct{}

func (l *myDataLoader) Load(ctx context.Context, lc *loader.LoadContext) (*loader.LoadResponse, error) {
    w := lc.Transfer
    raw, _ := os.ReadFile(strings.TrimPrefix(lc.Request.SourceURI, "file://"))

    var file struct {
        Entities      []struct{ ID, Type, Label string; Properties map[string]any } `json:"entities"`
        Relationships []struct{ Source, Target, Type string }                       `json:"relationships"`
    }
    json.Unmarshal(raw, &file)

    for _, e := range file.Entities {
        if err := w.WriteVertex(ctx, transfer.Vertex{
            ID: e.ID, EntityType: e.Type, Label: e.Label, Properties: e.Properties,
        }); err != nil {
            return nil, err
        }
    }
    for _, r := range file.Relationships {
        if err := w.WriteEdge(ctx, transfer.Edge{
            SourceID: r.Source, TargetID: r.Target, RelationshipType: r.Type,
        }); err != nil {
            return nil, err
        }
    }

    return &loader.LoadResponse{Status: loader.StatusRunning}, nil
    // SDK closes the writer; receipt fields land in the response
    // automatically. The platform-issued job_id is what callers poll.
}

// (Job, Formats, Health implementations omitted for brevity.)

func main() {
    ctx := context.Background()
    gatewayURL := os.Getenv("PLATFORM_GATEWAY_URL")

    // The sidecar's workload token (see "Authenticating to the platform").
    provider, stop, err := auth.WorkloadTokenProviderFromEnv(ctx, gatewayURL)
    if err != nil {
        log.Fatalf("workload token: %v", err)
    }
    defer stop()

    cc, _ := transfer.NewHTTPCommitClient(
        gatewayURL,
        os.Getenv("OGA_TENANT_ID"),
        "my-kit",
        transfer.WithTokenProvider(provider),
    )
    cfg := &loader.ServerConfig{
        Port: "8400",
        HandlerOptions: []loader.HandlerOption{
            // Builds the writer for you. Full-snapshot imports need no
            // option here: declare loaders[].governed_predicates_file in the
            // kit manifest (see "Full-snapshot feeds" above).
            loader.WithCommitClient(cc, "my-kit"),
            loader.WithLoaderKind(transfer.KindData),
        },
    }
    loader.ListenAndServe(ctx, cfg, &myDataLoader{})
}
```

The kit handler:

- Receives a `*loader.LoadContext` carrying the request and a fresh `transfer.Writer`.
- Streams records via `WriteVertex` / `WriteEdge` / `WriteEntityType` / `WriteHierarchy`.
- Returns its `LoadResponse` — the SDK closes the writer for you and merges the platform-issued `job_id` and stats into the response before sending it on the wire.

## Multi-pass loader (large files, > 5 MiB)

When source data is too large to hold a parsed in-memory representation, implement `loader.StreamingLoaderHandler` to walk the input multiple times. Typical pattern: pass 1 emits vertices and builds a source-id → platform-id map; pass 2 emits edges with resolved IDs:

```go
type myStreamingLoader struct {
    idMap map[string]string
}

// Load is required by the interface but never called when Plan / Pass exist.
func (l *myStreamingLoader) Load(_ context.Context, _ *loader.LoadContext) (*loader.LoadResponse, error) {
    return nil, errors.New("use Plan/Pass instead")
}

func (l *myStreamingLoader) Plan(_ context.Context, _ *loader.LoadContext) (*loader.LoadPlan, error) {
    return &loader.LoadPlan{
        Passes: []loader.PassSpec{
            {Name: "vertices", EntryKinds: []string{"vertex"}, Description: "Stream entities"},
            {Name: "edges",    EntryKinds: []string{"edge"},   Description: "Stream relationships"},
        },
    }, nil
}

func (l *myStreamingLoader) Pass(ctx context.Context, lc *loader.LoadContext, p *loader.PassSpec) error {
    f, err := os.Open(strings.TrimPrefix(lc.Request.SourceURI, "file://"))
    if err != nil { return err }
    defer f.Close()

    dec := json.NewDecoder(f)
    switch p.Name {
    case "vertices":
        l.idMap = make(map[string]string, 50_000)
        for {
            var v sourceEntity
            if err := dec.Decode(&v); errors.Is(err, io.EOF) { break }
            l.idMap[v.SourceID] = v.PlatformID()
            if err := lc.Transfer.WriteVertex(ctx, v.toVertex()); err != nil { return err }
        }
    case "edges":
        for {
            var r sourceRelationship
            if err := dec.Decode(&r); errors.Is(err, io.EOF) { break }
            edge := r.toEdge(l.idMap)
            if err := lc.Transfer.WriteEdge(ctx, edge); err != nil { return err }
        }
    }
    return nil
}
```

The SDK detects the streaming variant via type assertion and drives the Plan / Pass loop instead of calling Load. The same `lc.Transfer` is shared across all passes.

## Ontology loader convenience

For ontology loaders the `ontology` package wraps the writer with a "register a batch of types" surface:

```go
import "github.com/ontogisai/oga-kit-sdk/ontology"

func (l *myOntologyLoader) Load(ctx context.Context, lc *loader.LoadContext) (*loader.LoadResponse, error) {
    types := buildEntityTypeDefs(...)
    hierarchy := buildHierarchy(...)

    reg := ontology.NewRegistrar(lc.Transfer)
    if err := reg.RegisterTypes(ctx, ontology.RegisterTypesRequest{
        EntityTypes:   types,
        TypeHierarchy: hierarchy,
    }); err != nil {
        return failed(err)
    }
    return &loader.LoadResponse{Status: loader.StatusRunning}, nil
}
```

The registrar leaves the underlying writer open — the SDK closes it once at request end, and the platform registers and activates the types as one batch.

## Event types

An entity event is one occurrence at one time about one entity (its subject), optionally observed by another entity (its producer), with a flat set of typed properties: a contact passing a reader, a door forced open. A kit declares its event types in files listed in the manifest (from release 1.23.0):

```yaml
# manifest.yaml
spec:
  event_type_files:
    - ontology/event-types.yaml
```

```yaml
# ontology/event-types.yaml
api_version: ontogis.ai/v1
kind: EventTypeDefinition
metadata:
  name: example-event-types
spec:
  event_types:
    - name: "acs:access"
      display_name: { en-US: "Access" }
      subject_types: ["acs:Contact"]          # a type matches its subtypes
      producer_types: ["brick:Access_Reader"] # set: every event names a producer
      properties:
        - { name: direction, type: enum, values: [entry, exit], required: true }
        - { name: body_temperature, type: float, unit: degC, privacy: { classification: health } }
        - { name: source_ref, type: string }
      privacy: { classification: personal }
      # retention_days: 365                   # absent keeps every event
```

| Field | Rule |
|---|---|
| `name` | `prefix:local`, lowercase prefix; unique across the kit's files |
| `subject_types` | required, at least one entity type |
| `producer_types` | optional |
| `properties` | at most 32, names unique ignoring case; scalar types only (`manifest.EventPropertyTypeTokens`: string, boolean, integer, float, datetime and enum tokens; not `text`); `values` only for `enum`; `unit` only for integer and float |
| `privacy.classification` | a lowercase token, on the event type and on any property |
| `retention_days` | positive, or absent |

The file is decoded strictly: an unknown key, or a second YAML document, is an error. Check the files in your kit's CI with `manifest.ValidateEventTypeFilePaths(paths...)`, which also refuses a type name declared in two files. A platform release that knows `event_type_files` is required first: an older platform refuses it as an unknown manifest key.

Stored events are read with two platform tools (from release 1.24.0): `kg_event_types` lists the tenant's event types, and `kg_event_list` lists the events of one or more types by subject, by producer or for the whole type, over a time window. An agent or MCP server declares them as it declares any platform tool ([Tool grants](#tool-grants-what-your-agent-and-mcp-server-may-call)). Each event is shown only when the caller may read its subject, and a property whose classification the caller may not read is left out and named in `omitted_properties`.

## Tenant boundary

Loaders never trust `tenant_id` from a request body. The platform sets the `X-Tenant-ID` header authoritatively on its calls to the loader sidecar; the SDK's HTTP server reads it from the header on every `POST /load`, validates any body claim matches, and overwrites `LoadRequest.TenantID` with the header value before invoking the kit handler.

Agents (from release 1.9.0) answer an A2A message only when `X-Tenant-ID` is the agent's own tenant, `OGA_TENANT_ID`. Any other message, including one with no header, gets HTTP 403 with JSON-RPC error `-32001` and never reaches the runtime; an agent started without `OGA_TENANT_ID` refuses every message. Every platform caller sets the header, so a kit test that posts to its agent directly must set it too. The agent card and the probes need no header.

## Memory ceiling guidance

Above `transfer.InlineBodyLimit` (700 KiB) the writer spools the artifact to an unlinked temp file in `TMPDIR` and uploads it from there, holding only a 256 KiB write buffer and one encoded record in memory. Loader memory is therefore bounded by what the kit's parser holds, not by what it has emitted. The emitted bytes go to disk instead, so a sidecar needs a writable `TMPDIR` with room for the artifact (the platform mounts one at `/tmp`); a writer that cannot create its spool fails the write rather than falling back to memory.

A writer that is abandoned instead of closed releases its spool through `transfer.Discarder` (`transfer.DiscardWriter(w)` calls it when `w` implements it). The SDK's connector and loader servers do this on every path that drops a writer, and a kit that builds its own writers outside those servers should defer it right after creating one — it is a no-op once `Close` has run. Because the spool is unlinked as soon as it is created, even a writer dropped without `Discard`, or a process that is killed, leaves no file behind — but a dropped writer's disk space is only returned when the garbage collector closes its descriptor, which is why the servers discard explicitly.

For source files larger than `transfer.MultiPassThreshold` (5 MiB), kit authors should:

1. Switch from `os.ReadFile` + `json.Unmarshal` to `json.Decoder` streaming
2. Implement `StreamingLoaderHandler` so the parser's working set stays bounded across passes

The SDK has no opinion about how the kit parses — only about how records leave the loader. The 5 MiB constant is a guideline, not an enforced threshold.

## Source connectors

A loader runs when an operator asks it to. A **Source Connector** runs continuously: it either **polls** an upstream system on a cadence, or the upstream **pushes** to it via the platform's webhook ingress (`/ingest/webhook/{token}` → the connector's `POST /webhook/{binding}`). `connector.ListenAndServe` serves that contract — the webhook routes, `/connector/sync/{binding}`, `/healthz`, `/livez`, `/connector/test-connection` — plus one poll loop per poll-enabled binding, unless the platform owns the schedule ([The platform's poll schedule](#the-platforms-poll-schedule)).

Declare the bindings in the kit manifest and collapse them to the runtime mode with `connector.ModeFromStrings`:

```yaml
source_connectors:
  - name: my-sync
    bindings:
      - id: upstream-feed
        external_system: upstream
        source_type: my_snapshot
        modes: [webhook, poll]        # a LIST in the manifest…
```

```go
// …one IngressMode at runtime. Use the SDK's resolver rather than writing your
// own: the platform provisions ingress from the manifest, so a connector that
// disagrees about what a declared mode means serves no route for half of it and
// silently 404s every delivery.
b.Mode = connector.ModeFromStrings(spec.Modes)
```

### The source system

Every loader and every source-connector binding names the system its records come from, in `external_system`. The platform records each entity, edge and type a feed writes as owned by `{kit}/{external_system}`, so:

- **A connector serves one source system.** All its bindings declare the same `external_system`.
- **A loader and a connector fed by the same source declare the same value.** They write the same records; under two values the platform would record them as two owners.

`manifest.Validate` refuses a loader without the field and a connector whose bindings name more than one system (from release 1.5.0), as the platform's install and upgrade do (`OGA-DKIT-VAL-1057`). A platform release that knows the loader field is required first: an older platform refuses it as an unknown key.

### Classes the source stops publishing

A connector that sends its classes through the platform's ontology-snapshot intake can let the platform remove the ones it stops publishing. Declare it on the connector's manifest entry (from release 1.15.0):

```yaml
source_connectors:
  - name: my-sync
    ontology_cleanup: remove_empty_omitted   # absent = off
```

The platform then periodically proposes removing an entity type that the connector's source owns, that is absent from the source's last confirmed snapshot, and that no live entity, no remaining type and no active policy uses. The proposal is an ontology change request, reviewed and applied like a snapshot's changes, and it never removes or changes a record. `remove_empty_omitted` is the only accepted value; `manifest.Validate` refuses any other.

Off by default, so a class missing from a snapshot is kept. Declare it for a connector whose classes follow a tree the customer edits (a category renamed or deleted at the source), not for a catalogue whose exports may be partial. A platform release that knows the field is required first: an older platform refuses it as an unknown key.

### Sync now

A poll binding drains on its ticker (or on the platform's schedule, from release 1.14.0: [below](#the-platforms-poll-schedule)), and also when the platform asks (an operator's "sync now", from release 1.4.0):

| Route | Answer |
|---|---|
| `POST /connector/sync/{binding}` | `202` and the drain's status: one drain starts now. `409` and the running drain's status when one is already running. `503` until the first `Connect` attempt ends, and once shutdown has begun. |
| `GET /connector/sync/{binding}` | `200` and the latest drain's status (`connector.SyncStatus`). |

Both answer `404` for an unknown or webhook-only binding. The ticker and `POST` share one drain per binding: a tick that finds a sync-now drain running is skipped, so `Sync` is never called concurrently for one binding and the cursor stays with the binding.

The status is the latest drain, running or finished: `outcome` (`running`, `succeeded`, `failed`), `trigger` (`poll`, `manual` or `schedule`), `started_at`, `finished_at`, `records` and `batches` committed, the committed `job_ids` (the latest 100) and, for a failed drain, `error` (cut at 512 bytes; a transport error's URL keeps only its location, without query or userinfo). Batches committed before a failure stay committed, and the next drain starts again from the page that failed. A drain whose `Sync` reports `HasMore` without moving the cursor is failed. The status is kept in memory, so a restarted connector reports no drain until its first one; webhook deliveries do not appear in it.

Nothing to implement: the server drives your `Sync` as it does on a tick. Make sure `Sync` honours its context, which shutdown cancels.

#### The platform's poll schedule

From release 1.14.0 the platform can own a poll binding's schedule. It sets `OGA_CONNECTOR_POLL_OWNER=platform` (`connector.EnvPollOwner`) in the connector's environment; the server then runs no poll loop, not even the first drain after `Connect`, and `Config.PollInterval` is unused. Each drain arrives as `POST /connector/sync/{binding}?trigger=schedule` and is reported with `trigger` `schedule` (`connector.SyncTriggerSchedule`), which is how the platform knows the connector honours its schedule: an older SDK answers `manual` and keeps its own ticker. Any other `trigger` value, or none, is an operator's sync now (`manual`). Without the variable the binding drains on its ticker as before, so a connector built on 1.14.0 still polls on an older platform. Nothing to implement: keep `PollInterval` for the older platform.

### Ordering pages: wait for a commit

The server commits each page's batch as Sync returns it, and the platform writes the batches in no order relative to each other. When a later page depends on an earlier one, such as rooms whose edges point at the sites of the page before, set `WaitForCommit` on the earlier page:

```go
cfg := &connector.Config{
    Port:          port,
    WriterFactory: factory,
    StatusClient:  cc, // the *transfer.HTTPCommitClient the factory's writers commit through
}

// In Sync, on the sites page:
return &connector.SyncResult{NextCursor: next, HasMore: true, WaitForCommit: true}, nil
```

The server then waits for that batch's job to finish before it calls Sync for the next page, and logs the job id and how long it waited. A failed job, a wait past `CommitWait.Timeout`, or a missing `StatusClient` fails the Sync as a failed commit does: the cursor does not advance, and the next drain (a tick or a sync now) runs the page again. The batch was committed, so the binding's sync status lists its job beside the failure. A page whose job fails on every attempt therefore holds the binding at that page, so set the flag only where the next pages must not be sent without it. Keep `CommitWait`'s default timeout: a page that timed out is committed again, and if its first job is still writing, two jobs write the same records at once. A page that emitted nothing commits nothing and waits for nothing; pages without the flag are not waited on. Webhook deliveries are unaffected.

### Webhook processing: sync (default) or async

```go
cfg := &connector.Config{
    Port:          port,
    WriterFactory: factory,
    WebhookMode:   connector.WebhookAsync,   // opt in
    WebhookQueueDepth: 16,                   // optional; 16 is the default
}
```

| | `WebhookSync` (default) | `WebhookAsync` |
|---|---|---|
| Response | after the handler, reflecting its outcome | `202` **before** the handler runs |
| Handler error | becomes a 5xx → the provider retries | can only be logged |
| Full queue | n/a | `429` (never a silent drop) |
| Use when | the work fits comfortably in the request | a download or large parse risks the webhook ingress's 30 s timeout |

**⚠️ Async moves retry ownership to your connector.** Once `202` is sent the provider considers the delivery accepted, so a later failure is unreportable. Choose async only if your connector is either safe to lose a delivery — a full-snapshot connector is, because the next trigger re-reads everything and repairs the gap — or owns its own retry and dedupe. Your handler must also tolerate running *after* the response was written, so do not capture anything request-scoped.

This is a Go field rather than a manifest key on purpose: whether ACK-before-process is safe is a property of your handler's code, so it belongs with the code and not somewhere an operator could flip it without touching the handler that has to satisfy it.

The `connectPending` gate applies in both modes — a delivery arriving before the connector's first `Connect` attempt completes gets `503`, so the provider retries rather than the delivery being accepted and lost.

### Rejecting a malformed payload with `400`

Implement `connector.PayloadValidator` and a body you cannot accept is answered `400` **before** the delivery is queued:

```go
func (c *MyConnector) ValidateWebhookPayload(_ context.Context, _ connector.Binding, payload []byte) error {
    var n Notification
    if err := json.Unmarshal(payload, &n); err != nil {
        return fmt.Errorf("invalid notification json: %w", err)
    }
    if strings.TrimSpace(n.PresignedURL) == "" {
        return errors.New("presigned_url is required")
    }
    return nil
}
```

**An async connector should take this.** It is the one class of failure async mode would otherwise hide: without a validator a malformed body gets `202`, so the upstream team debugs a silent failure holding a success status. Sync connectors gain from it too — a handler cannot tell "your payload is bad" from "my downstream broke", so it reports both as `500`.

| | no validator | with validator |
|---|---|---|
| async, malformed body | `202`, then logged | **`400`**, never queued |
| sync, malformed body | `500` (handler error) | **`400`** |

Three constraints:

- **Keep it cheap and side-effect free.** It runs inline in the request, ahead of the queue. Doing I/O here — resolving the payload's URL, calling the external system — reintroduces exactly the request-timeout exposure async mode exists to remove, while looking like validation.
- **Return an error only when the payload itself is unacceptable.** For a transient condition return `nil` and let the handler deal with it: a `400` tells the caller to change its request, which is wrong advice for a fault that would clear on retry.
- **Your handler still validates.** The interface is optional, so the handler is the layer that must hold regardless.

It runs *after* the `connectPending` gate, so a delivery arriving during the boot window is still a retryable `503` rather than a `400` the caller would never retry. Distinct from `ValidationHandler`, which answers the provider's subscribe-time challenge on the webhook `GET` and carries no payload.

### Extra routes

Needing one more endpoint should not cost you the whole contract:

```go
cfg.ExtraRoutes = map[string]http.Handler{
    "POST /trigger": triggerHandler,
    "GET /metrics":  promHandler,
}
```

A pattern colliding with a reserved contract path (`/webhook/{binding}`, `/connector/sync/{binding}`, `/healthz`, `/livez`, `/connector/test-connection`), whatever its wildcard is named, or a literal path one of them would match (`/connector/sync/status`), is refused at startup and names the path — `http.ServeMux` panics on a duplicate registration, and a kit must not shadow a route the platform probes.

### Fetching a published artifact

When the upstream pushes a pointer rather than the payload — a presigned URL in the webhook body — **the connector dereferences it, never the platform** (SSRF containment). `fetch` supplies the guards:

```go
dl := fetch.New(
    fetch.WithMaxBytes(300<<20),           // your upstream's realistic ceiling
    fetch.WithHostAllowlist(hosts),        // from per-tenant config
    fetch.WithBearer(token, pollHost),     // sent ONLY to that host
)
res, err := dl.Get(ctx, notification.PresignedURL)
if err != nil {
    return err
}
defer res.Close()                          // deletes the spooled temp file

// res.Hash is the sha256 of the artifact, computed during the transfer:
// compare it against the publisher's claimed checksum, and use it as the
// no-op gate's key. res.Reader() hands out an independent reader each call,
// so a multi-pass parse needs no rewind and no second download.
if err := parse(res.Reader()); err != nil {
    return err
}
```

HTTPS-only, size-capped, allowlist-checked before any request is made, bounded retry that treats a 4xx as permanent and a 5xx as retryable, and errors that redact the query string — for a presigned URL, the signature *is* the credential.

Set the allowlist whenever a fetch target arrives in a webhook body: even a validly signed notification can then only point your connector at a known origin. An allowlist that reduces to nothing is treated as *unset*, not deny-all, so reading it from optional config degrades to unrestricted rather than to a connector that can fetch nothing.

**Pick the cap for your own downstream, not from this example.** 300 MB suits a connector that emits over the transfer wire. A connector that PUTs its artifact back to the platform's ontology-snapshot intake must stay at or below that intake's own 64 MiB body cap — which is what `DefaultMaxBytes` is — or a clear, immediate size rejection becomes a 413 that only arrives after a full download has succeeded.

**The artifact is spooled to a temp file, not held in memory**. `Result` owns an open descriptor and a file on disk, so the caller **must** `Close` it — a leak per failed cycle is its own outage at these sizes. Memory use stays flat whatever the artifact's size.

Three things follow from that:

- **`res.Hash` is free.** The transfer is the one unavoidable pass over the bytes, so the SHA-256 is computed during it. Nothing needs a second read to gate on content or to check a publisher's checksum.
- **`WithTempDir` matters when `/tmp` is RAM-backed.** Spooling to a tmpfs moves the artifact off the Go heap but *not* out of the container's memory allowance: a 300 MB artifact on a tmpfs `/tmp` counts about 300 MB against the container's memory limit. When the platform runs sidecars on Kubernetes, `/tmp` is an `emptyDir` on node disk, so the default is correct there; on the platform's Docker runtime it is tmpfs, so either size the cap against the memory limit or point `WithTempDir` at a disk-backed mount.
- **Sweep once at startup.** `Close` is the only thing that removes a spool and `SIGKILL` runs no defers, so a component killed mid-download leaves the partial artifact behind. Under Kubernetes an `emptyDir` survives *container* restarts, so a crash-looping component accumulates one per crash:

  ```go
  if n, err := fetch.SweepStaleSpools(tempDir, fetch.DefaultStaleSpoolAge); err != nil {
      slog.Warn("could not sweep stale download spools", "error", err)
  } else if n > 0 {
      slog.Info("removed abandoned download spools", "count", n)
  }
  ```

  It is age-based (default one hour, against a two-minute per-attempt timeout) so it can never delete a live download, which is what makes it safe to call unconditionally even when several components share a directory.

## Build an agent

```yaml
# agents/my-agent.yaml
agent_id: my-domain-agent
name: My Domain Agent
description: Handles domain-specific queries
version: "1.0.0"
port: "8200"
category: customer_extension
domain: my-vertical
skills:
  - id: query
    name: Domain Query
    description: Answers domain-specific questions
    tags: [query, domain]
proactive_reasoning:
  system_prompt: |
    You are a domain expert agent. Use the available MCP tools
    to answer questions about the knowledge graph.
  tool_categories: [kg_entity, kg_document]
```

```go
package main

import (
    "context"
    "log/slog"
    "os"

    "github.com/ontogisai/oga-kit-sdk/agent"
)

func main() {
    ctx := context.Background()

    profile, err := agent.LoadDomainAgentProfile(envOr("AGENT_PROFILE_PATH", "/config/profile.yaml"))
    if err != nil {
        slog.Error("load profile failed", "error", err)
        os.Exit(1)
    }

    deps, err := agent.ConnectRuntimeDeps(ctx, &agent.RuntimeDepsConfig{
        GatewayURL: os.Getenv("PLATFORM_GATEWAY_URL"),
        AgentID:    profile.AgentID,
        TenantID:   os.Getenv("OGA_TENANT_ID"),
    })
    if err != nil {
        // Includes a failed first workload-token mint: do not serve.
        slog.Error("connect failed", "error", err)
        os.Exit(1)
    }
    defer deps.Close()

    runtime := agent.NewDefaultRuntime(profile, deps)
    agent.ListenAndServe(ctx, profile.Port, runtime)
}
```

## Proactive actions

A proactive agent declares the actions it may propose under
`proactive_reasoning.actions`. Each action's `outcome` block answers one
question — **where does the result live?** — by setting exactly one of two
intents:

- `knowledge_graph_entity` — the result is a first-class **domain entity** in
  the Knowledge Graph; the platform writes it. Optionally also sync it to an
  external system with an `integration` block (the hybrid pattern).
- `external_system_record` — the result lives only in an **external system**;
  the KG keeps a lightweight reference vertex. Requires an `integration`.

The platform **always owns Knowledge Graph writes** — an `integration` tool is
for custom processing and/or external-system calls, never for writing the KG
entity itself. Its result is recorded as an `ExternalSystemRecord` and/or merged
per `result_mapping`.

### Example 1 — Knowledge-graph entity (no external system)

```yaml
proactive_reasoning:
  routing: { target_roles: [site_operator] }   # required when actions are declared
  actions:
    - name: log_observation
      description: Record an advisory observation for the operator
      human_action_mode: acknowledgement
      risk_level: informational
      outcome:
        knowledge_graph_entity:
          type: new                            # registered in the active ontology at install
          name: AgentObservation
          schema:                              # required for type=new
            type: object
            required: [observation]
            properties:
              observation: { type: string }
              severity: { type: string, enum: [info, warning, alert] }
```

### Example 2 — Hybrid (KG entity + external system sync)

```yaml
    - name: create_work_order
      description: Raise a corrective work order for the affected equipment
      human_action_mode: approval
      risk_level: medium
      outcome:
        knowledge_graph_entity:
          type: existing                       # WorkOrder already in the active ontology
          name: WorkOrder
          relationships:
            - { source: event.entity_id, edge_type: AFFECTS, direction: outgoing }
          integration:                         # OPTIONAL — also create the WO in the external system
            system: work_order_system
            tool: wo_create_work_order
            result_mapping:                    # <ExternalSystemRecord field>: <tool-result field>
              external_record_id: wo_number    # REQUIRED when integration is present
              status: wo_status                # optional
```

### Example 3 — External-system record (no domain entity)

```yaml
    - name: raise_sap_incident
      description: Raise an incident in SAP
      human_action_mode: approval
      risk_level: high
      outcome:
        external_system_record:
          system: sap
          schema:                              # required — describes the payload sent to the tool
            type: object
            required: [equipment_id, priority]
            properties:
              equipment_id: { type: string }
              priority: { type: string, enum: [P1, P2, P3] }
          integration:                         # REQUIRED for external_system_record
            tool: sap_create_incident
            result_mapping:
              external_record_id: id
              status: state
```

### Validation (at `LoadDomainAgentProfile` / kit CI / sidecar startup)

| Rule | Error code |
|------|-----------|
| `human_action_mode` ∈ {approval, acknowledgement} | `OGA-DKIT-VAL-1030` |
| `risk_level` ∈ {informational, low, medium, high} | `OGA-DKIT-VAL-1031` |
| `outcome` sets exactly one of `knowledge_graph_entity` / `external_system_record` | `OGA-DKIT-VAL-1046` |
| `knowledge_graph_entity.type` ∈ {existing, new}; `name` required | `OGA-DKIT-VAL-1032` |
| schema required (`knowledge_graph_entity.type=new` / `external_system_record`) | `OGA-DKIT-VAL-1033` |
| schema is valid JSON Schema 2020-12 | `OGA-DKIT-VAL-1034` |
| `external_system_record.system` required | `OGA-DKIT-VAL-1035` |
| `integration.system` required for a hybrid `knowledge_graph_entity` integration | `OGA-DKIT-VAL-1035` |
| `integration` / `integration.tool` required (external_system_record + tool) | `OGA-DKIT-VAL-1036` |
| `integration.result_mapping.external_record_id` required when integration present | `OGA-DKIT-VAL-1045` |
| `relationships[].source` starts with `event.` / `payload.`; `direction` ∈ {outgoing, incoming} | `OGA-DKIT-VAL-1037` / `1038` |
| `relationships[].*` sets exactly one of `edge_type` / `edge`; long-form `edge.type` ∈ {existing,new}, `edge.name` required | `OGA-DKIT-VAL-1047` / `1048` / `1049` |
| `auto_approve_timeout` / routing + escalation durations parse; routing required when actions present | `OGA-DKIT-VAL-1039` / `1041` / `1042` |

The reasoning LLM picks one action (or `no_action`) and produces a payload
conforming to that action's schema; the platform validates the payload again at
execution time before writing the outcome.

## Tool grants: what your agent and MCP server may call

The Platform Gateway lets a kit agent or MCP server sidecar call the platform tools its kit
declares, and refuses any other tool with `403 tool_not_allowed` (reason `not_in_scope`). Its tool
discovery lists only those tools.

- **An agent** is granted the union of its `AgentProfile`'s `spec.capabilities[].tools`. A name is a
  platform tool (`kg_*`) or a tool your kit defines. List every tool the agent calls,
  grounding-strategy steps included.
- **An MCP server** is granted the union of its tools' `composition_reference`, rendered from each
  `mcptools.Tool.Composition`. Only platform tools may be named there.

A `loader.*` operation is never declared (loaders and source connectors are granted those by their
kind), and an unknown name is refused. The platform applies these rules at upload, install and
upgrade (`OGA-DKIT-VAL-1056`). The SDK applies the same rules, with the same message
(`*manifest.ToolGrantError`):

- `mcptools.RenderToolsManifest` and `manifest.ParseToolDefinitions` refuse a composition the
  platform would refuse, so `go generate` fails rather than the upload.
- `manifest.ValidateAgentTools(agentName, tools, kitTools)` checks an agent's list; call it from
  your kit's tests. `manifest.PlatformTools()` lists the platform tools.

At run time, `mcptools` holds each tool's handler to that tool's own `Composition`: a
`gateway.CallTool` to a platform tool the running tool does not list returns a
`*gateway.CompositionError` and sends nothing. The gateway grants the sidecar the union over all
its tools, so this is the stricter, per-tool check. It is enforced in production as well as in
tests: a handler that drifts from its declaration fails its tool call wherever it runs, which is
why your handler tests catch it. It is not the security boundary (the gateway is). Calls made
outside a tool handler (agents, loaders) are not checked by the SDK.

A kit upgrade that removes a tool from a declaration takes effect on the sidecar's next call,
without a restart. This needs a platform release that grants tools by declaration; an older
platform grants agents and MCP servers nothing.

## Prompt fragments: the safety scan

The platform scans every file a kit declares under `spec.prompt_fragments` when a kit version is
uploaded or adopted, and again at install. A fragment that fails is refused with
`OGA-DKIT-SAFE-2101`, naming the file and the reason. The scan refuses prompt-injection phrases
(override attempts, persona swaps, `<system>` tags and chat-template tokens, requests to print the
system prompt, jailbreak phrases) and, by default, more than 5 sentences that start like an
instruction (`Use`, `Run`, `Always`, `Never`, ...). It matches after folding full-width and other
compatibility characters and dropping zero-width characters. A fragment larger than 10 KiB
(`promptscan.MaxFragmentBytes`, after trimming) is refused with `OGA-DKIT-VAL-1022`.

Write a fragment as reference material: vocabulary, definitions, how the domain is organized,
which tools answer which questions. The scan catches common phrasings. Passing it does not make a
fragment safe, so review fragments like code.

`promptscan` is the same scan. Run it from a test in your kit's repository, so CI fails instead of
the upload:

```go
func TestPromptFragmentsPassTheSafetyScan(t *testing.T) {
    if err := promptscan.CheckKit("."); err != nil {
        t.Fatal(err)
    }
}
```

`CheckKit` uses the platform's default settings (`promptscan.DefaultConfig`) and checks the size
limit. A scan failure is a `*promptscan.FragmentError` with the file and its violations.

A kit declares one fragment file per agent: a second `spec.prompt_fragments` entry with the same
`target` is refused at upload with `OGA-DKIT-VAL-1022`, and by `manifest.ValidatePromptFragments`,
which `manifest.Validate` and `CheckKit` call. Put all of a kit's guidance for one agent in one file.

## Test with mocks

`transfer.FakeCommitClient` records every prepare / put / complete call so kit tests can assert on the artifact body, transport mode, and request shape without standing up a gateway. It also answers `Status`, so it can stand in for the client of `transfer.WaitForJob` and `connector.Config.StatusClient`: a job it minted is completed, unless `StatusFn` answers otherwise.

```go
fc := &transfer.FakeCommitClient{}
w := transfer.NewOntologyWriter(fc, "test-kit")

reg := ontology.NewRegistrar(w)
reg.RegisterTypes(ctx, ontology.RegisterTypesRequest{...})
receipt, _ := w.Close(ctx)

if receipt.Mode != transfer.TransportInline {
    t.Errorf("small payload should not trigger presigned upload")
}
if fc.CompleteCalls() != 1 {
    t.Errorf("expected exactly one loader.complete call")
}
```

`transfer.NopWriter` is a test-only writer that discards records — useful when testing the request-routing path without exercising the persistence path:

```go
factory := func(_ context.Context, _ transfer.LoadKind, _ *loader.LoadRequest) (transfer.Writer, error) {
    return transfer.NewNopWriter("test-job"), nil
}
```

## Locale keys (BCP-47)

Every locale-keyed map a kit emits — `KitMetadata.DisplayName`,
`KitMetadata.Description`, `EntityTypeDef.DisplayName`,
`EntityTypeDef.Description`, `TypeProperty.Description` — MUST use full
BCP-47 tags (`en-US`, `vi-VN`, `zh-CN`). Short-form language-only tags
(`en`, `vi`, `zh`) are rejected at parse / validation time so the
platform's locale matcher cannot silently disagree on the kit's
intended locale.

Manifest YAML:

```yaml
metadata:
  display_name:
    en-US: "My Kit"
    vi-VN: "Bộ Khởi Động"
  description:
    en-US: "..."
    vi-VN: "..."
```

Programmatic validation for kit-side type definitions:

```go
import "github.com/ontogisai/oga-kit-sdk/transfer"

if err := transfer.ValidateLocaleKeys(
    "entity_type.display_name",
    typeDef.DisplayName,
); err != nil {
    return err // names the offending field + key
}
```

The `manifest.Validate` function automatically calls the same helper
on `KitMetadata.DisplayName` and `KitMetadata.Description` — kits that
ship a malformed manifest get a clear error during install.

## Kit description (restricted Markdown)

The console shows `metadata.description` on the kit cards. Each locale's
value is restricted Markdown (CommonMark):

| Allowed | Not allowed |
|---|---|
| Paragraphs, bullet and numbered lists, **bold**, *italic*, `inline code`, `https` links | Raw HTML, images, tables, headings |

- **First paragraph = summary.** The card shows it: one or two sentences,
  about 300 characters at most. Put details in later paragraphs or bullets.
  The length is guidance; `Validate` does not check it.
- **Use YAML's literal block style (`|`).** The folded style (`>-`) joins
  lines and breaks lists.
- **Every locale** follows the same convention.
- `manifest.Validate` rejects a description containing a raw HTML tag,
  naming the field and locale. HTML inside a code span (`` `<id>` ``) or
  escaped (`\<`) is text and passes. A plain-text description is valid and
  renders as one paragraph.

```yaml
metadata:
  description:
    en-US: |
      An example kit that models sites and the things located at them.

      - Adds **ontology classes** for sites and their contents
      - Ships a data loader that imports `ex:Asset` records
      - See the [kit guide](https://example.com/kit-guide)
    vi-VN: |
      Bộ kit mẫu mô hình hóa các địa điểm và những gì đặt tại đó.

      - Thêm **các lớp ontology** cho địa điểm và nội dung của chúng
      - Có một data loader nhập các bản ghi `ex:Asset`
```

## Package Structure

| Package | Purpose |
|---------|---------|
| `transfer/` | Streaming `Writer`, presigned-URL handoff, fake clients for tests |
| `ontology/` | `Registrar` convenience over `transfer.Writer` for batch type registration |
| `loader/` | HTTP loader-sidecar contract: `LoaderHandler`, `StreamingLoaderHandler`, `Client`, `ListenAndServe` |
| `manifest/` | `KitManifest` types, `Parse`, `Validate` |
| `promptscan/` | The platform's safety scan for prompt fragments, `CheckKit` for kit tests |
| `agent/` | `AgentRuntime` interface, `DefaultRuntime`, `ListenAndServe` |
| `agent/streampipeline` | The streaming reasoning loop domain agents run on, with the clarification and confirm-before-write turns |
| `connector/` | Source-connector contract: `ListenAndServe`, poll and webhook bindings, sync now, the time-series sink |
| `egress/` | Egress-sync contract: push entities to an external system of record, report its record id, withdraw records |
| `outcomereport/` | Receiving side of the platform's sync-outcome report, for a sidecar that declares `receives_outcome_report: true` |
| `mcptools/` | Runtime for a kit's MCP tool server sidecar, `RenderToolsManifest` |
| `fetch/` | Guarded download of an artifact a customer system published (HTTPS only, size cap, host allowlist) |
| `kitlog/` | Structured JSON logging for kit sidecars |
| `gateway/` | `PlatformGatewayClient` (MCP, LLM, workflows, inter-agent, registry) |
| `auth/` | `TokenManager` (workload token from the bootstrap identity), `WorkloadTokenProviderFromEnv`, `CredentialWatcher` |
| `sidecarenv/` | Names of the environment variables the platform sets on every sidecar (`OGA_TENANT_ID`, `AGENT_REGISTRATION_ID`, `PLATFORM_GATEWAY_URL`, the bootstrap identity, ...) |
| `testing/mcpmock` | Mock MCP server |
| `testing/loadermock` | Programmable mock loader sidecar |

## Design Principles

1. **Zero platform dependencies** — this module imports no platform code
2. **Domain-agnostic** — no domain vocabulary types; each kit brings its own
3. **Interface-first** — consumers depend on interfaces, platform provides implementations
4. **Testable** — fake clients and mock writers for all wire surfaces
5. **Tenant boundary by construction** — `X-Tenant-ID` flows through gateway auth, never from body claims
6. **Stable API** — semver, backward-compatible within major versions

## License

The OGA Kit SDK is licensed under the Apache License 2.0. See [LICENSE](LICENSE)
and [NOTICE](NOTICE); keep both with any copy or derivative you distribute.

The SDK is the open integration contract for kits. The ONTOGIS AI Platform it
connects to is proprietary software, licensed separately by ONTOGIS AI, and this
licence grants no rights in it. Nor does it grant rights in the ONTOGIS AI or OGA
names or logo (Apache License 2.0, section 6).

Contributions are accepted under the Apache License 2.0 (section 5).
