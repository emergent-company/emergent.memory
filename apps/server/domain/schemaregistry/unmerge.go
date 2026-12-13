package schemaregistry

// Undoing an object-type merge from its ledger (issue #2087).
//
// A merge is a data conversion: every object of the source type is retyped and
// its properties are rewritten through an operator-authored mapping, and the
// source row is retired. The objects are afterwards ordinary objects of the
// target type — indistinguishable from ones that were always there — so the
// ledger (`kb.object_type_merges` + `kb.object_type_merge_objects`, migration
// 00357) is the only record of which rows the conversion moved and what the
// mapping was. This file is the operation that reads it back.
//
// What can be restored exactly:
//
//   - the objects' type, for a member the merge retyped;
//   - a mapped property's value, through the inverse of the recorded mapping
//     (the merge moved `from` to `to`, so the unmerge moves `to` back to `from`);
//   - a key the merge renamed to resolve a collision, from `previous_key`;
//   - the archived registry row, under its original spelling and live again.
//
// What cannot, and is reported rather than guessed:
//
//   - a property the merge dropped: the ledger stores the mapping, not an "as
//     merged" snapshot, so the value is gone;
//   - a value a merge value-conflict discarded (the target already held a
//     different value under the destination, so the source value was dropped).
//     The ledger records the mapping but not which objects conflicted, and an
//     inverse over a kept target value would move that value onto the source
//     property name — a new lie. Such an object is one the operator has to
//     review; the response names the mapping so the ambiguity is visible.
//
// The one refusal is the same reason: because there is no snapshot, an inverse
// mapping applied over an object edited *after* the merge would silently convert
// that later edit too. A member written after the merge therefore refuses the
// unmerge (409), and a dry run reports the members instead of refusing so the
// operator can see what has moved on. Refusing is the honest default.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// UnmergeTypeRequest is the body of an unmerge. Everything the operation needs
// is on the merge's ledger row, so the body carries only the dry run.
type UnmergeTypeRequest struct {
	// DryRun computes and reports what an unmerge would restore without writing
	// anything. Members written since the merge are reported in EditedObjects
	// instead of refusing, so the preview names them.
	DryRun bool `json:"dry_run,omitempty"`
}

// UnmergeMemberRef names one member of a merge the unmerge cannot restore
// because it was written after the merge.
type UnmergeMemberRef struct {
	ObjectID string  `json:"object_id"`
	Key      *string `json:"key,omitempty"`
}

// UnmergeKeyRestore is one member whose key the unmerge puts back: the merge
// renamed it to resolve a live-key collision, and `previous_key` is the key it
// held before.
type UnmergeKeyRestore struct {
	ObjectID    string `json:"object_id"`
	PreviousKey string `json:"previous_key"`
	CurrentKey  string `json:"current_key"`
}

// UnmergeTypeResult is the report an unmerge returns, for both the dry run and
// the applied reversal.
type UnmergeTypeResult struct {
	DryRun           bool   `json:"dry_run"`
	MergeID          string `json:"merge_id"`
	Source           string `json:"source"`
	Target           string `json:"target"`
	SourceRegistryID string `json:"source_registry_id"`
	TargetRegistryID string `json:"target_registry_id"`
	// ArchivedTypeName is the spelling the source row held while it was retired.
	ArchivedTypeName string `json:"archived_type_name"`
	// Mapping is the conversion the ledger recorded, which the unmerge inverts.
	Mapping []MergePropertyMapping `json:"mapping"`
	// UnrestorableProperties are the source properties the merge dropped. The
	// ledger holds no snapshot of their values, so they are not restored.
	UnrestorableProperties []string `json:"unrestorable_properties,omitempty"`

	// ObjectCount is the number of live objects restored; HistoryRowCount is the
	// number of superseded or soft-deleted rows restored with them.
	ObjectCount     int `json:"object_count"`
	HistoryRowCount int `json:"history_row_count"`

	KeyRestores []UnmergeKeyRestore `json:"key_restores,omitempty"`
	// EditedObjects are members written after the merge. A non-empty list
	// refuses an applied unmerge; a dry run reports them and writes nothing.
	EditedObjects []UnmergeMemberRef `json:"edited_objects,omitempty"`

	// UnmergedAt is set by an applied unmerge: the ledger row now carries it and
	// no longer describes a conversion in effect.
	UnmergedAt *time.Time `json:"unmerged_at,omitempty"`

	// Reembedded is the number of live objects queued for re-embedding.
	Reembedded int `json:"reembedded,omitempty"`
	// Warnings are post-commit failures the unmerge cannot retry: a re-embed
	// enqueue or a journal write. The restoration itself is committed.
	Warnings []string `json:"warnings,omitempty"`
}

