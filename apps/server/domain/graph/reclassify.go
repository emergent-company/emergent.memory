package graph

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// UnclassifiedMarkerKey is the property a `thing`-fallback object carries to
// record what the extractor proposed and why it was not accepted. The leading
// underscore is the internal-property convention: merge never treats such a key
// as a conflict, and the gateway's property editor and display list drop it.
//
// The key and its fields are exported from the graph package because the
// reclassify action lives here (the object write) while the extraction fallback
// writes the marker; extraction imports graph, so both spell it once.
const UnclassifiedMarkerKey = "_unclassified"

const (
	// UnclassifiedProposedTypeKey names the type the extractor proposed.
	UnclassifiedProposedTypeKey = "proposed_type"
	// UnclassifiedProposedPropertiesKey holds the raw properties the extractor
	// proposed, including the keys the root definition does not declare.
	UnclassifiedProposedPropertiesKey = "proposed_properties"
)

// UnclassifiedProposal is the reclassification an `_unclassified` marker
// proposes: the type to move the object to, and the extractor's raw properties.
type UnclassifiedProposal struct {
	Type       string
	Properties map[string]any
}

// parseUnclassifiedProposal reads the `_unclassified` marker from an object's
// properties. ok is false when the object carries no marker, when the marker is
// malformed, or when it names no proposed type — in every such case there is
// nothing to reclassify.
func parseUnclassifiedProposal(props map[string]any) (UnclassifiedProposal, bool) {
	raw, found := props[UnclassifiedMarkerKey]
	if !found {
		return UnclassifiedProposal{}, false
	}
	marker, ok := raw.(map[string]any)
	if !ok {
		return UnclassifiedProposal{}, false
	}
	proposedType, _ := marker[UnclassifiedProposedTypeKey].(string)
	proposedType = strings.TrimSpace(proposedType)
	if proposedType == "" {
		return UnclassifiedProposal{}, false
	}
	var proposed map[string]any
	if rawProps, ok := marker[UnclassifiedProposedPropertiesKey].(map[string]any); ok {
		proposed = rawProps
	}
	return UnclassifiedProposal{Type: proposedType, Properties: proposed}, true
}

// reclassifiedProperties builds the property map the retyped object is written
// with: the object's own content minus the bookkeeping marker, plus the
// proposed properties the root definition did not declare. A key already
// present at the top level wins over the stored proposal, because that value may
// have been reviewed or merged after the fallback write and the proposal is the
// older of the two.
func reclassifiedProperties(props map[string]any, proposal UnclassifiedProposal) map[string]any {
	out := make(map[string]any, len(props)+len(proposal.Properties))
	for key, value := range props {
		if key == UnclassifiedMarkerKey {
			continue
		}
		out[key] = value
	}
	for key, value := range proposal.Properties {
		if key == "" || key == UnclassifiedMarkerKey {
			continue
		}
		if _, exists := out[key]; exists {
			continue
		}
		out[key] = value
	}
	return out
}

// reclassifiedKey returns the key a retyped object keeps. The `thing` fallback
// scopes its dedup key to the proposed type ("Ada [Personage]") so two proposals
// that share a name but not a type cannot overwrite each other (#1594). Once the
// object carries the proposed type that scope is no longer needed — and keeping
// it would make the object unaddressable by its natural key, so a later
// extraction of the same entity would mint a duplicate. The suffix is stripped
// only when it is exactly the one the fallback appended.
func reclassifiedKey(key *string, proposedType string) *string {
	if key == nil {
		return nil
	}
	suffix := " [" + proposedType + "]"
	if !strings.HasSuffix(*key, suffix) {
		return key
	}
	base := strings.TrimSpace(strings.TrimSuffix(*key, suffix))
	if base == "" {
		return nil
	}
	return &base
}

// reclassifyChangeSummary records the property changes of the retype together
// with the type change itself. A type change is a column move, so the ordinary
// property diff cannot see it; the history must still name it.
func reclassifyChangeSummary(oldProps, newProps map[string]any, fromType, toType string) map[string]any {
	summary := computeChangeSummary(oldProps, newProps)
	if summary == nil {
		summary = map[string]any{}
	}
	updated, _ := summary["updated"].(map[string]any)
	if updated == nil {
		updated = map[string]any{}
		summary["updated"] = updated
	}
	updated["/type"] = map[string]any{"from": fromType, "to": toType}
	paths, _ := summary["paths"].([]string)
	summary["paths"] = append(paths, "/type")
	meta, _ := summary["meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		summary["meta"] = meta
	}
	meta["updated"] = len(updated)
	return summary
}

