package schemaregistry

// Object-type merge: an explicit, operator-authored conversion of one live type
// onto another.
//
// A project accumulates legacy and hand-made types ("Company", "Vendor",
// "customer") beside the catalogue type that should have been used. Renaming the
// objects is not enough (schemas.Repository.MigrateTypes is text-only): the
// source type's properties have to arrive under the target's names, the source
// type has to stop being offered, and the conversion has to be explainable
// afterwards. This file is that operation for object types.
//
// The shape is deliberately the same as the case-collision repair (collision.go),
// because it is the same problem with an operator-chosen winner instead of a
// derived one: one transaction, the per-project type-tree advisory lock, objects
// retyped, and one write that takes the loser out of the live registry. Three
// differences are the whole point of the separate entry point:
//
//   - the winner is chosen by the caller, and the loser is archived rather than
//     deleted, so its definition history survives and the source spelling stays
//     attributable. `superseded_by` names the target row, which is the column's
//     documented meaning ("the live row that replaced this one"), so a reader can
//     answer "what did Company become?" without a side table.
//   - the property conversion is explicit. Every property the source type
//     declares must be mapped to a target property or marked drop; a missing
//     mapping is a 422 naming the properties rather than a silent loss. `force`
//     is the acknowledged-loss variant of the same request.
//   - properties an *object* carries that the source type never declared are not
//     part of the contract, so they ride along untouched: the merge only rewrites
//     the keys it was told about.
//
// Because retiring a live type is what RetireType already does, a pack that still
// declares the source keeps working: every reader filters the declaration
// against the retirement record (pkg/typeretirement), so the retired type stops
// being offered even though the pack cannot be edited.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

const (
	// MergeKeyConflictFail refuses the merge when a live source object would
	// collide with a live target object's key. It is the default: two live
	// objects under one key are not something a type rename should decide.
	MergeKeyConflictFail = "fail"
	// MergeKeyConflictSuffix rewrites the colliding source key to
	// `<key>~<source type>`, which keeps both objects and makes the provenance
	// visible in the key.
	MergeKeyConflictSuffix = "suffix"

	// MergeValueConflictKeepTarget keeps the value the object already holds
	// under the destination property and drops the source value. Default.
	MergeValueConflictKeepTarget = "keep_target"
	// MergeValueConflictOverwrite lets the source value win.
	MergeValueConflictOverwrite = "overwrite"
	// MergeValueConflictFail refuses the merge on the first object that holds
	// two different values for one destination property.
	MergeValueConflictFail = "fail"

	// mergeObjectPageSize bounds the rows read and written per statement, so a
	// merge over a large type does not build one enormous VALUES list.
	mergeObjectPageSize = 500
	// mergeEmbeddingBatchSize bounds one re-embed enqueue call.
	mergeEmbeddingBatchSize = 500
	// mergeConflictSampleLimit bounds how many individual value conflicts the
	// result lists. The count is always complete.
	mergeConflictSampleLimit = 50
	// mergeKeySuffixLimit bounds the `<key>~<source>` disambiguation loop.
	mergeKeySuffixLimit = 1000
)

// MergePropertyMapping is one declared source property's destination.
//
// Exactly one of To and Drop is set: To moves the property (and its value on
// every object) to that name, Drop removes it from every object. From == To is
// a legal no-op mapping, which is what a generator emits for a property both
// types already share.
type MergePropertyMapping struct {
	From string `json:"from"`
	To   string `json:"to,omitempty"`
	Drop bool   `json:"drop,omitempty"`
}

// MergeTypeRequest is the body of a merge. The source type is the path
// parameter, so the body names only the destination and the conversion.
type MergeTypeRequest struct {
	// Target is the live type the source is folded into. It must be a type the
	// project declares (a projected catalogue ancestor is definition-only and is
	// refused).
	Target string `json:"target"`
	// Properties maps the source properties the target does not already offer.
	// Omitting one of those is a 422 unless Force is set; a property the target
	// already offers needs no mapping, because it keeps its name and its value.
	Properties []MergePropertyMapping `json:"properties,omitempty"`
	// Force acknowledges that the conversion is incomplete: declared source
	// properties the map omits are left on the objects under their old names, and
	// a destination the target does not declare is written anyway. Both are
	// reported in the result rather than refused.
	Force bool `json:"force,omitempty"`
	// OnKeyConflict is "fail" (default) or "suffix".
	OnKeyConflict string `json:"on_key_conflict,omitempty"`
	// OnValueConflict is "keep_target" (default), "overwrite" or "fail".
	OnValueConflict string `json:"on_value_conflict,omitempty"`
	// DryRun computes and reports the conversion without writing anything. It
	// reports unmapped properties instead of refusing them, so the map can be
	// authored from the response.
	DryRun bool `json:"dry_run,omitempty"`
}

// MergeKeyRewrite is one live source object whose key the merge renames.
type MergeKeyRewrite struct {
	Key      string  `json:"key"`
	NewKey   string  `json:"new_key"`
	BranchID *string `json:"branch_id,omitempty"`
}

// MergeKeyConflict is one key held live by both a source and a target object.
type MergeKeyConflict struct {
	Key      string  `json:"key"`
	BranchID *string `json:"branch_id,omitempty"`
}

// MergeValueConflict is one object that already holds a different value under a
// destination property.
type MergeValueConflict struct {
	ObjectID string  `json:"object_id"`
	Key      *string `json:"key,omitempty"`
	From     string  `json:"from"`
	To       string  `json:"to"`
}

