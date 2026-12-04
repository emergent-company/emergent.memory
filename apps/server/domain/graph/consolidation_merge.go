package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// Object-level consolidation: absorb one object into another across type
// boundaries, in one transaction, with lineage.
//
// Branch merge already knows how to absorb two objects of the same type, but
// its candidate selection is gated on the source object's own type
// (FindSimilarObjectInBranch filters `WHERE type = ?`). The fragmentation this
// engine fixes is precisely cross-type — one real-world thing typed differently
// by different documents — so candidate selection cannot be the gate and the
// absorb has to be reachable on its own. Everything below the decision is the
// same work branch merge does: property policy, provenance union, contributions,
// merged outcomes, a version write on the survivor and a tombstone on the
// absorbed object.
const (
	// MergeStrategyEnrich fills the survivor's empty properties from the
	// absorbed object; the survivor wins every conflict. This is the default
	// because the survivor was chosen as the better entity.
	MergeStrategyEnrich = "enrich"
	// MergeStrategyOverwrite lets the absorbed object win conflicting properties.
	MergeStrategyOverwrite = "overwrite"
	// MergeStrategyKeepRicher fills empties like enrich, but on a conflict between
	// two populated values it keeps the one carrying more content (longer string,
	// more elements). A heuristic, and named as one.
	MergeStrategyKeepRicher = "keep_richer"
)

// ObjectMergeRequest asks to absorb SourceCanonicalID into TargetCanonicalID.
// The survivor is always the target, so an agent that prefers the other
// object's type can either pass keep_type or swap the two sides.
type ObjectMergeRequest struct {
	ProjectID         uuid.UUID
	TargetCanonicalID uuid.UUID
	SourceCanonicalID uuid.UUID
	// Strategy is one of the MergeStrategy* constants. Empty means enrich.
	Strategy string
	// KeepType overrides the survivor's type. It must be one of the two sides'
	// types: consolidation may pick which type wins, never invent one.
	KeepType string
	// Reason and DecidedBy are recorded on the version's change summary and on
	// every consolidation pair the merge settles, so the decision stays
	// attributable after the absorbed object is gone.
	Reason    string
	DecidedBy string
	// MaxRelationshipsDropped is an optional budget on edges a merge may drop
	// (an edge internal to the absorbed object, or a repointed edge that
	// duplicates one already deleted). Nil means no budget — the historical
	// behaviour — so a caller that does not reason about drops is unaffected.
	// A caller that does, and passes 0 so a lossy merge is refused rather than
	// applied, is the intended use: the point of the budget is that an agent
	// merging without a preview cannot lose an edge silently.
	MaxRelationshipsDropped *int
}

