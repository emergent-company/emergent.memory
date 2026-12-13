package schemaregistry

// Relationship-type (edge) merge: the object-type merge's primitive applied to
// the other registry (issue #2088).
//
// A relationship type is registered in kb.project_edge_schema_registry, one row
// per (project, installed schema, type_name), while the edges themselves are
// kb.graph_relationships.type. An object-type merge converges objects; it says
// nothing about edges. A project with a legacy edge type beside its catalogue
// counterpart therefore had no path to converge them, which is what this file
// adds:
//
//   - the source type's live registry rows are retired exactly the way an object
//     type is retired (archived spelling, superseded_at, superseded_by the target
//     row, enabled false), so their definitions survive and "what did WORKS_AT
//     become?" is answered by the registry (#1328's shape, applied to edges);
//   - every relationship of the source type, live or superseded, is retyped in
//     place and its properties are rewritten through the caller's explicit map;
//     the pass is paged by id and runs in one transaction, so a failure leaves
//     neither half of the conversion;
//   - the conversion records itself in kb.edge_type_merges /
//     kb.edge_type_merge_relationships, the object ledger's sibling, so the rows
//     it moved can be found (and an unmerge built) after they have become
//     ordinary edges of the target type.
//
// Three relationship-specific differences from the object merge:
//
//   - Edges have no key. `on_key_conflict` therefore has no suffixing meaning and
//     is refused rather than silently ignored.
//   - kb.graph_relationships holds at most one live HEAD per
//     (project, [branch,] type, src, dst) (00034/00354). A live source edge and a
//     live target edge on the same endpoints would collide the moment the source
//     is retyped, and the database would reject the UPDATE. That is a conflict,
//     not something a type rename may decide: the merge refuses it (409) and
//     names the pairs, exactly as the object merge refuses a colliding key. There
//     is no suffix equivalent, because endpoints cannot be renamed.
//   - The registry is per installed schema, so the same relationship type name
//     may be declared by several schemas of one project. Those rows are one edge
//     type to kb.graph_relationships (which stores only a name), so a merge
//     retires every live row of the source name and folds the property sets of
//     all of them into the definition the conversion reads.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

const (
	// edgeMergePageSize bounds the relationships read and written per statement,
	// so a merge over a large type does not build one enormous VALUES list.
	edgeMergePageSize = 500
	// edgeMergeConflictSampleLimit bounds how many individual value conflicts the
	// result lists. The count is always complete.
	edgeMergeConflictSampleLimit = 50
	// edgeMergePairSampleLimit bounds how many colliding endpoint pairs a refusal
	// names.
	edgeMergePairSampleLimit = 5
)

// MergeEdgePairConflict is one live (source, target) endpoint pair held on the
// same branch by both a source edge and a target edge. Retyping the source edge
// would put two live HEADs on one key, which the relationship head index forbids.
type MergeEdgePairConflict struct {
	SrcID    string  `json:"src_id"`
	DstID    string  `json:"dst_id"`
	BranchID *string `json:"branch_id,omitempty"`
}

// MergeRelationshipValueConflict is one relationship that already holds a
// different value under a destination property.
type MergeRelationshipValueConflict struct {
	RelationshipID string `json:"relationship_id"`
	From           string `json:"from"`
	To             string `json:"to"`
}