// unmergeLedger is the header row an unmerge reads.
type unmergeLedger struct {
	ID               string          `bun:"id"`
	SourceRegistryID string          `bun:"source_registry_id"`
	TargetRegistryID string          `bun:"target_registry_id"`
	SourceTypeName   string          `bun:"source_type_name"`
	TargetTypeName   string          `bun:"target_type_name"`
	ArchivedTypeName string          `bun:"archived_type_name"`
	Mapping          json.RawMessage `bun:"mapping"`
	CreatedAt        time.Time       `bun:"created_at"`
	UnmergedAt       *time.Time      `bun:"unmerged_at"`
}

// unmergeMember is one row the merge retyped, with the state the unmerge reads.
type unmergeMember struct {
	ID          string          `bun:"id"`
	Key         *string         `bun:"key"`
	PreviousKey *string         `bun:"previous_key"`
	Properties  json.RawMessage `bun:"properties"`
	UpdatedAt   time.Time       `bun:"updated_at"`
	Live        bool            `bun:"live"`
}

// unmergeObjectUpdate is one row's restored state inside a page write.
type unmergeObjectUpdate struct {
	ID         string
	Key        *string
	Properties json.RawMessage
}

// UnmergeType undoes the conversion a merge recorded.
//
// The whole reversal is one transaction under the same per-project type-tree
// lock the merge takes: the objects' types, properties and keys, and the
// registry row that becomes live again, are committed together, so a failed
// unmerge leaves neither half of it.
func (r *Repository) UnmergeType(ctx context.Context, projectID, userID, mergeID string, req *UnmergeTypeRequest) (*UnmergeTypeResult, error) {
	if req == nil {
		req = &UnmergeTypeRequest{}
	}
	parsedID, err := uuid.Parse(strings.TrimSpace(mergeID))
	if err != nil {
		return nil, apperror.NewBadRequest(fmt.Sprintf("mergeId %q is not a UUID", mergeID))
	}
	mergeUUID := parsedID.String()

	var result *UnmergeTypeResult
	var liveObjectIDs []string

	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := r.requireProject(ctx, tx, projectID); err != nil {
			return err
		}
		if err := takeTreeLock(ctx, tx, projectID); err != nil {
			return err
		}

		ledger, err := loadUnmergeLedger(ctx, tx, projectID, mergeUUID)
		if err != nil {
			return err
		}
		if ledger.UnmergedAt != nil {
			return apperror.NewConflict(fmt.Sprintf(
				"merge %s was already unmerged at %s; the conversion it recorded is no longer in effect",
				ledger.ID, ledger.UnmergedAt.UTC().Format(time.RFC3339),
			))
		}
		mapping, err := decodeLedgerMapping(ledger)
		if err != nil {
			return err
		}
		inverse := invertMergeMapping(mapping)

		if err := requireMergeStateRestorable(ctx, tx, projectID, ledger); err != nil {
			return err
		}

		members, err := loadUnmergeMembers(ctx, tx, ledger.ID, !req.DryRun)
		if err != nil {
			return err
		}

		result = &UnmergeTypeResult{
			DryRun:                 req.DryRun,
			MergeID:                ledger.ID,
			Source:                 ledger.SourceTypeName,
			Target:                 ledger.TargetTypeName,
			SourceRegistryID:       ledger.SourceRegistryID,
			TargetRegistryID:       ledger.TargetRegistryID,
			ArchivedTypeName:       ledger.ArchivedTypeName,
			Mapping:                mapping,
			UnrestorableProperties: droppedProperties(mapping),
		}

		updates := make([]unmergeObjectUpdate, 0, len(members))
		for _, member := range members {
			if member.UpdatedAt.After(ledger.CreatedAt) {
				result.EditedObjects = append(result.EditedObjects, UnmergeMemberRef{
					ObjectID: member.ID,
					Key:      member.Key,
				})
				continue
			}
			properties, err := restoreObjectProperties(member.ID, member.Key, member.Properties, inverse)
			if err != nil {
				return err
			}
			key := member.Key
			if member.PreviousKey != nil {
				key = member.PreviousKey
				result.KeyRestores = append(result.KeyRestores, UnmergeKeyRestore{
					ObjectID:    member.ID,
					PreviousKey: *member.PreviousKey,
					CurrentKey:  derefString(member.Key),
				})
			}
			if member.Live {
				result.ObjectCount++
				liveObjectIDs = append(liveObjectIDs, member.ID)
			} else {
				result.HistoryRowCount++
			}
			updates = append(updates, unmergeObjectUpdate{ID: member.ID, Key: key, Properties: properties})
		}

		if len(result.EditedObjects) > 0 {
			if req.DryRun {
				return nil
			}
			return apperror.NewConflict(fmt.Sprintf(
				"%d object(s) this merge retyped were written after the merge; the ledger has no \"as merged\" snapshot, so applying the inverse mapping over a later edit would convert that edit too. Resolve %s by hand first, or run with dry_run to list every one",
				len(result.EditedObjects), describeObjectRefs(result.EditedObjects),
			))
		}
		if req.DryRun {
			return nil
		}

		unmergedAt := time.Now().UTC()
		if err := restoreArchiveRow(ctx, tx, projectID, ledger); err != nil {
			return err
		}
		for start := 0; start < len(updates); start += mergeObjectPageSize {
			end := start + mergeObjectPageSize
			if end > len(updates) {
				end = len(updates)
			}
			if err := writeUnmergePage(ctx, tx, ledger.SourceTypeName, updates[start:end]); err != nil {
				return err
			}
		}
		if err := recordUnmerge(ctx, tx, ledger.ID, userID, unmergedAt); err != nil {
			return err
		}
		result.UnmergedAt = &unmergedAt
		return nil
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("unmerge of %s produced no result", mergeID)
	}
	if result.DryRun {
		return result, nil
	}

	// Everything below is post-commit and best-effort, exactly as in the merge:
	// the restoration is already durable, and failing the request now would
	// report a failure for work that landed. Each failure is surfaced in
	// Warnings instead.
	if r.enqueuer != nil && len(liveObjectIDs) > 0 {
		for start := 0; start < len(liveObjectIDs); start += mergeEmbeddingBatchSize {
			end := start + mergeEmbeddingBatchSize
			if end > len(liveObjectIDs) {
				end = len(liveObjectIDs)
			}
			n, err := r.enqueuer.EnqueueBatchEmbeddings(ctx, liveObjectIDs[start:end])
			result.Reembedded += n
			if err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("re-embed %s objects: %v", result.Source, err))
				break
			}
		}
	} else if r.enqueuer == nil && len(liveObjectIDs) > 0 {
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			"embedding is not wired in this deployment: %d restored object(s) were not queued for re-embedding",
			len(liveObjectIDs),
		))
	}
	if r.audit != nil {
		if err := r.audit.Log(ctx, graph.LogParams{
			ProjectID:  uuid.MustParse(projectID),
			EventType:  graph.EventTypeUnmerge,
			EntityType: stringPtr("object_type"),
			EntityID:   optionalUUID(result.SourceRegistryID),
			ObjectType: stringPtr(result.Source),
			ActorType:  "user",
			ActorID:    optionalUUID(userID),
			Metadata: map[string]any{
				"merge_id":           result.MergeID,
				"source":             result.Source,
				"target":             result.Target,
				"archived_type_name": result.ArchivedTypeName,
				"objects":            result.ObjectCount,
				"history_rows":       result.HistoryRowCount,
				"mapping":            result.Mapping,
			},
		}); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("write the journal entry: %v", err))
		}
	} else {
		result.Warnings = append(result.Warnings,
			"the journal is not wired in this deployment: the unmerge was not journalled")
	}
	return result, nil
}