// MergeTypeResult is the report a merge returns, for both the dry run and the
// applied conversion.
type MergeTypeResult struct {
	DryRun           bool   `json:"dry_run"`
	Source           string `json:"source"`
	Target           string `json:"target"`
	SourceRegistryID string `json:"source_registry_id"`
	TargetRegistryID string `json:"target_registry_id"`

	// Mapping is the request's mapping, normalised (trimmed, defaults applied,
	// identity mappings kept).
	Mapping []MergePropertyMapping `json:"mapping"`
	// SourceProperties is every property the source type offers its objects,
	// inherited ones included, sorted. It is what a dry run needs to author the
	// map.
	SourceProperties []string `json:"source_properties,omitempty"`
	// UnmappedSourceProperties are the source properties the target does not
	// offer and the request does not map. Non-empty means those values stay on
	// the objects under their old names, undeclared on the target, which unless
	// Force is set is a refusal.
	UnmappedSourceProperties []string `json:"unmapped_source_properties,omitempty"`
	// UnknownSourceProperties are mapped names the source type does not declare.
	// A mapping may still legitimately name an object key outside the
	// declaration, so these are reported rather than refused.
	UnknownSourceProperties []string `json:"unknown_source_properties,omitempty"`
	// UndeclaredOnTarget are destination names the target type does not declare.
	// The values are written undeclared, which is allowed only with Force.
	UndeclaredOnTarget []string `json:"undeclared_on_target,omitempty"`

	// ObjectCount is the number of live objects retyped; HistoryRowCount is the
	// number of superseded or soft-deleted rows retyped with them.
	ObjectCount     int `json:"object_count"`
	HistoryRowCount int `json:"history_row_count"`

	KeyConflicts   []MergeKeyConflict   `json:"key_conflicts,omitempty"`
	KeyRewrites    []MergeKeyRewrite    `json:"key_rewrites,omitempty"`
	ValueConflicts []MergeValueConflict `json:"value_conflicts,omitempty"`
	// ValueConflictCount is complete even when ValueConflicts is sampled.
	ValueConflictCount int `json:"value_conflict_count,omitempty"`

	// ArchivedTypeName and SupersededAt are set by an applied merge: the source
	// row now holds the archived spelling and is retired as of that instant.
	ArchivedTypeName string     `json:"archived_type_name,omitempty"`
	SupersededAt     *time.Time `json:"superseded_at,omitempty"`
	// MergeID names the ledger row this merge wrote. It is what an unmerge takes:
	// the ledger holds the mapping, the retired spelling and every object the
	// conversion moved.
	MergeID string `json:"merge_id,omitempty"`

	// Reembedded is the number of embedding jobs the merge queued.
	Reembedded int `json:"reembedded,omitempty"`
	// Warnings are post-commit failures the merge cannot retry: a re-embed
	// enqueue or a journal write. The conversion itself is committed.
	Warnings []string `json:"warnings,omitempty"`
}

// mergeMapping is one validated mapping. drop and to are mutually exclusive.
type mergeMapping struct {
	from string
	to   string
	drop bool
}