// MergeEdgeTypeResult is the report an edge merge returns, for both the dry run
// and the applied conversion.
type MergeEdgeTypeResult struct {
	DryRun bool   `json:"dry_run"`
	Source string `json:"source"`
	Target string `json:"target"`
	// SourceRegistryIDs and TargetRegistryIDs are every live row of each name.
	// They are plural because the registry is per installed schema and several
	// schemas may declare one relationship type.
	SourceRegistryIDs []string `json:"source_registry_ids"`
	TargetRegistryIDs []string `json:"target_registry_ids"`

	// Mapping is the request's mapping, normalised (trimmed, defaults applied,
	// identity mappings kept).
	Mapping []MergePropertyMapping `json:"mapping"`
	// SourceProperties is every property the source edge types declare, across
	// all their schemas, sorted. It is what a dry run needs to author the map.
	SourceProperties []string `json:"source_properties,omitempty"`
	// UnmappedSourceProperties are the source properties the target does not
	// offer and the request does not map.
	UnmappedSourceProperties []string `json:"unmapped_source_properties,omitempty"`
	// UnknownSourceProperties are mapped names the source type does not declare.
	UnknownSourceProperties []string `json:"unknown_source_properties,omitempty"`
	// UndeclaredOnTarget are destination names the target type does not declare.
	UndeclaredOnTarget []string `json:"undeclared_on_target,omitempty"`

	// RelationshipCount is the number of live relationships retyped;
	// HistoryRowCount is the number of superseded or soft-deleted rows retyped
	// with them.
	RelationshipCount int `json:"relationship_count"`
	HistoryRowCount   int `json:"history_row_count"`

	// PairConflicts are live endpoint pairs held by both types. Under the default
	// policy they are a refusal; a dry run reports them instead.
	PairConflicts []MergeEdgePairConflict `json:"pair_conflicts,omitempty"`
	// ValueConflicts is sampled; ValueConflictCount is complete.
	ValueConflicts     []MergeRelationshipValueConflict `json:"value_conflicts,omitempty"`
	ValueConflictCount int                              `json:"value_conflict_count,omitempty"`

	// ArchivedTypeNames are the spellings the retired source rows now hold, and
	// SupersededAt is the retirement instant, shared by every source row.
	ArchivedTypeNames []string   `json:"archived_type_names,omitempty"`
	SupersededAt      *time.Time `json:"superseded_at,omitempty"`
	// MergeID names the ledger row this merge wrote.
	MergeID string `json:"merge_id,omitempty"`

	// Reembedded is the number of relationship embedding jobs the merge queued.
	Reembedded int `json:"reembedded,omitempty"`
	// Warnings are post-commit failures the merge cannot retry. The conversion
	// itself is committed.
	Warnings []string `json:"warnings,omitempty"`
}

// edgeRegistryRow is one live edge-registry declaration.
type edgeRegistryRow struct {
	ID         string          `bun:"id"`
	SchemaID   string          `bun:"schema_id"`
	TypeName   string          `bun:"type_name"`
	JSONSchema json.RawMessage `bun:"json_schema"`
}

// edgeRegistrySpelling is one row's spelling and retirement state, read for the
// archived-name probe and the already-retired answer.
type edgeRegistrySpelling struct {
	TypeName     string     `bun:"type_name"`
	SupersededAt *time.Time `bun:"superseded_at"`
	SupersededBy *string    `bun:"superseded_by"`
}