// loadUnmergeLedger reads the merge header the caller named, if it belongs to
// this project. A merge id from another project is reported as not found rather
// than leaking that it exists.
func loadUnmergeLedger(ctx context.Context, q bun.IDB, projectID, mergeID string) (*unmergeLedger, error) {
	var ledger unmergeLedger
	err := q.NewRaw(`
		SELECT id::text AS id,
		       source_registry_id::text AS source_registry_id,
		       target_registry_id::text AS target_registry_id,
		       source_type_name, target_type_name, archived_type_name,
		       mapping, created_at, unmerged_at
		FROM kb.object_type_merges
		WHERE id = ?::uuid AND project_id = ?::uuid
	`, mergeID, projectID).Scan(ctx, &ledger)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperror.NewNotFound("Merge", mergeID)
	}
	if err != nil {
		return nil, fmt.Errorf("read the merge ledger row %s: %w", mergeID, err)
	}
	return &ledger, nil
}

// decodeLedgerMapping turns the recorded mapping back into the normalised shape
// the merge validated, so the inverse is computed from exactly what ran.
func decodeLedgerMapping(ledger *unmergeLedger) ([]MergePropertyMapping, error) {
	var mapping []MergePropertyMapping
	if len(ledger.Mapping) > 0 {
		if err := json.Unmarshal(ledger.Mapping, &mapping); err != nil {
			return nil, fmt.Errorf("read the mapping merge %s recorded: %w", ledger.ID, err)
		}
	}
	if mapping == nil {
		mapping = []MergePropertyMapping{}
	}
	return mapping, nil
}

