# Domain Guide — Memory Go Server

This guide documents all server domain packages under `apps/server/domain/`. It covers HTTP routes, key entities, enums/constants, and service/subsystem notes for each domain.

**Related references (not duplicated here):**
- `apps/server/domain/mcp/README.md` — full MCP tools, resources, and prompts reference
- `apps/server/domain/documents/UPLOAD_API.md` — document upload API

Package conventions (fx modules, Echo handlers, Bun repositories, job queues, test
commands) are documented by the code and its tests; the server packages carry no
contributor guide of their own. (Other apps do: `e2e/README.md` and
`apps/connector.mac/CONTRIBUTING.md`.)

---

## Table of Contents

1. [health](#health)
2. [provider](#provider)
3. [schemaregistry](#schemaregistry)
4. [embeddingpolicies](#embeddingpolicies)
5. [schemas](#schemas)
6. [sandbox](#sandbox)
7. [sandboximages](#sandboximages)
8. [mcp](#mcp)
9. [mcpregistry](#mcpregistry)
10. [extraction](#extraction)
11. [scheduler](#scheduler)

---

## health

### Overview

Exposes health-check and diagnostics endpoints. No authentication required. Used by load balancers, Kubernetes probes, and on-call engineers. The `/api/diagnostics` endpoint is particularly useful for live DB pool inspection and slow-query detection.

### HTTP Routes

| Method | Path | Handler | Auth |
|--------|------|---------|------|
| GET | `/health` | `Health` | none |
| GET | `/healthz` | `Healthz` | none |
| GET | `/ready` | `Ready` | none |
| GET | `/debug` | `Debug` | none (dev only) |
| GET | `/api/diagnostics` | `Diagnostics` | none |

### Response Shapes

**`/health`** → `HealthResponse`
```json
{
  "status": "healthy",
  "timestamp": "2026-01-01T00:00:00Z",
  "uptime": "3h12m5s",
  "version": "1.2.3",
  "checks": {
    "database": "healthy"
  }
}
```

**`/healthz`** → plain text `OK` (200) or `Service Unavailable` (503)

**`/ready`** → `{ "status": "ready" }` or `{ "status": "not_ready", "message": "..." }`

**`/debug`** (dev-only) → Go runtime memory stats + DB pool stats as JSON

**`/api/diagnostics`** → comprehensive object:
- `db_pool` — Bun connection pool stats
- `pg_stat_activity` — active Postgres sessions
- `long_queries` — queries running > 5 s
- `settings` — relevant pg settings
- `table_sizes` — top tables by size

---

## provider

### Overview

Manages LLM provider credentials and tracks token usage and cost. Credentials (API keys, service account JSON) are AES-GCM encrypted at rest and never returned via API. Supports two scopes: **org-level** (default fallback) and **project-level** (override). Currently supported providers: `google-ai` and `vertex-ai`.

Usage events are written asynchronously via a 1024-event buffered channel — callers never block on accounting. Cost estimation uses org-configured custom rates if present, otherwise falls back to global retail rates stored per 1M tokens.

### HTTP Routes

| Method | Path | Handler | Auth |
|--------|------|---------|------|
| PUT | `/api/v1/organizations/:orgId/providers/:provider` | `UpsertOrgProviderConfig` | authenticated |
| GET | `/api/v1/organizations/:orgId/providers/:provider` | `GetOrgProviderConfig` | authenticated |
| DELETE | `/api/v1/organizations/:orgId/providers/:provider` | `DeleteOrgProviderConfig` | authenticated |
| GET | `/api/v1/organizations/:orgId/providers` | `ListOrgProviderConfigs` | authenticated |
| GET | `/api/v1/organizations/:orgId/usage` | `GetOrgUsage` | authenticated |
| PUT | `/api/v1/projects/:projectId/providers/:provider` | `UpsertProjectProviderConfig` | authenticated |
| GET | `/api/v1/projects/:projectId/providers/:provider` | `GetProjectProviderConfig` | authenticated |
| DELETE | `/api/v1/projects/:projectId/providers/:provider` | `DeleteProjectProviderConfig` | authenticated |
| GET | `/api/v1/projects/:projectId/usage` | `GetProjectUsage` | authenticated |
| GET | `/api/v1/providers/:provider/models` | `ListModels` | authenticated |
| POST | `/api/v1/providers/:provider/test` | `TestProvider` | authenticated |

### Key Entities

**`OrgProviderConfig`** — table `kb.org_provider_configs`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `org_id` | UUID | FK → org |
| `provider` | ProviderType | `"google-ai"` \| `"vertex-ai"` |
| `encrypted_credential` | `[]byte` | AES-GCM encrypted; never returned in API |
| `encryption_nonce` | `[]byte` | AES-GCM nonce |
| `gcp_project` | string | Vertex AI only |
| `location` | string | Vertex AI only |
| `generative_model` | string | model name override |
| `embedding_model` | string | model name override |
| `created_at` | time.Time | |
| `updated_at` | time.Time | |

**`ProjectProviderConfig`** — table `kb.project_provider_configs` — same fields, `project_id` instead of `org_id`.

**`LLMUsageEvent`** — table `kb.llm_usage_events`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `project_id` | UUID | nullable |
| `org_id` | UUID | |
| `provider` | ProviderType | |
| `model` | string | |
| `operation` | OperationType | |
| `text_input_tokens` | int64 | |
| `image_input_tokens` | int64 | |
| `video_input_tokens` | int64 | |
| `audio_input_tokens` | int64 | |
| `output_tokens` | int64 | |
| `estimated_cost_usd` | float64 | |
| `created_at` | time.Time | |

### Enums / Constants

```go
type ProviderType string
const (
    ProviderTypeGoogleAI  ProviderType = "google-ai"
    ProviderTypeVertexAI  ProviderType = "vertex-ai"
)

type ModelType string
const (
    ModelTypeEmbedding  ModelType = "embedding"
    ModelTypeGenerative ModelType = "generative"
)

type OperationType string
const (
    OperationTypeGenerate OperationType = "generate"
    OperationTypeEmbed    OperationType = "embed"
)
```

### Request / Response DTOs

**`UpsertProviderConfigRequest`**
```json
{
  "apiKey": "...",
  "serviceAccountJson": "...",
  "gcpProject": "my-gcp-project",
  "location": "us-central1",
  "generativeModel": "gemini-2.0-flash",
  "embeddingModel": "text-embedding-004"
}
```

**`ProviderConfigResponse`** — all `OrgProviderConfig` fields except credential bytes; includes a `configured: true/false` flag.

### Service Notes

- `UsageService.Track(event LLMUsageEvent)` — non-blocking; drops events if buffer full (logged as warning)
- `UsageService` starts a background goroutine on app start (via fx `OnStart` lifecycle hook) that batches events and bulk-inserts every 5 s or when buffer reaches 100 events
- `ProviderRegistry` resolves the active model config for a project by merging project-level config over org-level config
- `catalog.go` — static map of provider → model → pricing (retail rates per 1M tokens)

---

## schemaregistry

### Overview

Manages per-project graph node and edge type definitions. Types describe the schema of objects that can be stored in the knowledge graph. Each type carries a JSON Schema, UI config, and extraction config. A type's `source` records its origin: contributed by a pack (`template`), registered by hand (`custom`), proposed by the extraction pipeline (`discovered`), or materialised only as an ancestor (`catalog`, always projected).

Types form a **single-parent tree** rooted at the reserved `Thing` (never a row). A type names its one supertype in `parent_type`; a type that declares none resolves as a child of the root. The chain is made resolvable by **projected** rows — ancestors materialised from the shipped catalogue when a write introduces a type whose parent the project does not hold — and a retirement keeps a definition's history after the spelling stops being offered. The tree is served through the registry's own reads; there is no separate tree endpoint.

### HTTP Routes

| Method | Path | Handler | Auth |
|--------|------|---------|------|
| GET | `/api/schema-registry/projects/:projectId` | `GetProjectTypes` | authenticated |
| GET | `/api/schema-registry/projects/:projectId/retired-types` | `ListRetiredTypes` | authenticated |
| GET | `/api/schema-registry/projects/:projectId/types/:typeName` | `GetObjectType` | authenticated |
| GET | `/api/schema-registry/projects/:projectId/types/:typeName/versions` | `GetTypeVersionHistory` | authenticated |
| GET | `/api/schema-registry/projects/:projectId/stats` | `GetTypeStats` | authenticated |
| POST | `/api/schema-registry/projects/:projectId/types` | `CreateType` | authenticated, `schema:write` for API tokens |
| PUT | `/api/schema-registry/projects/:projectId/types/:typeName` | `UpdateType` | authenticated, `schema:write` for API tokens |
| DELETE | `/api/schema-registry/projects/:projectId/types/:typeName` | `DeleteType` | authenticated, `schema:write` for API tokens |
| POST | `/api/schema-registry/projects/:projectId/types/:typeName/retire` | `RetireType` | authenticated, `schema:write` for API tokens |

`retired-types` is a sibling of the types routes rather than `/types/retired` on
purpose: a declared type may legitimately be named "retired", and a static route
would shadow — and so make unreachable — the definition read of that live type.
`versions` and `retire` are the hierarchy change's reads/writes over a definition:
a re-parent is a version, and a retired row keeps its history under an archived
spelling. Relationship-type CRUD (`/relationship-types`, `/relationship-types/:name`)
is registered in the same group and is not part of the type tree.

### Key Entity

**`ProjectObjectSchemaRegistry`** — table `kb.project_object_schema_registry`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `project_id` | UUID | FK → project |
| `type_name` | string | unique per project, case-insensitively |
| `source` | string | `"template"` \| `"custom"` \| `"discovered"` \| `"catalog"` (the last marks a projected ancestor) |
| `schema_id` | UUID | nullable; set when the definition came from a pack |
| `schema_version` | int | incremented on definition changes, including a re-parent |
| `json_schema` | jsonb | the definition object; may declare `parent`, `properties`, `required` |
| `ui_config` | jsonb | display hints for the admin UI |
| `extraction_config` | jsonb | hints for the extraction pipeline |
| `enabled` | bool | disabled types are skipped during extraction |
| `discovery_confidence` | float64 | set when `source = "discovered"` |
| `description` | string | human-readable description |
| `namespace` | string | nullable; scopes the name |
| `parent_type` | text | nullable; the immediate parent in the type tree. NULL reads as a child of the reserved root `Thing` (backfilled by the hierarchy reconciliation) |
| `projected` | bool | true when the row exists only so a descendant's ancestor chain resolves (an ancestor projected from the catalogue, not requested or installed). A projected row has no pack declaration and is not offered to extraction |
| `superseded_by` | UUID | nullable; the live row that replaced this one when a name collision was resolved in its favour. A type retired without a replacement points at itself |
| `superseded_at` | timestamptz | nullable; when set the row is retired — never listed, counted or resolved as a live type. `superseded_at IS NULL` is the definition of a live row |
| `created_by` | UUID | user ID |
| `created_at` | time.Time | |
| `updated_at` | time.Time | |

### Object-type hierarchy

- **One parent, one tree.** A type declares at most one supertype. `parent_type`
  stores the name in the spelling the tree walks; the write path resolves it
  against the project's live types and the shipped catalogue before storing it,
  so a dangling edge is not written.
- **The root is implicit.** `Thing` is the reserved root. It is never a row: a
  project that installed a catalogue type between the two merges that removed it
  may still carry a stale `Thing` row, which the reconciliation validates rather
  than deletes. A create naming the root is refused.
- **Projected ancestors.** Every write path that can introduce a type whose
  parent is a catalogue type applies the same ancestor closure: it materialises
  the missing ancestors as `projected` rows, so the chain is resolvable by
  construction. `projected` records *why* the row exists and is cleared when the
  type is explicitly requested — it is not a permanent label.
- **Re-parenting is a version.** A `PUT` that names a new `parent` bumps
  `schema_version`; an omitted or blank `parent` preserves the stored edge, so an
  older client cannot empty a tree it has never heard of. The version row
  snapshots the edge in force (`project_object_schema_registry_versions.parent_type`).
- **Retirement, not deletion.** A leaf type can be retired in place: the row is
  renamed to an archived spelling, stamped `superseded_at`, and disabled, so its
  history survives and the original spelling is freed. A type that still has live
  children cannot be deleted or retired (409, naming the children).
- **No same-name redefinition.** `(project_id, lower(type_name))` is unique. A
  same-name operation resolves to the existing row and merges under that
  operation's rules; specialising is a *different* name with a parent.

### Enums / Constants

`source` is a plain string column, not a Go enum type. Its values:

```go
//   "template"   — contributed by an installed pack (the pack still declares it;
//                  a retirement filters that declaration)
//   "custom"     — registered through the HTTP API
//   "discovered" — proposed by the extraction pipeline
//   "catalog"    — a projected ancestor: written only to make a descendant's
//                  parent chain resolve, always with projected = true
```

### Request / Response DTOs

**`CreateTypeRequest`**: `type_name`, `parent`, `json_schema`, `ui_config`,
`extraction_config`, `description`, `namespace`, `enabled`. `parent` is a pointer
so omitted is distinguishable from `""`; both read as "child of the root".

**`UpdateTypeRequest`**: the same fields, all optional (PATCH semantics).

**`SchemaRegistryEntryDTO`** — the list and single-get response shape:
`SchemaRegistryEntryDTO.parentType` (string, omitted for a root) and
`SchemaRegistryEntryDTO.projected` (bool) carry the tree state; the definition
itself is `json_schema`.

**`ProjectObjectSchemaRegistry`** — the create/update response shape (the entity):
`parentType`, `projected`, and `projectedAncestors` — the catalogue ancestors
the write materialised for the declared parent. `projectedAncestors` is a
response-only field, never a column, and is empty when the write projected
nothing.

**`ObjectTypeHistoryResponse`**: `project_id`, `type_name`, `current_version`,
and `versions[]` of `ObjectTypeVersionDTO` (each snapshot's `json_schema`,
`ui_config`, `extraction_config`, `enabled`, `description`, `namespace`,
`created_at`, an `active` flag, and `parentType` — the parent edge in force when
that version was written, not the live one). A direct child of the reserved root
reports `Thing` when its stored edge names the root, and omits the field when the
snapshot recorded no edge (a row written before the hierarchy column existed). A
re-parent is therefore explainable from the history: the version trigger copies
`parent_type` whenever it changes, so each snapshot carries the edge it was
written under (#1651).

**`RetiredType`** — the retire response: `typeName`, `archivedTypeName`,
`supersededAt`. **`RetiredTypeEntry`** — the retired-types list row: `id`,
`archivedTypeName`, `supersededAt` (the archived spelling and when the row was
retired).

**`SchemaRegistryStats`** — the stats response: total / enabled / by-source type
counts and object distribution.

---

## embeddingpolicies

### Overview

Controls which graph object types receive vector embeddings and under what conditions. Each policy is scoped to a project and an `object_type`. Policies can restrict embedding to objects that carry specific labels, exclude objects with certain statuses, and limit the size of text passed to the embedding model. The extraction pipeline checks these policies before dispatching embedding jobs.

### HTTP Routes

| Method | Path | Handler | Auth / Scope |
|--------|------|---------|--------------|
| GET | `/api/graph/embedding-policies` | `ListEmbeddingPolicies` | `graph:read` |
| GET | `/api/graph/embedding-policies/:id` | `GetEmbeddingPolicy` | `graph:read` |
| POST | `/api/graph/embedding-policies` | `CreateEmbeddingPolicy` | `graph:write` |
| PATCH | `/api/graph/embedding-policies/:id` | `UpdateEmbeddingPolicy` | `graph:write` |
| DELETE | `/api/graph/embedding-policies/:id` | `DeleteEmbeddingPolicy` | `graph:write` |

The `project_id` is extracted from the authenticated request context (not from a URL parameter) for list/create operations. Individual operations scope to the policy's own `project_id`.

### Key Entity

**`EmbeddingPolicy`** — table `kb.embedding_policies`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `project_id` | UUID | FK → project |
| `object_type` | string | matches a type in `schemaregistry` |
| `enabled` | bool | master on/off switch |
| `max_property_size` | int | max bytes of any single property sent for embedding |
| `required_labels` | text[] | object must have ALL of these labels |
| `excluded_labels` | text[] | object must have NONE of these labels |
| `relevant_paths` | text[] | JSON paths to include in the embedding text |
| `excluded_statuses` | text[] | object status values that skip embedding |
| `created_at` | time.Time | |
| `updated_at` | time.Time | |

### Request / Response DTOs

**`CreateEmbeddingPolicyRequest`**: `objectType`, `enabled`, `maxPropertySize`, `requiredLabels`, `excludedLabels`, `relevantPaths`, `excludedStatuses`

**`UpdateEmbeddingPolicyRequest`**: same fields, all optional (PATCH semantics).

**`EmbeddingPolicyResponse`**: mirrors the entity, field names in camelCase.

---

## schemas

### Overview

Schemas are versioned bundles of object type schemas, relationship type schemas, UI configs, and extraction prompts. They form a global catalog from which schemas can be assigned to projects. Once assigned, a project can activate or deactivate individual schemas. A helper endpoint (`compiled-types`) returns the merged type registry view for a project, combining all active schemas, the project's own authored registry types, and the projected ancestors that make a declared parent resolvable.

### HTTP Routes

| Method | Path | Handler | Auth |
|--------|------|---------|------|
| POST | `/api/schemas` | `CreatePack` | authenticated (admin) |
| GET | `/api/schemas/:packId` | `GetPack` | authenticated |
| PUT | `/api/schemas/:packId` | `UpdatePack` | authenticated (admin) |
| DELETE | `/api/schemas/:packId` | `DeletePack` | authenticated (admin) |
| GET | `/api/schemas/projects/:projectId` | `ListPacks` | project scope |
| GET | `/api/schemas/projects/:projectId/available` | `GetAvailablePacks` | project scope |
| GET | `/api/schemas/projects/:projectId/installed` | `GetInstalledPacks` | project scope |
| GET | `/api/schemas/projects/:projectId/compiled-types` | `GetCompiledTypes` | project scope |
| POST | `/api/schemas/projects/:projectId/assign` | `AssignPack` | project scope |
| POST | `/api/schemas/projects/:projectId/merge-preview` | `PreviewMerge` | project scope |
| PATCH | `/api/schemas/projects/:projectId/assignments/:assignmentId` | `UpdateAssignment` | project scope |
| DELETE | `/api/schemas/projects/:projectId/assignments/:assignmentId` | `DeleteAssignment` | project scope |

### Key Entities

**`GraphMemorySchema`** — table `kb.graph_schemas`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `name` | string | unique identifier name |
| `version` | string | semver string |
| `description` | string | |
| `author` | string | |
| `source` | string | e.g. `"official"`, `"community"` |
| `license` | string | SPDX license ID |
| `repository_url` | string | |
| `documentation_url` | string | |
| `object_type_schemas` | jsonb | array of `{"name","label","parent","properties","required",...}` objects; a definition may declare one `parent` supertype and a type that declares none is a child of the reserved root `Thing`. Legacy map of type name → JSON Schema is read-compatible |
| `relationship_type_schemas` | jsonb | array of `{"name","sourceType","targetType"}`; legacy map of rel type → schema is read-compatible |
| `ui_configs` | jsonb | map of type name → UI config |
| `extraction_prompts` | jsonb | map of type name → prompt config |
| `migrations` | jsonb | nullable; migration hints an upgrade may offer (`SchemaMigrationHints`) |
| `checksum` | string | md5 of canonical content (32 hex characters) |
| `project_id` | UUID | nullable; the owning project when the pack is project-scoped (NULL for a builtin/shared pack) |
| `pending_review` | bool | true for discovery output awaiting an explicit install, so a client can tell "proposed by a run" from "unassigned" |
| `draft` | bool | drafts are not visible to projects |
| `published_at` | time.Time | nullable |
| `deprecated_at` | time.Time | nullable |
| `created_at` | time.Time | |
| `updated_at` | time.Time | |

**`relationship_type_schemas`: request shape vs stored shape.** These are not
interchangeable, and the distinction is deliberate:

- **HTTP request** (`POST /api/schemas`, `PUT /api/schemas/:schemaId`): a JSON
  **array** of `{"name","sourceType","targetType"}` objects, for example
  `[{"name":"annotates","sourceType":"Note","targetType":"Note"}]`. This is the
  only form the `validateSchemaDefinitions` validator accepts; sending the map
  form returns `400` with a message that names the array shape.
- **Stored** (`kb.graph_schemas.relationship_type_schemas`): jsonb. `CreatePack`
  persists the array it was given, and the blueprint apply/seeder path
  (`blueprints.packSchemaJSON`) also writes the array form — one entry per
  `(sourceType, targetType)` pair, which is why a pack whose relationship type
  is expanded across several pairs is representable. Rows written by other
  producers (the discovery path, the MCP create-schema tool, older seeds) may
  still carry the **legacy map** of rel type → schema; readers
  (`parseRelationshipTypeSchemas`) normalise both. A map cannot hold more than
  one source/target pair for the same relationship name, so new writers must
  use the array. Do not "simplify" the request helper by sending the stored map
  shape.

**`ProjectMemorySchema`** — table `kb.project_schemas` (assignment join table)

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `project_id` | UUID | |
| `schema_id` | UUID | |
| `active` | bool | the operator toggle; an inactive assignment doesn't contribute compiled types |
| `installed_at` | time.Time | |
| `removed_at` | time.Time | nullable; retirement. A row is live only when `active = true` AND `removed_at IS NULL` — the two drift apart is what let a superseded pack keep feeding extraction (#1246) |
| `source_blueprint_id` | UUID | nullable; the blueprint that created this assignment, so unapply reverses only what it created (NULL = assigned outside any blueprint) |
| `created_at` | time.Time | |
| `updated_at` | time.Time | |

### Service Notes

- `GetCompiledTypes` merges all active schemas for a project into a single flat type map, with later-assigned schemas overriding earlier ones for the same type name. The view also carries the project's own authored registry types (`source = "custom"`, no `schema_id`, enabled, not projected) — the same set extraction offers since #1588 — so the compiled read and the extraction read agree about what a project offers. A pack declaration wins over a registry row of the same name, matched case-insensitively.
- The compiled view is the hierarchy read: each `objectTypes[]` entry carries
  `parent`, `projected`, `ancestors` (nearer first, ending at the root), and
  `resolvedProperties` / `resolvedRequired` (the child-first merge over that
  chain). `properties` / `required` stay the type's own declarations. Projected
  rows (ancestors materialised for a descendant) are appended to the view too, so
  a caller walking `parent` never leaves the response.
- `AssignPack` applies the same ancestor closure on install: the ancestors it
  materialised are reported in `projected_types` and are never one of the pack's
  declarations. Each declared type lands in exactly one outcome list —
  `installed_types` (newly written), `replaced_types` (this pack's own, replaced
  by an upgrade), `merged_types` (another owner's, merged because the request
  asked), `skipped_types` (another owner's, no merge asked, so its definition
  stands), `retired_types` (retired by the project, so the declaration is
  filtered rather than written). A dry run reports the same shape without
  writing.
- Deleting a schema that is currently assigned to any project returns a 409 Conflict.

---

## sandbox

### Overview

The largest domain. Manages **agent sandboxes** — isolated compute environments (Firecracker microVMs, E2B sandboxes, or gVisor containers) where AI agents execute code. Also manages **hosted MCP servers** — persistent containers that expose MCP tool endpoints via a stdio bridge.

Key subsystems:

| Subsystem | File | Purpose |
|-----------|------|---------|
| Orchestrator | `orchestrator.go` | create/stop/resume/snapshot sandboxes; lifecycle FSM |
| Checkout Service | `checkout.go` | git clone + branch setup inside a sandbox |
| Warm Pool | `warm_pool.go` | pre-booted container pool (cuts boot latency; repo checkout is per run) |
| Cleanup Worker | `cleanup.go` | periodic eviction of expired/idle sandboxes |
| Auto Provisioner | `auto_provisioner.go` | on-demand provisioning triggered by agent sessions |
| MCP Hosting | `mcp_hosting.go` | start/stop/restart hosted MCP server containers |
| Stdio Bridge | `stdio_bridge.go` | JSON-RPC bridge between HTTP and container stdio |
| Setup Executor | `setup_executor.go` | run setup scripts inside a sandbox after creation |
| Audit Middleware | `audit.go` | records every tool invocation for compliance |

**Warm pool scope:** the pool pre-boots containers from an image only. It does not
clone a repository, run setup commands, or carry session environment vars; callers
still run checkout/setup after `Acquire`, and the container is destroyed at teardown.
The pool cuts container boot time, not git clone time (see #1846).

### HTTP Routes — Sandbox Management

| Method | Path | Handler | Scope |
|--------|------|---------|-------|
| GET | `/api/v1/agent/sandboxes` | `ListSandboxes` | `admin:read` |
| GET | `/api/v1/agent/sandboxes/providers` | `ListProviders` | `admin:read` |
| GET | `/api/v1/agent/sandboxes/:id` | `GetSandbox` | `admin:read` |
| POST | `/api/v1/agent/sandboxes` | `CreateSandbox` | `admin:write` |
| POST | `/api/v1/agent/sandboxes/from-snapshot` | `CreateFromSnapshot` | `admin:write` |
| DELETE | `/api/v1/agent/sandboxes/:id` | `DeleteSandbox` | `admin:write` |
| POST | `/api/v1/agent/sandboxes/:id/stop` | `StopSandbox` | `admin:write` |
| POST | `/api/v1/agent/sandboxes/:id/resume` | `ResumeSandbox` | `admin:write` |
| POST | `/api/v1/agent/sandboxes/:id/attach` | `AttachSandbox` | `admin:write` |
| POST | `/api/v1/agent/sandboxes/:id/detach` | `DetachSandbox` | `admin:write` |
| POST | `/api/v1/agent/sandboxes/:id/snapshot` | `SnapshotSandbox` | `admin:write` |

### HTTP Routes — Tool Execution (all require `admin:write` + audit middleware)

| Method | Path | Handler |
|--------|------|---------|
| POST | `/api/v1/agent/sandboxes/:id/bash` | `BashTool` |
| POST | `/api/v1/agent/sandboxes/:id/read` | `ReadTool` |
| POST | `/api/v1/agent/sandboxes/:id/write` | `WriteTool` |
| POST | `/api/v1/agent/sandboxes/:id/edit` | `EditTool` |
| POST | `/api/v1/agent/sandboxes/:id/glob` | `GlobTool` |
| POST | `/api/v1/agent/sandboxes/:id/grep` | `GrepTool` |
| POST | `/api/v1/agent/sandboxes/:id/git` | `GitTool` |

### HTTP Routes — Hosted MCP Servers

| Method | Path | Handler | Scope |
|--------|------|---------|-------|
| GET | `/api/v1/mcp/hosted` | `ListHostedServers` | `admin:read` |
| GET | `/api/v1/mcp/hosted/:id` | `GetHostedServer` | `admin:read` |
| POST | `/api/v1/mcp/hosted` | `RegisterMCPServer` | `admin:write` |
| POST | `/api/v1/mcp/hosted/:id/call` | `CallMCPServer` | `admin:write` |
| POST | `/api/v1/mcp/hosted/:id/restart` | `RestartMCPServer` | `admin:write` |
| DELETE | `/api/v1/mcp/hosted/:id` | `DeleteHostedServer` | `admin:write` |

### Key Entity

**`AgentSandbox`** — table `kb.agent_sandboxes`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `agent_session_id` | UUID | nullable; owning agent session |
| `container_type` | ContainerType | `"agent_sandbox"` \| `"mcp_server"` |
| `provider` | ProviderType | `"firecracker"` \| `"e2b"` \| `"gvisor"` |
| `provider_sandbox_id` | string | provider-assigned ID |
| `repository_url` | string | git repo to check out |
| `branch` | string | git branch |
| `deployment_mode` | DeploymentMode | `"managed"` \| `"self-hosted"` |
| `lifecycle` | Lifecycle | `"ephemeral"` \| `"persistent"` |
| `status` | Status | see below |
| `created_at` | time.Time | |
| `last_used_at` | time.Time | updated on every tool call |
| `expires_at` | time.Time | nullable; used by cleanup worker |
| `resource_limits` | jsonb | CPU/memory/disk constraints |
| `snapshot_id` | string | nullable; ID of last snapshot |
| `mcp_config` | jsonb | MCP server config (for `mcp_server` type) |
| `metadata` | jsonb | free-form key-value metadata |

### Enums / Constants

```go
type ContainerType string
const (
    ContainerTypeAgentSandbox ContainerType = "agent_sandbox"
    ContainerTypeMCPServer    ContainerType = "mcp_server"
)

type ProviderType string
const (
    ProviderTypeFirecracker ProviderType = "firecracker"
    ProviderTypeE2B         ProviderType = "e2b"
    ProviderTypeGVisor      ProviderType = "gvisor"
)

type DeploymentMode string
const (
    DeploymentModeManaged    DeploymentMode = "managed"
    DeploymentModeSelfHosted DeploymentMode = "self-hosted"
)

type Lifecycle string
const (
    LifecycleEphemeral  Lifecycle = "ephemeral"
    LifecyclePersistent Lifecycle = "persistent"
)

type Status string
const (
    StatusCreating Status = "creating"
    StatusReady    Status = "ready"
    StatusStopping Status = "stopping"
    StatusStopped  Status = "stopped"
    StatusError    Status = "error"
)
```

### Tool Request / Response DTOs

**`BashRequest`**: `command` (string), `timeout` (int, ms), `workdir` (string)
**`BashResponse`**: `stdout`, `stderr`, `exitCode`, `timedOut`

**`ReadRequest`**: `filePath`, `offset` (int, line), `limit` (int, lines)
**`ReadResponse`**: `content`, `lineCount`, `truncated`

**`WriteRequest`**: `filePath`, `content`

**`EditRequest`**: `filePath`, `oldString`, `newString`, `replaceAll` (bool)
**`EditResponse`**: `replacements` (int)

**`GlobRequest`**: `pattern`, `path` (base dir)
**`GlobResponse`**: `files` ([]string)

**`GrepRequest`**: `pattern`, `path`, `include` (file glob), `maxResults`
**`GrepResponse`**: `matches` ([]`GrepMatch`); `GrepMatch`: `file`, `line`, `content`

**`GitRequest`**: `args` ([]string), `workdir`
**`GitResponse`**: `stdout`, `stderr`, `exitCode`

### MCP Hosting DTOs

**`RegisterMCPServerRequest`**: `name`, `imageRef`, `command` ([]string), `env` (map), `mcpConfig` (jsonb)
**`MCPCallRequest`**: `method`, `params` (jsonb)
**`MCPCallResponse`**: `result` (jsonb), `error` (jsonb)
**`MCPServerStatus`**: `id`, `name`, `status`, `pid`, `uptime`, `lastError`

### Audit Middleware

Every tool call (bash/read/write/edit/glob/grep/git) is wrapped by `audit.go`, which records:
- sandbox ID, agent session ID, tool name, request payload hash, response status, duration
- Written to `kb.sandbox_audit_log` asynchronously

---

## sandboximages

### Overview

Admin catalog of sandbox base images. Images are provider-specific Docker references that the sandbox orchestrator pulls when creating new sandboxes. Implements the `sandbox.ImageResolver` interface so the sandbox domain can look up an image by name without depending on this package directly.

### HTTP Routes

| Method | Path | Handler | Scope |
|--------|------|---------|-------|
| GET | `/api/admin/sandbox-images` | `ListImages` | `admin:read` |
| GET | `/api/admin/sandbox-images/:id` | `GetImage` | `admin:read` |
| POST | `/api/admin/sandbox-images` | `CreateImage` | `admin:write` |
| DELETE | `/api/admin/sandbox-images/:id` | `DeleteImage` | `admin:write` |

### Key Entity

**`SandboxImage`** — table `kb.sandbox_images`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `name` | string | human-readable name; used as resolver key |
| `type` | ImageType | `"built_in"` \| `"custom"` |
| `docker_ref` | string | full Docker image reference (registry/repo:tag) |
| `provider` | ProviderName | `"firecracker"` \| `"gvisor"` |
| `status` | ImageStatus | `"pending"` \| `"pulling"` \| `"ready"` \| `"error"` |
| `error_msg` | string | populated when `status = "error"` |
| `project_id` | UUID | nullable; null = global (available to all projects) |
| `created_at` | time.Time | |
| `updated_at` | time.Time | |

### Enums / Constants

```go
type ImageType string
const (
    ImageTypeBuiltIn ImageType = "built_in"
    ImageTypeCustom  ImageType = "custom"
)

type ImageStatus string
const (
    ImageStatusPending ImageStatus = "pending"
    ImageStatusPulling ImageStatus = "pulling"
    ImageStatusReady   ImageStatus = "ready"
    ImageStatusError   ImageStatus = "error"
)

type ProviderName string
const (
    ProviderNameFirecracker ProviderName = "firecracker"
    ProviderNameGVisor      ProviderName = "gvisor"
)
```

### `sandbox.ImageResolver` Interface

```go
type ImageResolver interface {
    ResolveImage(ctx context.Context, name string, provider ProviderName) (*SandboxImage, error)
}
```

`sandboximages.Store` satisfies this interface. The sandbox orchestrator receives it via fx dependency injection.

---

## mcp

### Overview

Core MCP (Model Context Protocol) JSON-RPC server. Exposes tools, resources, and prompts to MCP clients (Claude Desktop, Cursor, etc.). Supports two transports:

- **SSE transport** — long-lived Server-Sent Events connection (legacy MCP spec)
- **Streamable HTTP transport** — per-request HTTP with optional streaming (MCP spec 2025-11-25)

Brave Search integration provides a web-search tool when a Brave API key is configured.

> **See `apps/server/domain/mcp/README.md` for the full tools, resources, and prompts reference.**

### HTTP Routes

| Method | Path | Handler | Auth |
|--------|------|---------|------|
| GET | `/mcp/sse` | `SSEConnect` | token in query param |
| POST | `/mcp/messages` | `SSEMessage` | token in query param |
| POST | `/mcp` | `StreamableHTTP` | Bearer token |
| GET | `/mcp` | `StreamableHTTP` (GET for SSE upgrade) | Bearer token |
| DELETE | `/mcp` | `StreamableHTTP` (session close) | Bearer token |

### Key Internals

**`EventStore`** — in-memory ring buffer of SSE events per session. Used to replay missed events when a client reconnects with `Last-Event-ID`.

**`JSONRPCHandler`** — routes `method` strings to registered tool/resource/prompt handlers. Returns `{"jsonrpc":"2.0","id":...,"result":...}` or `{"jsonrpc":"2.0","id":...,"error":{...}}`.

**`BraveSearchClient`** — wraps `api.search.brave.com/res/v1/web/search`. Enabled only when `BRAVE_SEARCH_API_KEY` env var is set.

---

## mcpregistry

### Overview

Per-project registry of external MCP servers. Manages proxy connections to external servers (stdio commands, SSE endpoints, plain HTTP endpoints) and mirrors their tool catalogs into the local database so agents can discover available tools without connecting to every server on each request.

Also provides a client for the official MCP registry at `registry.modelcontextprotocol.io` — allowing admins to search and install community MCP servers directly.

### HTTP Routes — Project MCP Servers

| Method | Path | Handler | Scope |
|--------|------|---------|-------|
| GET | `/api/admin/mcp-servers` | `ListServers` | `admin:read` |
| GET | `/api/admin/mcp-servers/:id` | `GetServer` | `admin:read` |
| GET | `/api/admin/mcp-servers/:id/tools` | `ListServerTools` | `admin:read` |
| POST | `/api/admin/mcp-servers/:id/inspect` | `InspectServer` | `admin:read` |
| POST | `/api/admin/mcp-servers` | `CreateServer` | `admin:write` |
| PATCH | `/api/admin/mcp-servers/:id` | `UpdateServer` | `admin:write` |
| DELETE | `/api/admin/mcp-servers/:id` | `DeleteServer` | `admin:write` |
| PATCH | `/api/admin/mcp-servers/:id/tools/:toolId` | `UpdateTool` | `admin:write` |
| POST | `/api/admin/mcp-servers/:id/sync` | `SyncServer` | `admin:write` |

### HTTP Routes — Official MCP Registry

| Method | Path | Handler | Scope |
|--------|------|---------|-------|
| GET | `/api/admin/mcp-registry/search` | `SearchRegistry` | `admin:read` |
| GET | `/api/admin/mcp-registry/servers/:name` | `GetRegistryServer` | `admin:read` |
| POST | `/api/admin/mcp-registry/install` | `InstallFromRegistry` | `admin:write` |

### Key Entities

**`MCPServer`** — table `kb.mcp_servers`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `project_id` | UUID | scoped to a project |
| `name` | string | display name |
| `enabled` | bool | disabled servers are not proxied |
| `type` | MCPServerType | connection type |
| `command` | string | for `stdio` type: executable path |
| `args` | text[] | for `stdio` type: arguments |
| `env` | jsonb | environment variables for `stdio` |
| `url` | string | for `sse`/`http` types |
| `headers` | jsonb | HTTP headers for `sse`/`http` |
| `created_at` | time.Time | |
| `updated_at` | time.Time | |

**`MCPServerTool`** — table `kb.mcp_server_tools`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `server_id` | UUID | FK → `mcp_servers` |
| `tool_name` | string | as reported by the server |
| `description` | string | |
| `input_schema` | jsonb | JSON Schema for tool inputs |
| `enabled` | bool | disabled tools are filtered from agent context |
| `created_at` | time.Time | |

### Enums / Constants

```go
type MCPServerType string
const (
    MCPServerTypeBuiltin MCPServerType = "builtin"
    MCPServerTypeStdio   MCPServerType = "stdio"
    MCPServerTypeSSE     MCPServerType = "sse"
    MCPServerTypeHTTP    MCPServerType = "http"
)
```

### Service Notes

- **`ProxyManager`** (`proxy.go`) — maintains a pool of live `mcp-go` client connections, keyed by server ID. Connections are created lazily on first use and evicted when a server is deleted/disabled.
- **`SyncServer`** — connects to the external server, calls `tools/list`, and upserts results into `kb.mcp_server_tools`. Safe to call repeatedly (idempotent).
- **`InspectServer`** — like `SyncServer` but returns the tool list in the response without persisting. Used during initial setup to preview what a server exposes.
- **`RegistryClient`** (`registry_client.go`) — HTTP client for `registry.modelcontextprotocol.io/api/v0`. Supports `search`, `get`, and `install` flows. `InstallFromRegistry` creates a new `MCPServer` record and immediately runs a sync.
- **`mcp_tools.go`** — exposes `mcp-servers/list` and `mcp-servers/call` as MCP tools, making the registry itself available to agents running inside the MCP server.

---

## extraction

### Overview

The extraction pipeline orchestrates turning raw documents into structured knowledge graph objects. It manages multiple async job queues and exposes two separate HTTP APIs:

1. **Admin API** — CRUD on extraction jobs, bulk operations, logs.
2. **Embedding Control API** — internal endpoints to pause/resume/reconfigure the embedding worker (used by ops tooling; no authentication on these routes by design — they should be network-restricted).

### HTTP Routes — Admin API

| Method | Path | Handler | Scope |
|--------|------|---------|-------|
| GET | `/api/admin/extraction-jobs/projects/:projectId` | `ListJobs` | `admin:read` |
| GET | `/api/admin/extraction-jobs/projects/:projectId/statistics` | `GetStatistics` | `admin:read` |
| GET | `/api/admin/extraction-jobs/:jobId` | `GetJob` | `admin:read` |
| GET | `/api/admin/extraction-jobs/:jobId/logs` | `GetJobLogs` | `admin:read` |
| POST | `/api/admin/extraction-jobs` | `CreateJob` | `admin:write` |
| POST | `/api/admin/extraction-jobs/projects/:projectId/bulk-cancel` | `BulkCancelJobs` | `admin:write` |
| DELETE | `/api/admin/extraction-jobs/projects/:projectId/bulk-delete` | `BulkDeleteJobs` | `admin:write` |
| POST | `/api/admin/extraction-jobs/projects/:projectId/bulk-retry` | `BulkRetryJobs` | `admin:write` |
| PATCH | `/api/admin/extraction-jobs/:jobId` | `UpdateJob` | `admin:write` |
| DELETE | `/api/admin/extraction-jobs/:jobId` | `DeleteJob` | `admin:write` |
| POST | `/api/admin/extraction-jobs/:jobId/cancel` | `CancelJob` | `admin:write` |
| POST | `/api/admin/extraction-jobs/:jobId/retry` | `RetryJob` | `admin:write` |

### HTTP Routes — Embedding Control API

| Method | Path | Handler | Auth |
|--------|------|---------|------|
| GET | `/api/embeddings/status` | `GetEmbeddingStatus` | none (internal) |
| POST | `/api/embeddings/pause` | `PauseEmbeddings` | none (internal) |
| POST | `/api/embeddings/resume` | `ResumeEmbeddings` | none (internal) |
| PATCH | `/api/embeddings/config` | `UpdateEmbeddingConfig` | none (internal) |

> **Note:** Embedding control routes have no authentication middleware. They must be protected at the network/firewall level.

### Key Entities

**`ObjectExtractionJob`** — table `kb.object_extraction_jobs`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `project_id` | UUID | |
| `document_id` | UUID | nullable |
| `datasource_id` | UUID | nullable |
| `job_type` | JobType | |
| `trigger_type` | TriggerType | |
| `status` | internal job status | mapped to DTO status for API responses |
| `priority` | int | higher = processed first |
| `error_msg` | string | last error |
| `retry_count` | int | |
| `max_retries` | int | |
| `started_at` | time.Time | nullable |
| `completed_at` | time.Time | nullable |
| `created_at` | time.Time | |
| `updated_at` | time.Time | |

**`ExtractionJobLog`** — table `kb.extraction_job_logs`

| Field | Type | Notes |
|-------|------|-------|
| `id` | UUID | PK |
| `job_id` | UUID | FK → extraction job |
| `operation` | LogOperation | type of step |
| `message` | string | human-readable log line |
| `metadata` | jsonb | structured context (model used, token counts, etc.) |
| `created_at` | time.Time | |

Additional job tables (same pattern, different queues):
- `kb.chunk_embedding_jobs`
- `kb.graph_embedding_jobs`
- `kb.document_parsing_jobs`
- `kb.data_source_sync_jobs`

### Enums / Constants

```go
type JobType string
const (
    JobTypeFullExtraction    JobType = "full_extraction"
    JobTypeReextraction      JobType = "reextraction"
    JobTypeIncremental       JobType = "incremental"
)

type TriggerType string
const (
    TriggerTypeManual    TriggerType = "manual"
    TriggerTypeScheduled TriggerType = "scheduled"
    TriggerTypeWebhook   TriggerType = "webhook"
)

type LogOperation string
const (
    LogOperationLLMCall              LogOperation = "llm_call"
    LogOperationChunkProcessing      LogOperation = "chunk_processing"
    LogOperationObjectCreation       LogOperation = "object_creation"
    LogOperationRelationshipCreation LogOperation = "relationship_creation"
    LogOperationSuggestionCreation   LogOperation = "suggestion_creation"
    LogOperationValidation           LogOperation = "validation"
    LogOperationError                LogOperation = "error"
)
```

### Job Status Mapping (internal → API DTO)

| Internal DB status | API DTO status |
|--------------------|----------------|
| `pending` | `"queued"` |
| `processing` | `"running"` |
| `completed` | `"completed"` |
| `failed` | `"failed"` |
| `dead_letter` | `"failed"` |
| `cancelled` | `"cancelled"` |

Note: the DTO value `"requires_review"` maps back to internal `completed` with a review flag set on the job metadata.

### Statistics Response

`GET .../statistics` returns per-project counts broken down by status and job type, plus throughput metrics (jobs per hour, average duration).

---

## scheduler

### Overview

Background cron scheduler using `robfig/cron` with seconds precision. Runs maintenance tasks on a fixed schedule. No HTTP routes — entirely internal.

### Tasks

| Task | Schedule | Purpose |
|------|----------|---------|
| `RevisionCountRefreshTask` | every 15 min | Refreshes cached revision counts on graph nodes to avoid expensive COUNT queries at read time |
| `TagCleanupTask` | every 30 min | Removes orphaned tags (tags with no associated objects) |
| `CacheCleanupTask` | every 15 min | Deletes expired `kb.auth_introspection_cache` rows and prunes `kb.embedding_cache` rows older than `EMBEDDING_CACHE_RETENTION_DAYS` (default 30 days). The two deletes are independent, so one failing table does not skip the other |
| `StaleJobCleanupTask` | every 10 min | Reaps `processing`/`running` rows whose in-flight `started_at` is stale across all five swept tables (`kb.email_jobs` stamps `started_at` at dequeue) after a worker crash. Never terminal-fails `pending` jobs — those are queued, not stale. A mass reap above `STALE_JOB_MASS_REAP_THRESHOLD` (default 1000) emits the `alert=mass_stale_reap` `ERROR` log (log-based alerting) and increments the in-process `scheduler_stale_jobs_reaped_total` counter |

All tasks run with a **30-minute hard timeout** via `context.WithTimeout`. If a task exceeds this limit it is cancelled and the error is logged; the next scheduled run will attempt it again.

### fx Integration

```go
// module.go wires the scheduler into the fx lifecycle
fx.Provide(NewScheduler)
fx.Invoke(RegisterTasks)

// Scheduler starts on app OnStart and stops gracefully on OnStop
```

Tasks are registered by calling `scheduler.AddFunc(cronExpr, task.Run)`. Each task receives its dependencies via fx injection.

---

*This document was generated from source code in `apps/server/domain/`. Package conventions are documented by the code itself; for MCP tools/resources/prompts detail, see `apps/server/domain/mcp/README.md`.*