// MergeEdgeType folds the source relationship type into the target type.
//
// The whole conversion is one transaction under the per-project type-tree lock,
// which is the lock every other registry write takes: the retired rows and the
// retyped edges are committed together.
func (r *Repository) MergeEdgeType(ctx context.Context, projectID, userID, typeName string, req *MergeTypeRequest) (*MergeEdgeTypeResult, error) {
	if req == nil {
		return nil, apperror.NewBadRequest("a merge request is required")
	}
	sourceName := strings.TrimSpace(typeName)
	if sourceName == "" {
		return nil, apperror.NewBadRequest("typeName is required")
	}
	targetName := strings.TrimSpace(req.Target)
	if targetName == "" {
		return nil, apperror.NewBadRequest("target is required")
	}
	if strings.EqualFold(sourceName, targetName) {
		return nil, apperror.NewBadRequest(fmt.Sprintf("a relationship type cannot be merged into itself: %q", sourceName))
	}

	mapping, bySource, keyPolicy, valuePolicy, err := normalizeMergeRequest(req)
	if err != nil {
		return nil, err
	}
	if keyPolicy != MergeKeyConflictFail {
		// A relationship has no key, so there is nothing a suffix policy could
		// rewrite. Refusing is honest; accepting it would promise a resolution the
		// merge cannot perform.
		return nil, apperror.NewBadRequest(
			"on_key_conflict does not apply to relationship types: an edge has no key, and a live (source, target) pair held by both types is always refused",
		)
	}

	var result *MergeEdgeTypeResult
	var liveRelationshipIDs []string

	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := r.requireProject(ctx, tx, projectID); err != nil {
			return err
		}
		if err := takeTreeLock(ctx, tx, projectID); err != nil {
			return err
		}

		rows, err := loadLiveEdgeRegistryRows(ctx, tx, projectID)
		if err != nil {
			return err
		}
		sources := liveEdgeRowsNamed(rows, sourceName)
		if len(sources) == 0 {
			// A type that has already been merged is not live. Name what it became
			// instead of reporting an unknown type.
			spellings, err := loadEdgeRegistrySpellings(ctx, tx, projectID)
			if err != nil {
				return err
			}
			if retired, ok := retiredEdgeSpellingRow(spellings, sourceName); ok {
				if became := liveEdgeTypeNameByID(rows, retired.SupersededBy); became != "" {
					return apperror.NewConflict(fmt.Sprintf(
						"relationship type %q was already merged into %q and is archived as %q; run the merge against %q instead",
						sourceName, became, retired.TypeName, became,
					))
				}
				return apperror.NewConflict(fmt.Sprintf(
					"relationship type %q is already retired and is archived as %q; a merge retires its source once, so there is nothing left to convert",
					sourceName, retired.TypeName,
				))
			}
			return apperror.NewNotFound("RelationshipType", sourceName)
		}
		targets := liveEdgeRowsNamed(rows, targetName)
		if len(targets) == 0 {
			return apperror.NewNotFound("RelationshipType", targetName)
		}

		sourceProps := declaredEdgeProperties(sources)
		targetProps := declaredEdgeProperties(targets)
		required := unmappedAgainstTarget(sourceProps, targetProps)
		unmapped := missingMappings(required, bySource)
		unknown := unknownMappings(sourceProps, bySource)
		undeclaredTarget := undeclaredDestinations(targetProps, mapping)

		if !req.DryRun && !req.Force {
			if len(unmapped) > 0 {
				return apperror.NewValidation(fmt.Sprintf(
					"relationship type %q declares %d propert%s the merge does not map: %s; map each one to a target property or mark it drop",
					sourceName, len(unmapped), plural(len(unmapped), "y", "ies"), strings.Join(unmapped, ", "),
				))
			}
			if len(undeclaredTarget) > 0 {
				return apperror.NewValidation(fmt.Sprintf(
					"the target relationship type %q does not declare %s; map each source property onto one the target declares, add the propert%s to %q first, or pass force to write %s undeclared",
					targetName, strings.Join(undeclaredTarget, ", "),
					plural(len(undeclaredTarget), "y", "ies"), targetName,
					plural(len(undeclaredTarget), "value", "values"),
				))
			}
		}

		pairConflicts, err := planEdgePairConflicts(ctx, tx, projectID, sourceName, targetName)
		if err != nil {
			return err
		}
		if !req.DryRun && len(pairConflicts) > 0 {
			return apperror.NewConflict(fmt.Sprintf(
				"%d live relationship(s) connect the same endpoints under both %q and %q and would collide the moment the source is retyped (%s); a live edge head is unique per (branch, source, target, type), so retire or delete the redundant edge(s) first",
				len(pairConflicts), sourceName, targetName, edgePairSample(pairConflicts),
			))
		}

		stats, err := retypeRelationships(ctx, tx, projectID, sourceName, targetName, mapping, valuePolicy, req.DryRun)
		if err != nil {
			return err
		}

		result = &MergeEdgeTypeResult{
			DryRun:                   req.DryRun,
			Source:                   sourceName,
			Target:                   targetName,
			SourceRegistryIDs:        edgeRegistryIDs(sources),
			TargetRegistryIDs:        edgeRegistryIDs(targets),
			Mapping:                  renderMapping(mapping),
			SourceProperties:         sortedKeys(sourceProps),
			UnmappedSourceProperties: unmapped,
			UnknownSourceProperties:  unknown,
			UndeclaredOnTarget:       undeclaredTarget,
			RelationshipCount:        stats.relationships,
			HistoryRowCount:          stats.history,
			PairConflicts:            pairConflicts,
			ValueConflicts:           stats.conflicts,
			ValueConflictCount:       stats.conflictCount,
		}
		if req.DryRun {
			return nil
		}

		spellings, err := loadEdgeRegistrySpellings(ctx, tx, projectID)
		if err != nil {
			return err
		}
		archived, retiredAt, err := archiveEdgeRows(ctx, tx, projectID, sources, targets, spellings)
		if err != nil {
			if errors.Is(err, errTypeRowAlreadyRetired) {
				return apperror.NewConflict(fmt.Sprintf(
					"relationship type %q was retired by another request while the merge ran; the merge has been rolled back, retry to see its current state",
					sourceName,
				))
			}
			return fmt.Errorf("archive relationship type %q: %w", sourceName, err)
		}
		result.ArchivedTypeNames = archived
		result.SupersededAt = &retiredAt

		mergeID, err := recordEdgeMerge(ctx, tx, projectID, userID, edgeMergeLedgerEntry{
			sources:       sources,
			targets:       targets,
			sourceName:    sourceName,
			targetName:    targetName,
			archivedNames: archived,
			mapping:       result.Mapping,
			result:        result,
			members:       stats.members,
		})
		if err != nil {
			return err
		}
		result.MergeID = mergeID
		liveRelationshipIDs = stats.liveIDs
		return nil
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("merge relationship type %s into %s produced no result", sourceName, targetName)
	}
	if result.DryRun {
		return result, nil
	}

	// Everything below is post-commit and best-effort: the conversion is already
	// durable, and failing the request now would report a failure for work that
	// landed.
	if r.enqueuer != nil && len(liveRelationshipIDs) > 0 {
		for start := 0; start < len(liveRelationshipIDs); start += mergeEmbeddingBatchSize {
			end := start + mergeEmbeddingBatchSize
			if end > len(liveRelationshipIDs) {
				end = len(liveRelationshipIDs)
			}
			n, err := r.enqueuer.EnqueueBatchEmbeddings(ctx, liveRelationshipIDs[start:end])
			result.Reembedded += n
			if err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("re-embed %s relationships: %v", result.Target, err))
				break
			}
		}
	} else if r.enqueuer == nil && len(liveRelationshipIDs) > 0 {
		// A relationship's type is part of its embedding text too, so silence here
		// would read as "re-embedded" when the vectors are stale.
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			"embedding is not wired in this deployment: %d retyped relationship(s) were not queued for re-embedding",
			len(liveRelationshipIDs),
		))
	}
	if r.audit != nil {
		if err := r.audit.Log(ctx, graph.LogParams{
			ProjectID:  uuid.MustParse(projectID),
			EventType:  graph.EventTypeMerge,
			EntityType: stringPtr("edge_type"),
			EntityID:   optionalUUID(result.SourceRegistryIDs[0]),
			ObjectType: stringPtr(result.Source),
			ActorType:  "user",
			ActorID:    optionalUUID(userID),
			Metadata: map[string]any{
				"source":               result.Source,
				"target":               result.Target,
				"target_registry_ids":  result.TargetRegistryIDs,
				"archived_type_names":  result.ArchivedTypeNames,
				"relationships":        result.RelationshipCount,
				"history_rows":         result.HistoryRowCount,
				"value_conflict_count": result.ValueConflictCount,
				"mapping":              result.Mapping,
			},
		}); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("write the journal entry: %v", err))
		}
	} else {
		result.Warnings = append(result.Warnings,
			"the journal is not wired in this deployment: the merge was not journalled")
	}
	return result, nil
}