// invertMergeMapping is the mapping that undoes the one the merge applied: every
// move `from -> to` becomes `to -> from`. Drops and identity entries have no
// inverse: a dropped value is gone, and `a -> a` moved nothing.
func invertMergeMapping(mapping []MergePropertyMapping) []mergeMapping {
	inverse := make([]mergeMapping, 0, len(mapping))
	for _, m := range mapping {
		if m.Drop || m.From == m.To || m.From == "" || m.To == "" {
			continue
		}
		inverse = append(inverse, mergeMapping{from: m.To, to: m.From})
	}
	return inverse
}

// droppedProperties names the source properties the merge dropped, sorted. They
// are reported because an unmerge cannot bring their values back.
func droppedProperties(mapping []MergePropertyMapping) []string {
	out := make([]string, 0, len(mapping))
	for _, m := range mapping {
		if m.Drop {
			out = append(out, m.From)
		}
	}
	sort.Strings(out)
	return out
}

// requireMergeStateRestorable refuses an unmerge whose registry state has moved
// on since the merge, before any object is touched.
func requireMergeStateRestorable(ctx context.Context, q bun.IDB, projectID string, ledger *unmergeLedger) error {
	// The target has to be live: restoring objects of the source spelling onto a
	// target that has itself been merged or retired would leave two conversions
	// half in effect.
	var targetName string
	err := q.NewRaw(`
		SELECT type_name
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND id = ?::uuid AND superseded_at IS NULL
	`, projectID, ledger.TargetRegistryID).Scan(ctx, &targetName)
	if errors.Is(err, sql.ErrNoRows) {
		return apperror.NewConflict(fmt.Sprintf(
			"the target type %q of merge %s is no longer live (it was retired, deleted or merged since); unmerging would restore objects onto a type the project no longer offers",
			ledger.TargetTypeName, ledger.ID,
		))
	}
	if err != nil {
		return fmt.Errorf("read the merge target %s: %w", ledger.TargetRegistryID, err)
	}

	// The archived row must still be the one this merge left behind: same id,
	// same archived spelling, still retired. Anything else means the row moved on
	// and restoring it here would resurrect a state nobody asked for.
	var archived struct {
		TypeName     string  `bun:"type_name"`
		SupersededBy *string `bun:"superseded_by"`
	}
	err = q.NewRaw(`
		SELECT type_name, superseded_by::text AS superseded_by
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND id = ?::uuid AND superseded_at IS NOT NULL
	`, projectID, ledger.SourceRegistryID).Scan(ctx, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return apperror.NewConflict(fmt.Sprintf(
			"the archived row merge %s retired (id %s) is gone; the conversion cannot be undone from the registry",
			ledger.ID, ledger.SourceRegistryID,
		))
	}
	if err != nil {
		return fmt.Errorf("read the archived row %s: %w", ledger.SourceRegistryID, err)
	}
	if archived.TypeName != ledger.ArchivedTypeName || archived.SupersededBy == nil || *archived.SupersededBy != ledger.TargetRegistryID {
		return apperror.NewConflict(fmt.Sprintf(
			"the row merge %s retired no longer holds the state it left behind (expected %q superseded by %s); the conversion cannot be undone safely",
			ledger.ID, ledger.ArchivedTypeName, ledger.TargetRegistryID,
		))
	}

	// The original spelling has to be free: the live uniqueness index folds case,
	// so a type declared under that spelling since the merge is a real conflict.
	var liveClash int
	if err := q.NewRaw(`
		SELECT count(*)
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
	`, projectID, ledger.SourceTypeName).Scan(ctx, &liveClash); err != nil {
		return fmt.Errorf("check the spelling %s is free: %w", ledger.SourceTypeName, err)
	}
	if liveClash > 0 {
		return apperror.NewConflict(fmt.Sprintf(
			"a live type is now spelled %q; the archived row cannot take its old spelling back. Rename or merge the type that holds it first",
			ledger.SourceTypeName,
		))
	}

	// No live object may hold the source spelling: the merge retyped every row,
	// so one that does was created afterwards, outside the conversion. Its key
	// could also collide with a key this unmerge puts back.
	var stray int
	if err := q.NewRaw(`
		SELECT count(*)
		FROM kb.graph_objects
		WHERE project_id = ? AND lower(type) = lower(?) AND deleted_at IS NULL
	`, projectID, ledger.SourceTypeName).Scan(ctx, &stray); err != nil {
		return fmt.Errorf("check no object still holds the type %s: %w", ledger.SourceTypeName, err)
	}
	if stray > 0 {
		return apperror.NewConflict(fmt.Sprintf(
			"%d object(s) hold the type %q again, which the merge had removed; they were created after the merge and are not part of its ledger. Resolve them before unmerging",
			stray, ledger.SourceTypeName,
		))
	}
	return nil
}