// ObjectMergeSide is one object as the merge saw it.
type ObjectMergeSide struct {
	CanonicalID uuid.UUID `json:"canonical_id"`
	EntityID    uuid.UUID `json:"entity_id"`
	Type        string    `json:"type"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Version     int       `json:"version"`
	Degree      int       `json:"degree"`
	DataClass   string    `json:"data_class"`
}

// ObjectMergePlan is what a merge would do, computed without writing. It is
// both the dry-run a reviewer reads and the document an agent decides against.
type ObjectMergePlan struct {
	Target *ObjectMergeSide `json:"target"`
	Source *ObjectMergeSide `json:"source"`
	// KeepType is the survivor's type after the merge.
	KeepType string `json:"keep_type"`
	// TypeChanged reports whether the survivor takes the other side's type.
	TypeChanged bool   `json:"type_changed"`
	Strategy    string `json:"strategy"`

	PropertiesFilled      []string `json:"properties_filled"`
	PropertiesConflicting []string `json:"properties_conflicting"`
	LabelsAdded           []string `json:"labels_added"`

	RelationshipsRepointed int `json:"relationships_repointed"`
	RelationshipsCollapsed int `json:"relationships_collapsed"`
	RelationshipsDropped   int `json:"relationships_dropped"`

	// Warnings are non-blocking facts a decider should see (a conflicting
	// property, an owner decision taken, a type that only one side uses).
	Warnings []string `json:"warnings,omitempty"`
}

// ObjectMergeResult is a completed merge.
type ObjectMergeResult struct {
	Plan *ObjectMergePlan `json:"plan"`
	// MergedVersionID is the new HEAD version row of the survivor.
	MergedVersionID uuid.UUID `json:"merged_version_id"`
	// PairsSettled counts consolidation queue rows this merge resolved.
	PairsSettled int `json:"pairs_settled"`
}

// isMergeStrategy reports whether s is a strategy a caller may pass.
func isMergeStrategy(s string) bool {
	switch s {
	case MergeStrategyEnrich, MergeStrategyOverwrite, MergeStrategyKeepRicher:
		return true
	}
	return false
}

// loadObjectMergeSides reads both live main-graph heads and applies the guards
// that must hold for preview and merge alike.
func (s *Service) loadObjectMergeSides(ctx context.Context, db bun.IDB, projectID uuid.UUID, req *ObjectMergeRequest) (*GraphObject, *GraphObject, error) {
	if req.TargetCanonicalID == uuid.Nil || req.SourceCanonicalID == uuid.Nil {
		return nil, nil, apperror.New(400, "invalid_merge_request",
			"target and source canonical ids are required")
	}
	if req.TargetCanonicalID == req.SourceCanonicalID {
		return nil, nil, apperror.New(400, "invalid_merge_request",
			"cannot merge an object into itself")
	}

	target, err := s.repo.GetHeadByCanonicalID(ctx, db, projectID, req.TargetCanonicalID, nil)
	if err != nil {
		if errors.Is(err, apperror.ErrNotFound) {
			return nil, nil, apperror.New(404, "target_not_found",
				"the target object has no live main-graph head")
		}
		return nil, nil, fmt.Errorf("read merge target: %w", err)
	}
	source, err := s.repo.GetHeadByCanonicalID(ctx, db, projectID, req.SourceCanonicalID, nil)
	if err != nil {
		if errors.Is(err, apperror.ErrNotFound) {
			return nil, nil, apperror.New(404, "source_not_found",
				"the source object has no live main-graph head")
		}
		return nil, nil, fmt.Errorf("read merge source: %w", err)
	}

	if target.DeletedAt != nil {
		return nil, nil, apperror.New(409, "target_deleted", "the target object is deleted")
	}
	if source.DeletedAt != nil {
		return nil, nil, apperror.New(409, "source_deleted",
			"the source object is already deleted or absorbed")
	}
	if source.MergedToCanonicalID != nil {
		return nil, nil, apperror.New(409, "source_already_merged",
			"the source object was already merged into another canonical")
	}

	return target, source, nil
}

// keepTypeFor resolves the survivor's type from the request, refusing a type
// that belongs to neither side.
func keepTypeFor(req *ObjectMergeRequest, target, source *GraphObject) (string, error) {
	keep := strings.TrimSpace(req.KeepType)
	if keep == "" {
		return target.Type, nil
	}
	if keep != target.Type && keep != source.Type {
		return "", apperror.New(400, "invalid_keep_type",
			fmt.Sprintf("keep_type must be one of the two objects' types (%q or %q)",
				target.Type, source.Type))
	}
	return keep, nil
}

// buildObjectMergePlan computes the whole merge without writing. MergeObjects
// applies exactly this plan inside its transaction, so the plan an agent
// approves is the plan that runs.
func (s *Service) buildObjectMergePlan(ctx context.Context, db bun.IDB, projectID uuid.UUID, req *ObjectMergeRequest) (*ObjectMergePlan, *GraphObject, *GraphObject, error) {
	target, source, err := s.loadObjectMergeSides(ctx, db, projectID, req)
	if err != nil {
		return nil, nil, nil, err
	}

	keepType, err := keepTypeFor(req, target, source)
	if err != nil {
		return nil, nil, nil, err
	}

	strategy := req.Strategy
	if strategy == "" {
		strategy = MergeStrategyEnrich
	}
	if !isMergeStrategy(strategy) {
		return nil, nil, nil, apperror.New(400, "invalid_strategy",
			fmt.Sprintf("strategy must be one of %q, %q, %q",
				MergeStrategyEnrich, MergeStrategyOverwrite, MergeStrategyKeepRicher))
	}

	plan := &ObjectMergePlan{
		Target:      s.mergeSide(ctx, db, projectID, target),
		Source:      s.mergeSide(ctx, db, projectID, source),
		KeepType:    keepType,
		Strategy:    strategy,
		TypeChanged: keepType != target.Type,
	}

	// A survivor whose type changes keeps its key, so the (project, type, key)
	// uniqueness of main-graph heads must be checked here rather than discovered
	// as a unique-violation mid-transaction. The uniqueness index is partial
	// (`deleted_at IS NULL`), so a tombstone under the new type does not block —
	// and FindHeadByTypeAndKey does return tombstones, because the upsert restore
	// path needs them.
	if plan.TypeChanged && target.Key != nil && *target.Key != "" {
		conflict, ferr := s.repo.FindHeadByTypeAndKey(ctx, db, projectID, nil, keepType, *target.Key)
		if ferr != nil {
			return nil, nil, nil, fmt.Errorf("check keep_type key conflict: %w", ferr)
		}
		if conflict != nil && conflict.DeletedAt == nil && conflict.CanonicalID != target.CanonicalID {
			return nil, nil, nil, apperror.New(409, "keep_type_key_conflict",
				fmt.Sprintf("another %s object already uses key %q; keep the survivor's own type or merge the other way round",
					keepType, *target.Key))
		}
	}

	// Property plan, computed exactly as the merge will apply it. Provenance is
	// exempt from the strategy: both sides' sources always survive, so a
	// provenance key is neither a fill nor a conflict, whatever the policy.
	_, filled, conflicting := planObjectProperties(strategy, target.Properties, source.Properties)
	plan.PropertiesFilled = withoutProvenanceKeys(filled)
	plan.PropertiesConflicting = withoutProvenanceKeys(conflicting)
	plan.LabelsAdded = labelsOnlyIn(source.Labels, target.Labels)
	if len(plan.PropertiesConflicting) > 0 && strategy != MergeStrategyOverwrite {
		rule := "in the survivor's favour"
		if strategy == MergeStrategyKeepRicher {
			rule = "towards the richer value"
		}
		plan.Warnings = append(plan.Warnings,
			fmt.Sprintf("%d property conflict(s) resolved %s", len(plan.PropertiesConflicting), rule))
	}
	if target.Type != source.Type {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("types differ: %s → %s (survivor keeps %s)",
			source.Type, target.Type, keepType))
	}

	// Relationship plan: what happens to the absorbed object's edges when their
	// endpoint moves to the survivor.
	rels, err := s.repo.GetRelationshipsByEndpoint(ctx, db, projectID, source.CanonicalID, nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read source relationships: %w", err)
	}
	for _, rel := range rels {
		newSrc, newDst := repointedEndpoints(rel, source.CanonicalID, target.CanonicalID)
		if newSrc == newDst {
			plan.RelationshipsDropped++
			continue
		}
		existing, herr := s.repo.GetRelationshipHead(ctx, db, projectID, nil, rel.Type, newSrc, newDst)
		if herr != nil {
			return nil, nil, nil, fmt.Errorf("check relationship collision: %w", herr)
		}
		if existing != nil && existing.DeletedAt != nil {
			plan.RelationshipsDropped++
			plan.Warnings = append(plan.Warnings, fmt.Sprintf(
				"edge %s→%s was deleted; the duplicate assertion is dropped, not revived",
				rel.Type, newDst))
			continue
		}
		if existing != nil && existing.CanonicalID != rel.CanonicalID {
			plan.RelationshipsCollapsed++
			continue
		}
		plan.RelationshipsRepointed++
	}

	sort.Strings(plan.PropertiesFilled)
	sort.Strings(plan.PropertiesConflicting)
	sort.Strings(plan.LabelsAdded)
	return plan, target, source, nil
}

// PreviewObjectMerge computes the merge plan without writing anything.
func (s *Service) PreviewObjectMerge(ctx context.Context, req *ObjectMergeRequest) (*ObjectMergePlan, error) {
	plan, _, _, err := s.buildObjectMergePlan(ctx, s.repo.DB(), req.ProjectID, req)
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// mergeDropBudgetError refuses a merge that would drop more edges than the
// caller's budget allows. It is refused, never applied: both call sites run
// before anything is committed, so a refused merge leaves the graph and the
// queue untouched.
func mergeDropBudgetError(dropped, budget int) error {
	return apperror.New(409, "merge_would_drop_relationships", fmt.Sprintf(
		"this merge drops %d relationship(s) exceeding max_relationships_dropped=%d; nothing was written. "+
			"Raise the budget only when the drops are accounted for (a self-loop, or a duplicate of a deleted edge), "+
			"otherwise defer the pair", dropped, budget))
}

// checkRelationshipDropBudget applies a budget to a drop count. A nil budget
// allows any number of drops.
func checkRelationshipDropBudget(budget *int, dropped int) error {
	if budget == nil || dropped <= *budget {
		return nil
	}
	return mergeDropBudgetError(dropped, *budget)
}

// MergeObjects absorbs req.SourceCanonicalID into req.TargetCanonicalID.
//
// The whole thing is one transaction: the survivor's new version, the absorbed
// object's tombstone, every repointed edge and the queue rows the merge settles
// either all land or none do. A partial absorb is the worst outcome available —
// it leaves edges pointing at a deleted object, which is exactly the orphan this
// mechanism exists to remove.
func (s *Service) MergeObjects(ctx context.Context, req *ObjectMergeRequest) (*ObjectMergeResult, error) {
	// The plan is computed outside the transaction for its cheap reads, then
	// re-validated under lock below: a concurrent write between the two is caught
	// by the version check, not silently applied to stale data.
	plan, _, _, err := s.buildObjectMergePlan(ctx, s.repo.DB(), req.ProjectID, req)
	if err != nil {
		return nil, err
	}
	// Refuse before opening the transaction, using the plan's count. It agrees
	// with the merge's own count unless a concurrent write lands between the
	// two reads, so the cheap pre-check is exact in the common case and can only
	// over-count in a race (a spurious refusal, never a silent loss). The budget
	// is re-checked against the actual count once the edges have moved, because
	// an edge written between the plan and the lock could also add a drop the
	// plan never saw.
	if err := checkRelationshipDropBudget(req.MaxRelationshipsDropped, plan.RelationshipsDropped); err != nil {
		return nil, err
	}

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer s.rollbackTx(tx)

	// Lock both objects in canonical-id order so two merges touching the same
	// pair cannot deadlock each other.
	locks := []uuid.UUID{req.TargetCanonicalID, req.SourceCanonicalID}
	sort.Slice(locks, func(i, j int) bool { return locks[i].String() < locks[j].String() })
	for _, cid := range locks {
		if err := s.repo.AcquireObjectLock(ctx, tx.Tx, cid); err != nil {
			return nil, fmt.Errorf("lock object %s: %w", cid, err)
		}
	}

	target, source, err := s.loadObjectMergeSides(ctx, tx, req.ProjectID, req)
	if err != nil {
		return nil, err
	}
	// The plan was built from an unlocked read; if either head advanced, the plan
	// the caller approved is not the plan that would run.
	if target.Version != plan.Target.Version || source.Version != plan.Source.Version {
		return nil, apperror.New(409, "merge_plan_stale",
			"one of the objects changed while the merge plan was being made; preview it again")
	}

	mergedClass, mergedOwner, err := resolveMergedOwner(
		source.DataClass, source.OwnerSourceID, target.DataClass, target.OwnerSourceID)
	if err != nil {
		return nil, err
	}
	if err := s.refuseConsolidationOverExclusiveOwner(ctx, req.ProjectID, target, source); err != nil {
		return nil, err
	}

	strategy := plan.Strategy
	mergedProps, _, _ := planObjectProperties(strategy, target.Properties, source.Properties)
	// Provenance is exempt from the property policy, as in every other merge
	// path: absorbing must never drop the other document's sources.
	mergedProps = applyProvenanceUnion(mergedProps, target.Properties, source.Properties)
	// Branch merge lets the newest description win regardless of policy, because
	// there the two sides are the same entity seen twice and recency is the only
	// signal. Here the decider named the survivor and a property policy
	// deliberately, so a recency heuristic would silently override the choice the
	// preview showed — and preview and merge must agree. The absorbed description
	// stays in the absorbed object's version history, and `overwrite` is how a
	// caller says the other side's text should win.

	labels := unionLabels(target.Labels, source.Labels)
	if labels == nil {
		labels = []string{}
	}
	name := target.Name
	if name == nil || strings.TrimSpace(*name) == "" {
		name = source.Name
	}

	reason := strings.TrimSpace(req.Reason)
	decidedBy := strings.TrimSpace(req.DecidedBy)
	changeSummary := map[string]any{
		"source":                "consolidation",
		"strategy":              strategy,
		"absorbed_canonical_id": source.CanonicalID.String(),
		"absorbed_type":         source.Type,
		"keep_type":             plan.KeepType,
	}
	if reason != "" {
		changeSummary["reason"] = reason
	}
	if decidedBy != "" {
		changeSummary["decided_by"] = decidedBy
	}

	newVersion := &GraphObject{
		Type:          plan.KeepType,
		Name:          name,
		Key:           target.Key,
		Status:        target.Status,
		Namespace:     target.Namespace,
		Labels:        labels,
		Properties:    mergedProps,
		ProjectID:     req.ProjectID,
		ChangeSummary: changeSummary,
		DataClass:     mergedClass,
		OwnerSourceID: mergedOwner,
	}
	if err := s.repo.CreateVersion(ctx, tx.Tx, target, newVersion); err != nil {
		return nil, fmt.Errorf("write survivor version: %w", err)
	}
	if err := s.unionMergeContributions(ctx, tx.Tx, req.ProjectID, ContributionSubjectObject,
		[]uuid.UUID{target.ID, source.ID}, newVersion.ID, newVersion.BranchID); err != nil {
		return nil, fmt.Errorf("union object contributions: %w", err)
	}
	if err := s.markMergedOutcomes(ctx, tx.Tx, req.ProjectID, ContributionSubjectObject,
		newVersion.ID, newVersion.CanonicalID); err != nil {
		return nil, fmt.Errorf("record merged outcome: %w", err)
	}

	relStats, relEmbeddingIDs, err := s.repointObjectRelationships(ctx, tx.Tx, req.ProjectID,
		target.CanonicalID, source.CanonicalID, strategy, changeSummary)
	if err != nil {
		return nil, err
	}
	// The authoritative drop count. A refusal here rolls the whole transaction
	// back through the deferred rollback, so the graph is unchanged.
	if err := checkRelationshipDropBudget(req.MaxRelationshipsDropped, relStats.dropped); err != nil {
		return nil, err
	}

	// Tombstone the absorbed head with the merge ledger on it. The tombstone is
	// the live HEAD, so the pointer has to ride the version write: stamping the
	// superseded row would leave the head looking like an ordinary deletion.
	actorType, actorID := actorFromContext(ctx, nil)
	reasonPtr := &reason
	if reason == "" {
		reasonPtr = nil
	}
	if err := s.repo.SoftDeleteInto(ctx, tx.Tx, source, actorType, actorID, reasonPtr,
		&target.CanonicalID); err != nil {
		return nil, fmt.Errorf("tombstone absorbed object: %w", err)
	}

	settled, err := settleConsolidationPairs(ctx, tx.Tx, req.ProjectID,
		target.CanonicalID, source.CanonicalID, plan, reason, decidedBy)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit consolidation merge: %w", err)
	}

	// Only after the commit: an embedding job for a version that rolled back
	// would point at a row that does not exist.
	s.enqueueEmbeddingForType(ctx, req.ProjectID, newVersion.Type, newVersion.ID.String())
	if len(relEmbeddingIDs) > 0 && s.relEmbeddingEnqueuer != nil {
		if _, err := s.relEmbeddingEnqueuer.EnqueueBatchRelationshipEmbeddings(ctx, relEmbeddingIDs); err != nil {
			s.log.Warn("failed to enqueue relationship embeddings after consolidation merge",
				logger.Error(err))
		}
	}

	plan.RelationshipsRepointed = relStats.repointed
	plan.RelationshipsCollapsed = relStats.collapsed
	plan.RelationshipsDropped = relStats.dropped

	return &ObjectMergeResult{
		Plan:            plan,
		MergedVersionID: newVersion.ID,
		PairsSettled:    settled,
	}, nil
}

// mergeSide renders one object for a plan, including its live relationship
// degree (the prior an agent uses to pick the survivor).
func (s *Service) mergeSide(ctx context.Context, db bun.IDB, projectID uuid.UUID, obj *GraphObject) *ObjectMergeSide {
	side := &ObjectMergeSide{
		CanonicalID: obj.CanonicalID,
		EntityID:    obj.ID,
		Type:        obj.Type,
		Version:     obj.Version,
		DataClass:   obj.DataClass,
	}
	if obj.Name != nil {
		side.Name = *obj.Name
	}
	if d, ok := obj.Properties["description"].(string); ok {
		side.Description = d
	}
	if rels, err := s.repo.GetRelationshipsByEndpoint(ctx, db, projectID, obj.CanonicalID, nil); err == nil {
		side.Degree = len(rels)
	}
	return side
}

// planObjectProperties applies the strategy to (survivor, absorbed) properties
// and reports the keys filled and the keys that conflicted. It never mutates its
// inputs.
func planObjectProperties(strategy string, winner, loser map[string]any) (merged map[string]any, filled, conflicting []string) {
	switch strategy {
	case MergeStrategyOverwrite:
		// The absorbed side wins conflicts, but a key it does not carry must not
		// delete the survivor's value.
		merged = map[string]any{}
		for k, v := range winner {
			merged[k] = v
		}
		for k, lv := range loser {
			if k == "" {
				continue
			}
			if wv, ok := winner[k]; ok && !propEmpty(wv) && !propEmpty(lv) && fmt.Sprint(wv) != fmt.Sprint(lv) {
				conflicting = append(conflicting, k)
			}
			if propEmpty(lv) {
				continue
			}
			merged[k] = lv
		}
		return merged, filled, conflicting

	case MergeStrategyKeepRicher:
		merged = map[string]any{}
		for k, v := range winner {
			merged[k] = v
		}
		for k, lv := range loser {
			if k == "" {
				continue
			}
			wv, ok := winner[k]
			if !ok || propEmpty(wv) {
				if !propEmpty(lv) {
					merged[k] = lv
					filled = append(filled, k)
				}
				continue
			}
			if propEmpty(lv) {
				continue
			}
			if fmt.Sprint(wv) == fmt.Sprint(lv) {
				continue
			}
			conflicting = append(conflicting, k)
			if propRichness(lv) > propRichness(wv) {
				merged[k] = lv
			}
		}
		return merged, filled, conflicting

	default: // MergeStrategyEnrich
		merged = map[string]any{}
		for k, v := range winner {
			merged[k] = v
		}
		for k, lv := range loser {
			if k == "" {
				continue
			}
			wv, ok := winner[k]
			if !ok || propEmpty(wv) {
				if !propEmpty(lv) {
					merged[k] = lv
					filled = append(filled, k)
				}
				continue
			}
			if !propEmpty(lv) && fmt.Sprint(wv) != fmt.Sprint(lv) {
				conflicting = append(conflicting, k)
			}
		}
		return merged, filled, conflicting
	}
}

// propEmpty reports whether a property carries no value. Mirrors the "empty"
// notion applyPropsPolicy uses so the two cannot disagree about a fill.
func propEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(t) == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false
}

// propRichness is the keep_richer heuristic: more content wins a conflict. A
// longer description, a longer list, a larger object. Deliberately crude and
// symmetric, so it never prefers a side for a reason the caller cannot see.
func propRichness(v any) int {
	switch t := v.(type) {
	case nil:
		return 0
	case []any:
		return len(t)
	case map[string]any:
		return 2 * len(t)
	}
	return len(fmt.Sprint(v))
}

// labelsOnlyIn returns the labels present in extra but not in base, in a stable
// order.
func labelsOnlyIn(extra, base []string) []string {
	if len(extra) == 0 {
		return nil
	}
	have := make(map[string]bool, len(base))
	for _, l := range base {
		have[l] = true
	}
	out := make([]string, 0, len(extra))
	for _, l := range extra {
		if !have[l] {
			out = append(out, l)
		}
	}
	return out
}

// repointedEndpoints moves an endpoint that is the absorbed canonical onto the
// survivor.
func repointedEndpoints(rel *GraphRelationship, absorbed, survivor uuid.UUID) (uuid.UUID, uuid.UUID) {
	src, dst := rel.SrcID, rel.DstID
	if src == absorbed {
		src = survivor
	}
	if dst == absorbed {
		dst = survivor
	}
	return src, dst
}

type relationshipRepointStats struct {
	repointed int
	collapsed int
	dropped   int
}

// repointObjectRelationships moves every edge that touched the absorbed object
// onto the survivor.
//
// Three outcomes, and the third is the one a hand-written fix gets wrong:
//   - a plain repoint writes a new version of the relationship with the moved
//     endpoint, keeping its canonical id and therefore its history;
//   - a collision (the survivor already has an edge of the same type to the same
//     other endpoint) absorbs the moving edge into the existing one — properties
//     per strategy, provenance unioned, contributions unioned, merged outcome
//     recorded — and tombstones the mover;
//   - a self-loop (both endpoints were the absorbed object) is dropped: it is
//     true of one object, not of the survivor.
func (s *Service) repointObjectRelationships(
	ctx context.Context,
	tx bun.Tx,
	projectID, survivor, absorbed uuid.UUID,
	strategy string,
	changeSummary map[string]any,
) (relationshipRepointStats, []string, error) {
	stats := relationshipRepointStats{}
	var embeddingIDs []string

	rels, err := s.repo.GetRelationshipsByEndpoint(ctx, tx, projectID, absorbed, nil)
	if err != nil {
		return stats, nil, fmt.Errorf("read absorbed object relationships: %w", err)
	}

	actorType, actorID := actorFromContext(ctx, nil)

	for _, rel := range rels {
		newSrc, newDst := repointedEndpoints(rel, absorbed, survivor)

		if newSrc == newDst {
			if err := s.repo.SoftDeleteRelationship(ctx, tx, rel, actorType, actorID, mergeReasonPtr("self-loop after consolidation")); err != nil {
				return stats, nil, fmt.Errorf("drop self-loop relationship %s: %w", rel.CanonicalID, err)
			}
			stats.dropped++
			continue
		}

		existing, err := s.repo.GetRelationshipHead(ctx, tx, projectID, nil, rel.Type, newSrc, newDst)
		if err != nil {
			return stats, nil, fmt.Errorf("resolve relationship collision %s: %w", rel.CanonicalID, err)
		}

		// A tombstoned edge is a decision, not a collision: someone said this
		// edge is not true. Reviving it because another document asserted it
		// would silently undo that decision, so the duplicate assertion is
		// dropped instead — and the plan says so.
		if existing != nil && existing.DeletedAt != nil {
			if err := s.repo.SoftDeleteRelationship(ctx, tx, rel, actorType, actorID,
				mergeReasonPtr("duplicate of a relationship that was deleted")); err != nil {
				return stats, nil, fmt.Errorf("drop duplicate of deleted relationship %s: %w", rel.CanonicalID, err)
			}
			stats.dropped++
			continue
		}

		if existing != nil && existing.CanonicalID != rel.CanonicalID {
			mergedProps, _, _ := planObjectProperties(strategy, existing.Properties, rel.Properties)
			mergedProps = applyProvenanceUnion(mergedProps, existing.Properties, rel.Properties)
			newVersion := &GraphRelationship{
				Properties:    mergedProps,
				Label:         existing.Label,
				Weight:        existing.Weight,
				ProjectID:     projectID,
				ChangeSummary: changeSummary,
			}
			if err := s.repo.CreateRelationshipVersion(ctx, tx, existing, newVersion); err != nil {
				return stats, nil, fmt.Errorf("collapse relationship %s into %s: %w",
					rel.CanonicalID, existing.CanonicalID, err)
			}
			if err := s.unionMergeContributions(ctx, tx, projectID, ContributionSubjectRelationship,
				[]uuid.UUID{existing.ID, rel.ID}, newVersion.ID, newVersion.BranchID); err != nil {
				return stats, nil, fmt.Errorf("collapse relationship %s: %w", rel.CanonicalID, err)
			}
			if err := s.markMergedOutcomes(ctx, tx, projectID, ContributionSubjectRelationship,
				newVersion.ID, newVersion.CanonicalID); err != nil {
				return stats, nil, fmt.Errorf("collapse relationship %s: merged outcome: %w", rel.CanonicalID, err)
			}
			if err := s.repo.SoftDeleteRelationship(ctx, tx, rel, actorType, actorID,
				mergeReasonPtr("collapsed into an equivalent relationship")); err != nil {
				return stats, nil, fmt.Errorf("tombstone collapsed relationship %s: %w", rel.CanonicalID, err)
			}
			embeddingIDs = append(embeddingIDs, newVersion.ID.String())
			stats.collapsed++
			continue
		}

		newVersion := &GraphRelationship{
			Properties:    rel.Properties,
			Label:         rel.Label,
			Weight:        rel.Weight,
			ProjectID:     projectID,
			ChangeSummary: changeSummary,
		}
		if err := s.repo.createRelationshipVersion(ctx, tx, rel, newVersion, newSrc, newDst); err != nil {
			return stats, nil, fmt.Errorf("repoint relationship %s: %w", rel.CanonicalID, err)
		}
		embeddingIDs = append(embeddingIDs, newVersion.ID.String())
		stats.repointed++
	}

	return stats, embeddingIDs, nil
}

// refuseConsolidationOverExclusiveOwner refuses a merge that would version a
// source-owned object whose source has opted into exclusive write policy and
// did not list the caller as a principal. Same policy as branch merge, applied
// to the two heads a consolidation touches.
func (s *Service) refuseConsolidationOverExclusiveOwner(ctx context.Context, projectID uuid.UUID, heads ...*GraphObject) error {
	owners := make(map[uuid.UUID]*GraphObject)
	for _, head := range heads {
		if head == nil || !sourceOwnedClass(head.DataClass) || head.OwnerSourceID == nil {
			continue
		}
		owners[*head.OwnerSourceID] = head
	}
	if len(owners) == 0 {
		return nil
	}
	sourceIDs := make([]uuid.UUID, 0, len(owners))
	for id := range owners {
		sourceIDs = append(sourceIDs, id)
	}
	policies, err := s.repo.SourceWritePolicies(ctx, s.repo.DB(), projectID, sourceIDs)
	if err != nil {
		return err
	}
	principals, err := ListSourceWritePrincipals(ctx, s.repo.DB(), projectID, sourceIDs)
	if err != nil {
		return err
	}
	actor := sourceWriteActorFromContext(ctx, nil)
	if actor.Type == ActorUser && actor.ID != nil {
		role, rerr := s.repo.projectRole(ctx, s.repo.DB(), projectID, *actor.ID)
		if rerr != nil {
			return rerr
		}
		actor.Role = role
	}
	for owner := range owners {
		if policies[owner] != SourceWritePolicyExclusive {
			continue
		}
		if sourceWritePermitted(owner, principals[owner], actor) {
			continue
		}
		return sourceOwnedWriteRefusal(owner)
	}
	return nil
}

// settleConsolidationPairs records a merge on the queue: the exact pair becomes
// `merged`, and every other pair naming the absorbed object becomes `stale` in
// the same transaction. Every status except `merged` is settled, not just
// `proposed`: once the object is absorbed, a `distinct` or `deferred` verdict
// about it is obsolete — the two entities it judged no longer exist — and
// leaving it would show a decider a pair whose side is gone.
//
// Staling retires the pair's status, never its history: reason, decided_by and
// decided_at belong to whoever made the earlier verdict, so they are written
// only on the pair this merge actually decided. A staled `distinct` row keeps
// its original rationale for the audit trail, and a staled `proposed` row is
// still not claiming a verdict it never received.
//
// The pair rows are locked first so a verdict landing concurrently cannot slip
// between this read and the write: a `distinct` that commits first is overwritten
// here (the graph is merged, so the verdict is moot), and one that arrives after
// sees the locked, already-merged row and refuses.
func settleConsolidationPairs(
	ctx context.Context,
	tx bun.Tx,
	projectID, survivor, absorbed uuid.UUID,
	plan *ObjectMergePlan,
	reason, decidedBy string,
) (int, error) {
	keepType := plan.KeepType
	strategy := plan.Strategy
	var reasonPtr, decidedByPtr *string
	if r := strings.TrimSpace(reason); r != "" {
		reasonPtr = &r
	}
	if d := strings.TrimSpace(decidedBy); d != "" {
		decidedByPtr = &d
	}

	if _, err := tx.NewRaw(`
		SELECT id FROM kb.consolidation_pairs
		WHERE project_id = ? AND (a_canonical_id = ? OR b_canonical_id = ?)
		ORDER BY id
		FOR UPDATE`, projectID, absorbed, absorbed).Exec(ctx); err != nil {
		return 0, fmt.Errorf("lock consolidation pairs: %w", err)
	}

	res, err := tx.NewUpdate().
		Model((*ConsolidationPair)(nil)).
		Set("status = CASE WHEN a_canonical_id = ? AND b_canonical_id = ? THEN ? ELSE ? END",
			minCanonical(survivor, absorbed), maxCanonical(survivor, absorbed),
			ConsolidationStatusMerged, ConsolidationStatusStale).
		Set("keep_type = CASE WHEN a_canonical_id = ? AND b_canonical_id = ? THEN ? ELSE keep_type END",
			minCanonical(survivor, absorbed), maxCanonical(survivor, absorbed), keepType).
		Set("strategy = CASE WHEN a_canonical_id = ? AND b_canonical_id = ? THEN ? ELSE strategy END",
			minCanonical(survivor, absorbed), maxCanonical(survivor, absorbed), strategy).
		Set("plan = CASE WHEN a_canonical_id = ? AND b_canonical_id = ? THEN ?::jsonb ELSE plan END",
			minCanonical(survivor, absorbed), maxCanonical(survivor, absorbed), planJSON(plan)).
		// Only the merged pair names a survivor: a staled row was never decided,
		// and writing the survivor onto it would claim a verdict it did not get.
		Set("merge_canonical_id = CASE WHEN a_canonical_id = ? AND b_canonical_id = ? THEN ? ELSE merge_canonical_id END",
			minCanonical(survivor, absorbed), maxCanonical(survivor, absorbed), survivor).
		// The verdict columns belong to the pair this merge decided. A staled row
		// was settled by the graph, not by its decider, so it keeps whatever
		// rationale it already carried rather than having the merge's reason
		// written over it.
		Set("reason = CASE WHEN a_canonical_id = ? AND b_canonical_id = ? THEN COALESCE(?, reason) ELSE reason END",
			minCanonical(survivor, absorbed), maxCanonical(survivor, absorbed), reasonPtr).
		Set("decided_by = CASE WHEN a_canonical_id = ? AND b_canonical_id = ? THEN COALESCE(?, decided_by) ELSE decided_by END",
			minCanonical(survivor, absorbed), maxCanonical(survivor, absorbed), decidedByPtr).
		Set("decided_at = CASE WHEN a_canonical_id = ? AND b_canonical_id = ? THEN now() ELSE decided_at END",
			minCanonical(survivor, absorbed), maxCanonical(survivor, absorbed)).
		Set("updated_at = now()").
		Where("project_id = ?", projectID).
		Where("status <> ?", ConsolidationStatusMerged).
		Where("(a_canonical_id = ? OR b_canonical_id = ?)", absorbed, absorbed).
		Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("settle consolidation pairs: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// withoutProvenanceKeys drops the reserved provenance keys from a property-key
// list: they are unioned whatever the strategy, so they are never a fill and
// never a conflict.
func withoutProvenanceKeys(keys []string) []string {
	if len(keys) == 0 {
		return keys
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		switch k {
		case provenanceSourcesKey, provenanceSourceIDKey, provenanceJobIDKey:
			continue
		}
		out = append(out, k)
	}
	return out
}

func minCanonical(a, b uuid.UUID) uuid.UUID {
	if a.String() < b.String() {
		return a
	}
	return b
}

func maxCanonical(a, b uuid.UUID) uuid.UUID {
	if a.String() > b.String() {
		return a
	}
	return b
}

// planJSON renders the plan for storage on the pair row. A marshal failure is not
// worth failing a merge over: the plan is audit colour, the merged columns are
// the record.
func planJSON(plan *ObjectMergePlan) string {
	if plan == nil {
		return "null"
	}
	b, err := json.Marshal(plan)
	if err != nil {
		return "null"
	}
	return string(b)
}

func mergeReasonPtr(s string) *string { return &s }

// objectMergedRefusal is the one refusal for a tombstone that carries the merge
// ledger. Both the live write path (upsertObject) and the explicit restore
// endpoint use it, so the two cannot disagree about whether an absorbed
// identity may be resurrected: it may not. Restoring the tombstone would bring
// back the duplicate the merge removed and leave the ledger pointing at a live
// object it no longer owns; unmerging is not an operation this package offers.
func objectMergedRefusal(obj *GraphObject) error {
	if obj == nil || obj.MergedToCanonicalID == nil {
		return nil
	}
	return apperror.New(409, "object_merged", fmt.Sprintf(
		"object %s (%s %q) was merged into canonical %s; write to that object instead",
		obj.ID, obj.Type, derefString(obj.Name), obj.MergedToCanonicalID))
}