// --- the registry ------------------------------------------------------------

// loadLiveEdgeRegistryRows reads the project's live edge declarations. A
// relationship type declared by several installed schemas yields one row per
// schema.
func loadLiveEdgeRegistryRows(ctx context.Context, q bun.IDB, projectID string) ([]edgeRegistryRow, error) {
	var rows []edgeRegistryRow
	if err := q.NewRaw(`
		SELECT id::text AS id, schema_id::text AS schema_id, type_name, json_schema
		FROM kb.project_edge_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
		ORDER BY created_at, id
	`, projectID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read the project's relationship types: %w", err)
	}
	return rows, nil
}

// loadEdgeRegistrySpellings reads every edge spelling a project holds, live and
// retired. The archived spelling has to avoid collisions with retired spellings
// too, and an already-retired type is invisible to the live read.
func loadEdgeRegistrySpellings(ctx context.Context, q bun.IDB, projectID string) ([]edgeRegistrySpelling, error) {
	var rows []edgeRegistrySpelling
	if err := q.NewRaw(`
		SELECT type_name, superseded_at, superseded_by::text AS superseded_by
		FROM kb.project_edge_schema_registry
		WHERE project_id = ?
		ORDER BY created_at, id
	`, projectID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read the project's relationship type spellings: %w", err)
	}
	return rows, nil
}