// loadUnmergeMembers reads every row the merge retyped, with its pre-merge key
// where the merge renamed one. FOR UPDATE is what makes the pass serialise
// against an edit of a row it is about to restore (a dry run takes no locks).
func loadUnmergeMembers(ctx context.Context, q bun.IDB, mergeID string, lock bool) ([]unmergeMember, error) {
	locking := ""
	if lock {
		locking = " FOR UPDATE OF o"
	}
	var rows []unmergeMember
	if err := q.NewRaw(`
		SELECT o.id::text AS id, o.key, m.previous_key, o.properties, o.updated_at,
		       (o.supersedes_id IS NULL AND o.deleted_at IS NULL) AS live
		FROM kb.object_type_merge_objects m
		JOIN kb.graph_objects o ON o.id = m.object_id
		WHERE m.merge_id = ?::uuid
		ORDER BY o.id`+locking+`
	`, mergeID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read the objects merge %s retyped: %w", mergeID, err)
	}
	return rows, nil
}

// restoreObjectProperties applies the inverse mapping to one object's property
// object. Only the mapped keys are read or written: everything else on the
// object rides along untouched, the same contract the merge holds.
func restoreObjectProperties(objectID string, key *string, raw json.RawMessage, inverse []mergeMapping) (json.RawMessage, error) {
	if len(inverse) == 0 {
		return raw, nil
	}
	if len(raw) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if string(raw) == "null" {
		return raw, nil
	}
	var properties map[string]json.RawMessage
	if err := json.Unmarshal(raw, &properties); err != nil {
		return nil, apperror.NewValidation(fmt.Sprintf(
			"object %s has properties that are not a JSON object, so the unmerge cannot restore them; repair that object first",
			describeObject(objectID, key),
		))
	}
	if properties == nil {
		properties = map[string]json.RawMessage{}
	}
	changed := false
	for _, m := range inverse {
		value, present := properties[m.from]
		if !present {
			continue
		}
		properties[m.to] = value
		delete(properties, m.from)
		changed = true
	}
	if !changed {
		return raw, nil
	}
	encoded, err := json.Marshal(properties)
	if err != nil {
		return nil, apperror.NewInternal("encode unmerged object properties", err)
	}
	return encoded, nil
}