// MergeType folds the source type into the target type.
//
// The whole conversion is one transaction under the per-project type-tree lock:
// the tree the merge leaves behind (the source retired, its children already
// refused) and the rows it rewrites are committed together, so a failed merge
// leaves neither half of it.
func (r *Repository) MergeType(ctx context.Context, projectID, userID, typeName string, req *MergeTypeRequest) (*MergeTypeResult, error) {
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
		return nil, apperror.NewBadRequest(fmt.Sprintf("a type cannot be merged into itself: %q", sourceName))
	}
	if strings.EqualFold(sourceName, schemas.RootTypeName) {
		// The root is implicit: it has no registry row and holds no objects of its
		// own, so there is nothing to merge and nothing to retire.
		return nil, apperror.NewValidation(fmt.Sprintf(
			"the reserved root type %q is implicit and cannot be merged", schemas.RootTypeName,
		))
	}

	mapping, bySource, keyPolicy, valuePolicy, err := normalizeMergeRequest(req)
	if err != nil {
		return nil, err
	}

	var result *MergeTypeResult
	var liveObjectIDs []string

	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := r.requireProject(ctx, tx, projectID); err != nil {
			return err
		}
		if err := takeTreeLock(ctx, tx, projectID); err != nil {
			return err
		}

		rows, err := loadLiveTreeRows(ctx, tx, projectID)
		if err != nil {
			return err
		}
		source, found := findLiveType(rows, sourceName)
		if !found {
			// A type that has already been merged is not live, and a bare 404
			// would say "unknown type" about a spelling the registry can still
			// answer for. Name what it became instead.
			spellings, err := loadRegistrySpellings(ctx, tx, projectID)
			if err != nil {
				return err
			}
			if retired, ok := retiredSpellingRow(spellings, sourceName); ok {
				became := ""
				if retired.SupersededBy != nil {
					for i := range rows {
						if rows[i].ID == *retired.SupersededBy {
							became = rows[i].TypeName
							break
						}
					}
				}
				if became != "" {
					return apperror.NewConflict(fmt.Sprintf(
						"type %q was already merged into %q and is archived as %q; run the merge against %q instead",
						sourceName, became, retired.TypeName, became,
					))
				}
				return apperror.NewConflict(fmt.Sprintf(
					"type %q is already retired and is archived as %q; a merge retires its source once, so there is nothing left to convert",
					sourceName, retired.TypeName,
				))
			}
			return apperror.NewNotFound("Type", sourceName)
		}
		target, found := findLiveType(rows, targetName)
		if !found {
			return apperror.NewNotFound("Type", targetName)
		}
		if target.Projected {
			// A projected row exists only so a descendant's ancestor chain
			// resolves; it is not a declaration and is not offered, so folding a
			// real type into it would produce a type nothing reads.
			return apperror.NewConflict(fmt.Sprintf(
				"type %q is a projected ancestor of the catalogue hierarchy and is not offered as a type; merge onto a type the project declares",
				target.TypeName,
			))
		}

		live := make(map[string]string, len(rows))
		for i := range rows {
			live[rows[i].Folded] = rows[i].TypeName
		}
		if children := liveChildrenOf(source, rows, live, r.catalogue.Spelling); len(children) > 0 {
			return retireRefusal(source.TypeName, children)
		}

		// Serialise with object creation before reading the rows the merge will
		// rewrite. A create under the source spelling takes FOR SHARE on this
		// same registry row in the kb.guard_graph_object_type_not_retired trigger
		// (migration 00358): a create that commits first makes this lock wait and
		// is then part of the retype pass, and a create that starts after this
		// lock blocks until the source is archived and is refused instead of
		// being stranded. The type-tree lock serialises registry writers; this
		// row lock serialises object creators, which do not take that lock
		// (issue #2086).
		if err := lockRegistryRowForUpdate(ctx, tx, projectID, source.ID); err != nil {
			if errors.Is(err, errTypeRowAlreadyRetired) {
				return apperror.NewConflict(fmt.Sprintf(
					"type %q was retired by another request while the merge ran; the merge has been rolled back, retry to see its current state",
					source.TypeName,
				))
			}
			return err
		}

		resolver, err := r.mergeResolver(rows)
		if err != nil {
			return err
		}
		sourceProps, err := declaredProperties(resolver, source.TypeName)
		if err != nil {
			return err
		}
		targetProps, err := declaredProperties(resolver, target.TypeName)
		if err != nil {
			return err
		}

		// A property is only the operator's to map when the target does not
		// already offer it. Inherited properties (both types descend from the
		// reserved root, so both carry its description/identifier/url) and names
		// the target declares itself keep their value under the same name, and a
		// merge does not touch them. Requiring a mapping for those would make
		// every merge restate the whole ancestry.
		required := unmappedAgainstTarget(sourceProps, targetProps)
		unmapped := missingMappings(required, bySource)
		unknown := unknownMappings(sourceProps, bySource)
		undeclaredTarget := undeclaredDestinations(targetProps, mapping)

		if !req.DryRun && !req.Force {
			if len(unmapped) > 0 {
				return apperror.NewValidation(fmt.Sprintf(
					"type %q declares %d propert%s the merge does not map: %s; map each one to a target property or mark it drop",
					source.TypeName, len(unmapped), plural(len(unmapped), "y", "ies"), strings.Join(unmapped, ", "),
				))
			}
			if len(undeclaredTarget) > 0 {
				return apperror.NewValidation(fmt.Sprintf(
					"the target type %q does not declare %s; map each source property onto one the target declares, add the propert%s to %q first, or pass force to write %s undeclared",
					target.TypeName, strings.Join(undeclaredTarget, ", "),
					plural(len(undeclaredTarget), "y", "ies"), target.TypeName,
					plural(len(undeclaredTarget), "value", "values"),
				))
			}
		}

		keyPlan, err := planMergeKeyRewrites(ctx, tx, projectID, source.TypeName, target.TypeName)
		if err != nil {
			return err
		}
		if !req.DryRun && keyPolicy == MergeKeyConflictFail && len(keyPlan.conflicts) > 0 {
			return apperror.NewConflict(fmt.Sprintf(
				"%d object key(s) exist live under both %q and %q and would collide after retyping (%s); set on_key_conflict=suffix to move the source objects to <key>~%s, or resolve those objects by hand first",
				len(keyPlan.conflicts), source.TypeName, target.TypeName,
				keySample(keyPlan.conflicts), source.TypeName,
			))
		}

		stats, err := retypeObjects(ctx, tx, projectID, source.TypeName, target.TypeName,
			keyPlan, mapping, valuePolicy, req.DryRun)
		if err != nil {
			return err
		}

		// key_rewrites is what a suffix policy would rename. Under the default
		// policy the conflicts are a refusal and nothing is renamed, so reporting
		// rewrites there would describe a conversion that will not happen.
		var keyRewrites []MergeKeyRewrite
		if keyPolicy == MergeKeyConflictSuffix {
			keyRewrites = keyPlan.rewrites
		}

		result = &MergeTypeResult{
			DryRun:                   req.DryRun,
			Source:                   source.TypeName,
			Target:                   target.TypeName,
			SourceRegistryID:         source.ID,
			TargetRegistryID:         target.ID,
			Mapping:                  renderMapping(mapping),
			SourceProperties:         sortedKeys(sourceProps),
			UnmappedSourceProperties: unmapped,
			UnknownSourceProperties:  unknown,
			UndeclaredOnTarget:       undeclaredTarget,
			ObjectCount:              stats.objects,
			HistoryRowCount:          stats.history,
			KeyConflicts:             keyPlan.conflicts,
			KeyRewrites:              keyRewrites,
			ValueConflicts:           stats.conflicts,
			ValueConflictCount:       stats.conflictCount,
		}
		if req.DryRun {
			return nil
		}

		spellings, err := loadRegistrySpellings(ctx, tx, projectID)
		if err != nil {
			return err
		}
		// The archive write is the retirement's own, with superseded_by naming the
		// target: the source row keeps its definition history and its spelling
		// stays attributable, and "what did Company become?" is answered by the
		// registry rather than by a side table.
		archived, retiredAt, err := archiveTypeRow(ctx, tx, projectID, source, target.ID, spellings)
		if err != nil {
			// A miss here means the row it read inside this transaction was
			// retired underneath the lock; report that as the race it is rather
			// than as a missing type. Anything else (spelling exhaustion, a
			// failed write) is a real failure and must not read as "not found".
			if errors.Is(err, errTypeRowAlreadyRetired) {
				return apperror.NewConflict(fmt.Sprintf(
					"type %q was retired by another request while the merge ran; the merge has been rolled back, retry to see its current state",
					source.TypeName,
				))
			}
			return fmt.Errorf("archive type %q: %w", source.TypeName, err)
		}
		result.ArchivedTypeName = archived
		result.SupersededAt = &retiredAt

		// Record the conversion before the transaction commits: the retyped
		// objects are ordinary objects of the target type from now on, so this is
		// the only durable answer to "which rows did this merge move?" — and the
		// only thing an unmerge can restore from.
		mergeID, err := recordMerge(ctx, tx, projectID, userID, mergeLedgerEntry{
			source:   source,
			target:   target,
			archived: archived,
			mapping:  result.Mapping,
			result:   result,
			members:  stats.members,
		})
		if err != nil {
			return err
		}
		result.MergeID = mergeID
		liveObjectIDs = stats.liveIDs
		return nil
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("merge %s into %s produced no result", sourceName, targetName)
	}
	if result.DryRun {
		return result, nil
	}

	// Everything below is post-commit and best-effort: the conversion is already
	// durable, and failing the request now would report a failure for work that
	// landed. Each failure is surfaced in Warnings instead.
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
					fmt.Sprintf("re-embed %s objects: %v", result.Target, err))
				break
			}
		}
	} else if r.enqueuer == nil && len(liveObjectIDs) > 0 {
		// Silence here would read as "re-embedded", which is wrong: an object's
		// type is part of its embedding text, so these embeddings are stale.
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			"embedding is not wired in this deployment: %d retyped object(s) were not queued for re-embedding",
			len(liveObjectIDs),
		))
	}
	if r.audit != nil {
		if err := r.audit.Log(ctx, graph.LogParams{
			ProjectID:  uuid.MustParse(projectID),
			EventType:  graph.EventTypeMerge,
			EntityType: stringPtr("object_type"),
			EntityID:   optionalUUID(result.SourceRegistryID),
			ObjectType: stringPtr(result.Source),
			ActorType:  "user",
			ActorID:    optionalUUID(userID),
			Metadata: map[string]any{
				"source":             result.Source,
				"target":             result.Target,
				"target_registry_id": result.TargetRegistryID,
				"archived_type_name": result.ArchivedTypeName,
				"objects":            result.ObjectCount,
				"history_rows":       result.HistoryRowCount,
				"mapping":            result.Mapping,
			},
		}); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("write the journal entry: %v", err))
		}
	} else {
		// Same reasoning as the enqueuer above: a merge that nobody journal claims
		// did not record itself in the project's history, and saying nothing would
		// read as if it had.
		result.Warnings = append(result.Warnings,
			"the journal is not wired in this deployment: the merge was not journalled")
	}
	return result, nil
}