// liveEdgeRowsNamed resolves a request spelling against the live rows: the exact
// spelling first, then the folded one, because nothing enforces the stored case
// and a caller may not know it.
func liveEdgeRowsNamed(rows []edgeRegistryRow, name string) []edgeRegistryRow {
	out := make([]edgeRegistryRow, 0, 1)
	for _, row := range rows {
		if row.TypeName == name {
			out = append(out, row)
		}
	}
	if len(out) > 0 {
		return out
	}
	folded := strings.ToLower(name)
	for _, row := range rows {
		if strings.ToLower(row.TypeName) == folded {
			out = append(out, row)
		}
	}
	return out
}

// declaredEdgeProperties is the union of the properties every live declaration
// of one relationship type offers. An edge does not inherit, so this is simply
// the declared set (unlike object types, whose ancestors contribute).
func declaredEdgeProperties(rows []edgeRegistryRow) map[string]struct{} {
	out := make(map[string]struct{})
	for _, row := range rows {
		properties, _ := decodeTypeDefinition(row.JSONSchema)
		for property := range properties {
			out[property] = struct{}{}
		}
	}
	return out
}

// edgeRegistryIDs lists the rows' ids in the order they were read.
func edgeRegistryIDs(rows []edgeRegistryRow) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return out
}

// liveEdgeTypeNameByID answers what a retired row was replaced by, using the live
// rows the caller already read.
func liveEdgeTypeNameByID(rows []edgeRegistryRow, id *string) string {
	if id == nil {
		return ""
	}
	for _, row := range rows {
		if row.ID == *id {
			return row.TypeName
		}
	}
	return ""
}

// retiredEdgeSpellingRow reports the retired row whose archived spelling derives
// from typeName (or is that spelling verbatim). It mirrors the object registry's
// lookup so both retirements answer "already retired" the same way.
func retiredEdgeSpellingRow(spellings []edgeRegistrySpelling, typeName string) (edgeRegistrySpelling, bool) {
	folded := strings.ToLower(typeName)
	for _, row := range spellings {
		if row.SupersededAt == nil {
			continue
		}
		archived := strings.ToLower(row.TypeName)
		if archived == folded || strings.HasPrefix(archived, folded+archiveInfix) {
			return row, true
		}
	}
	return edgeRegistrySpelling{}, false
}

// archiveEdgeRows retires every live row of the source name, in the caller's
// transaction. Each row's superseded_by prefers a target row declared by the same
// schema and falls back to the first target; the ids and archived spellings it
// returns are what the ledger records.
func archiveEdgeRows(
	ctx context.Context,
	tx bun.Tx,
	projectID string,
	sources, targets []edgeRegistryRow,
	spellings []edgeRegistrySpelling,
) ([]string, time.Time, error) {
	taken := make(map[string]struct{}, len(spellings))
	for _, spelling := range spellings {
		taken[strings.ToLower(spelling.TypeName)] = struct{}{}
	}

	retiredAt := time.Now().UTC()
	archivedNames := make([]string, 0, len(sources))
	for _, source := range sources {
		archived, err := archivedTypeName(source.TypeName, source.ID, func(candidate string) bool {
			_, exists := taken[strings.ToLower(candidate)]
			return exists
		})
		if err != nil {
			return nil, time.Time{}, err
		}
		taken[strings.ToLower(archived)] = struct{}{}

		supersededBy := targets[0].ID
		for _, target := range targets {
			if target.SchemaID == source.SchemaID {
				supersededBy = target.ID
				break
			}
		}

		result, err := tx.NewRaw(`
			UPDATE kb.project_edge_schema_registry
			SET type_name = ?, superseded_by = ?::uuid, superseded_at = ?,
			    enabled = false, updated_at = ?
			WHERE project_id = ? AND id = ?::uuid AND superseded_at IS NULL
		`, archived, supersededBy, retiredAt, retiredAt, projectID, source.ID).Exec(ctx)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("failed to retire %s: %w", source.TypeName, err)
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return nil, time.Time{}, fmt.Errorf("%w: %s", errTypeRowAlreadyRetired, source.TypeName)
		}
		archivedNames = append(archivedNames, archived)
	}
	return archivedNames, retiredAt, nil
}

// --- endpoint-pair conflicts -------------------------------------------------

