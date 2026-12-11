## Changelog

## [Unreleased]

### Added

- The `github-app-workflow` pack (now 1.10.0) declares `draft` on the review
  subject (`GitHubPullRequest`) and `labels` and `draft` on `GitHubReviewLane`.
  A review lane is an ordinary work item, so an agent's rule can now condition on
  the pull request's labels or on whether its head is a draft, evaluated against
  the lane the reviewer would take. `draft` is the pull request's draft flag and
  the lane's own `status` stays `ready` or `draft` accordingly. The change is
  data-only and the provider pack reconciles in place, so no migration or rule
  edit is needed.

- GitHub issues and review lanes now record who reported them. The
  `github-app-workflow` pack (now 1.9.0) declares `reporter` and `reporter_type`
  on `GitHubIssue` and `GitHubReviewLane`: `reporter` is the GitHub login of the
  issue author (the delivery's `issue.user`) or, for a review lane, the pull
  request's author (`pull_request.user`), and `reporter_type` is GitHub's
  `User`/`Bot`. They are distinct from `assignee`, which is the agent the claim
  or board move assigned. The change is data-only and the provider pack
  reconciles in place, so no migration or rule edit is needed; an existing object
  picks the values up on its next delivery, and re-running **Import open issues**
  fills them for imported issues. Historical lanes and issues that receive no
  further delivery keep no reporter — the login cannot be recovered without
  reading GitHub.

- `emergent-type-tree -project <uuid> -apply -cut <type>` cuts one object type's
  parent edge and reparents it to the reserved root `Thing`, reporting the edge it
  cut and any violation that remains. The startup reconciliation keeps refusing to
  serve over a tree it cannot prove (design D8) — the write paths validate every
  new edge, so the remaining source of a violation is state written before that
  gate existed — and this is the operator repair that makes the refusal survivable
  without hand SQL. A cycle is the one state `-apply` cannot fix on its own,
  because every parent is already set and an already-set parent is untouched;
  `-cut` requires one project and `-apply`, and is never fanned out across a fleet.

- A retired object type can now be found again: `GET
  /api/schema-registry/projects/:projectId/retired-types` lists the project's
  retired rows, newest retirement first, reporting the archived spelling the row
  holds and when it was retired. Before this read the archived spelling a
  retirement returned was the only string that addressed the row — the type list
  offers live rows only and the definition read resolves live types — so an
  operator who did not capture it had no API route back and had to reach for
  `psql`. The read is its own route rather than a flag on the live list, so no
  existing read's `superseded_at IS NULL` predicate is loosened, and it is a
  sibling of the type routes rather than `/types/retired`, which would shadow a
  live type declared under that name. An optional `search` narrows the list to
  archived spellings containing a substring; the archived spelling a retirement
  writes embeds the name it was declared under, so the name in an operator's logs
  finds the row. The row's original name is not reported, because it is not
  stored — recovering it from the spelling is an inference, and making it a fact
  is a column and a migration of its own. The Go SDK mirrors the endpoint.
- A type's parent is now part of the schema-registry write API. `POST` and `PUT`
  `/api/schema-registry/projects/:projectId/types` accept `parent`, and the write
  is refused unless the resulting tree is sound: one parent per type, exactly one
  root, no cycle, depth within 32, and no property declared against the
  incompatible type or format of an ancestor's. An omitted parent means the
  reserved root on create and the stored parent on update, so a client that has
  never heard of `parent` cannot detach a tree; a parent the project does not hold
  but the shipped catalogue defines has its ancestors projected from the
  catalogue, and the names added are returned as `projectedAncestors`. The Go SDK
  mirrors the field, and the type reads now report `parentType` and `projected`.

- Deleting an object type that still has live children is now refused with `409`
  naming the children. The delete would otherwise leave every child's parent edge
  naming a type no live row holds, and the next startup reconciliation would
  re-project or adopt the orphans — changing their effective property set without
  the caller asking. A child is matched by the same name resolution the tree uses,
  so a row stored under a different case blocks the delete of the row it resolves
  to, and a row that declares no parent belongs to the implicit root rather than to
  any deletable type. Deleting a leaf still removes the row, and its version
  history cascades with it; a retired row is not a child, and the endpoint does not
  delete a retired row either, so the history a retirement preserves survives.

- Object types can now be retired instead of deleted: `POST`
  `/api/schema-registry/projects/:projectId/types/:typeName/retire` stops
  offering a type while keeping its definition history. The row is renamed to an
  archived spelling (`<name>~superseded-<id>`, the probe migration 00330 uses),
  stamped `superseded_at`, disabled, and left in place, so every version snapshot
  survives; the original spelling is freed for a new declaration. A type that
  still has live children is refused with `409` naming them, for the same reason
  the delete path refuses one, and retiring an already-retired type is reported
  as a conflict naming the archived spelling rather than silently retired twice.
  The response is the archived spelling the row now holds, and the Go SDK mirrors
  the endpoint.

- Rolling back an object-data migration now restores the type registry from the
  historic pack version **as it was declared**, even when today's write rules
  would refuse that declaration. A project that stored a type name with leading
  or trailing whitespace before those rules existed can roll back again: the row
  comes back with the spelling the pack holds, untrimmed, and the padded names
  are logged with the project and the pack so the state is visible. The one
  declaration a rollback still refuses is a pack that declares the same type
  under two spellings differing only in case: the registry keeps one row per
  type ignoring case, so restoring both is impossible and restoring one would
  silently drop the other definition — the refusal says so, naming both
  spellings, because a historic pack version cannot be edited.

- `emergent-schemaregistry`: an operator command that resolves legacy
  object-type names differing only in case (for example `Person` and `person`).
  It reports what it will do and changes nothing without `-confirm`; when it
  does run it retypes the losing type's objects, folds the losing definition
  into the winner under the inherited-property rules, and carries every version
  snapshot onto the winner so no definition is lost.
- Object-type names are now unique per project, case-insensitively. An upgrade
  that finds two rows with the exact same name keeps the highest-versioned row
  under that name and retires the others **in place** — renamed to
  `<name>~superseded-<id>`, disabled, and pointed at the winner — so their
  definition history is preserved rather than cascade-deleted. `~` is now
  reserved in a declared type name.
- The server backfills the object-type hierarchy at startup: a type whose name is
  in the shipped catalogue takes its catalogue parent, a missing ancestor is
  projected from the catalogue (recursively to the reserved root `Thing`, which
  stays implicit and has no row of its own), and every other type is adopted by
  `Thing`. An edge that no longer resolves — its parent type was deleted — is
  repaired rather than left to block the server: a catalogue parent is
  re-projected from the shipped catalogue, and a parent the catalogue does not
  define is adopted by `Thing`; both repairs are logged. The pass is idempotent
  and refuses to serve when a project's tree cannot be proved — a cycle or a
  second root — naming the offending types. A root row that declares a parent has
  it cleared, and one whose definition conflicts with the catalogue's is reported
  and left unchanged, rather than either stopping the server.
  `emergent-type-tree` reports a project's tree without writing, and reconciles
  it on demand with `-apply`.
- Discovery's `max_total_types` default is raised from 40 to 200. The budget
  counts only object types beyond the shipped catalogue (see Fixed), so a project
  converging onto a large part of it is no longer declined by the auto-apply
  gate. The startup reconciliation lifts a project that stores exactly the old
  default 40; any other stored value is a deliberate setting and is left alone.

### Fixed

- A GitHub issue re-import no longer drops the reporter it already recorded. The
  backfill rebuilt the property bag without falling back to the earlier value, so
  a response GitHub returns without a `user` (a deleted or withheld account)
  erased `reporter`/`reporter_type`; a login that arrived without an account type
  also erased the recorded `reporter_type`. All four writers (issue ingest, the
  open-issue import, and both reviewer-lane paths) now go through one
  `withReporter` helper that reads the earlier bag and carries each value the
  delivery cannot supply.

- A run-scoped durable work block now actually records the head it was written
  against. `UpsertWorkBlockForHead` stamps `head_sha` for a
  protocol/no_artifact/retryable/timeout park, but the upsert underneath it used
  an explicit column list that omitted `head_sha`, so the stamp was dropped on
  the way to `kb.work_blocks`: every such block read back as item-wide and a new
  head inherited the previous head's park — the stranding #1822 set out to
  remove, with its own DB tests as the only thing that noticed. The column is now
  in the insert and in the conflict update (`head_sha = EXCLUDED.head_sha`), so a
  re-stamped block follows the head while a block written without one keeps its
  item-wide meaning.

- A project that installed a pack declaring the reserved root before the root
  stopped being declared keeps neither half of that state any more: the startup
  reconciliation (and `emergent-type-tree -apply`) now rewrites the stored pack so
  it no longer declares `Thing`, through the ordinary pack update, and deletes the
  registry row the install materialised from it — `source = 'template'`,
  `projected = false`, no parent, owned by that pack. The pass is shape-scoped,
  not catalogue-scoped: `source = 'template'` is what every pack install writes,
  and no pack name is checked, so any pack that declared the reserved root is
  converged the same way — including one a user authored rather than the shipped
  catalogue. The schema generation is bumped so the compiled caches and the type
  resolver invalidate, and every id the run changed is reported in the boot log
  and by the command. The root is implicit in every project, so that row is not a
  type: leaving it in place kept it in the schema-registry list, discovery's
  existing-type list and the MCP type lists even though the compiled view already
  hid it. A row that did not come from an install — a `custom` root row, or a
  project type spelled in another case — is left alone, and a second run changes
  nothing.

  The deletion is hard and unversioned: the row's `registry_versions` history is
  removed with it (`ON DELETE CASCADE`), and any edit a project made to that row
  through the API — the one non-synthetic content it can hold — is discarded with
  it rather than archived, because a row for the reserved root is a defect rather
  than a type (the root resolves without a row).

- Discovery's `max_total_types` no longer decays with the shipped catalogue.
  The gate compared the whole accepted set against the budget, so catalogue
  batches ate the headroom: at the default 200 and a 192-type catalogue only
  eight types were left, and once the catalogue passed 200 a run accepting a
  full catalogue would be declined with no value admitted by the validate cap
  (also 200). Catalogue types are baseline vocabulary and now do not count; the
  budget bounds the object types a project adds beyond the catalogue, so a
  full-catalogue accept is admitted whatever the catalogue's size and the
  default no longer has to track it. #1546

- A catalogue type's compiled definition inherits the reserved root's
  declarations again. #1515 stopped the catalogue install declaring the root,
  which is right — it is implicit and has no row — but the compiled view resolves
  a type's effective properties from the pack's declarations alone, so every
  catalogue type resolved as if the root declared nothing while its ancestry
  still named it: across the shipped 172 types, 171 lost `identifier` and
  `same_as`, 62 lost `description`, 35 lost `url` and 11 lost `name`, including
  the required half — an `Offer`'s effective required set went from
  `[price name]` to `[price]`. The compile now merges the shipped catalogue's
  root declaration as the farthest ancestor of a type whose chain belongs to the
  catalogue's tree, so a nearer or own declaration still wins and the root stays
  out of the compiled types. The scope is a conjunction, not a type's
  provenance: a type inherits the root's declaration when its ancestor chain ends
  at the reserved root and either its own name is a catalogue type's spelling or
  a non-root ancestor in that chain is one; it inherits none when its chain ends
  anywhere other than the reserved root, or when neither its own name nor an
  ancestor below the root is a catalogue spelling — whether the type is adopted
  by the root or declares the root as its parent, as before.

- Installing catalogue types no longer materialises the reserved root `Thing` as
  an installed type. The install's ancestor closure still resolves through the
  root, but the pack it assigns now declares only the types below it, so no
  registry row is written for the root — it stays implicit and out of the
  compiled types, the extraction allowlist, discovery's existing-type list and
  the Schema page (design D3). A request that names the root is refused wherever
  it appears in the list — alone or beside another type — with one message
  saying why the root cannot be installed and that the whole request installs
  nothing, so the `Thing` the caller supplied is never silently dropped from the
  response (`{"Thing","Movie"}` used to answer `200` with `Movie` installed and
  no report of the ignored `Thing`). A spelling that differs from the root only
  in case is refused the same way on this path, where it can only mean the root
  or a name the catalogue does not declare. The exemption is the set the install
  derives from what the project already holds, so a project still carrying a
  root row written before this change can re-install; a request that names the
  root itself, including a client echoing its installed set back as a `replace`,
  is refused like any other caller. A requested name the project has retired is
  still omitted from the report without a field of its own (#1557); that
  predates this change and is unchanged.

- Retiring a type a schema pack contributes now stops it being offered, and a
  pack re-install no longer resurrects it. Retirement keeps the definition
  history but the pack keeps declaring the type in
  `kb.graph_schemas.object_type_schemas`, so the compiled-types view, the
  extraction/validation schema provider and the classifier prompt now filter
  that declaration against the project's retirement record. A name the project
  has declared live again is not filtered, so re-creating a retired spelling
  still works. Installing a pack that still declares a retired type reports it
  once in `retired_types` and writes no live row for it; the install re-reads the
  retirement record under the same tree lock it writes under, so a type retired
  while an install is in flight is not resurrected by that install.

- A declared object-type name with leading or trailing whitespace is now refused
  as a bad request instead of being stored. The registry's uniqueness folds case
  and not space, so `Movie` and `" Movie"` could both exist as live types, and a
  child declared under one of them named a type the tree resolver — which trims —
  could never match.

- Installing a schema pack that declares the same type under two spellings
  differing only in case (for example `Person` and `person`) is now refused with
  a message naming both declarations, instead of silently storing whichever one
  map iteration reached last. The registry's uniqueness is case-insensitive, so
  only one of the declarations could ever be registered; the pack author is
  asked to pick a single spelling. Preview and dry-run refuse for the same
  reason, and the check also runs at pack create/update.
- Creating an object type whose name differs only in case from one the project
  already has now reports a name clash instead of an internal error, and
  installing a schema pack whose declaration differs in case from a type the
  project already holds no longer aborts the whole install.
- A type retired by the hierarchy upgrade (`<name>~superseded-<id>`) is no
  longer offered as a live type by discovery or by the schema tools; previously
  its preserved spelling could be suggested to the model as a type to reuse.
- The startup hierarchy reconciliation clears two `parent_type` values it used to
  report success on and then refuse to boot over, neither of which `-apply` could
  clear: a parent naming the reserved root in another case (`THING`) was projected
  as a row spelled `Thing` parented to itself, and a whitespace-only parent was
  skipped by the fill-in (the guard matched only NULL and `''`) while the pass
  reported success. A case variant of the root is now folded to `Thing` without a
  row being projected, a whitespace-only parent is rewritten (on the root, cleared
  to NULL), and a row that declares itself as its parent — reachable from a
  request spelling the root in another case — is adopted under `Thing`; each is
  reported as a repair.

### Changed

- The built-in catalogue now spells a free-text relationship one way: the
  `_name` suffix. Fourteen properties that shipped as a bare noun —
  `provider` on `BroadcastService`, `CableOrSatelliteService`, `MemberProgram`
  and `EducationalOccupationalProgram`; `manufacturer` on `Equipment`, `Device`,
  `Component` and `MedicalDevice`; `publisher` on `ComicSeries` and
  `DataCatalog`; `composer` on `SheetMusic`; `funder` on `ResearchProject`;
  `technology` on `StorageSystem`; and `performer` on `PerformanceRole` — are
  now `provider_name`, `manufacturer_name`, `publisher_name`, `composer_name`,
  `funder_name`, `technology_name` and `performer_name`, joining the types that
  already used the suffix. The
  rename is data-only: an installed project schema pack keeps the property
  definitions it was installed with, and object properties already written under
  a bare key are not rewritten. A project that stored values there must migrate
  them (for example `UPDATE kb.graph_objects SET properties = properties -
  'manufacturer' || jsonb_build_object('manufacturer_name',
  properties->'manufacturer') WHERE type = 'Equipment' AND properties ?
  'manufacturer'`) or keep treating the old key as legacy. A catalogue test now
  fails when one concept is answered by both property shapes.

- The shipped catalogue's ancestry-expansion budget is sized from a measurement
  rather than picked as a wall: `maxAncestryPairs` moved from 50,000 to 150,000
  after the load was memoized, so the ~120,400 pre-dedup pairs the remaining
  `Organization` subtree projects to are loadable instead of refused by the cap
  (#1849). The bound still stops a runaway expansion, and a batch that needs more
  is a decision carrying its own measurement, not a silent load failure.

- A GitHub issue no longer starts coding work when it is ingested. The
  `github-app-workflow` pack (now 1.7.0) declares a `backlog` lane as the
  `GitHubIssue` initial status, and under the default work rule a new issue
  lands there unassigned with nothing written to GitHub. Work starts when a human
  moves the item out of Backlog into a lane the bound agent's work rule triggers
  on — for the shipped `coding` agent, `ready` — or assigns it, which stays a
  start signal for every definition. A reopen of an item a human closed lands it
  back in Backlog unassigned, so it takes a fresh move — unless the agent's rule
  triggers on `backlog` (the opt-in below), where the reopen is an arrival and
  starts a run as it comes. The delivery still stamps the
  `source_trigger_id` and `dispatched_by` provenance, because the reconciler's
  unassigned-backfill guard skips an issue carrying neither an assignee nor a
  provable trigger row, and the board move needs the lane to route to; mirrored
  labels keep arriving with every webhook payload, so a peer's claim still reaches
  the board and blocks the start through the agents-side foreign-claim guard,
  without a GitHub read on an issue nobody has started.

  The claim on GitHub follows the run, not the ingest (#1729): the dispatch that
  starts a run claims the live issue — configured responsible assignee,
  `status: in-progress` and `manager: memory-coding` labels, receipt comment —
  and refuses to start if a peer lane holds it, so a start from the board still
  shows up on GitHub. An issue that only waits in Backlog stays free, and an
  item a bulk backfill created without a proven source trigger is never claimed.
  Backfilled issues are unchanged — they stay in `ready`, unassigned, and idle
  until a human assigns them — as are the `GitHubReviewLane` lanes.

  The gate is the rule itself, not a new switch: an agent whose `GitHubIssue`
  rule triggers on `backlog` (or a legacy `triggerStatuses` naming it) keeps the
  old auto-start-on-ingest behaviour, and on ingest a definition that cannot be
  read starts nothing rather than guessing. The agents side asks the same
  question before it dispatches a freshly created issue, so a rules-based and a
  legacy definition agree on what a landing lane means. A project picks up the
  new lane on its next issue delivery, since the provider pack is reconciled in
  place; no migration and no rule edit are required.

### Upgrade notes — run before the next release

- **Run the object-type collision report before upgrading.** The upcoming
  hierarchical object-type release makes type names unique per project
  case-insensitively, and its migration cannot run over a project that holds two
  types whose names differ only in case. Before upgrading, run the report and
  then apply it (inside the server container, which carries the command):

  ```bash
  emergent-schemaregistry -all-projects            # report only
  emergent-schemaregistry -all-projects -confirm   # apply
  ```

  If the upgrade's migration fails on a collision, its message names the project
  and both types; run the command, then restart. A single project can also be
  repaired on its own with `-project <uuid>`.

  The command reads the same environment as `emergent-migrate`
  (`DATABASE_URL`, else `POSTGRES_HOST`/`POSTGRES_PORT`/`POSTGRES_DB`, and the
  `DB_*`/`MEMORY_PG_*` spellings), so it works unmodified inside the server
  container. It refuses — naming the pack, the assignment and the type — when a
  pack still offers the spelling being retired, including a **superseded
  assignment that is still active** (mark that assignment inactive, or drop the
  type from it, then re-run); when the pack that declares the winning type lacks a
  property the merge would add, or declares it incompatibly; and when retyping the
  losing type's objects would collide on an existing object key. Each of those is
  a state to fix, not something the command resolves by guessing.

## [0.97.0] - 2026-11-15

### Breaking changes

- **The env-configured GitHub webhook ingress is retired.** The gateway route
  `/webhooks/github` and `AGENT_TRIGGER_TOKEN` no longer exist. GitHub Apps must
  deliver to `/api/webhooks/source-apps/{webhookKey}` (created by the source-App
  wizard); installs still pointing an App webhook at the old path stop receiving
  events.

### Added

- Project-owned source Apps alongside org-wide credentials, with a guided
  GitHub review setup wizard, installation repositories listed as checkboxes,
  and GitHub review lanes surfaced as board work items.
- A weekly spending window for usage budgets, with a usage-budget section and
  admin controls.
- `entity-write` over MCP can set an entity's display name.

### Changed

- Source triggers moved below settings on the source page, with a dedicated
  trigger add page.
- Provider resolution tries instance slugs first; model-config writes apply only
  the supplied fields, atomically.
- Gateway re-issues session cookies from post-refresh claims instead of
  appending a second `Set-Cookie`.
- GitHub App installation tokens are minted with bare repository names, and
  trigger runs are trusted only when verified.

## [0.96.0] - 2026-11-13

### Added

- Instance-wide email settings for Zitadel and Memory, managed by a platform
  superadmin from **Settings → Platform email** (encrypted SMTP config, test
  send, no restart required).
- The deploy portal now has a separate Railway setup page, target-card
  `deploy`/`planned` actions, and a **Skip email for now** option that points to
  Platform email.
- The installer creates the first human admin with a verified email and a
  temporary password and grants the trusted `memory-superadmin` role.

## [Unreleased]

### Changed

**The release alias gate tolerates a retried publisher's re-stamped image** (2026-11-27)

`v0.104.4` failed its web-ui publish because `release-versions.json` recorded the
digest of a publisher attempt that the job's retry then replaced. A rebuild is not
digest-stable — buildx stamps `created` and appends an attestation manifest — so a
retried publisher moves the release tag's digest while a container receives the
identical image, and the next release's alias assertion refused a legitimate alias
with a message that blamed a force-moved tag. `check_previous_map` now compares
the two manifests' *whole* image config document and layer `diff_ids` before
failing, ignoring only the top-level `created` stamp and `history` that a rebuild
necessarily re-stamps: a re-published identical build passes with a warning that
names the retry and the `gh workflow run release-versions.yml --field tag=<release>`
repair, while a different payload, runtime field (`HEALTHCHECK`, `OnBuild`, …),
`Env` order or architecture set — or a digest the registry no longer serves —
still fails closed (#1203). An image that stamps a wall-clock value into its own
output (the server bakes `BUILD_TIME` from the job start into the binary)
changes its payload on every retry, so it stays fail-closed and the record is
regenerated after the publisher settles.

**The queued-run sweep now covers fan-out and session runs** (2026-11-16)

The stale-run reaper spared every run with a `root_run_id` or a `session_id`,
so a fan-out child or an A2A/session turn whose dispatch job no worker could
claim sat `submitted` for ever — the same stall #880 fixed for top-level runs
(#893 scoped the sweep there). The sweep now reads the job ledger for those
shapes too and re-enqueues or fails them exactly as it does a top-level run,
with one guard: a run that a worker already claimed (`attempt_count > 0`) is
never re-enqueued, because that risks a second turn, and is reported as a
counted `spared` outcome instead of staying silent.

**Source-App webhook failures answer in the apperror envelope** (2026-11-16)

`POST /api/webhooks/source-apps/{webhookKey}` used to answer every failure with a
plain-text body (`unknown app`, `invalid signature`, …), which a sender could only
match as a string. Failures now come from the shared handler as
`{"error":{"code","message"}}`: the message text is unchanged, so a webhook
delivery log reads the same, and `code` is machine-readable. Statuses are
unchanged — `400`, `401`, `404`, `503`, `500` — and the codes are
`unreadable_body` (400, the body could not be read), `malformed_payload` (400),
`invalid_signature` (401), `source_app_not_found` (404),
`source_app_unconfigured` (503) and `internal_error` (500). The seven sites were
also outside the ratchet that counts raw `echo.NewHTTPError`, so it now counts
plain-text `c.String` error bodies as well (baseline 0).

**Embedding-control failures answer the apperror envelope, and the ratchet counts c.JSON error bodies** (2026-11-16)

The seventeen `c.JSON(4xx/5xx, map[string]any{"error": err.Error()})` bodies
under `/api/embeddings/*` bypassed `apperror.HTTPErrorHandler` the same way, and
a repository or provider failure put its raw message on the wire for the eight
500 paths. Each failure now returns `*apperror.Error` with a code
(`invalid_request_body` for a bad bind, `forbidden` for the deployment-wide
refusal, `internal_error` otherwise), a message written for the caller, and the
cause kept for the 5xx log line; `c.JSON` is used only for success bodies.
`scripts/lint-ratchet.sh` now counts this shape too — non-test
`c.JSON(http.Status<4xx|5xx>, map[...]{"error": ...})` lines, excluding 2xx
success bodies and the `domain/mcp` JSON-RPC contract — pinned at baseline 0, so
the next handler cannot reintroduce one unnoticed.

**Error bodies from six handler families now come from the apperror envelope** (2026-11-16)

The model-config, tracing, devtools (`/coverage`, `/docs`), backups, `/debug`
and platform-email handlers built their failures with `echo.NewHTTPError`. Most
passed a fixed string, but four sites put a cause on the wire or lost the code
altogether: the Tempo passthrough relayed an upstream body and its status
verbatim, an unreachable Tempo produced a 502 whose message named the URL and
the DNS/TLS state, a Zitadel SMTP failure produced a 502 with the provider's
result text, and the two "tracing not enabled" answers were a 503 that the shared
handler could only label `internal_error` — indistinguishable from a Tempo
outage. They now construct `*apperror.Error` with a code chosen per cause and a
message written for the client, keeping the underlying error for logging:
`invalid_project_id`, `invalid_request_body`, `invalid_path`,
`invalid_retention`, `backup_not_ready`, `forbidden`, `not_found`,
`tracing_disabled`, `tempo_query_error` and `service_unavailable`. Statuses are
unchanged except:

- a trace-store fault is reported as `503 service_unavailable` instead of being
  relayed with Tempo's own status or body: upstream 5xx, an unreachable Tempo, a
  Tempo `401`/`403` (its credentials are the server's, not the caller's), and a
  `408`/`429` (retryable) all answer 503, so a trace store that is down no
  longer looks like a Memory-server fault or a bad credential. `memory traces`
  reads the error code to report the right cause.
- a Tempo `404` is this API's `not_found`, and a rejected TraceQL query
  (`400`/`409`/`422`) keeps its status with Tempo's diagnostic under
  `tempo_query_error` (capped at 512 runes).
- the production `/debug` 404 body reads "Resource not found" instead of
  "Not found", and the `/docs` asset route now rejects a path-traversal attempt
  with `403 forbidden` instead of serving it or answering 404.

### BREAKING CHANGES

**A2A enforces `agents:read` / `agents:write` for session credentials** (2026-11-15)

The A2A v1.0 surface (`/message:send`, `/message:stream`, `/tasks*`,
`/extendedAgentCard`) used to skip its scope gate for every credential that was
not an `emt_…` project API token: the guard returned early for OIDC/session
callers, so `agents:read` / `agents:write` were decorative for them. The gate now
applies to every credential (issue #660, shipped in #795), and every
project-addressed route additionally requires the caller to belong to the
addressed project's organization — `X-Project-ID` is a selector, never a grant.
The unauthenticated global card is unchanged, and an `emt_…` token keeps the
scopes it was minted with and stays bound to its own project.

A signed-in session's scopes are derived from its project membership role, so the
visible change is:

| Project role | `agents:read` (card, task list/get) | `agents:write` (send, stream, cancel) |
|---|---|---|
| `project_admin` | yes | yes |
| `project_user` | yes | **no** — now 403 |
| `project_viewer` | yes | **no** — now 403 |

A `superadmin_full` session keeps the full catalogue. A session with no project
membership resolves to its `org_admin` entitlements when it has them, and
otherwise to `MEMORY_OIDC_DEFAULT_SCOPES` (then to nothing); neither set carries
`agents:*`, so it is refused on this surface unless that default is changed. An
*unrecognised* project role — or a role lookup that fails — does not fall back
to that default: it fails closed to no scopes at all. A `memory login` session is
subject to the same matrix: `memory a2a discover`, `memory a2a tasks list` and
`memory a2a tasks get` keep working for every project role, while `memory a2a
send`, `memory a2a tasks cancel` and `memory acp` now need a project admin or a
project token carrying `agents:write`. `memory acp` is the other A2A consumer:
it forwards every prompt over `POST /message:stream`, so it is a write surface
even though its documented setup uses `MEMORY_PROJECT_TOKEN`, whose defaults
include `agents:*`. No documented flow promises A2A writes to a `project_user`
or `project_viewer` session (their role grants graph, document and chat access,
not agent management), and nothing in the web UI calls A2A, so the migration is
to authenticate with an `emt_…` token carrying `agents:write` — the
project-token defaults already include `agents:*`:

```bash
memory projects create-token <project> --scopes agents:read,agents:write
```

A caller who is not a member of the addressed project's organization is now
refused as well (403, or 404 for an unknown project) instead of reaching another
project's card, tasks and runs.

**Embeddings are resolved only from the project's configured provider** (2026-11-12)

`GCP_PROJECT_ID`, `GOOGLE_API_KEY`, `EMBEDDING_PROVIDER`, `EMBEDDING_MODEL`,
`EMBEDDING_DIMENSION` and `EMBEDDINGS_NETWORK_DISABLED` no longer configure
embeddings — neither on hosted deployments nor on self-hosted single-tenant
installs. Every embedding call resolves the provider, model and credentials from
the project's model config and provider credentials, so vectors are only ever
produced by the provider the user configured for that project. A project with no
embedding model configured logs one warning per project —

```
embeddings: embedding model was not set for this project — semantic vectors will not be generated
```

— and ingestion, graph CRUD and lexical search keep working with no vectors until
one is configured. Configure it with `memory projects set-models --embedding
<provider>/<model>` or `memory provider configure-project <provider>
--embedding-model <model>`. `GOOGLE_API_KEY` / `GCP_PROJECT_ID` remain
generative-model (chat/extraction) environment fallbacks only, and the
`backfill-embeddings` tool now requires `--project-id` so it resolves that
project's provider.

**MCP share creation requires an explicit tool allowlist** (2026-11-05)

`POST /api/projects/{projectId}/mcp/shares` now rejects a request that omits
`tools`, or sends an empty array, with HTTP 422. Previously an omitted list
created an "unrestricted" instance whose token still carried only the legacy
read-only scopes, so tools that write failed at call time. Send the explicit
list — the presets in `GET /api/projects/{projectId}/mcp/tools` (the default
read-only set included) are ready-made values. Existing shares with a NULL
allowlist are unchanged and remain usable, and the legacy
`POST /api/projects/{projectId}/mcp/share` endpoint still mints a read-only
share without a tool list.

**`memory projects create-token` no longer writes `.env.local` by default** (2026-10-22)

The command used to merge the freshly minted plaintext token into `.env.local` in
the current working directory, which silently dropped a live credential into
whatever directory you happened to be in — often a checkout. Writing is now
opt-in: pass `--write-env` to get the old behaviour (the file is created with mode
`0600` and its path is printed with a warning). `--no-env` is accepted as a
deprecated no-op so existing scripts keep working. If you relied on the token
being picked up automatically, add `--write-env`.

**Python SDK requires Python 3.10+** (2026-10-21)

`sdk/python` (`emergent-memory`) drops Python 3.9, which reached end of life in
October 2025 and is no longer supported by the type-checking toolchain.
`requires-python` is now `>=3.10`, so the next `python-sdk/v*` release will
refuse to install on 3.9; pin the previous tag if you still need it.

**The duplicate OIDC scope authority is removed** (2026-09-30)

`MEMORY_OIDC_TRUST_TOKEN_SCOPES` and `MEMORY_USERINFO_GRANT_ALL_SCOPES` are removed, along with
the token-scope grant branch and the permissive userinfo all-or-nothing branch. An OIDC token can
no longer mint a Memory scope under any configuration: `Zitadel` is reduced to authentication, and
the userinfo fallback now uses the standard fail-closed resolution (application entitlements →
app-owned default → empty). Anyone still relying on either flag must migrate to application-owned
scopes (project memberships, `org_admin`, superadmin grants, or `MEMORY_OIDC_DEFAULT_SCOPES`)
before upgrading — there is no opt-in that restores the previous behaviour. The authenticated
`/api/health/scope-authority` endpoint now reports `introspection_configured` only.

**Token-carried OIDC scopes are no longer honoured by default** (2026-09-29)

`MEMORY_OIDC_TRUST_TOKEN_SCOPES` now defaults to `false`. Anyone who configured Memory scope
names in Zitadel loses those grants on upgrade; set `MEMORY_OIDC_TRUST_TOKEN_SCOPES=true` to
retain them temporarily. When set, the server emits a startup warning on every boot and the
flag remains opt-in; migrate IdP-configured Memory scope names to application-owned scopes
(project memberships, `org_admin`, superadmin grants, or `MEMORY_OIDC_DEFAULT_SCOPES`) before
removing it. The deprecated `ZITADEL_OIDC_DEFAULT_SCOPES` and
`ZITADEL_USERINFO_GRANT_ALL_SCOPES` aliases are removed in this release.

### Added

**`memory graph reindex-embeddings` gains `--chunks`, so a model change can move the chunk corpus** (2026-11-12)

Changing a project's embedding model left its document chunks stranded: chunk
embedding jobs were produced only by the chunking pipeline, so objects and
relationships could be reindexed but chunks could not (issue #624). `POST
/api/graph/reindex-embeddings` now accepts `chunks=true`, and the CLI exposes it
as `memory graph reindex-embeddings --chunks`, which re-queues the project's
document chunks alongside objects and relationships. Combined with `--force`
this makes an embedding-model switch recoverable:

```bash
memory graph reindex-embeddings --force --chunks
```

Parent chunks are skipped (they are structural context and never embedded), rows
that already have an active job are not queued twice, and the response reports
`chunks_enqueued` next to the existing counters. See
[docs-astro/src/content/docs/user-guide/model-setup.mdx](docs-astro/src/content/docs/user-guide/model-setup.mdx).

**Project search page** (2026-11-04)

The web UI gains a top-level **Search** page (`/search`, sidebar: *Search*) that runs
one unified query over everything a project knows: the text of ingested documents
(full-text and, when an embedding model is configured, vector similarity — fused
server-side) and knowledge-graph objects. This closes a real gap: the documents list
only matched filenames, and the objects browser's search asked for graph results
only, so a project with ingested documents but no extracted graph had no content
search at all.

- Results are split into Documents (matched passage, how it matched, score) and
  Objects sections. The *Search in* filter narrows the request to documents or
  objects; *Results* caps it at 10, 25 (default) or 50.
- Degrades honestly: a chunk matched by keyword only is badged as such, and a
  zero-hit search in a project with no embedding model says so and links to the
  embeddings page.
- Document names are resolved gateway-side (the search response carries only a
  document id), at most eight lookups in flight; a failed lookup falls back to
  `Document <id>`.

**MCP branch tool parity** (2026-10-27)

The MCP tool surface now covers the branch operations the REST API already
exposed, so agents no longer need to fall back to HTTP for branch inspection or
forking:

- `graph-branch-get` — fetch one branch by name or UUID (`branches:read`)
- `graph-branch-update` — rename a branch and/or change its description (`branches:write`)
- `graph-branch-merge-readiness` — object and pending-embedding counts that gate a merge (`branches:read`)
- `graph-branch-fork` — create a branch and bulk-copy a source branch's objects and relationships, optionally filtered by entity type (`branches:write`)
- `graph-branch-merge` gained a `policy` argument; `policy=manual` with `execute=false` is the REST compare/diff view

Branch-mutating additions (`update`, `fork`) are also in the default dangerous
tool set for share links.

**Recent Items Page** (2025-12-15)

New "Recent" page that displays recently accessed documents and objects, enabling quick access to frequently used items.

**Features:**

- **Dual-table layout**: Shows "Recent Objects" and "Recent Documents" in separate tables for clear organization
- **Activity tracking**: Records document and object views with timestamps
- **Relative time display**: Shows access times as "just now", "5 minutes ago", "yesterday", etc.
- **Action badges**: Visual indicators showing whether items were "viewed" or "edited"
- **Click-to-navigate**: Click any row to open the document or object detail view
- **Empty states**: Friendly messaging when no recent activity exists

**Technical Implementation:**

- New `kb.user_recent_items` database table with upsert behavior (10 items per type per user/project)
- `UserActivityModule` with fire-and-forget recording pattern (non-blocking)
- New scopes: `user-activity:read` and `user-activity:write`
- Frontend utility `formatRelativeTime` using native `Intl.RelativeTimeFormat`
- Route: `/admin/recent` with sidebar navigation (clock icon)

**API Endpoints:**

- `POST /user-activity/record` - Record activity (fire-and-forget from document/object views)
- `GET /user-activity/recent` - Get recent items with optional type filtering

---

**Optimized Entity Extraction (Map-Reduce + Semantic Chunking)** (2025-11-21)

Refactored the entity extraction pipeline to use a highly parallelized LangGraph Map-Reduce architecture with Semantic Chunking.

**Improvements:**

- **Semantic Chunking**: Uses `text-embedding-004` to split documents based on topic shifts rather than arbitrary token counts, ensuring better context preservation.
- **Single-Pass Extraction**: Consolidates all entity types (Requirements, Risks, etc.) into a unified schema, reducing LLM calls by ~80% (1 call per chunk instead of N types per chunk).
- **Parallel Execution**: Processes all chunks in parallel using LangGraph `Send` API.
- **Cost Efficiency**: Optimized for `gemini-2.5-flash`.

**Technical Changes:**

- Replaced `RecursiveCharacterTextSplitter` with `SemanticChunkerService`.
- Replaced sequential loop in `LangChainGeminiProvider` with `LangGraph` workflow.
- Introduced `UnifiedSchemaFactory` to merge Zod schemas dynamically.

---

**Unified Search Endpoint** (2025-11-19)

New `POST /search/unified` endpoint combines graph object search and document chunk search into a single unified interface with multiple fusion strategies.

**Features:**

- **Parallel Search Execution**: Runs graph search and text search concurrently for optimal performance
- **5 Fusion Strategies**:
  - `weighted`: Score-based combination with configurable weights (default)
  - `rrf`: Reciprocal Rank Fusion (rank-based, handles different score scales)
  - `interleave`: Alternates between graph and text results for balanced representation
  - `graph_first`: Prioritizes graph objects (decisions, requirements) over text chunks
  - `text_first`: Prioritizes document chunks over graph objects
- **Relationship Expansion**: Optionally expands relationships for graph results (configurable depth, neighbors, direction)
- **Result Type Filtering**: Choose to return graph-only, text-only, or both result types
- **Performance Tracking**: Returns execution time metadata for each search phase
- **Debug Mode**: Includes score distributions and raw results (requires `search:debug` scope)

**API Usage:**

```bash
POST /search/unified
Authorization: Bearer <token>
X-Project-ID: <projectId>

{
  "query": "hybrid search architecture",
  "limit": 20,
  "resultTypes": "both",
  "fusionStrategy": "weighted",
  "weights": {
    "graphWeight": 0.6,
    "textWeight": 0.4
  },
  "relationshipOptions": {
    "enabled": true,
    "maxDepth": 1,
    "maxNeighbors": 5,
    "direction": "both"
  }
}
```

**Response Structure:**

```typescript
{
  results: Array<GraphResult | TextResult>,  // Unified list with type discriminator
  metadata: {
    total_elapsed_ms: number,
    graph: { total, returned, elapsed_ms, channels },
    text: { total, returned, elapsed_ms },
    fusion_strategy: string
  }
}
```

**Authorization:**

- Requires `search:read` scope for all operations
- Requires `search:debug` scope for `includeDebug: true`

**Test Coverage:**

- 15 E2E test scenarios covering all fusion strategies, result filtering, validation, and authorization
- Separate quality tests for hybrid search (document chunks) and graph search with relationships

See `/apps/server/src/modules/unified-search/` for implementation details.

### Fixed

**A pack's bare scalar `items` is rejected instead of silently unenforced** (2026-11-15)

An array property declaring `"items": "string"` instead of the object form
`"items": {"type": "string"}` used to be accepted, installed and then validated
nothing:
`PropertyDefFromMap` only reads an object `items`, so the element schema was
dropped without a word and `POST /api/graph/objects/validate` accepted an
integer in a declared `array<string>`. `POST /api/schemas` and `PUT
/api/schemas/:packId` now reject the bare scalar with a 400 naming the property
and the expected object shape. The other non-object `items` forms — a tuple
array of schemas, a boolean schema and `null` — are valid JSON Schema (or mean
absent) and remain accepted, as before. The `code-memory` blueprint's seven
scalar declarations are corrected to the object form (Closes #726).

**Embedding resolution and `projects set-models` stop failing late and quietly** (2026-11-12)

The embedding fast path resolved credentials by dialect only, so a project whose
embedding model named a provider *instance* (`google-eu/...`) could not
embed — it now resolves by the full model reference, falling back to the
dialect's default instance for legacy names. The defensive `cred == nil` branch
is gone: `Resolve`/`ResolveByRef` only return `nil, nil` when the request has no
project, which the adapter already rejected, so the branch mislabelled an
unreachable case as an unusable credential. The missing-credential message no
longer repeats "for project" ("no provider config found for project: google has
no credentials for 1a3d…"), and `ResolveAnyEmbedding` now returns the first
project-config lookup error with the provider in context instead of logging at
Debug and reporting the permanent-looking "no embedding model configured".

`memory projects set-models` now rejects a provider segment that is neither a
supported dialect nor an existing project provider instance slug, with a 400 at
write time rather than an `unsupported provider` (or missing slug) failure per
call later. The API key does not have to exist yet — only the provider name must
be known.

`PUT /api/v1/projects/:id/model-config` is a partial update: a model the caller
omits keeps its stored value. Previously `set-models --generative X` wrote
`embedding_model = ''` and silently removed the project's embedding model, which
since the project-only embeddings change meant no vectors were written at all.
Clearing the model config remains `DELETE` on the same endpoint. CLI help, the
bundled `memory-providers` skill and the model-setup guide now describe the
partial semantics instead of warning that both flags are required (Refs #690,
#687).

**`POST /api/graph/reindex-embeddings` batches all three arms** (2026-11-12)

The objects and relationships arms collected every matching id into memory and
handed the whole slice to one `WHERE id IN (…)` enqueue, which Postgres rejects
past 65535 bind parameters — so reindexing an established project failed outright
instead of degrading, exactly the corpus the `--force --chunks` model-migration
recovery path targets. Both arms now keyset-paginate by `(created_at, id)` in
pages of 2000, enqueue one page per call and sum the returned counts; the `force`
vs non-force predicate, the namespace key/prefix filters and the active-job
`NOT EXISTS` exclusion apply on every page. The chunks arm keeps its single
`INSERT … SELECT` per page, now with the same keyset bound, so a model switch no
longer turns the whole chunk corpus into one long statement and WAL burst. Each
page has a 30 s context bound; the loop walks the corpus to completion and
returns the summed count — there is no row cap and no silent truncation (#677).

**`kb.embedding_cache` is now pruned after a retention window** (2026-11-12)

The embedding cache was write-only: `Get`/`Put` with no delete path, so every
entry survived forever. A model switch orphans every row (the key includes the
model), and the format-in-key change in #683 made every pre-existing row
unreachable while still stored — the table grew monotonically. The existing
`cache_cleanup` task now also deletes `kb.embedding_cache` rows older than
`EMBEDDING_CACHE_RETENTION_DAYS` (default 30 days; values <= 0 fall back to 30,
there is no "disable"), backed by a new `created_at` index (migration `00295`).
The two cache deletes stay independent: a failure in one is logged and reported
without skipping the other. The cache remains global, not project-scoped —
`cache_key` is a hash with no project column, so two projects on the same model
and text share an entry — and this change does not scope it; that would need a
schema and key change. TTL pruning is the smallest bounded fix (Closes #684).

**Embedding configuration failures are quiet, permanent and non-fatal** (2026-11-12)

`pkg/embeddings` reports a missing embedding model once per project, but every
caller logged the same failure again per call: one unified search could emit four
warnings, and every MCP entity create with `check_similar` added another. Callers
now treat the configuration sentinels — `ErrNoProjectContext`,
`ErrEmbeddingModelNotSet` and the new `ErrEmbeddingCredentialUnusable` — as
already reported, via the new `embeddings.IsNotConfigured(err)` helper, and keep
per-call warnings for real provider failures (timeouts, 429, 401/403). All four
search legs go through one guard, and the same rule now covers the MCP similarity
check, skill description and trigger-message embeddings, and the document/schema
vector classifiers. Extraction's `isPermanentEmbeddingError` classifies all three
sentinels as permanent, so a project whose provider credential is unusable fails
its embedding job once instead of retrying to `max_attempts` and dead-lettering,
and `graph.VectorSearchByText` now returns an empty result set for those
sentinels — matching unified search's lexical fallback — instead of an error the
MCP similarity check could only log. A project whose model config names a
provider it has no credential for (reachable today: configure a provider, point
the project's embedding model at it, then remove the provider config) is now that
same unusable-credential case rather than a plain lookup error, via the new
`provider.ErrNoProjectProviderConfig`; transient failures still surface and
retry. The dead `projectID != ""` branches are gone from `backfill-embeddings`,
which has required `--project-id` since embeddings became project-only (Refs
#682).

**Docs and CLI no longer point at the removed org-level provider setup** (2026-11-12)

`docs-astro/src/content/docs/user-guide/model-setup.mdx` and the bundled `memory-onboard` /
`memory-providers` skills told users to run `memory provider configure …` at the
org level, which no longer exists — provider credentials and model selection are
project-scoped. They now use `memory provider configure-project`, describe the
real resolution chain (project model config → provider credential → none, never
org), and document the embedding-specific behaviour: project-only, no
environment fallback, one warning per project, lexical fallback. `memory provider
list`, `memory provider models` and `memory provider test` without a provider
argument no longer call the deprecated org-level API (which made `list` and a bare
`test` fail outright and `models` list nothing), `memory init` configures and
verifies the project's provider instead of the organization's, and the "no
provider configured" hints name `configure-project` (Closes #681).
`configure-project`'s own help and its `--remove` message no longer claim to
override or fall back to org config — removing a project's config leaves it with
no credentials for that provider. The Go SDK provider reference now matches the
client it documents (project-scoped methods, current `ProviderConfig` /
`TestProviderResponse` / `UpsertProviderConfigRequest` fields) instead of the
long-removed org methods and policies.

**Corpus text and search queries are embedded with their own task — Google AI projects must re-embed** (2026-11-12)

Stored graph and chunk text was embedded through the same method a search query
uses, so the two shared one task format. For the Google clients the task is part
of the embedded input (`task_type`, or a text prefix for `gemini-embedding-2`), so
a corpus written that way is compared against query vectors of the wrong format —
retrieval degrades quietly instead of failing.

Ingest now has its own document method (`EmbedDocumentWithUsage`, and
`EmbedDocument` for callers that only need the vector), and the corpus writers use
it: the chunk, object, relationship and sweep workers, the graph service's
relationship triplet embeddings, and the `backfill-embeddings` command. Real
search strings still go through `EmbedQuery`/`EmbedQueryWithUsage` — unified
search, graph vector and hybrid search, skill lookup — and the Vertex client now
sends `RETRIEVAL_QUERY` there. On `gemini-embedding-2` that is the documented
`task: search result | query: …` prefix. Skill *description* embeddings keep using
the query method on both the write and the search side, so they remain consistent
with each other; moving them is a behaviour change to skill retrieval, left for a
follow-up rather than bundled into this fix. The embedding cache key now includes
the format, so a document and a query of the same text can no longer share an
entry; existing cache rows simply miss once and are re-embedded.

**Action required for Google AI (`google`) projects:** that provider has sent
`RETRIEVAL_QUERY` from its query method since an earlier release, and that method
was also the ingest path — so its stored corpus vectors are query-format. Those
projects must be re-embedded to be comparable with query vectors again:

```bash
memory graph reindex-embeddings --force --chunks
```

Vertex (`google-vertex`) projects wrote document-format corpus vectors already, so
they need no re-embed — query vectors change, but a query is computed per search.
Projects on the other providers (OpenAI-compatible, noop) are unaffected: their
clients do not vary the input by task.

**`gemini-embedding-2` is served on the `google-vertex` provider** (2026-11-12)

The Vertex AI embeddings client could not serve the GA `gemini-embedding-2`
family: it sent `task_type` on every request, and that model does not accept the
field — its task travels as a text prefix. Requests for `gemini-embedding-2` now
carry the documented prefixes — `title: none | text: …` for indexed text,
`task: search result | query: …` for an explicit query — and no `task_type`, and
the model catalog no longer filters the id out for the `google-vertex` provider.

**`memory projects show-models` honours `--json` / `--output`** (2026-10-22)

`show-models` used to print the human block for every output format, so a script
asking for JSON silently received text. It now emits a stable contract for
`--output json|yaml` — `{"projectId", "generative": {"model", "source"},
"embedding": {"model", "source"}}`, every key always present, unresolved models
as empty strings — while unsupported formats are rejected instead of rendered as
text. The human output is unchanged.

---

### BREAKING CHANGES

**API Headers Simplified - X-Org-ID Header Removed** (2025-11-18)

The `X-Org-ID` header has been removed from all API endpoints. API requests now only require the `X-Project-ID` header for tenant scoping. The organization ID is automatically derived from the project ID on the backend.

**Migration Required:**

- **Frontend**: Remove `X-Org-ID` from all API request headers
- **Backend Services**: Remove `X-Org-ID` from API calls to this server
- **Custom Controllers**: Update to no longer read `x-org-id` header

**Benefits:**

- Simpler API with single source of truth for tenant context
- Eliminates possibility of mismatched org/project pairs
- Better security through server-side derivation
- Cleaner code with less validation logic

**Before:**

```bash
curl -H "X-Org-ID: abc123" -H "X-Project-ID: xyz789" /api/documents
```

**After:**

```bash
curl -H "X-Project-ID: xyz789" /api/documents
```

See [Migration Guide](./docs/archive/migrations/remove-org-id-header-migration.md) for complete migration instructions.

---

**Database Environment Variables Renamed** (v2.0.0)

All database environment variables have been standardized from `PG*` to `POSTGRES_*` format for consistency with Docker conventions and better clarity.

**Migration Required:**

| Old Variable (deprecated) | New Variable (required) |
| ------------------------- | ----------------------- |
| `PGHOST`                  | `POSTGRES_HOST`         |
| `PGPORT`                  | `POSTGRES_PORT`         |
| `PGUSER`                  | `POSTGRES_USER`         |
| `PGPASSWORD`              | `POSTGRES_PASSWORD`     |
| `PGDATABASE`              | `POSTGRES_DB`           |
| `PGDATABASE_E2E`          | `POSTGRES_DB_E2E`       |

**Action Required:**
Update your `.env` file with new variable names. See `.env.example` for reference.

```bash
# Backup your current config
cp .env .env.backup

# Update variables in .env from PG* to POSTGRES_*
# Use .env.example as template
```

**Impact:**

- All scripts now require `POSTGRES_*` variables
- Configuration schema updated
- Docker compose production deployment uses `POSTGRES_*`
- Tests use `POSTGRES_*` variables
- No backward compatibility - old variables will not work

### Security

- Hardened multi-tenant Graph RLS enforcement:
  - Introduced dedicated non-bypass application role `app_rls` with scoped CRUD grants; automatic post-schema role switch prevents `rolbypassrls` leakage.
  - Dynamic policy purge & deterministic recreation for `kb.graph_objects` / `kb.graph_relationships` (drops legacy permissive `*_isolation` policies) in both full & minimal schema paths.
  - FORCE ROW LEVEL SECURITY enabled on graph tables; per-query GUC application (`app.current_org_id`, `app.current_project_id`, `row_security=on`) ensures policies honored across pooled connections.
  - Policies tightened: tenant-scoped visibility/update when context present; explicit wildcard only when both org & project context empty.
  - Added insert fallback logic leveraging GUCs when org/project not provided to maintain consistent tenancy attribution.
  - Removed verbose debug logging; retained concise RLS enablement confirmation.
  - Tests: `graph-rls.security.spec.ts` validates isolation, wildcard mode, and cross-tenant update blocking (all passing).
  - Secret externalization: Added `APP_RLS_PASSWORD` env var; removed hard-coded credential for `app_rls` role (fallback to previous value if unset for backwards compatibility). Added regression test `graph-rls.policies.spec.ts` asserting exact policy set (guards against drift / reintroduction of permissive policies).
  - Strict verification & fail-fast guard: Added `RLS_POLICY_STRICT` env var. When true, schema ensure (both minimal & full paths) performs canonical policy set validation (exact 8 policies) and fails startup on mismatch. In non-strict mode, mismatches log a warning without aborting (existing regression test still covers drift detection).
  - Automatic password rotation: On each startup, role switch logic issues `ALTER ROLE app_rls PASSWORD <APP_RLS_PASSWORD>` so secret rotation only requires updating the environment + restart (no manual SQL). Fallback password remains for local/dev when env unset.

### Added

- Tests: Centralized deterministic vector helpers (`tests/utils/vector-helpers.ts`) providing `baseVec()` epsilon non‑zero vector (avoids zero‑norm cosine edge cases) now used across controller and service vector specs.
- Tests: Service vector search spec expanded with distance threshold filtering (minScore alias of maxDistance) and combined orgId+projectId filter coverage.
- Refactor: Service-level vector search spec updated to consume shared helper removing duplicated epsilon logic for maintainability.
- Vector Search: Service now directly supports `maxDistance` option (alias for legacy `minScore`, with precedence when both supplied) matching controller DTO semantics; added tests for precedence, zero-dimension query guard, and alias behavior.
- OpenAPI: Regenerated after vector search description / alias precedence updates. New hash: `e04be993c47a792e68baecb677b48013119342c73e6ba4803affb72a646b38bb`.
- Validation: Added range enforcement (0–2) for `minScore`/`maxDistance` in both vector search DTOs plus once-per-process debug warnings when legacy `minScore` used without `maxDistance`.
- Tests: Added OpenAPI alias regression test `tests/openapi/openapi-vector-alias.spec.ts` asserting both `minScore` and `maxDistance` remain documented.
- OpenAPI: Added vector similarity endpoints `/graph/objects/vector-search` (POST) and `/graph/objects/{id}/similar` (GET) plus full‑text search endpoint `/graph/objects/fts` (GET) with `graph:read` scopes. Paths+tags hash updated to `f408826cf4afb53f3cc9d044fd18e5191f89ae75bbdb60d8df80e789f7a82785` and full document hash `879a47133c6d84b0998fb71820c364e16ffc3c34ba8275629280275afd2fcab3`.
- Tests: Introduced `tests/utils/seed-embeddings.ts` helper (deterministic pgvector seeding with slight per-item perturbations) and updated vector controller spec to use non-zero-norm base vectors (tiny epsilon) to ensure cosine distance computations always return rows instead of empty sets when zero vectors would be ignored by pgvector.
- Tests: Relocated service-level vector search spec to `tests/graph/graph-vector.search.spec.ts` and expanded it (ordering + type + labelsAll/labelsAny + keyPrefix) using epsilon-based non‑zero vectors for stable cosine distance behavior.
- Graph object Full-Text Search endpoint `/graph/objects/fts` supporting `q`, `type`, `label`, `branch_id` with websearch syntax and rank ordering.
- Asynchronous embedding pipeline scaffolding:
  - New table `kb.graph_embedding_jobs` (pending|processing|failed|completed) with priority & backoff scheduling.
  - `EmbeddingJobsService` for enqueue/dequeue/markFailed/markCompleted operations.
  - Automatic enqueue on object create / patch when embeddings are enabled and object lacks embedding.
  - Background `EmbeddingWorkerService` that dequeues jobs and computes deterministic placeholder embeddings (sha256 based) – ready for swap with real provider when `GOOGLE_API_KEY` is present.
  - Embedding provider abstraction (`EmbeddingProvider` DI token) with default `DummySha256EmbeddingProvider` allowing future plug-in of real model without altering worker logic.
- Conditional embedding provider selection: `GraphModule` now binds `GoogleVertexEmbeddingProvider` when `EMBEDDING_PROVIDER` is set to `vertex` or `google`; falls back to deterministic dummy otherwise.
- Placeholder `GoogleVertexEmbeddingProvider` implementation hashing content with a distinct salt (`vertex:`) until real HTTP integration is added.
- Real Vertex AI embedding provider HTTP attempt with graceful fallback & deterministic stub. Falls back to hash on network / response errors (logs once).
- `EMBEDDINGS_NETWORK_DISABLED` env flag to force deterministic local embeddings even when a real provider is selected (useful for CI determinism).
- Provider selection tests (`embedding-provider.selection.spec.ts`) and Vertex behavior tests (`embedding-provider.vertex.spec.ts`).

### Environment Variables

- `GOOGLE_API_KEY` – toggles `embeddingsEnabled` feature flag (placeholder implementation currently uses deterministic embeddings regardless, but real provider integration will key off this).
- `EMBEDDING_WORKER_INTERVAL_MS` – polling interval for the worker (default 2000ms).
- `EMBEDDING_WORKER_BATCH` – max jobs claimed per tick (default 5).
- `EMBEDDING_PROVIDER` – select embedding backend (`dummy` | `vertex`/`google`). Defaults to `dummy`.
- `VERTEX_EMBEDDING_MODEL` – (future) Vertex AI model id (default `text-embedding-004`).
- `GOOGLE_VERTEX_PROJECT` / `GOOGLE_VERTEX_LOCATION` – (future) explicit project & region configuration for Vertex calls.
- `EMBEDDINGS_NETWORK_DISABLED` – force dummy/deterministic mode even with `EMBEDDING_PROVIDER=vertex` (skips network calls).
- `APP_RLS_PASSWORD` – password for dedicated non-bypass role `app_rls` used to enforce Row Level Security (RLS) without superuser bypass. If unset, defaults to legacy fallback `app_rls_pw` (set explicitly in production and rotate via restart).

### Notes

- Worker is registered in `GraphModule` and auto-starts when DB is online. Tests can invoke `processBatch()` directly for deterministic behavior.
- Backoff: quadratic (attempt^2 \* baseDelay) capped at 1 hour.

### Added

- Graph objects: Added `fts` (tsvector) column and GIN index `idx_graph_objects_fts` plus placeholder `embedding BYTEA` and `embedding_updated_at TIMESTAMPTZ` columns. Inline lexical FTS vector populated on object create / patch / delete (tombstone) / restore using simple configuration over (type, key, serialized properties). Embedding column intentionally left null pending async embedding worker slice.
- Search scaffolding: Establishes baseline for future hybrid lexical + vector ranking without altering current search API surface.
- Telemetry: Added `graph.expand` in-memory telemetry emission mirroring existing traversal pagination event pattern.
- Tests: Added unit tests for `diffProperties` (added/removed/updated detection, large value hashing, truncation elision) and expand telemetry event shape & filter propagation.
- Relationship search ordering parity: `GET /graph/relationships/search` now supports `order=asc|desc` matching object search semantics (cursor remains created_at of last item in returned page regardless of direction).
- OpenAPI annotations (`@ApiQuery`) added for `order` parameter on object and relationship search endpoints.
- Stability: Branching spec marked sequential to eliminate rare PostgreSQL deadlock during parallel test runs involving advisory locks.
- OpenAPI golden scopes: Added `GET /graph/objects/{id}` to scope contract test (covers both graph:write and graph:read sentinel endpoints now).
- Developer utility: `print:openapi:scopes` script outputs sorted map of `method path -> scopes` to aid intentional updates of golden tests.
- OpenAPI full scope contract freeze: Added `tests/openapi-scope-golden-full.spec.ts` asserting exact mapping of every secured endpoint -> scopes (41 endpoints). Update this only with intentional, documented auth changes.
- Branch merge dry-run relationship parity: `POST /graph/branches/:targetBranchId/merge` now reports relationship diffs alongside objects with per-relationship status: `added`, `unchanged`, `fast_forward`, `conflict`. Summary counts (`relationships_total`, `_unchanged/_added/_fast_forward/_conflict`) added to response schema. Fast-forward detection uses target subset-of-source changed path heuristic mirroring object logic. Conflicts surface overlapping changed path segments with differing terminal hashes.

### Tests

- Added descending and ascending relationship ordering pagination tests ensuring deterministic head selection and cursor paging across directions.
- Updated OpenAPI regression hash after intentional spec surface change (ordering query params). Hash: `1332872eec1ff2abf82f961486b8f77f9d9c0b91b143964d1797f961b95ee9ca`.
- Updated OpenAPI regression hash after restoring deterministic top-level tags (normalization in generation script). New hash: `8fc5d404f141fe752c16f6d5c781db560ed9c69b029e43187e144d9e9203a025`.

### Added

- Graph: Branch merge dry-run endpoint `POST /graph/branches/:targetBranchId/merge` (MVP). Provides classification of divergent objects (unchanged, added, fast_forward, conflict) using content hashes & path overlap heuristic. Execution (write) path intentionally omitted in this phase.
- Feature flag env var: `GRAPH_MERGE_ENUM_HARD_LIMIT` (default 500) limits enumeration of divergent canonical objects during dry-run.

### Notes

- Conflict detection currently treats any overlapping changed path between source and target with differing final content hash as conflict (no LCA path reduction yet). Future iteration will incorporate ancestor-aware diff narrowing.

### Added

- Graph traversal: expanded E2E coverage (direction in/out/both, multi-root dedupe, truncation, filtering) for `POST /graph/traverse`.
- Documentation: Updated `docs/spec/19-dynamic-object-graph.md` with current minimal traversal API (`/graph/traverse`) vs planned `/graph/expand` comparison.

### Added

- Database readiness interceptor returning 503 `upstream-unavailable` when DB reachable but schema incomplete.
- UUID route param validation pipe converting invalid UUIDs to 400 `bad-request` instead of 500 errors.

### Changed

- Tightened `SKIP_DB` semantics: only explicit `true`/`1` values honored to prevent accidental schema skips.
- Standardized validation error envelope across endpoints: `{ error: { code: 'validation-failed', message, details } }`.
- E2E minimal schema path now includes lightweight upgrade pass to create newly introduced membership tables without full drop.
- Ingestion edge cases now map to structured 4xx codes instead of generic 500s.

### Removed

- Temporary self-healing membership table creation logic from `PermissionService` after stabilizing deterministic schema upgrade path.

### Fixed

- Missing membership table errors (42P01) under `E2E_MINIMAL_DB` re-run path resolved via upgrade + ensured extension ordering.
- User profile phone validation test aligned with standardized error envelope (no reliance on deprecated top-level `message`).

### 2025-09-07

- Removed Passkey / WebAuthn custom flow (frontend helpers, backend routes, env vars). Consolidated on Zitadel hosted OIDC only.
- Stubbed then scheduled deletion of legacy `src/zitadel/passwordless.ts` (no runtime imports remain).
- Added tombstone note in `docs/archive/spec/15-passkey-auth.md`.

### 2025-08 (Earlier)

- Initial ingestion server, embeddings, Zitadel OIDC integration.