// normalizeMergeRequest validates the parts of a merge that do not depend on the
// project's state, and applies the documented defaults.
func normalizeMergeRequest(req *MergeTypeRequest) ([]mergeMapping, map[string]mergeMapping, string, string, error) {
	keyPolicy := strings.TrimSpace(req.OnKeyConflict)
	if keyPolicy == "" {
		keyPolicy = MergeKeyConflictFail
	}
	switch keyPolicy {
	case MergeKeyConflictFail, MergeKeyConflictSuffix:
	default:
		return nil, nil, "", "", apperror.NewBadRequest(fmt.Sprintf(
			"on_key_conflict must be %q or %q, got %q",
			MergeKeyConflictFail, MergeKeyConflictSuffix, req.OnKeyConflict,
		))
	}

	valuePolicy := strings.TrimSpace(req.OnValueConflict)
	if valuePolicy == "" {
		valuePolicy = MergeValueConflictKeepTarget
	}
	switch valuePolicy {
	case MergeValueConflictKeepTarget, MergeValueConflictOverwrite, MergeValueConflictFail:
	default:
		return nil, nil, "", "", apperror.NewBadRequest(fmt.Sprintf(
			"on_value_conflict must be %q, %q or %q, got %q",
			MergeValueConflictKeepTarget, MergeValueConflictOverwrite, MergeValueConflictFail,
			req.OnValueConflict,
		))
	}

	mapping := make([]mergeMapping, 0, len(req.Properties))
	bySource := make(map[string]mergeMapping, len(req.Properties))
	byTarget := make(map[string]string, len(req.Properties))
	for i, raw := range req.Properties {
		from := strings.TrimSpace(raw.From)
		to := strings.TrimSpace(raw.To)
		if from == "" {
			return nil, nil, "", "", apperror.NewBadRequest(fmt.Sprintf("properties[%d].from is required", i))
		}
		if raw.Drop && to != "" {
			return nil, nil, "", "", apperror.NewBadRequest(fmt.Sprintf(
				"properties[%d] sets both to and drop for %q; a property is moved or dropped, not both", i, from,
			))
		}
		if !raw.Drop && to == "" {
			return nil, nil, "", "", apperror.NewBadRequest(fmt.Sprintf(
				"properties[%d].to is required for %q unless drop is set", i, from,
			))
		}
		if _, dup := bySource[from]; dup {
			return nil, nil, "", "", apperror.NewBadRequest(fmt.Sprintf(
				"property %q is mapped more than once", from,
			))
		}
		if !raw.Drop {
			if previous, dup := byTarget[to]; dup {
				return nil, nil, "", "", apperror.NewBadRequest(fmt.Sprintf(
					"properties %q and %q both map to %q; two source properties cannot share one destination",
					previous, from, to,
				))
			}
			byTarget[to] = from
		}
		m := mergeMapping{from: from, to: to, drop: raw.Drop}
		mapping = append(mapping, m)
		bySource[from] = m
	}
	// A destination that is itself a moved or dropped source would read the value
	// this merge just wrote (or the one it is about to delete), so the result
	// would depend on the order the mappings were listed. Refuse it rather than
	// pick one. An identity entry (`b -> b`) reads and writes nothing, so it does
	// not make b a source.
	for _, m := range mapping {
		if m.drop || m.to == m.from {
			continue
		}
		other, ok := bySource[m.to]
		if !ok || (!other.drop && other.to == other.from) {
			continue
		}
		if other.drop {
			return nil, nil, "", "", apperror.NewBadRequest(fmt.Sprintf(
				"%q maps onto %q, which the same request drops; a destination cannot also be a source, because the value written into it would be deleted",
				m.from, m.to,
			))
		}
		return nil, nil, "", "", apperror.NewBadRequest(fmt.Sprintf(
			"%q maps onto %q, which is itself mapped from %q; a destination cannot also be a source, because reading it would depend on the order the mappings were listed",
			m.from, m.to, other.from,
		))
	}
	return mapping, bySource, keyPolicy, valuePolicy, nil
}