// planEdgePairConflicts reads the live head edges of both types and returns the
// (branch, source, target) pairs both hold. A live head is unique per that tuple,
// so every such pair would be rejected by uq_graph_relationships_head_main/branch
// when the source is retyped.
func planEdgePairConflicts(ctx context.Context, q bun.IDB, projectID, sourceName, targetName string) ([]MergeEdgePairConflict, error) {
	var rows []struct {
		Kind   string `bun:"kind"`
		SrcID  string `bun:"src_id"`
		DstID  string `bun:"dst_id"`
		Branch string `bun:"branch"`
	}
	if err := q.NewRaw(`
		SELECT lower(type) AS kind, src_id::text AS src_id, dst_id::text AS dst_id,
		       coalesce(branch_id::text, '') AS branch
		FROM kb.graph_relationships
		WHERE project_id = ?
		  AND lower(type) IN (lower(?), lower(?))
		  AND supersedes_id IS NULL AND deleted_at IS NULL
		ORDER BY branch, src_id, dst_id, kind
	`, projectID, sourceName, targetName).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read relationship endpoints: %w", err)
	}

	type pair struct {
		branch string
		src    string
		dst    string
	}
	sourceLower := strings.ToLower(sourceName)
	targetLower := strings.ToLower(targetName)
	targetPairs := make(map[pair]struct{}, len(rows))
	sourcePairs := make([]pair, 0, len(rows))
	for _, row := range rows {
		ref := pair{branch: row.Branch, src: row.SrcID, dst: row.DstID}
		switch row.Kind {
		case sourceLower:
			sourcePairs = append(sourcePairs, ref)
		case targetLower:
			targetPairs[ref] = struct{}{}
		}
	}

	conflicts := make([]MergeEdgePairConflict, 0, len(sourcePairs))
	for _, ref := range sourcePairs {
		if _, collides := targetPairs[ref]; !collides {
			continue
		}
		conflicts = append(conflicts, MergeEdgePairConflict{
			SrcID: ref.src, DstID: ref.dst, BranchID: nilIfEmpty(ref.branch),
		})
	}
	return conflicts, nil
}

// edgePairSample renders up to edgeMergePairSampleLimit pairs for a refusal
// message.
func edgePairSample(conflicts []MergeEdgePairConflict) string {
	sample := make([]string, 0, edgeMergePairSampleLimit)
	for i, conflict := range conflicts {
		if i >= edgeMergePairSampleLimit {
			break
		}
		sample = append(sample, fmt.Sprintf("%s -> %s", conflict.SrcID, conflict.DstID))
	}
	if len(conflicts) > len(sample) {
		return strings.Join(sample, ", ") + ", …"
	}
	return strings.Join(sample, ", ")
}

// --- relationship retyping ---------------------------------------------------

// edgeRetypeStats is what one pass over the source type's relationships produced.
type edgeRetypeStats struct {
	relationships int
	history       int
	conflictCount int
	conflicts     []MergeRelationshipValueConflict
	liveIDs       []string
	// members is every retyped row, which is what the ledger records.
	members []string
}

// edgeRelationshipUpdate is one row's new state inside a page write.
type edgeRelationshipUpdate struct {
	ID         string
	Properties json.RawMessage
}

