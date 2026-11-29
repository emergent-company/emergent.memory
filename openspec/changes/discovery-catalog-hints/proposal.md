## Why

The built-in catalog already owns the canonical type and relationship vocabulary, but discovery only consulted it *after* the model had invented names: the type-phase prompt listed the project's installed types and nothing else, so a corpus about films proposed `Film` next to the catalog's `Movie` and alignment had to undo the name. Two consequences followed from the same ordering:

- The relationship phase ran before the semantic type merge, so the relationship prompt listed invented near-duplicates (with none of the catalog properties a canonical type adopts) and the stored edges named types the merge was about to replace.
- A discovered type that aligned onto a catalog type still installed as a child of the reserved root, because discovery never declared a parent. The install tree gate added in #1318/#1333 validates and projects a declared parent, so the catalog's hierarchy — the reason the catalog defines one — never reached the registry.

The relationship side had two correctness gaps of its own: the deterministic alias pass renamed an invented edge onto a catalog name without checking the catalog declares that name *for that endpoint pair*, and the pack's relationship map is keyed by name, so two pairs normalising onto one name silently overwrote each other. Apply-time endpoint filtering had the mirror problem: it treated a relationship's endpoint list as a conjunction, dropping any multi-endpoint catalog relationship whose subtypes were not all accepted in the same run.

## What Changes

- **Type-phase catalog hints.** Before each batch's prompt is built, the batch's purpose, filenames and opening text are lexically resolved against the catalog; up to 15 canonical types the project does not already hold are offered to the model with their parent, so it reuses a canonical name instead of inventing one. `DISCOVERY_CATALOG_HINTS` (default on) disables it.
- **Canonicalise before the relationship phase.** The project read and the semantic type merge move before relationship discovery, so the relationship prompt and every stored endpoint name canonical types, and read the catalog properties a canonical type adopts.
- **Parent projection.** A discovered type that names (or is an alias of) a catalog type the project does not own is installed under the catalog's parent, which the install tree gate then validates and projects. A type the project already holds keeps the edge it shaped.
- **Endpoint-aware relationship normalisation.** The alias pass applies only when the catalog declares the canonical name for the discovered endpoint pair; otherwise the invented name is kept (and logged at debug) instead of asserting an edge the catalog does not have.
- **Multi-pair relationship schemas.** Two discovered pairs that normalise onto one catalog name union their endpoint lists in the installed pack rather than overwriting, and the reconcile unions a prior run's endpoints into the new definition instead of replacing it (the pack is keyed by name).
- **Pre-write state re-read.** The registered-type and current-pack read happens again immediately before the pack write, so an apply that lands while the relationship phase runs is converged onto rather than overwritten from a pre-apply snapshot.
- **Apply endpoint pruning.** Endpoint lists are narrowed to the accepted types (a dropped endpoint is removed; the edge is dropped only when a side empties), so a multi-endpoint relationship survives an incremental apply. A definition carrying both the singular and plural spelling loses the unconsumed one, so the pruned value cannot be undercut.
- **MCP finalize keeps the parent.** The MCP finalize adapter carries the type's parent, so a pack finalized over MCP keeps the catalog tree edge.

## Capabilities

### New Capabilities

- `discovery-catalog-alignment`: discovery's use of the built-in catalog as the canonical vocabulary in the type phase, the ordering of canonicalisation before relationship discovery, catalog-parent projection, and endpoint-aware relationship normalisation.

### Modified Capabilities

<!-- none — the catalog itself is unchanged; this is how discovery consumes it -->

## Impact

- `apps/server/domain/discoveryjobs/catalog_shape.go` — new: hints, parent application, relationship pair index
- `apps/server/domain/discoveryjobs/service.go` — hint section in the type prompt, merge before relationships, pre-write state re-read, parent in the pack definition, endpoint-aware normalisation, unioned relationship schemas (in-run and against the prior pack)
- `apps/server/domain/discoveryjobs/module.go` — keep the loaded catalog on the service; `DISCOVERY_CATALOG_HINTS`
- `apps/server/domain/discoveryjobs/dto.go` — `DiscoveredType.Parent`
- `apps/server/domain/discoveryjobs/apply.go` — endpoint lists pruned, not required to be wholly accepted
- Tests: `catalog_shape_test.go` (new), `relationship_taxonomy_test.go`, `type_similarity_test.go`, `apply_bootstrap_test.go`