// mergeResolver builds the tree the merge reads effective properties from: the
// project's live rows, with the shipped catalogue filling in any ancestor a
// project has not materialised. A live row wins over the catalogue's copy of the
// same name, because that is the definition the project actually holds.
func (r *Repository) mergeResolver(liveRows []treeRow) (*schemas.TypeTreeResolver, error) {
	nodes := make([]schemas.TypeNode, 0, len(liveRows)+len(r.catalogueNodes))
	seen := make(map[string]struct{}, len(liveRows))
	for _, row := range liveRows {
		properties, required := decodeTypeDefinition(row.JSONSchema)
		nodes = append(nodes, schemas.TypeNode{
			Name:       row.TypeName,
			Parent:     row.parent(),
			Properties: properties,
			Required:   required,
		})
		seen[strings.ToLower(row.TypeName)] = struct{}{}
	}
	for _, node := range r.catalogueNodes {
		if _, ok := seen[strings.ToLower(node.Name)]; ok {
			continue
		}
		nodes = append(nodes, node)
	}
	resolver, err := schemas.NewTypeTreeResolver(nodes)
	if err != nil {
		return nil, apperror.NewValidation(fmt.Sprintf(
			"the object-type tree cannot be read well enough to merge: %v", err,
		))
	}
	return resolver, nil
}

// declaredProperties is the property set a type declares to a caller: its own
// definitions plus every ancestor's, nearest declaration winning.
func declaredProperties(resolver *schemas.TypeTreeResolver, name string) (map[string]struct{}, error) {
	effective, err := resolver.Effective(name)
	if err != nil {
		return nil, apperror.NewValidation(fmt.Sprintf("resolve the properties of %q: %v", name, err))
	}
	out := make(map[string]struct{}, len(effective.Properties))
	for property := range effective.Properties {
		out[property] = struct{}{}
	}
	return out, nil
}

// unmappedAgainstTarget is the source's property set minus the target's: the
// properties whose name the target does not already offer, and which therefore
// have to be mapped onto something or accepted as loss.
func unmappedAgainstTarget(source, target map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, len(source))
	for property := range source {
		if _, offered := target[property]; offered {
			continue
		}
		out[property] = struct{}{}
	}
	return out
}

// missingMappings is the properties the request does not map, sorted so the
// refusal reads the same every time.
func missingMappings(required map[string]struct{}, bySource map[string]mergeMapping) []string {
	missing := make([]string, 0, len(required))
	for property := range required {
		if _, ok := bySource[property]; !ok {
			missing = append(missing, property)
		}
	}
	sort.Strings(missing)
	return missing
}

// unknownMappings is the mapped source names the type does not declare, sorted.
// They are reported, not refused: an object may carry a key outside its type's
// declaration, and mapping such a key is a legitimate cleanup.
func unknownMappings(declared map[string]struct{}, bySource map[string]mergeMapping) []string {
	unknown := make([]string, 0, len(bySource))
	for property := range bySource {
		if _, ok := declared[property]; !ok {
			unknown = append(unknown, property)
		}
	}
	sort.Strings(unknown)
	return unknown
}

// undeclaredDestinations is the mapping destinations the target does not declare,
// sorted. Writing them is allowed only with force, because the values then live
// on objects without a declaration the reads and forms can show.
func undeclaredDestinations(declared map[string]struct{}, mapping []mergeMapping) []string {
	out := make([]string, 0, len(mapping))
	seen := map[string]struct{}{}
	for _, m := range mapping {
		if m.drop {
			continue
		}
		if _, ok := declared[m.to]; ok {
			continue
		}
		if _, dup := seen[m.to]; dup {
			continue
		}
		seen[m.to] = struct{}{}
		out = append(out, m.to)
	}
	sort.Strings(out)
	return out
}

// findLiveType resolves a request spelling against the project's live rows: the
// exact spelling first, then the folded one, because the registry's uniqueness
// folds case and a caller may not know the stored spelling.
func findLiveType(rows []treeRow, name string) (treeRow, bool) {
	for _, row := range rows {
		if row.TypeName == name {
			return row, true
		}
	}
	folded := strings.ToLower(name)
	for _, row := range rows {
		if row.Folded == folded {
			return row, true
		}
	}
	return treeRow{}, false
}

// --- the merge ledger --------------------------------------------------------

// mergeLedgerEntry is what one merge records about itself.
type mergeLedgerEntry struct {
	source   treeRow
	target   treeRow
	archived string
	mapping  []MergePropertyMapping
	result   *MergeTypeResult
	members  []mergeLedgerMember
}

// recordMerge writes the conversion's ledger row and its object membership in the
// caller's transaction, and returns the new merge id.
//
// The header is one row and the membership is paged, because a merge over a large
// type is otherwise one enormous insert. Both are in the merge's transaction: a
// committed conversion with no record of it could never be undone, which is the
// one thing this record exists to prevent.
func recordMerge(
	ctx context.Context,
	tx bun.Tx,
	projectID, userID string,
	entry mergeLedgerEntry,
) (string, error) {
	var mergeID string
	if err := tx.NewRaw(`
		INSERT INTO kb.object_type_merges
			(project_id, source_registry_id, target_registry_id, source_type_name,
			 target_type_name, archived_type_name, mapping, object_count,
			 history_row_count, created_by)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?, ?, ?::jsonb, ?, ?, ?)
		RETURNING id::text
	`,
		projectID,
		entry.source.ID,
		entry.target.ID,
		entry.source.TypeName,
		entry.target.TypeName,
		entry.archived,
		string(mustMarshalJSON(entry.mapping)),
		entry.result.ObjectCount,
		entry.result.HistoryRowCount,
		optionalUUID(userID),
	).Scan(ctx, &mergeID); err != nil {
		return "", fmt.Errorf("record the merge of %s into %s: %w", entry.source.TypeName, entry.target.TypeName, err)
	}

	for start := 0; start < len(entry.members); start += mergeObjectPageSize {
		end := start + mergeObjectPageSize
		if end > len(entry.members) {
			end = len(entry.members)
		}
		page := entry.members[start:end]
		var query strings.Builder
		args := make([]any, 0, 3*len(page))
		query.WriteString(`
			INSERT INTO kb.object_type_merge_objects (merge_id, object_id, previous_key)
			VALUES `)
		for i, member := range page {
			if i > 0 {
				query.WriteString(", ")
			}
			query.WriteString("(?::uuid, ?::uuid, ?::text)")
			args = append(args, mergeID, member.ObjectID, member.PreviousKey)
		}
		if _, err := tx.NewRaw(query.String(), args...).Exec(ctx); err != nil {
			return "", fmt.Errorf("record the objects the merge of %s retyped: %w", entry.source.TypeName, err)
		}
	}
	return mergeID, nil
}

