## 1. Type-phase catalog hints

- [x] 1.1 Keep the loaded catalog on the discovery service (`SetCatalog`) alongside the flattened taxonomy
- [x] 1.2 Add `catalogHintsForBatch`: bounded query (purpose + filenames + 600 runes/doc, 4000-rune cap), lexical resolve, installed-type dedupe, 15-hint cap
- [x] 1.3 Render the hint section in `buildTypeDiscoveryPrompt` with name, catalog parent and description
- [x] 1.4 Gate hints with `DISCOVERY_CATALOG_HINTS` (default on)

## 2. Canonicalise before relationship discovery

- [x] 2.1 Read the project's registered types and current discovered pack before the relationship phase
- [x] 2.2 Run the semantic type merge before `discoverRelationships`, so the prompt and endpoints name canonical types
- [x] 2.3 Keep the reconcile step after relationship discovery

## 3. Catalog parent projection

- [x] 3.1 Add `DiscoveredType.Parent` and carry it through `mergeDiscoveredTypes`
- [x] 3.2 Set the parent from the catalog by name or alias, only for types the project does not already hold
- [x] 3.3 Write `parent` into the pack definition from `typesToObjectSchemas` and into the stored refined types
- [x] 3.4 Pin that the install tree gate validates and projects the declared parent

## 4. Relationship normalisation correctness

- [x] 4.1 Index catalog relationships by name, keeping every declared endpoint pair
- [x] 4.2 Apply the alias rename only when the declared pair matches the discovered pair (single or plural endpoints)
- [x] 4.3 Union endpoint lists when two pairs normalise onto one relationship name
- [x] 4.4 Log a skipped rename at debug level
- [x] 4.5 Union a prior pack's endpoints into the new definition at reconcile instead of replacing it
- [x] 4.6 Carry the parent through the MCP finalize adapter

## 5. Apply endpoint pruning

- [x] 5.1 Narrow relationship endpoint lists to the accepted types instead of requiring every endpoint to be accepted
- [x] 5.2 Preserve the singular/plural shape when writing the pruned endpoints back
- [x] 5.3 Update the apply tests and add the multi-endpoint and singular-shape cases
- [x] 5.4 Drop the unconsumed singular/plural sibling key so the pruned value cannot be undercut
- [x] 5.5 Re-read registered types and the current pack immediately before the pack write

## 6. Verification

- [x] 6.1 `gofmt -w` changed directories
- [x] 6.2 `go build ./apps/server/... ./apps/cli/...`
- [x] 6.3 `go vet ./apps/server/domain/discoveryjobs/...`
- [x] 6.4 `go test ./apps/server/domain/discoveryjobs/... ./apps/server/domain/catalog/... ./apps/server/domain/blueprints/...`
- [x] 6.5 `openspec validate discovery-catalog-hints`