// ReclassifyObject moves an `_unclassified` root-typed object to the type its
// marker proposes, once that type is installed in the project's effective
// schema.
//
// This is the recovery action the `thing` unknown-type fallback needs: the
// fallback persists an unknown-type payload as the reserved root and records
// the proposed type in `_unclassified`, but nothing could make it a `Personage`
// once that type was installed (#1681). The write is a normal object version —
// a new HEAD with a version row, the merged content validated against the
// target schema, and a fresh embedding for the new type/name/properties — not
// a bare type-column update.
//
// id may be the physical id written by the fallback or a canonical id. On the
// default staging-branch path the write is published by a merge as a NEW row
// with a NEW canonical id, so a physical id is resolved through the merge
// ledger (merged_to_canonical_id) before the write; the merge target's own
// branch is honoured rather than assumed to be main. The ledger is followed
// transitively (ResolveMergeTarget): a survivor that was itself absorbed later
// forms a chain, and one hop would land on a tombstone.
//
// A merged root object is retyped whole: the object carries the merged content,
// and the marker only names the last proposal's type. Splitting the proposed
// properties out would strand the other merged content on the reserved root. Retyping
// whole cannot lose properties; a key that already exists for the target type
// is refused rather than duplicated.
func (s *Service) ReclassifyObject(ctx context.Context, projectID, id uuid.UUID, actorID *uuid.UUID) (*GraphObjectResponse, error) {
	if s.schemaProvider == nil {
		return nil, apperror.NewConflict("cannot reclassify: project schemas are unavailable, so the proposed type cannot be verified as installed")
	}
	schemas, err := s.schemaProvider.GetProjectSchemas(ctx, projectID.String())
	if err != nil {
		return nil, apperror.NewInternal("failed to load project schemas", err)
	}
	if schemas == nil {
		return nil, apperror.NewConflict("cannot reclassify: the project has no effective object schema")
	}

	// Resolve the row the caller named before opening the transaction: a
	// physical id from the fallback may point at a source-branch row whose
	// content was published under a new canonical.
	row, err := s.repo.GetByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	canonicalID := row.CanonicalID
	branchID := row.BranchID
	followMerge := row.MergedToCanonicalID != nil
	if followMerge {
		canonicalID = *row.MergedToCanonicalID
	}

	actorType, actorID := actorFromContext(ctx, actorID)

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, apperror.NewInternal("failed to begin reclassify transaction", err)
	}
	defer s.rollbackTx(tx)

	// A merged row's ledger pointer can itself be a tombstone: a convergence
	// chain (A→B→C) leaves B deleted and merged into C, so following one
	// hop would read B's tombstone as if it were the live survivor. Resolve the
	// chain to its exit before locking and reading the head.
	if followMerge {
		canonicalID, err = s.repo.ResolveMergeTarget(ctx, tx.Tx, projectID, canonicalID)
		if err != nil {
			return nil, err
		}
	}

	if err := s.repo.AcquireObjectLock(ctx, tx.Tx, canonicalID); err != nil {
		return nil, err
	}

	var head *GraphObject
	if followMerge {
		head, err = s.repo.GetHeadByCanonicalIDAnyBranch(ctx, tx.Tx, projectID, canonicalID)
	} else {
		head, err = s.repo.GetHeadByCanonicalID(ctx, tx.Tx, projectID, canonicalID, branchID)
	}
	if err != nil {
		return nil, err
	}
	if head.DeletedAt != nil {
		return nil, apperror.NewBadRequest("cannot reclassify deleted object")
	}

	proposal, ok := parseUnclassifiedProposal(head.Properties)
	if !ok {
		return nil, apperror.NewConflict("cannot reclassify: the object carries no complete _unclassified marker")
	}
	if proposal.Type == catalog.RootTypeName {
		return nil, apperror.NewConflict("cannot reclassify: the marker proposes the reserved root type")
	}
	if proposal.Type == head.Type {
		return nil, apperror.NewConflict(fmt.Sprintf("cannot reclassify: the object is already of type %q", proposal.Type))
	}

	schema, installed := schemas.ObjectSchemas[proposal.Type]
	if !installed {
		return nil, apperror.NewConflict(fmt.Sprintf(
			"cannot reclassify: type %q is not installed in this project's effective schema", proposal.Type))
	}

	props := reclassifiedProperties(head.Properties, proposal)
	validated, err := validateProperties(props, schema)
	if err != nil {
		return nil, apperror.NewBadRequest("cannot reclassify: " + err.Error())
	}
	applySchemaDefaults(validated, schema)

	newKey := reclassifiedKey(head.Key, proposal.Type)

	// A retype into an existing identity would create the duplicate the
	// quarantine path refuses; surface it as an explicit conflict the reviewer
	// can resolve by merging instead.
	if newKey != nil {
		existing, err := s.repo.FindHeadByTypeAndKey(ctx, tx.Tx, projectID, head.BranchID, proposal.Type, *newKey)
		if err != nil {
			return nil, err
		}
		if existing != nil && existing.DeletedAt == nil {
			return nil, apperror.NewConflict(fmt.Sprintf(
				"cannot reclassify: an object of type %q with key %q already exists; merge the two objects instead",
				proposal.Type, *newKey))
		}
	}

	workCfg, err := s.objectTypeWorkConfig(ctx, projectID, proposal.Type)
	if err != nil {
		return nil, apperror.NewInternal("failed to load schemas", err)
	}
	if err := validateTypeStatus(workCfg, head.Status, nil); err != nil {
		return nil, apperror.NewConflict(fmt.Sprintf(
			"cannot reclassify: status %q is not allowed for type %q; set an allowed status first",
			derefString(head.Status), proposal.Type))
	}

	newVersion := &GraphObject{
		Type:       proposal.Type,
		Name:       head.Name,
		Key:        newKey,
		Status:     head.Status,
		Assignee:   head.Assignee,
		Properties: validated,
		Labels:     head.Labels,
		// The type change is the point of this write, so the resulting version
		// is a new identity for the embedding text: never carry the old vector.
		ChangeSummary: reclassifyChangeSummary(head.Properties, validated, head.Type, proposal.Type),
		ActorType:     &actorType,
		ActorID:       actorID,
	}
	if sv := s.resolveSchemaVersion(ctx, projectID, proposal.Type); sv != "" {
		newVersion.SchemaVersion = &sv
	}

	if err := s.repo.CreateVersion(ctx, tx.Tx, head, newVersion); err != nil {
		return nil, err
	}

	// The embedding text includes the type, so a retype always re-embeds. The
	// enqueue helper honours the target type's skipEmbeddings flag.
	if err := tx.Commit(); err != nil {
		return nil, apperror.NewInternal("failed to commit reclassify", err)
	}
	s.enqueueEmbeddingForType(ctx, projectID, proposal.Type, newVersion.ID.String())

	objType := newVersion.Type
	entityType := entityTypeObject
	fieldsChanged := []string{"type"}
	if newVersion.ChangeSummary != nil {
		if paths, ok := newVersion.ChangeSummary["paths"].([]string); ok {
			fieldsChanged = paths
		}
	}
	s.logEvent(ctx, LogParams{
		ProjectID:  projectID,
		BranchID:   newVersion.BranchID,
		EventType:  EventTypeUpdated,
		EntityType: &entityType,
		ObjectType: &objType,
		ActorType:  actorType,
		ActorID:    actorID,
		Metadata: map[string]any{
			"key":            derefString(newVersion.Key),
			"name":           objectTitle(newVersion),
			"object_type":    newVersion.Type,
			"previous_type":  head.Type,
			"fields_changed": fieldsChanged,
		},
	})

	resp := newVersion.ToResponse()
	resp.Properties = s.NormaliseDatePropertyValues(ctx, projectID, resp.Type, resp.Properties)
	s.emitObjectUpdated(ctx, resp)
	return resp, nil
}

// derefString returns the pointed-to string, or "" for nil.
func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