// mustMarshalJSON encodes a value the merge already holds in memory; a failure is
// a programming error, and recording an empty mapping would be worse than the
// panic the impossible case deserves.
func mustMarshalJSON(value any) []byte {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(fmt.Sprintf("encode the merge mapping: %v", err))
	}
	return encoded
}

// --- object key collisions ---------------------------------------------------

// mergeKeyRef is one object key within one branch. The empty branch is the main
// branch (branch_id IS NULL), which the unique index treats separately from every
// named branch.
type mergeKeyRef struct {
	branch string
	key    string
}

// mergeKeyPlan is the key side of a merge: the collisions found, and the rewrites
// that resolve them when the caller asked for suffixing.
type mergeKeyPlan struct {
	conflicts []MergeKeyConflict
	rewrites  []MergeKeyRewrite
	// byRef maps a live source key to its new key.
	byRef map[mergeKeyRef]string
}

// planMergeKeyRewrites reads the live head keys of both types and decides which
// source keys have to move.
//
// The index is (project_id, [branch_id,] type, key) over live heads, so a
// collision is a source head and a target head on the same branch holding the
// same key. Suffixing keeps both objects and stays inside the source's own key
// space: the candidate avoids every key either type already holds on that branch
// and every key this plan has already assigned, so a second collision on the
// rewrite cannot happen.
func planMergeKeyRewrites(ctx context.Context, q bun.IDB, projectID, sourceName, targetName string) (*mergeKeyPlan, error) {
	var rows []struct {
		Kind   string `bun:"kind"`
		Branch string `bun:"branch"`
		Key    string `bun:"key"`
	}
	// lower(type) on both sides: a registry row spelled "Person" can have objects
	// stored as "person" (nothing normalises the column), and a merge that missed
	// them would retire the type while leaving them under a spelling no live row
	// holds.
	if err := q.NewRaw(`
		SELECT lower(type) AS kind, coalesce(branch_id::text, '') AS branch, key
		FROM kb.graph_objects
		WHERE project_id = ?
		  AND lower(type) IN (lower(?), lower(?))
		  AND key IS NOT NULL AND key <> ''
		  AND supersedes_id IS NULL AND deleted_at IS NULL
		ORDER BY branch, key
	`, projectID, sourceName, targetName).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read object keys: %w", err)
	}

	sourceLower := strings.ToLower(sourceName)
	targetLower := strings.ToLower(targetName)
	taken := map[string]map[string]struct{}{}
	targetKeys := map[mergeKeyRef]struct{}{}
	sourceKeys := make([]mergeKeyRef, 0, len(rows))
	for _, row := range rows {
		if taken[row.Branch] == nil {
			taken[row.Branch] = map[string]struct{}{}
		}
		taken[row.Branch][row.Key] = struct{}{}
		ref := mergeKeyRef{branch: row.Branch, key: row.Key}
		switch row.Kind {
		case sourceLower:
			sourceKeys = append(sourceKeys, ref)
		case targetLower:
			targetKeys[ref] = struct{}{}
		}
	}
	sort.Slice(sourceKeys, func(i, j int) bool {
		if sourceKeys[i].branch != sourceKeys[j].branch {
			return sourceKeys[i].branch < sourceKeys[j].branch
		}
		return sourceKeys[i].key < sourceKeys[j].key
	})

	plan := &mergeKeyPlan{byRef: map[mergeKeyRef]string{}}
	for _, ref := range sourceKeys {
		if _, collides := targetKeys[ref]; !collides {
			continue
		}
		plan.conflicts = append(plan.conflicts, MergeKeyConflict{
			Key:      ref.key,
			BranchID: nilIfEmpty(ref.branch),
		})
		candidate, err := freeMergedKey(ref, sourceName, taken[ref.branch])
		if err != nil {
			return nil, err
		}
		plan.byRef[ref] = candidate
		plan.rewrites = append(plan.rewrites, MergeKeyRewrite{
			Key:      ref.key,
			NewKey:   candidate,
			BranchID: nilIfEmpty(ref.branch),
		})
	}
	return plan, nil
}

// freeMergedKey returns `<key>~<source>`, then `<candidate>~2`, `~3`, ... until
// the branch's key space does not hold it.
func freeMergedKey(ref mergeKeyRef, sourceName string, taken map[string]struct{}) (string, error) {
	base := ref.key + "~" + sourceName
	for n := 1; n <= mergeKeySuffixLimit; n++ {
		candidate := base
		if n > 1 {
			candidate = fmt.Sprintf("%s~%d", base, n)
		}
		if _, exists := taken[candidate]; !exists {
			taken[candidate] = struct{}{}
			return candidate, nil
		}
	}
	return "", apperror.NewConflict(fmt.Sprintf(
		"cannot find a free key for %q on this branch: every candidate from %q to %q is taken",
		ref.key, base, fmt.Sprintf("%s~%d", base, mergeKeySuffixLimit),
	))
}

// --- object retyping ---------------------------------------------------------

// mergeRetypeStats is what one pass over the source type's objects produced.
type mergeRetypeStats struct {
	objects       int
	history       int
	conflictCount int
	conflicts     []MergeValueConflict
	liveIDs       []string
	// members is every retyped row with the key it held before the merge, which
	// is what the ledger records for an unmerge.
	members []mergeLedgerMember
}