// retypeRelationships walks every row of the source type, rewrites its properties
// through the caller's mapping, and points it at the target type. It pages by id
// so one statement never carries the whole type.
//
// A dry run performs the same reads and computations and writes nothing, so the
// preview and the applied conversion cannot disagree.
func retypeRelationships(
	ctx context.Context,
	tx bun.Tx,
	projectID, sourceName, targetName string,
	mapping []mergeMapping,
	valuePolicy string,
	dryRun bool,
) (*edgeRetypeStats, error) {
	stats := &edgeRetypeStats{}
	cursor := "00000000-0000-0000-0000-000000000000"
	// FOR UPDATE serialises the pass against an edit of a row it is about to
	// rewrite, exactly as the object merge's pass does. A dry run takes no locks.
	lock := ""
	if !dryRun {
		lock = " FOR UPDATE"
	}
	for {
		var rows []struct {
			ID         string          `bun:"id"`
			Properties json.RawMessage `bun:"properties"`
			Live       bool            `bun:"live"`
		}
		// lower(type): nothing normalises the column, so a case variant of the
		// stored spelling is the same type to the registry and must move too.
		if err := tx.NewRaw(`
			SELECT id::text AS id, properties,
			       (supersedes_id IS NULL AND deleted_at IS NULL) AS live
			FROM kb.graph_relationships
			WHERE project_id = ? AND lower(type) = lower(?) AND id > ?::uuid
			ORDER BY id
			LIMIT ?`+lock+`
		`, projectID, sourceName, cursor, edgeMergePageSize).Scan(ctx, &rows); err != nil {
			return nil, fmt.Errorf("read %s relationships: %w", sourceName, err)
		}
		if len(rows) == 0 {
			break
		}
		cursor = rows[len(rows)-1].ID

		updates := make([]edgeRelationshipUpdate, 0, len(rows))
		for _, row := range rows {
			properties, rawConflicts, err := remapProperties(
				"relationship "+row.ID, row.Properties, mapping, valuePolicy)
			if err != nil {
				return nil, err
			}
			stats.conflictCount += len(rawConflicts)
			for _, conflict := range rawConflicts {
				if len(stats.conflicts) < edgeMergeConflictSampleLimit {
					stats.conflicts = append(stats.conflicts, MergeRelationshipValueConflict{
						RelationshipID: row.ID, From: conflict.from, To: conflict.to,
					})
				}
			}
			if valuePolicy == MergeValueConflictFail && len(rawConflicts) > 0 && !dryRun {
				return nil, apperror.NewValidation(fmt.Sprintf(
					"relationship %s already holds a different value for %s (mapped from %s); set on_value_conflict=overwrite or keep_target, run with dry_run to list every conflict, or resolve those relationships by hand first",
					row.ID, rawConflicts[0].to, rawConflicts[0].from,
				))
			}

			if row.Live {
				stats.relationships++
				stats.liveIDs = append(stats.liveIDs, row.ID)
			} else {
				stats.history++
			}
			stats.members = append(stats.members, row.ID)
			updates = append(updates, edgeRelationshipUpdate{ID: row.ID, Properties: properties})
		}
		if dryRun {
			continue
		}
		if err := writeRelationshipPage(ctx, tx, targetName, updates); err != nil {
			if isRelationshipHeadConflict(err) {
				return nil, apperror.NewConflict(fmt.Sprintf(
					"a live relationship connects the same endpoints under both %q and %q; a live edge head is unique per (branch, source, target, type), so retire or delete the redundant edge first",
					sourceName, targetName,
				))
			}
			return nil, err
		}
	}

	if !dryRun {
		// A row created under the source spelling after its page was read is
		// stranded under a type the merge is about to retire. After a complete
		// pass none may remain — live or not: a tombstone left behind is the same
		// hole, one snapshot deeper.
		var stragglers int
		if err := tx.NewRaw(`
			SELECT count(*)
			FROM kb.graph_relationships
			WHERE project_id = ? AND lower(type) = lower(?)
		`, projectID, sourceName).Scan(ctx, &stragglers); err != nil {
			return nil, fmt.Errorf("verify %s relationships moved: %w", sourceName, err)
		}
		if stragglers > 0 {
			return nil, apperror.NewConflict(fmt.Sprintf(
				"%d relationship(s) of type %q were created while the merge ran; the merge has been rolled back, retry it",
				stragglers, sourceName,
			))
		}
	}
	return stats, nil
}

