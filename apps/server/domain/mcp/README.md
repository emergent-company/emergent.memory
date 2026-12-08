# Model Context Protocol (MCP) Server

The Memory MCP server provides AI assistants with **self-documenting, schema-aware access** to the knowledge graph via the [Model Context Protocol](https://modelcontextprotocol.io/).

## Overview

This implementation exposes three core MCP capabilities:

1. **Tools** (~50+, across multiple tool files) - Execute operations on the knowledge graph (search, create, query, manage agents, documents, providers, skills, and more)
2. **Resources** (6) - Browse schema, templates, and project metadata
3. **Prompts** (5) - Guided workflows for common tasks

## Quick Start

### HTTP Transport

```bash
# Initialize session
curl -X POST http://localhost:3002/api/mcp/rpc \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <your-api-token>" \
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "initialize",
    "params": {
      "protocolVersion": "2025-11-25",
      "capabilities": {},
      "clientInfo": {"name": "test", "version": "1.0"}
    }
  }'

# List all resources
curl -X POST http://localhost:3002/api/mcp/rpc \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <your-api-token>" \
  -d '{
    "jsonrpc": "2.0",
    "id": 2,
    "method": "resources/list"
  }'
```

### SSE Transport (project-scoped)

The SSE transport uses a two-step flow: open a persistent SSE stream, then POST messages to the returned endpoint.

```bash
# Step 1 — Open SSE stream (replace <project-id> with your project UUID)
curl -N "http://localhost:3002/api/mcp/sse/<project-id>" \
  -H "Authorization: Bearer <your-api-token>"
# Server sends: event: endpoint\ndata: /api/mcp/sse/<project-id>/message?sessionId=<id>

# Step 2 — POST JSON-RPC to the message endpoint
curl -X POST "http://localhost:3002/api/mcp/sse/<project-id>/message?sessionId=<session-id>" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <your-api-token>" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}'
# Returns: HTTP 200 with JSON-RPC response body
```

**SSE Configuration:**

- **Connection Timeout**: 10 minutes (600s)
- **Ping Interval**: 4 hours (keeps connection alive under proxy timeouts)
- **Session state**: Survives SSE reconnects — `initialize` only needs to be called once per `sessionId`
- **OpenCode compatibility**: POST responses return `200 OK` with the JSON-RPC body directly

## Authentication

All requests require a valid API token. Two header formats are accepted:

| Header | Format | Notes |
|---|---|---|
| `Authorization` | `Bearer <api-token>` | **Recommended** — standard HTTP bearer auth |
| `X-API-Key` | `<api-token>` | Also accepted for backwards compatibility |

The project is resolved automatically from the token's scope. The legacy `X-Project-ID` header is no longer required.

### OAuth discovery

Clients that cannot send an API-key header — Google's Gemini custom-app
connector, for example — can use the built-in OAuth 2.1 authorization server
(authorization code + PKCE, dynamic client registration at
`/api/oauth/register`). An unauthenticated request to a `/api/mcp` route answers
`401` with

    WWW-Authenticate: Bearer resource_metadata="https://<host>/.well-known/oauth-protected-resource/api/mcp"

and the protected-resource metadata is served both at that path-inserted URL and
at the origin (`/.well-known/oauth-protected-resource`). Two details matter to
strict clients: `resource` always equals the URL the client addressed (RFC 9728
§3.3), and `scopes_supported` lists the scopes the authorization server
understands. Registered clients are public (PKCE, no client secret), and an
OAuth-issued token is an ordinary non-expiring project API token. Its grant
records the signed-in user and the consent model the user approved; an
account-wide grant is what lets an MCP session switch projects (see below).

### Session project selection

One connector can serve every project a user belongs to. The `project` tool
carries two session actions besides the project-info reads:

| Call | Effect |
|---|---|
| `project` `{ "action": "list" }` | Lists the projects the signed-in user belongs to, marking the session's active project. |
| `project` `{ "action": "use", "project_id": "<uuid>" }` | Makes that project active for the rest of the session. |

A switch is authorized exactly like `initialize`: the project's owning
organization is resolved server-side and checked against the caller's
`kb.organization_memberships`; a non-member is refused with `-32002`. The check
runs again on every later tool call, so removing a user from an organization
also revokes an already-switched session. A denied switch leaves the previous
project in place.

Project-bound API tokens stay bound to their project. A token minted by the
built-in OAuth authorization server is a user-scoped connector credential only
when its grant was approved under account-wide consent
(`core.oauth_grants.project_scope = 'account'`): the consent flow picks the
starting project, and the session may then switch to any project the signed-in
user belongs to. Grants created before that consent model existed are
`project`-scoped and stay bound to their project until the user re-consents.

Set `MCP_REQUIRE_PROJECT_SWITCH=true` to make the transports refuse write tools
until the client has explicitly selected the project with `project`
`action=use` (or an initialize `project_id`). Reads and the two project actions
stay available, so an agent can inspect and switch before its first write. This
closes the "agent silently wrote into whatever project the session defaulted
to" failure mode; it is off by default.

Organisation membership is otherwise the whole gate, so a member can switch into
every project the organisation owns. Set `MCP_PROJECT_ALLOWLIST` to a
comma-separated list of project UUIDs to narrow the session to those projects:
`project` `action=use`, an initialize `project_id` and the per-request re-check
all refuse a project outside the list (even one the caller is an org member of,
and even a project-bound token's own project), and `project` `action=list`
advertises only the listed projects. It is empty by default, which keeps
organisation membership as the only gate; a malformed entry fails startup.

## Protocol Methods

### Core Methods

| Method           | Description              | Params                            | Returns                   |
| ---------------- | ------------------------ | --------------------------------- | ------------------------- |
| `initialize`     | Start session            | `protocolVersion`, `capabilities` | Server capabilities       |
| `tools/list`     | List available tools     | -                                 | Array of tool definitions |
| `tools/call`     | Execute a tool           | `name`, `arguments`               | Tool result               |
| `resources/list` | List available resources | -                                 | Array of resource URIs    |
| `resources/read` | Read resource content    | `uri`                             | Resource contents         |
| `prompts/list`   | List available prompts   | -                                 | Array of prompt templates |
| `prompts/get`    | Generate prompt          | `name`, `arguments`               | Formatted prompt          |

## Resources (Self-Documenting Context)

Resources provide **read-only access** to schema, templates, and project metadata.

### Global Resources (No Project Required)

#### `emergent://schema/entity-types`

**Entity Type Catalog** - All registered entity types with counts

```json
{
  "uri": "emergent://schema/entity-types",
  "mimeType": "application/json",
  "text": "{\"entity_types\": [{\"name\": \"Person\", \"count\": 142, ...}]}"
}
```

**Use When:**

- Discovering what entity types exist
- Understanding schema structure
- Finding type-specific counts

---

#### `emergent://schema/relationships`

**Relationship Type Registry** - All valid relationship types

```json
{
  "uri": "emergent://schema/relationships",
  "mimeType": "application/json",
  "text": "{\"relationship_types\": [{\"name\": \"works_for\", ...}]}"
}
```

**Use When:**

- Discovering valid relationship types
- Understanding graph connections
- Designing queries

---

#### `emergent://templates/catalog`

**Template Pack Catalog** - All available template packs

```json
{
  "uri": "emergent://templates/catalog",
  "mimeType": "application/json",
  "text": "{\"template_packs\": [{\"id\": \"...\", \"name\": \"Research Project\", ...}]}"
}
```

**Use When:**

- Browsing available templates
- Finding templates for specific domains
- Understanding template structure

---

### Project-Scoped Resources

Require `X-Project-ID` header or `project_id` in URI.

#### `emergent://project/{id}/metadata`

**Project Statistics** - Entity/relationship counts, recent activity

```json
{
  "uri": "emergent://project/uuid/metadata",
  "mimeType": "application/json",
  "text": "{\"project_id\": \"...\", \"total_entities\": 1523, \"total_relationships\": 842, ...}"
}
```

**Use When:**

- Understanding project scope
- Monitoring graph growth
- Checking recent activity

---

#### `emergent://project/{id}/recent-entities`

**Recent Entities** - Last 50 modified entities

```json
{
  "uri": "emergent://project/uuid/recent-entities",
  "mimeType": "application/json",
  "text": "{\"entities\": [{\"id\": \"...\", \"type_name\": \"Person\", \"name\": \"Jane Doe\", ...}]}"
}
```

**Use When:**

- Tracking recent changes
- Finding recently added entities
- Understanding user activity

---

#### `emergent://project/{id}/templates`

**Installed Templates** - Template packs installed in project

```json
{
  "uri": "emergent://project/uuid/templates",
  "mimeType": "application/json",
  "text": "{\"installed_packs\": [{\"pack_id\": \"...\", \"installed_at\": \"...\", ...}]}"
}
```

**Use When:**

- Checking which templates are available
- Understanding project configuration
- Finding template-based creation options

---

## MCP Apps (interactive UI)

MCP Apps (SEP-1865, extension `io.modelcontextprotocol/ui`) lets a tool return
interactive HTML that the host renders in a sandboxed iframe. Claude (web and
desktop), ChatGPT, VS Code Copilot, Goose and other hosts support it; every other
client keeps getting the plain text result.

Negotiation happens on every transport that serves this server — the Streamable
HTTP endpoint `/api/mcp` (the connector URL every client is handed), the SSE
endpoint and the legacy RPC endpoint — so the answer does not depend on which
handler replied.

The server participates only when the host asks:

1. `initialize` — if the client advertises the extension with
   `mimeTypes: ["text/html;profile=mcp-app"]`, the session is marked UI-capable
   and the server advertises the same extension back.
2. `tools/list` — the `entity` tool then carries
   `_meta.ui.resourceUri: "ui://memory/entity-card"`. No other tool does, and no
   tool carries it for a host that did not negotiate.
3. `resources/read ui://memory/entity-card` — returns the single-file app as
   `text/html;profile=mcp-app` with `_meta.ui.csp`, plus `_meta.ui.domain` when the
   host is Claude.

The app renders the entities from the `entity` tool result (`action=query`): name,
type, key, up to four scalar properties, a **Relationships** button that calls
`entity` back with `action=edges`, and **Open in Memory**, which asks the host to
open the object page. It types no colour or font stack of its own: it reads the
host's `hostContext.styles.variables` (`--color-text-primary`,
`--color-border-secondary`, `--font-sans`, …) and falls back to CSS system colours,
so the card matches whatever host renders it and stays out of the brand-token
rule's way. Spacing is its own — hosts publish no spacing scale.

Deployment requirements:

- `MCP_PUBLIC_URL` must be the externally reachable API origin. For Claude the
  sandbox origin is `first-32-hex(sha256(<MCP_PUBLIC_URL>/api/mcp)) +
  ".claudemcpcontent.com"`, and the hash covers the exact connector URL Claude is
  configured with (a trailing slash changes it). The whole `_meta.ui.domain` field
  is Claude-specific and host-specific by spec, so it is emitted only when the
  negotiated client name contains `claude`; every other host gets the same bundle
  with no domain and falls back to its own sandbox origin. When
  `MCP_PUBLIC_URL` is unset the field is omitted and Claude uses a
  per-conversation origin — the app still renders, it just does not get a stable
  one.
- `WEB_UI_URL` (falling back to the app URL) is injected into the bundle so
  **Open in Memory** links are absolute.
- The bundle imports the pinned MCP Apps client SDK from `unpkg.com`, which is
  the only external origin declared in the resource CSP (`resourceDomains`; the
  app makes no `fetch`/XHR calls, so `connectDomains` is empty). Self-hosting the
  SDK means changing `appsUIAppSDKURL` and `appsUIAppSDKOrigin` together.

The agent-owned endpoint (`/api/mcp/agents/...`) is not a UI surface: it serves a
fixed five-tool catalog with no `entity` tool and no resources, so it neither
negotiates the extension nor advertises it.

Tests: `mcpapps_test.go` — including the streamable `/api/mcp` endpoint end to
end (negotiate, tool metadata, resource read) plus the Claude domain vector,
per-host domain gating and tool annotations.

The render itself is covered too, as far as a host-free rig can go:
`mcpapps_fixture_test.go` regenerates the exact served document into
`apps/web-ui/tests/e2e/specs/js/fixtures/mcp-entity-card.html` (and fails when
the committed copy drifts), and the hermetic Playwright spec
`mcp-entity-card.spec.ts` loads it in Chromium with the pinned SDK import stubbed
to a recording host. That executes the card, its escaping, the Relationships
round-trip (`entity` `action=edges`) and the Open in Memory link:

```sh
go test ./domain/mcp -run TestMCPAppsEntityCardFixtureRatchet
cd ../../web-ui/tests/e2e && npx playwright test --config=js-dom.config.ts mcp-entity-card.spec.ts
```

What a host-free rig cannot prove is the host side: Claude's sandbox origin
(`_meta.ui.domain`), CSP enforcement, and how the host serves its palette. Those
remain a manual check against a real host (issue #1869).

## Prompts (Guided Workflows)

Prompts generate **formatted guidance** for common tasks. Each prompt accepts arguments and returns a structured message.

### Available Prompts

#### `explore_entity_type`

**Browse Specific Entity Type** - Paginated exploration with filtering

**Arguments:**

- `entity_type` (required) - Type name to explore (e.g., "Person", "Organization")
- `limit` (optional, default: 50) - Results per page
- `offset` (optional, default: 0) - Pagination offset

**Example:**

```json
{
  "method": "prompts/get",
  "params": {
    "name": "explore_entity_type",
    "arguments": {
      "entity_type": "Decision",
      "limit": 20
    }
  }
}
```

**Returns:**

- Guidance on exploring entities
- Tool call: `search_entities` with pre-filled parameters
- Example usage patterns

---

#### `create_from_template`

**Template-Based Entity Creation** - Step-by-step creation workflow

**Arguments:**

- `template_pack_id` (required) - UUID of template pack
- `entity_type` (optional) - Specific entity type from pack

**Example:**

```json
{
  "method": "prompts/get",
  "params": {
    "name": "create_from_template",
    "arguments": {
      "template_pack_id": "pack-uuid",
      "entity_type": "ResearchQuestion"
    }
  }
}
```

**Returns:**

- Template selection guidance
- Required fields explanation
- Tool call: `create_entity` with template structure

---

#### `analyze_relationships`

**Relationship Discovery** - Find connections between entities

**Arguments:**

- `entity_id` (optional) - Starting entity UUID
- `depth` (optional, default: 1) - Traversal depth (1-3)
- `relationship_type` (optional) - Filter by relationship type

**Example:**

```json
{
  "method": "prompts/get",
  "params": {
    "name": "analyze_relationships",
    "arguments": {
      "entity_id": "entity-uuid",
      "depth": 2,
      "relationship_type": "collaborates_with"
    }
  }
}
```

**Returns:**

- Relationship exploration strategy
- Tool calls: `get_relationships`, `traverse_graph`
- Visualization suggestions

---

#### `setup_research_project`

**Complete Research Project Setup** - Multi-step project initialization

**Arguments:**

- `research_domain` (required) - Domain/field of research
- `include_templates` (optional, default: true) - Install domain templates

**Example:**

```json
{
  "method": "prompts/get",
  "params": {
    "name": "setup_research_project",
    "arguments": {
      "research_domain": "machine learning",
      "include_templates": true
    }
  }
}
```

**Returns:**

- Step-by-step setup guide
- Entity type recommendations
- Template pack suggestions
- Tool calls: `create_entity_type`, `install_template_pack`

---

#### `find_related_entities`

**Graph Traversal** - Discover connected entities

**Arguments:**

- `starting_entity_name` (required) - Name to search for
- `relationship_types` (optional) - Filter by specific relationship types
- `max_depth` (optional, default: 2) - Maximum traversal depth

**Example:**

```json
{
  "method": "prompts/get",
  "params": {
    "name": "find_related_entities",
    "arguments": {
      "starting_entity_name": "John Doe",
      "relationship_types": ["works_for", "manages"],
      "max_depth": 3
    }
  }
}
```

**Returns:**

- Search strategy
- Traversal guidance
- Tool calls: `search_entities`, `get_relationships`, `traverse_graph`

---

## Tools (Operations)

The project catalog is **consolidated**: one tool per resource and permission pair, with an
`action` argument selecting the operation. Consolidation follows the required scope, so a
read path never shares a tool with a write path (`schema` vs `schema-write`); the `-write`
suffix mirrors the scope name.

Every per-verb tool name from before the merge stays **callable as a deprecated alias**
(`entity-search`, `search-hybrid`, `schema-migration-preview`, ...). The alias table is
`toolAliases` in [`consolidated_catalog.go`](./consolidated_catalog.go): a legacy call is
canonicalised before authority is resolved, so it keeps its scope, its share-instance
allowlist entry and its saved agent-definition reference. Legacy names are no longer
advertised by `tools/list` — new clients should use the consolidated name plus `action`.

The **in-process agent catalog** (`GetInternalToolDefinitions`) intentionally keeps the
per-verb names, because agent tool whitelists, `bannedTools` and the per-project builtin
tool enable flags are keyed on them; consolidation there would coarsen those controls.

### Result Format

Structured tool results (entity/relationship writes, search, query, remember, forget) return a uniform JSON envelope so clients can classify success/failure without per-tool heuristics:

```json
{
  "ok": true,
  "data": { "...tool-specific fields...": "..." },
  "meta": { "created": 2, "failed": 0, "total": 2 }
}
```

Contract:

- `ok` (bool) — `true` on success, `false` when the operation failed. For batch tools, `false` when any item failed (partial failure is still `ok: false`).
- `error` (string) — present and non-empty only when `ok` is `false`.
- `data` — tool-specific payload; pre-existing field names are preserved here (`results`, `entities`, `data`, `pagination`, `run_id`, ...).
- `meta` — numeric counts and non-payload metadata (`created`, `failed`, `total`, `similar`, ...); omitted when empty.
- `message` (when present) is a human summary only — never a status signal. Determine status from `ok`/`error` alone.
- Status fields are booleans (`ok`); numeric counts never use the name `success`. Per-item results in `data.results` carry their own boolean `ok`.

`remember`/`forget` return structured JSON with `data.run_id` on both sync and async modes, so clients can call `remember-status` with the returned `run_id` without parsing prose.

### Quick Reference by Category

> Operator (platform-admin) tools are **not** in this table — they are served only on the dedicated `/api/mcp/admin` endpoint; see [Operator MCP Surface](#operator-mcp-surface-apimcpadmin).

Consolidated tools (`action` selects the operation):

| Tool | Scope | Actions |
|---|---|---|
| `project` | `graph:read` | `get`, `briefing` |
| `entity` | `graph:read` | `query`, `search`, `history`, `edges`, `traverse`, `tags` |
| `entity-write` | `graph:write` | `create`, `update`, `delete`, `restore` |
| `relationship-write` | `graph:write` | `create`, `update`, `delete` |
| `schema-types` | `graph:read` | `version`, `compiled`, `types` |
| `schema` | `schema:read` | `owned`, `available`, `installed`, `packs`, `get`, `history`, `icons`, `classify-document`, `pack-claims` |
| `schema-write` | `schema:write` | `assign`, `update-assignment`, `uninstall`, `create`, `delete`, `finalize-discovery`, `queue-reextraction` |
| `schema-migrate` | `schema:migrate` | `preview`, `execute`, `rollback`, `commit`, `status`, `archives`, `archive-get` |
| `blueprint` | `schema:read` | `list`, `get`, `versions`, `applied`, `apply-preview`, `updates-status`, `import-preview`, `model-overrides` |
| `blueprint-write` | `schema:write` | `create`, `update`, `publish`, `new-version`, `apply`, `unapply` |
| `branch` | `graph:read` | `list`, `get`, `readiness` |
| `branch-write` | `graph:write` | `create`, `update`, `fork`, `merge`, `delete` |
| `search` | `search` | `hybrid`, `semantic`, `similar` |
| `document` | `documents:read` | `list`, `get` |
| `document-write` | `documents:write` | `upload`, `delete` |
| `skill` | `skills:read` | `list`, `get` |
| `skill-write` | `skills:write` | `create`, `update`, `patch`, `delete` |
| `agent-def` | `agents:read` | `list`, `get`, `available` |
| `agent-def-write` | `agents:write` | `create`, `update`, `delete` |
| `agent` | `agents:read` | `list`, `get` |
| `agent-write` | `agents:write` | `create`, `update`, `delete`, `trigger` |
| `agent-run` | `agents:read` | `list`, `get`, `messages`, `tool-calls`, `status` |
| `agent-question` | `agents:read` | `list` (`run_id` scopes to one run; omit it for the whole project) |
| `agent-hook-write` | `agents:write` | `create`, `delete` |
| `adk-session` | `agents:read` | `list`, `get` |
| `session-todo` | *(session-owned, no scope)* | `list`, `update` |
| `project-write` | `projects:write` | `update`, `create` |
| `token` | `projects:write` | `list`, `get` |
| `token-write` | `projects:write` | `create`, `revoke` |

That is 29 consolidated tools: the catalog goes from 147 per-verb definitions to
69 advertised tools (29 consolidated + 40 that had no sibling). Of those 69, a
project token sees 46; 12 are superadmin-only and 11 are agent-only, and both
sets keep their per-verb names on the surface that serves them. A project's
endpoint also serves its relay tools, which are appended per project.

Tools that had no sibling keep their name: `relationship-list`,
`entity-bulk-update`, `entity-merge`, `session-get-messages`, `remember`, `forget`, `remember-status`,
`search-knowledge`, `journal-list`, `journal-add-note`, `feedback-submit`, `agent-hook-list`,
`agent-question-respond`, `web-search-brave`, `web-fetch`, `web-search-reddit`,
the `embedding-*`, `provider-*` and `trace-*` operator tools (their surface is
the admin endpoint, which stays per-verb) and the `mcp-*` registry tools.

Authority is the strictest of the folded tools: a family that folds an
operator-only or agent-only tool stays operator-only / agent-only, and a family
that folds a tool with a raised in-process bar (token minting, project creation)
keeps that bar for the whole family.

`action` is the only discriminator. `view` and `strategy` are **not** synonyms —
legacy tools carry them as ordinary parameters, so reading them as an action
would misroute a legacy call.

A family is never named after one of its own handlers. `remember` and `forget`
would otherwise be one family called `remember`, and a share allowlist entry
`["remember"]` could then mean either the pre-merge ingest tool or the whole
family — including the soft-delete. They stay two standalone tools, so
`remember {message}` keeps its exact old call shape and `forget` stays separately
grantable. A shape test enforces the rule for future merges.

### Share instances and the consolidated catalog

A share-instance allowlist may name either spelling. A **consolidated** name
(`entity`) grants the whole family; a **per-verb** name (`entity-search`) grants
exactly that action, so a share saved before the merge keeps its granularity and
`entity` + `action=query` is still refused. A share that grants part of a family
advertises that family with its `action` enum narrowed to the granted actions,
so `tools/list` never offers a call the allowlist would refuse.

Share presets keep the names they declare (`classify-document`, not `schema`)
for the same reason: canonicalising a one-action preset entry would widen it to
the whole family and add the family's scope to the share.

---

### Operator MCP Surface (`/api/mcp/admin`)

Platform administration tools are served on a **dedicated endpoint** — `GET|POST|DELETE /api/mcp/admin` — gated by `RequireAuth()` + `RequireSuperadminFull()` (an active `superadmin_full` grant in `core.superadmins`; a `superadmin_readonly` grant, `admin`/`admin:all` token, or `org_admin` does **not** satisfy it). The endpoint speaks the same MCP protocol/transport as `/api/mcp`, resolves no project context, and requires no project membership.

Operator tools are **no longer reachable on `/api/mcp`**: the project endpoint always excludes them from `tools/list` and refuses calls to them (method-not-found), regardless of the caller's superadmin status.

**Operator tool catalog** (38 tools; all `SuperadminOnly`):

- **Reads** (16): `superadmin-get`, `user-list`, `user-get`, `org-list`, `org-get`, `project-list`, `project-record-get`, `project-member-list`, `email-job-list`, `email-job-get`, `embedding-job-list`, `embedding-job-stats`, `extraction-job-list`, `extraction-job-stats`, `document-parsing-job-list`, `document-parsing-job-stats`.
- **Mutations** (14): `user-delete`, `org-delete`, `project-delete`, `superadmin-grant`, `project-member-create`, `project-member-delete`, `service-token-create`, `embedding-job-delete`, `embedding-job-cleanup`, `embedding-job-reset`, `extraction-job-delete`, `extraction-job-cancel`, `document-parsing-job-delete`, `document-parsing-job-retry`.
- **Pre-existing operator tools** (8): `embedding-status`, `embedding-pause`, `embedding-resume`, `embedding-config-update`, `provider-test`, `provider-usage-get`, `trace-list`, `trace-get`.

Every **mutation** requires an explicit `confirm=true` argument — this includes the pre-existing mutators `embedding-pause`, `embedding-resume`, and `embedding-config-update`. With `confirm` absent or false the tool performs **no side effect** and returns a structured dry-run (`dry_run`, `action`, `targets`, `message`) naming the intended action and its target identifiers.

See [`OPERATOR_MCP.md`](./OPERATOR_MCP.md) for the full runbook (authentication, connecting a client, the confirm/dry-run protocol, and the audit trail).

---

### Remember Status Tracking

**`remember-status`** - Check what an async `remember`/`forget` run actually did

`remember` and `forget` support `mode=async`, returning a `run_id` immediately while the graph mutation runs in the background. Use `remember-status` with that `run_id` to poll for completion and get a summary of the graph impact.

```json
{
  "name": "remember-status",
  "arguments": {
    "run_id": "uuid-here"
  }
}
```

Response fields: `run_id`, `status` (`running`/`completed`/`failed`), `objects_created`, `objects_updated`, `relationships_created`, `created_object_ids`, `created_relationship_ids`, `discovered_types`, `stale_jobs`, `summary`, and `error` (when failed). While the run is still in progress, counts are marked partial via a `partial: true` flag. `stale_jobs` counts queued extraction jobs terminal-failed by the stale-job sweep (error text equal to `jobs.StaleJobMessage`) — these are historical cleanup reaps, not current failures, so they are excluded from the `error`/failure list and never force `status: "failed"`; the count is always present (`0` when none) so the reap stays visible. When the run created objects, embedding readiness is also reported: `embeddings_pending`, `embeddings_failed`, `embeddings_stale`, and `embeddings_ready` (true when nothing is still processing) — embedding status does not affect the overall `status`, and stale-swept embedding jobs are counted in `embeddings_stale` rather than `embeddings_failed`. Aggregation is derived from the run's recorded `entity-create`/`entity-update`/`entity-relationship-create` tool calls, plus any `queue-reextraction` extraction jobs and their created objects' embedding jobs.

---

### New Tools (Added 2025-02-10)

#### Advanced Search \u0026 Discovery

**`search-hybrid`** - Most powerful search option

```json
{
  "name": "search-hybrid",
  "arguments": {
    "query": "architecture decisions",
    "types": ["Decision"],
    "limit": 20
  }
}
```

Combines full-text search, semantic similarity, and graph context for best results.

**`search-semantic`** - Find conceptually similar entities

```json
{
  "name": "search-semantic",
  "arguments": {
    "query": "strategic planning and resource allocation",
    "limit": 10
  }
}
```

Uses vector embeddings to find entities with similar meaning, even with different wording.

**`search-similar`** - Find entities similar to a given entity

```json
{
  "name": "search-similar",
  "arguments": {
    "entity_id": "uuid-here",
    "types": ["Document"],
    "limit": 10
  }
}
```

Discovers similar entities based on semantic similarity to a reference entity. Requires the entity to have an embedding (generated automatically when an LLM provider is configured). Returns an empty list if the entity has no embedding yet.

---

#### Graph Traversal

**`graph-traverse`** - Multi-hop graph exploration

```json
{
  "name": "graph-traverse",
  "arguments": {
    "start_entity_id": "uuid-here",
    "max_depth": 3,
    "direction": "both",
    "relationship_types": ["influences", "depends_on"]
  }
}
```

Explore deep connections beyond immediate neighbors (up to 5 hops).

---

#### Relationship Management (Complete CRUD)

**`relationship-list`** - Query relationships

```json
{
  "name": "relationship-list",
  "arguments": {
    "type": "works_at",
    "limit": 50
  }
}
```

**`relationship-update`** - Modify existing relationships

```json
{
  "name": "relationship-update",
  "arguments": {
    "relationship_id": "uuid-here",
    "properties": { "role": "Senior Engineer" },
    "weight": 0.9,
    "branch": "plan/my-feature"
  }
}
```

**`relationship-delete`** - Remove relationships

```json
{
  "name": "relationship-delete",
  "arguments": {
    "relationship_id": "uuid-here",
    "branch": "plan/my-feature"
  }
}
```

Both accept an optional `branch` (name or UUID) and write to that branch's
version chain instead of the main graph — the same semantics as
`entity-create`/`entity-update`. Omitting `branch` targets main.

---

#### Entity Lifecycle

**`entity-restore`** - Undo entity deletion

```json
{
  "name": "entity-restore",
  "arguments": {
    "entity_id": "uuid-here",
    "branch": "plan/my-feature"
  }
}
```

`entity-delete` and `entity-restore` also accept an optional `branch`. A
branch delete creates a branch-local tombstone that leaves the main object
live; a branch restore clears the branch tombstone. Omitting `branch` targets
main. A branch tombstone created by `entity-delete` is an ordinary object
version, so merging the branch applies the delete to main.

---

#### Batch Operations (High Performance)

**`entity-create`** (batch) - Create up to 100 entities in one request (100x faster!)

`name` is **required**: it is the entity's display name — the title the app's
object list and `entity action:"query"` render. It is a column and the **only**
source of the title: `properties.name` and `properties.title` are ordinary
properties and are never read as one. A spec without `name` is rejected instead
of being created nameless and displayed as `type · #ref`.

`key` is an **internal dedup identity**, not a human-facing field. On a batch
item it is optional and makes an import re-run update the same entity in place;
on the flat single-entity form (the human create surface) a caller-supplied key
is rejected and the server assigns the identity.

```json
{
  "name": "entity-create",
  "arguments": {
    "entities": [
      {
        "type": "Person",
        "key": "person-alice",
        "name": "Alice Chen",
        "properties": { "name": "Alice" },
        "labels": ["employee"]
      },
      {
        "type": "Person",
        "name": "Bob",
        "properties": { "name": "Bob" },
        "labels": ["contractor"]
      }
    ]
  }
}
```

**`relationship-create`** (batch) - Create up to 100 relationships in one request

```json
{
  "name": "relationship-create",
  "arguments": {
    "relationships": [
      {
        "type": "works_with",
        "source_id": "uuid-1",
        "target_id": "uuid-2"
      },
      {
        "type": "reports_to",
        "source_id": "uuid-2",
        "target_id": "uuid-3",
        "weight": 1.0
      }
    ]
  }
}
```

An optional `branch` (name or UUID) creates the relationships on that branch;
both endpoints must resolve on the same branch, as with inline relationships on
`entity-create`.

**`entity-update`** (batch) - Update up to 100 entities in one request

Pass `updates` instead of `entity_id`. Each item is
`{entity_id, name, properties, labels, status, branch_id?}`. Items are independent: a
bad item does not fail the batch, and the result carries one entry per item
(`{index, entity_id, ok, error?}`) plus `meta.succeeded/failed/total`, so a
retry targets only the failed indexes. Properties are merged per item, so
re-running a successful item is safe.

`name` renames the entity (the display column, same as `entity-create`) and, like
the other fields, is per item — so renaming a batch of objects is one call. The
result reports the name column, so a caller can verify the rename from the write
itself.

```json
{
  "name": "entity-update",
  "arguments": {
    "updates": [
      { "entity_id": "person-alice", "properties": { "team": "platform" } },
      { "entity_id": "person-bob", "status": "archived", "labels": ["former"] }
    ]
  }
}
```

**`entity-delete`** (batch) - Soft-delete up to 100 entities in one request

Pass `entity_ids` (UUIDs or keys) instead of `entity_id`; one optional `reason`
applies to every item. The per-item result is the same shape as
`entity-update`, so a retry targets only the failed indexes. This stays a soft
delete — deleted entities can be restored. Deleting an already-deleted id is an
idempotent no-op success (never a second tombstone), so replaying a whole batch
after a timeout is safe.

**`relationship-delete`** (batch) - Soft-delete up to 100 relationships

Pass `relationship_ids` (UUIDs) instead of `relationship_id`, with one optional
`reason` for all of them. Same per-item result and retry semantics; deleting an
already-deleted relationship is an idempotent success, so a whole-batch retry is
safe.

**`entity-bulk-update`** - Apply one action to every entity matching a filter

Mirrors the CLI's `graph objects bulk-update`. Takes `filter` (at least one of
`types`, `property_filters`, `labels`, `created_after`, `namespace`), an
optional `action`, `limit` and `dry_run`, and returns `{matched, affected}`.
`property_filters` is an array of `{path, op, value}` with `op` one of `eq`,
`neq`, `gt`, `gte`, `lt`, `lte`, `contains`, `exists`, `in`; the filter is
decoded strictly, so an unknown key, an empty `path`, an unknown `op`, or
`op=in` without an array value is rejected rather than silently ignored.

```json
{
  "name": "entity-bulk-update",
  "arguments": {
    "filter": { "types": ["Message"], "property_filters": [
      { "path": "days_since_access", "op": "gt", "value": 365 }
    ]},
    "action": "soft_delete",
    "dry_run": true
  }
}
```

The default action is `soft_delete`. `hard_delete` permanently removes rows and
requires a non-empty `filter.types` plus `confirm: true`; it is never inferred.
A namespaced caller is always scoped to its own namespace, and an agent run's
branch scope bounds the rows it can change (a main-only run cannot reach
branch-local rows). `dry_run` reports how many rows match (`matched`) without
changing anything, so `affected` is 0. Unlike the per-id batches this is one
project-scoped statement, not per item, and `limit` caps how many rows are
affected (default 1000, max 100000) — re-run while `matched > affected` to
continue.

Note on trust boundaries: this tool is **not** in the share-link deny set by
accident — it is denied to share runs, requires the `graph:write` scope, and
enforces the agent's per-type write rules. Agents that may not delete a type
cannot soft-delete or hard-delete it through a filter.

**`entity-merge`** - Drain the duplicate-object queue: discover, inspect, judge, absorb

Duplicate objects survive the whole pipeline when one real-world thing is typed
differently by different documents: write-time identity resolution only matches
`(project_id, type, name)`, and branch merge only probes the source object's own
type, so a cross-type duplicate is never looked at again. This tool is the pass
that closes it, in six actions.

`discover` materialises candidate pairs for the project into
`kb.consolidation_pairs` — deterministic SQL, no model, idempotent. Two exact
bands: `exact_same_type` (same normalised name and type under different keys: the
write key was bypassed) and `exact_cross_type` (same name, different types: the
fragmentation band). `max_pairs` caps one run (default 5000). Discovery also
retires pairs whose endpoint is no longer a live head as `stale`.

`similar: true` additionally emits band 3 (`similar_same_type`): near-duplicate
names that do not normalise to the same string — `Ignis` vs `Ignis Burner`,
`Plant 7` vs `Plant 07`, a typo, a legal suffix — within one type. It is
same-type only (a cross-type near-match is almost always two real things) and
opt-in because it costs one vector index probe per anchor: the query walks
`similar_max_anchors` embedded heads (default 2000) per run in canonical-id
order from a per-project watermark, so successive runs cover the corpus rather
than re-reading its head, and keeps each head's `k` nearest same-type
neighbours (default 5) that pass a lexical prefilter (trigram or substring
containment) and a cosine-similarity floor (default 0.86). The pair
carries `similarity`, so the decider sees the evidence. `max_pairs` is spent
exact-bands-first; band 3 can never crowd an exact duplicate out of a run. The
scheduler's hourly discovery reads the same switch per project from
`pipeline_policy.consolidation.similar_enabled` (with `similar_threshold`,
`similar_neighbors`, `similar_max_anchors` overrides); it is off by default
because the cost gate is a measurement on the production corpus.

`queue` reads the work queue, oldest first, with an optional `band` filter and
`limit`/`cursor` paging; each row carries both sides (id, type, name, version,
live relationship degree) so a decider does not need a second read.
`band=similar_same_type` instead orders by descending `similarity`, so the
strongest near-duplicate candidates come first.

`preview` computes the merge plan without writing: which properties are filled,
which conflict, which edges are repointed/collapsed/dropped, and any warning
(type change, owner decision). `merge` applies it, and requires `confirm: true`.

A pair is addressed by `pair_id` with `keep` naming the survivor — `"a"` (the
default) or `"b"` — or by explicit `target`/`source` (canonical id, entity id or
key). `strategy` is `enrich` (default: fill the survivor's empty properties, the
survivor wins conflicts), `overwrite` (the absorbed side wins conflicts) or
`keep_richer` (on a conflict keep the longer/more populated value).
`keep_type` picks which side's type the survivor takes; it must be one of the
two and cannot invent a third.

The absorb is one transaction: the survivor's new HEAD version, the absorbed
object's tombstone (stamped `merged_to_canonical_id`), every repointed
relationship and the queue rows it settles all land or none do. An edge the two
objects shared collapses to one, an edge that becomes a self-loop is dropped,
provenance (`_sources`) is unioned regardless of strategy, and a plan the caller
previewed against an older version is refused (`409 merge_plan_stale`) instead of
applied to data it never saw.

`distinct` is the negative verdict, and it is part of the queue's value: the
pair leaves the queue and stays out while both heads are unchanged, reopening
only when one of them gains a version — new evidence, which is the only thing
that can change the answer. `defer` parks a pair that needs evidence the decider
does not have yet, on the same reopen rule. `merged` is terminal: absorbing one
object retires every other pair naming it as `stale`, and a later write that
matches the absorbed identity is refused (`409 object_merged`, naming the
survivor) rather than resurrecting the duplicate. The explicit restore endpoint
refuses a merge tombstone the same way, so a merge cannot be undone by restoring
the absorbed row; unmerging is not an operation this tool offers.

A merge is destructive, so the tool is in the share-link deny set and requires
`graph:write`. `remember-status` counts a completed merge as one object updated
(the survivor version) and one deleted (the absorbed tombstone).

---

#### Metadata \u0026 Discovery

**`tag-list`** - Get all unique tags used in project

```json
{
  "name": "tag-list"
}
```

---

### Legacy Tools (Existing)

See the Quick Reference table above for the advertised tool names. The legacy `verb_noun`
snake_case names (e.g., `query_entities`, `create_entity`, `assign_template_pack`) are no
longer used, and the per-verb `area[-noun]-action` names this catalog replaced
(`entity-search`, `search-hybrid`, `graph-branch-merge`, ...) remain callable as deprecated
aliases. `action` on the consolidated tool is the supported spelling; the alias table lives
in [`consolidated_catalog.go`](./consolidated_catalog.go).

## Error Handling

All methods return standard JSON-RPC 2.0 error responses:

```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "error": {
    "code": -32603,
    "message": "Entity not found",
    "data": {
      "entity_id": "...",
      "project_id": "..."
    }
  }
}
```

**Common Error Codes:**

- `-32700` - Parse error (invalid JSON)
- `-32600` - Invalid request (missing params)
- `-32601` - Method not found
- `-32603` - Internal error (database, validation)

## Performance \u0026 Limits

### Resource Limits

- **Recent Entities**: Maximum 50 items
- **Entity Search**: Default 50, max 100 per page
- **Traversal Depth**: Maximum 5 levels (recommended: 1-3)

### Timeout Configuration

- **HTTP Request**: 30 seconds
- **SSE Connection**: 10 minutes (600s)
- **SSE Ping Interval**: 4 minutes (240s)

### Caching

- Schema metadata cached for 5 minutes
- Template catalogs cached for 10 minutes
- Project metadata refreshed on-demand

## Best Practices

### 1. Start with Resources

Before calling tools, browse resources to understand:

- Available entity types (`emergent://schema/entity-types`)
- Valid relationships (`emergent://schema/relationships`)
- Project context (`emergent://project/{id}/metadata`)

### 2. Use Prompts for Guidance

Instead of manually constructing tool calls:

1. Call `prompts/get` with task-appropriate prompt
2. Review returned guidance
3. Execute suggested tool calls

### 3. Handle Errors Gracefully

- Check resource existence before operations
- Validate entity types against schema
- Use search before create to avoid duplicates

### 4. Optimize Traversals

- Start with depth=1, increase if needed
- Filter by relationship type when possible
- Use recent entities for quick discovery

## Integration Examples

### OpenCode

Add to `opencode.json` in your project directory:

```json
{
  "mcp": {
    "memory": {
      "type": "remote",
      "url": "https://api.example.com/api/mcp/sse/<project-id>",
      "headers": {"Authorization": "Bearer <your-api-token>"},
      "oauth": false,
      "enabled": true,
      "timeout": 60000
    }
  }
}
```

Replace `<project-id>` with your project UUID and `<your-api-token>` with a project-scoped API token.

Verify the connection:
```bash
opencode mcp list
# Should show "memory" as connected with tool count
```

### Python Client

```python
import requests

class EmergentMCP:
    def __init__(self, base_url, api_key):
        self.base_url = base_url
        self.headers = {
            "Content-Type": "application/json",
            "Authorization": f"Bearer {api_key}",
        }

    def call_method(self, method, params=None):
        payload = {
            "jsonrpc": "2.0",
            "id": 1,
            "method": method,
            "params": params or {}
        }
        resp = requests.post(
            f"{self.base_url}/api/mcp/rpc",
            json=payload,
            headers=self.headers
        )
        return resp.json()["result"]

    # Resources
    def list_resources(self):
        return self.call_method("resources/list")

    def read_resource(self, uri):
        return self.call_method("resources/read", {"uri": uri})

    # Prompts
    def get_prompt(self, name, arguments):
        return self.call_method("prompts/get", {
            "name": name,
            "arguments": arguments
        })

    # Tools
    def search_entities(self, query, type_filter=None):
        return self.call_method("tools/call", {
            "name": "entity-search",
            "arguments": {
                "query": query,
                "type_filter": type_filter
            }
        })

# Usage
client = EmergentMCP(
    base_url="http://localhost:3002",
    api_key="your-api-token"
)

# Browse schema
resources = client.list_resources()
entity_types = client.read_resource("emergent://schema/entity-types")

# Get guidance
prompt = client.get_prompt("explore_entity_type", {"entity_type": "Person"})

# Execute operation
results = client.search_entities("John Doe", type_filter=["Person"])
```

### TypeScript Client

```typescript
interface MCPClient {
  callMethod<T>(method: string, params?: any): Promise<T>;
}

class EmergentMCP implements MCPClient {
  constructor(
    private baseURL: string,
    private apiKey: string
  ) {}

  async callMethod<T>(method: string, params?: any): Promise<T> {
    const response = await fetch(`${this.baseURL}/api/mcp/rpc`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'Authorization': `Bearer ${this.apiKey}`,
      },
      body: JSON.stringify({
        jsonrpc: '2.0',
        id: 1,
        method,
        params: params || {},
      }),
    });
    const data = await response.json();
    if (data.error) throw new Error(data.error.message);
    return data.result;
  }

  // Resources
  listResources() {
    return this.callMethod('resources/list');
  }

  readResource(uri: string) {
    return this.callMethod('resources/read', { uri });
  }

  // Prompts
  getPrompt(name: string, arguments: any) {
    return this.callMethod('prompts/get', { name, arguments });
  }

  // Tools
  searchEntities(query: string, typeFilter?: string[]) {
    return this.callMethod('tools/call', {
      name: 'entity-search',
      arguments: { query, type_filter: typeFilter },
    });
  }
}

// Usage
const client = new EmergentMCP(
  'http://localhost:3002',
  'your-api-token'
);

// Browse + Execute
const types = await client.readResource('emergent://schema/entity-types');
const prompt = await client.getPrompt('explore_entity_type', {
  entity_type: 'Decision',
});
const results = await client.searchEntities('strategic decisions');
```

## Troubleshooting

### Common Issues

**"Method not found" error:**

- Check method name spelling (case-sensitive)
- Verify protocol version in initialize (2025-11-25)

**"Resource not found" error:**

- Verify URI format: `emergent://category/resource`
- For project resources, ensure a project-scoped API token is used
- Check resource list: `resources/list`

**"Invalid arguments" error:**

- Check prompt argument names (case-sensitive)
- Required arguments must be provided
- Validate argument types (string, number, boolean)

**SSE Connection Drops:**

- Normal after 10 minutes (configured timeout)
- Implement auto-reconnect in client
- Check firewall/proxy settings

### Debug Mode

Enable verbose logging:

```bash
LOG_LEVEL=debug /usr/local/go/bin/go run ./cmd/server
```

Check logs:

```bash
tail -f logs/mcp.log | grep -E "(RESOURCE|PROMPT|TOOL)"
```

## Development

### Adding a New Resource

1. **Define resource URI** in `service.go`:

   ```go
   const ResourceNewFeature = "emergent://category/new-feature"
   ```

2. **Add to resource list** in `listResources()`:

   ```go
   {
       URI:         ResourceNewFeature,
       Name:        "New Feature Resource",
       Description: "Description of what it provides",
       MimeType:    "application/json",
   }
   ```

3. **Implement reader** in `service.go`:

   ```go
   func (s *Service) readNewFeatureResource(ctx context.Context, projectID string) (string, error) {
       // Fetch data
       // Return JSON string
   }
   ```

4. **Add to router** in `readResource()`:
   ```go
   case ResourceNewFeature:
       return s.readNewFeatureResource(ctx, projectID)
   ```

### Adding a New Prompt

1. **Define prompt definition** in `listPrompts()`:

   ```go
   {
       Name:        "new_workflow",
       Description: "Guide for new workflow",
       Arguments: []PromptArgument{
           {Name: "param1", Description: "Parameter description", Required: true},
       },
   }
   ```

2. **Implement generator** in `service.go`:

   ```go
   func (s *Service) generateNewWorkflowPrompt(args map[string]interface{}) (PromptMessage, error) {
       // Validate arguments
       // Generate guidance
       // Return PromptMessage
   }
   ```

3. **Add to router** in `getPrompt()`:
   ```go
   case "new_workflow":
       return s.generateNewWorkflowPrompt(args)
   ```

### Testing

Run E2E tests:

```bash
cd apps/server
POSTGRES_PASSWORD=... /usr/local/go/bin/go test ./tests/e2e/... -run "TestMCP" -v
```

Test via HTTP:

```bash
./scripts/test_mcp.sh
```

## References

- [MCP Specification](https://modelcontextprotocol.io/specification/draft)
- [Implementation Guide](./MCP_RESOURCES_PROMPTS_IMPLEMENTATION.md)
- [Timeout Optimization](./MCP_SSE_TIMEOUT_INCREASE.md)
- [Tools Reference](./MCP_TOOLS.md)

## Sharing Read-Only MCP Access

Project admins can generate a read-only MCP token and optionally email setup instructions to teammates or external agents — no Memory account required on the recipient's end.

### Endpoint

```
POST /api/projects/:projectId/mcp/share
```

**Request body** (all fields optional):

```json
{
  "name": "Alice CI agent",
  "emails": ["alice@example.com"]
}
```

**Response:**

```json
{
  "token": "emt_...",
  "mcpUrl": "https://api.example.com/api/mcp",
  "projectId": "<uuid>",
  "snippets": {
    "claudeDesktop": "{ ... }",
    "cursor": "{ ... }"
  }
}
```

**Implementation notes (`share.go`):**

- Calls `apitokenSvc.Create` with `readOnlyMCPScopes` (the fine-grained read set: `documents:read`, `chunks:read`, `search`, `search:read`, `graph:read`, `graph:search:read`, `journal:read`, `extraction:read`, `tasks:read`, `user-activity:read`, `notifications:read`, `schema:read`, `agents:read`, `projects:read`, `chat:use`) — the coarse `data:read` umbrella it used to carry is retired from token creation
- Enforces `project_admin` role via `apitokenSvc.GetUserProjectRole` — returns 403 for non-admins
- Email addresses are validated (RFC 5322 regex) before token creation — invalid address → 422, no token created
- Emails dispatched via `emailSvc.Enqueue` (async, non-blocking) using the `mcp-invite` Handlebars template
- `mcpUrl` is derived from the incoming request's `Host` + `X-Forwarded-Proto` headers
- Token name defaults to `"MCP Read-Only Share — YYYY-MM-DD HH:MM:SS"` to avoid duplicate-name conflicts

## Share Instances and Presets

The legacy read-only flow above is superseded by **share instances**: a named
key whose token scopes are derived from an explicit tool allowlist
(`share_instance.go`). Instances are managed at
`/api/projects/:projectId/mcp/shares` and in the gateway at
`/settings/mcp-servers/shares`.

Creating a share requires an explicit, non-empty tool allowlist; the catalog
endpoint is what the UI draws its choices from. A NULL allowlist survives only
on legacy rows (the `/mcp/share` flow and instances created before allowlists),
where it means *unrestricted within the minted token's scopes* — for a legacy
row that is the read-only scope set. `CreateShareInstance` rejects a nil
allowlist so a new share can never be labelled unrestricted while carrying
read-only scopes:

```
GET /api/projects/:projectId/mcp/tools
→ { "tools": [ … ], "total": N, "templates": [ … ] }
```

`templates` is the named preset list resolved against that project's catalog
(`share_templates.go`). Each entry carries `id`, `label`, `description`,
`tools`, `toolCount`, and `default` on the create-form preselection. Presets are
declared as required-scope sets plus explicit tool names, so a tool added under
an included scope joins every preset that includes it without a code change, and
a renamed tool drops out of a preset instead of breaking a create. A preset that
resolves to no tools is omitted.

Ids are frozen — the gateway renders them as `data-share-template` values:

| id | Scope sets |
|---|---|
| `read-only` (default) | `search`, `graph:read`, `documents:read`, `journal:read`, `schema:read`, `skills:read`, `agents:read`, `projects:read` |
| `knowledge-writer` | read-only plus `graph:write`, `documents:write`, `journal:write` |
| `schema-admin` | `graph:read`, `schema:read`, `schema:write`, `schema:migrate`, `skills:read` |
| `agent-observer` | `agents:read`, `search`, `graph:read` |
| `documents-only` | `documents:read`, `documents:write` plus `classify-document`, `search-hybrid`, `search-semantic` |
| `full-access` | every tool in the shareable catalog |

Tool scopes are derived from the selected tool names, not from the preset's
declaration. A tool may also need a runtime-only scope: `search-knowledge`, `remember` and
`forget` call chat-route loopbacks (`/query`, `/remember`, `/forget`) with the
caller's token, and those routes require `chat:use`, so a share that includes
one derives `chat:use` too
(`shareToolAdditionalScopes` in `share_instance.go`) — the same scope the legacy
read-only share token carried.

Presets cannot exceed what a share may grant: `admin`, `admin:all`,
`projects:write`, and the agent execution/mutation tools are refused by the
allowlist itself (`isNonShareableScope`, `agentExecutionTools`,
`agentMutationTools`), so `full-access` is the ceiling — not "admin". The
create/update payload still carries an explicit `tools` list; a template is a
form convenience, not a request field.


---

## Changelog

### 2026-03 (current)

**SSE transport: OpenCode compatibility fix**

- `POST /api/mcp/sse/:projectId/message` now returns `200 OK` with the JSON-RPC response object directly in the HTTP body (previously returned `202 Accepted` with a `{status, jsonrpc, id, result, error}` envelope)
- Session initialization state is now stored independently of the SSE stream — `tools/list` and `tools/call` work after an SSE reconnect as long as `initialize` was called at least once in the session

**Branch fork endpoint**

- New `POST /api/graph/branches/:id/fork` endpoint creates a branch and bulk-copies HEAD objects + relationships from the source
- Canonical IDs preserved for merge-back identity awareness
- Optional `filter_types` for selective type copying

**Tool naming standardisation & expansion (~50+ tools)**

All tool names were standardised to `area[-noun]-action` hyphenated kebab-case. Legacy `verb_noun` snake_case names are no longer used. Additional tool files were added covering agents, documents, embeddings, providers, skills, tokens, and traces.

Selected renames: `hybrid_search` → `search-hybrid`, `semantic_search` → `search-semantic`, `find_similar` → `search-similar`, `traverse_graph` → `graph-traverse`, `list_relationships` → `relationship-list`, `restore_entity` → `entity-restore`, `list_tags` → `tag-list`.

**Authentication simplified**

- `Authorization: Bearer <token>` is now the recommended authentication method
- `X-API-Key` header continues to be accepted for backwards compatibility
- The `X-Project-ID` header is no longer required; project scope is derived from the token

### 2025-02-10

**MCP Tools Expansion (18 → 29 tools)**

- Added 11 new tools for enhanced AI agent capabilities: `search-hybrid`, `search-semantic`, `search-similar`, `graph-traverse`, `relationship-list`, `relationship-update`, `relationship-delete`, `entity-restore`, `entity-create` (batch), `relationship-create` (batch), `tag-list`
- Added 6 resources for self-documenting context
- Added 5 prompts for guided workflows
- Increased SSE timeout to 10 minutes
- Optimized ping interval to 4 minutes

### 2024-12-XX

- Initial MCP implementation
- 18 tools for graph operations
- HTTP and SSE transports
- Authentication via API keys