// mergeLedgerMember is one row a merge retyped.
type mergeLedgerMember struct {
	ObjectID    string
	PreviousKey *string
}

// mergeObjectUpdate is one row's new state inside a page write.
type mergeObjectUpdate struct {
	ID  string
	Key *string
	// Properties is the row's JSON object after the mapping. It is always
	// present: the column is NOT NULL, so an empty object is `{}` and never SQL
	// NULL.
	Properties json.RawMessage
}

// retypeObjects walks every row of the source type, rewrites its properties
// through the caller's mapping, and points it at the target type. It pages by id
// so one statement never carries the whole type.
//
// A dry run performs the same reads and computations and writes nothing, so the
// preview and the applied conversion cannot disagree.
func retypeObjects(
	ctx context.Context,
	tx bun.Tx,
	projectID, sourceName, targetName string,
	keyPlan *mergeKeyPlan,
	mapping []mergeMapping,
	valuePolicy string,
	dryRun bool,
) (*mergeRetypeStats, error) {
	stats := &mergeRetypeStats{}
	cursor := "00000000-0000-0000-0000-000000000000"
	// FOR UPDATE is what makes the pass serialise against an edit of an object
	// it is about to rewrite: bun's write replaces the whole properties column, so
	// without the lock a concurrent update between the read and the write is lost.
	// A dry run takes no locks — it writes nothing, and holding a type's rows for
	// the length of a preview would block real writes for no gain.
	lock := ""
	if !dryRun {
		lock = " FOR UPDATE"
	}
	for {
		var rows []struct {
			ID         string          `bun:"id"`
			Key        *string         `bun:"key"`
			Branch     string          `bun:"branch"`
			Properties json.RawMessage `bun:"properties"`
			Live       bool            `bun:"live"`
		}
		// lower(type): see planMergeKeyRewrites — a case variant of the stored
		// spelling is the same type to the registry, so it must move too.
		if err := tx.NewRaw(`
			SELECT id::text AS id, key, coalesce(branch_id::text, '') AS branch,
			       properties,
			       (supersedes_id IS NULL AND deleted_at IS NULL) AS live
			FROM kb.graph_objects
			WHERE project_id = ? AND lower(type) = lower(?) AND id > ?::uuid
			ORDER BY id
			LIMIT ?`+lock+`
		`, projectID, sourceName, cursor, mergeObjectPageSize).Scan(ctx, &rows); err != nil {
			return nil, fmt.Errorf("read %s objects: %w", sourceName, err)
		}
		if len(rows) == 0 {
			break
		}
		cursor = rows[len(rows)-1].ID

		updates := make([]mergeObjectUpdate, 0, len(rows))
		for _, row := range rows {
			properties, conflicts, err := remapObjectProperties(row.ID, row.Key, row.Properties, mapping, valuePolicy)
			if err != nil {
				return nil, err
			}
			stats.conflictCount += len(conflicts)
			for _, conflict := range conflicts {
				if len(stats.conflicts) < mergeConflictSampleLimit {
					stats.conflicts = append(stats.conflicts, conflict)
				}
			}
			if valuePolicy == MergeValueConflictFail && len(conflicts) > 0 && !dryRun {
				return nil, apperror.NewValidation(fmt.Sprintf(
					"object %s already holds a different value for %s (mapped from %s); set on_value_conflict=overwrite or keep_target, run with dry_run to list every conflict, or resolve those objects by hand first",
					describeObject(row.ID, row.Key), conflicts[0].To, conflicts[0].From,
				))
			}

			key := row.Key
			previousKey := (*string)(nil)
			if rewritten, ok := keyPlan.byRef[mergeKeyRef{branch: row.Branch, key: derefString(row.Key)}]; ok {
				key = &rewritten
				previousKey = row.Key
			}
			if row.Live {
				stats.objects++
				stats.liveIDs = append(stats.liveIDs, row.ID)
			} else {
				stats.history++
			}
			stats.members = append(stats.members, mergeLedgerMember{ObjectID: row.ID, PreviousKey: previousKey})
			updates = append(updates, mergeObjectUpdate{ID: row.ID, Key: key, Properties: properties})
		}
		if dryRun {
			continue
		}
		if err := writeMergePage(ctx, tx, targetName, updates); err != nil {
			return nil, err
		}
	}

	if !dryRun {
		// A row created under the source spelling after its page was read is
		// stranded under a type the merge is about to retire, and nothing would
		// record it. The retype predicate covers every row, so after a complete
		// pass none may remain — live or not: a tombstone left behind is the same
		// hole, one snapshot deeper.
		var stragglers int
		if err := tx.NewRaw(`
			SELECT count(*)
			FROM kb.graph_objects
			WHERE project_id = ? AND lower(type) = lower(?)
		`, projectID, sourceName).Scan(ctx, &stragglers); err != nil {
			return nil, fmt.Errorf("verify %s objects moved: %w", sourceName, err)
		}
		if stragglers > 0 {
			return nil, apperror.NewConflict(fmt.Sprintf(
				"%d object(s) of type %q were created while the merge ran; the merge has been rolled back, retry it",
				stragglers, sourceName,
			))
		}
	}
	return stats, nil
}

// writeMergePage applies one page as a single UPDATE over a VALUES list.
func writeMergePage(ctx context.Context, tx bun.Tx, targetName string, updates []mergeObjectUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	var query strings.Builder
	args := make([]any, 0, 1+3*len(updates))
	// The SET placeholder is rendered before the VALUES list, so its argument
	// has to be first.
	args = append(args, targetName)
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
		return fmt.Errorf("retype objects to %s: %w", targetName, err)
	}
	// The rows were locked by the read, so every one of them must still be there;
	// a short count means a row vanished underneath the transaction and the page
	// no longer describes what was written. A count that cannot be read at all is
	// the same problem, so it fails rather than skipping the check.
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("retype objects to %s: read the written row count: %w", targetName, err)
	}
	if affected != int64(len(updates)) {
		return fmt.Errorf("retype objects to %s: wrote %d of %d rows", targetName, affected, len(updates))
	}
	return nil
}