// writeRelationshipPage applies one page as a single UPDATE over a VALUES list.
func writeRelationshipPage(ctx context.Context, tx bun.Tx, targetName string, updates []edgeRelationshipUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	var query strings.Builder
	args := make([]any, 0, 1+2*len(updates))
	// The SET placeholder is rendered before the VALUES list, so its argument has
	// to be first.
	args = append(args, targetName)
	query.WriteString(`UPDATE kb.graph_relationships AS r
		SET type = ?, properties = v.props::jsonb
		FROM (VALUES `)
	for i, update := range updates {
		if i > 0 {
			query.WriteString(", ")
		}
		query.WriteString("(?::uuid, ?::jsonb)")
		args = append(args, update.ID, string(update.Properties))
	}
	query.WriteString(") AS v(id, props) WHERE r.id = v.id")
	result, err := tx.NewRaw(query.String(), args...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("retype relationships to %s: %w", targetName, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("retype relationships to %s: read the written row count: %w", targetName, err)
	}
	if affected != int64(len(updates)) {
		return fmt.Errorf("retype relationships to %s: wrote %d of %d rows", targetName, affected, len(updates))
	}
	return nil
}

// isRelationshipHeadConflict reports whether err is the live-head uniqueness
// violation (00034/00354), which a concurrent writer can still produce between
// the conflict plan and the write.
func isRelationshipHeadConflict(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pgErr.Code != "23505" {
		return false
	}
	return pgErr.ConstraintName == "uq_graph_relationships_head_main" ||
		pgErr.ConstraintName == "uq_graph_relationships_head_branch"
}

// --- the edge-merge ledger ---------------------------------------------------

// edgeMergeLedgerEntry is what one edge merge records about itself.
type edgeMergeLedgerEntry struct {
	sources       []edgeRegistryRow
	targets       []edgeRegistryRow
	sourceName    string
	targetName    string
	archivedNames []string
	mapping       []MergePropertyMapping
	result        *MergeEdgeTypeResult
	members       []string
}

// recordEdgeMerge writes the conversion's ledger row and its edge membership in
// the caller's transaction, and returns the new merge id.
func recordEdgeMerge(
	ctx context.Context,
	tx bun.Tx,
	projectID, userID string,
	entry edgeMergeLedgerEntry,
) (string, error) {
	sourceArray, sourceArgs := uuidArrayExpr(edgeRegistryIDs(entry.sources))
	targetArray, targetArgs := uuidArrayExpr(edgeRegistryIDs(entry.targets))
	archivedArray, archivedArgs := textArrayExpr(entry.archivedNames)

	args := make([]any, 0, 4+len(sourceArgs)+len(targetArgs)+len(archivedArgs))
	args = append(args, projectID)
	args = append(args, sourceArgs...)
	args = append(args, targetArgs...)
	args = append(args, entry.sourceName, entry.targetName)
	args = append(args, archivedArgs...)
	args = append(args, string(mustMarshalJSON(entry.mapping)),
		entry.result.RelationshipCount, entry.result.HistoryRowCount, optionalUUID(userID))

	var mergeID string
	if err := tx.NewRaw(`
		INSERT INTO kb.edge_type_merges
			(project_id, source_registry_ids, target_registry_ids, source_type_name,
			 target_type_name, archived_type_names, mapping, relationship_count,
			 history_row_count, created_by)
		VALUES (?::uuid, `+sourceArray+`, `+targetArray+`, ?, ?, `+archivedArray+`,
		        ?::jsonb, ?, ?, ?)
		RETURNING id::text
	`, args...).Scan(ctx, &mergeID); err != nil {
		return "", fmt.Errorf("record the merge of %s into %s: %w", entry.sourceName, entry.targetName, err)
	}

	for start := 0; start < len(entry.members); start += edgeMergePageSize {
		end := start + edgeMergePageSize
		if end > len(entry.members) {
			end = len(entry.members)
		}
		page := entry.members[start:end]
		var query strings.Builder
		pageArgs := make([]any, 0, 2*len(page))
		query.WriteString(`
			INSERT INTO kb.edge_type_merge_relationships (merge_id, relationship_id)
			VALUES `)
		for i, relationshipID := range page {
			if i > 0 {
				query.WriteString(", ")
			}
			query.WriteString("(?::uuid, ?::uuid)")
			pageArgs = append(pageArgs, mergeID, relationshipID)
		}
		if _, err := tx.NewRaw(query.String(), pageArgs...).Exec(ctx); err != nil {
			return "", fmt.Errorf("record the relationships the merge of %s retyped: %w", entry.sourceName, err)
		}
	}
	return mergeID, nil
}

// uuidArrayExpr renders an ARRAY[...] expression for the given ids, with one
// placeholder per id, so a multi-row value is bound element by element rather
// than through a driver-specific array encoding.
func uuidArrayExpr(ids []string) (string, []any) {
	if len(ids) == 0 {
		return "'{}'::uuid[]", nil
	}
	parts := make([]string, 0, len(ids))
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, "?::uuid")
		args = append(args, id)
	}
	return "ARRAY[" + strings.Join(parts, ", ") + "]", args
}

// textArrayExpr is uuidArrayExpr for a text[] column.
func textArrayExpr(values []string) (string, []any) {
	if len(values) == 0 {
		return "'{}'::text[]", nil
	}
	parts := make([]string, 0, len(values))
	args := make([]any, 0, len(values))
	for _, value := range values {
		parts = append(parts, "?")
		args = append(args, value)
	}
	return "ARRAY[" + strings.Join(parts, ", ") + "]::text[]", args
}