// restoreArchiveRow makes the archived registry row live again under its
// original spelling.
func restoreArchiveRow(ctx context.Context, q bun.IDB, projectID string, ledger *unmergeLedger) error {
	result, err := q.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET type_name = ?, superseded_at = NULL, superseded_by = NULL,
		    enabled = true, updated_at = now()
		WHERE project_id = ? AND id = ?::uuid AND superseded_at IS NOT NULL
	`, ledger.SourceTypeName, projectID, ledger.SourceRegistryID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("restore the type %s: %w", ledger.SourceTypeName, err)
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return apperror.NewConflict(fmt.Sprintf(
			"the archived row merge %s retired was changed while the unmerge ran; the unmerge has been rolled back, retry to see its current state",
			ledger.ID,
		))
	}
	return nil
}

// recordUnmerge stamps the ledger row, which is both the audit trail and the
// idempotency guard: a row carrying unmerged_at is no longer in effect.
func recordUnmerge(ctx context.Context, q bun.IDB, mergeID, userID string, unmergedAt time.Time) error {
	result, err := q.NewRaw(`
		UPDATE kb.object_type_merges
		SET unmerged_at = ?, unmerged_by = ?
		WHERE id = ?::uuid AND unmerged_at IS NULL
	`, unmergedAt, optionalUUID(userID), mergeID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("record the unmerge of %s: %w", mergeID, err)
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return apperror.NewConflict(fmt.Sprintf(
			"merge %s was unmerged by another request while this one ran; the unmerge has been rolled back, retry to see its current state",
			mergeID,
		))
	}
	return nil
}

// writeUnmergePage applies one page as a single UPDATE over a VALUES list.
func writeUnmergePage(ctx context.Context, tx bun.Tx, sourceName string, updates []unmergeObjectUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	var query strings.Builder
	args := make([]any, 0, 1+3*len(updates))
	// The SET placeholder is rendered before the VALUES list, so its argument
	// has to be first.
	args = append(args, sourceName)
	query.WriteString(`UPDATE kb.graph_objects AS o
		SET type = ?, properties = v.props::jsonb, key = v.key, updated_at = now()
		FROM (VALUES `)
	for i, update := range updates {
		if i > 0 {
			query.WriteString(", ")
		}
		query.WriteString("(?::uuid, ?::jsonb, ?::text)")
		args = append(args, update.ID, string(update.Properties), update.Key)
	}
	query.WriteString(") AS v(id, props, key) WHERE o.id = v.id")
	result, err := tx.NewRaw(query.String(), args...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("restore objects to %s: %w", sourceName, err)
	}
	// The rows were locked by the read, so every one of them must still be there.
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("restore objects to %s: read the written row count: %w", sourceName, err)
	}
	if affected != int64(len(updates)) {
		return fmt.Errorf("restore objects to %s: wrote %d of %d rows", sourceName, affected, len(updates))
	}
	return nil
}

// describeObjectRefs names up to five edited members for a refusal message.
func describeObjectRefs(refs []UnmergeMemberRef) string {
	sample := make([]string, 0, 5)
	for i, ref := range refs {
		if i >= 5 {
			break
		}
		if ref.Key != nil && *ref.Key != "" {
			sample = append(sample, fmt.Sprintf("%q (%s)", *ref.Key, ref.ObjectID))
			continue
		}
		sample = append(sample, ref.ObjectID)
	}
	if len(refs) > len(sample) {
		return strings.Join(sample, ", ") + ", …"
	}
	return strings.Join(sample, ", ")
}