// mergePropertyConflict is one row's value conflict before it is attributed to
// the kind of row that holds the property object: an object (with its id and
// key) or a relationship (with its id). Both merges resolve it the same way, so
// the conversion itself reports it without assuming the row type.
type mergePropertyConflict struct {
	from string
	to   string
}

// remapProperties applies the mapping to one property object.
//
// Only mapped keys are read or written: a key the source type never declared is
// outside the conversion's contract and rides along untouched. A destination that
// already holds a different value is a conflict, resolved by valuePolicy. subject
// names the row in an error, so an object and a relationship read the same
// conversion with their own identity.
func remapProperties(
	subject string,
	raw json.RawMessage,
	mapping []mergeMapping,
	valuePolicy string,
) (json.RawMessage, []mergePropertyConflict, error) {
	if len(raw) == 0 {
		// Unreachable through the column (it is NOT NULL with a '{}' default),
		// but a nil raw must not become a NULL write, which the constraint would
		// refuse and fail the whole merge on one odd row.
		return json.RawMessage(`{}`), nil, nil
	}
	if string(raw) == "null" {
		// JSON null is a value the column permits; there are no keys to move.
		return raw, nil, nil
	}
	var properties map[string]json.RawMessage
	if err := json.Unmarshal(raw, &properties); err != nil {
		// The column is JSONB and every in-tree writer stores an object. A row
		// that is not one cannot be converted without guessing, and guessing here
		// would silently discard whatever it holds.
		return nil, nil, apperror.NewValidation(fmt.Sprintf(
			"%s has properties that are not a JSON object, so the merge cannot convert them; repair that row first",
			subject,
		))
	}
	if properties == nil {
		properties = map[string]json.RawMessage{}
	}

	conflicts := make([]mergePropertyConflict, 0, 1)
	changed := false
	for _, m := range mapping {
		if m.drop {
			if _, present := properties[m.from]; present {
				delete(properties, m.from)
				changed = true
			}
			continue
		}
		if m.from == m.to {
			continue
		}
		value, present := properties[m.from]
		if !present {
			continue
		}
		if existing, held := properties[m.to]; held && !jsonValuesEqual(existing, value) {
			// A different value already under the destination is a conflict under
			// every policy; overwrite resolves it by writing the source value below
			// instead of keeping the destination's, but the report still counts it.
			conflicts = append(conflicts, mergePropertyConflict{from: m.from, to: m.to})
			if valuePolicy == MergeValueConflictKeepTarget || valuePolicy == MergeValueConflictFail {
				// keep_target: the destination keeps the value it holds.
				delete(properties, m.from)
				changed = true
				continue
			}
		}
		properties[m.to] = value
		delete(properties, m.from)
		changed = true
	}
	if !changed {
		// Nothing was moved or dropped: the stored bytes are already correct, so
		// the row is not rewritten just to re-encode it.
		return raw, conflicts, nil
	}
	encoded, err := json.Marshal(properties)
	if err != nil {
		return nil, nil, apperror.NewInternal("encode merged object properties", err)
	}
	return encoded, conflicts, nil
}

// remapObjectProperties applies the shared conversion to one object's property
// object and attributes any conflict to that object.
func remapObjectProperties(
	objectID string,
	key *string,
	raw json.RawMessage,
	mapping []mergeMapping,
	valuePolicy string,
) (json.RawMessage, []MergeValueConflict, error) {
	properties, rawConflicts, err := remapProperties(describeObject(objectID, key), raw, mapping, valuePolicy)
	if err != nil {
		return nil, nil, err
	}
	conflicts := make([]MergeValueConflict, 0, len(rawConflicts))
	for _, conflict := range rawConflicts {
		conflicts = append(conflicts, MergeValueConflict{
			ObjectID: objectID, Key: key, From: conflict.from, To: conflict.to,
		})
	}
	return properties, conflicts, nil
}

// jsonValuesEqual compares two raw JSON values semantically, so a reordered
// object is equal and a differently formatted number is not.
func jsonValuesEqual(a, b json.RawMessage) bool {
	left, err := decodeJSONValue(a)
	if err != nil {
		return false
	}
	right, err := decodeJSONValue(b)
	if err != nil {
		return false
	}
	return reflect.DeepEqual(left, right)
}

// decodeJSONValue decodes without going through float64: a JSON number kept as
// float64 silently equates 1234567890123456789 with 1234567890123456790, and an
// integer identifier compared that way would be reported as "the same value"
// while the merge overwrites it.
func decodeJSONValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// --- small helpers -----------------------------------------------------------

// renderMapping is the mapping as the response reports it: the normalised
// request, so a client can show exactly what ran.
func renderMapping(mapping []mergeMapping) []MergePropertyMapping {
	out := make([]MergePropertyMapping, 0, len(mapping))
	for _, m := range mapping {
		out = append(out, MergePropertyMapping{From: m.from, To: m.to, Drop: m.drop})
	}
	return out
}

// sortedKeys renders a property set for the response, sorted.
func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// keySample renders up to five colliding keys for a refusal message.
func keySample(conflicts []MergeKeyConflict) string {
	sample := make([]string, 0, 5)
	for i, conflict := range conflicts {
		if i >= 5 {
			break
		}
		sample = append(sample, conflict.Key)
	}
	if len(conflicts) > len(sample) {
		return strings.Join(sample, ", ") + ", …"
	}
	return strings.Join(sample, ", ")
}

// describeObject names an object for an error message: its key when it has one,
// its id otherwise.
func describeObject(id string, key *string) string {
	if key != nil && *key != "" {
		return fmt.Sprintf("%q (%s)", *key, id)
	}
	return id
}

func nilIfEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func stringPtr(value string) *string { return &value }

// optionalUUID turns a user id into the journal's actor id, which is nil when the
// caller is not a user (an API token, a test).
func optionalUUID(value string) *uuid.UUID {
	parsed, err := uuid.Parse(value)
	if err != nil {
		return nil
	}
	return &parsed
}
