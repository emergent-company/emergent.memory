package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// mcpActorIDFromContext resolves the acting principal for graph service writes
// that record an actor id (specialise/reclassify): a stamped agent actor wins,
// then the authenticated user.
func mcpActorIDFromContext(ctx context.Context) *uuid.UUID {
	if _, id, ok := auth.ActorFromContext(ctx); ok && id != nil {
		return id
	}
	if raw := auth.UserIDFromContext(ctx); raw != "" {
		if id, err := uuid.Parse(raw); err == nil {
			return &id
		}
	}
	return nil
}

// resolveSpecialisableEntityID resolves an entity_id argument that may be a
// UUID or an entity key into the object's canonical UUID.
func (s *Service) resolveSpecialisableEntityID(ctx context.Context, projectUUID uuid.UUID, projectID string, args map[string]any) (uuid.UUID, error) {
	raw, _ := args["entity_id"].(string)
	if raw == "" {
		return uuid.Nil, toolArgErrorf("missing required parameter: entity_id")
	}
	if id, err := uuid.Parse(raw); err == nil {
		return id, nil
	}
	resolved, keyErr := s.resolveEntityIDByKey(ctx, projectUUID, raw)
	if keyErr != nil {
		return uuid.Nil, invalidEntityRefError("entity_id", raw, keyErr)
	}
	return resolved, nil
}

// checkSpecialiseScope enforces the agent type scope and write rules for a
// retype from the reserved root to target, and field restrictions against the
// object's top-level properties. found=false means the target does not exist;
// the service call then reports the miss.
func (s *Service) checkSpecialiseScope(
	ctx context.Context,
	projectUUID uuid.UUID,
	projectID string,
	entityID uuid.UUID,
	target string,
	checkTarget bool,
) error {
	scope := TypeScopeFromContext(ctx)
	writeRules := AgentWriteRulesFromContext(ctx)

	typ, found, lerr := typeForScopeGate(func() (string, error) {
		return s.lookupObjectType(ctx, projectID, entityID)
	})
	if lerr != nil {
		return lerr
	}
	if !found {
		return nil
	}
	if !scope.AllowsObject(typ) {
		return toolForbiddenf("specialise entity: object type is not allowed for this agent's scope")
	}
	if !writeRules.UpdateAllowed(typ) {
		return toolForbiddenf("specialise entity: updating objects of type %q is not allowed for this agent", typ)
	}
	if !checkTarget {
		return nil
	}
	if !scope.AllowsObject(target) {
		return toolForbiddenf("specialise entity: target type is not allowed for this agent's scope")
	}
	if !writeRules.CreateAllowed(target) {
		return toolForbiddenf("specialise entity: creating objects of type %q is not allowed for this agent", target)
	}
	obj, err := s.graphService.GetByID(ctx, projectUUID, entityID, false)
	if err != nil {
		return fmt.Errorf("specialise entity: %w", err)
	}
	if obj != nil {
		if err := writeRules.CheckFields(target, obj.Properties); err != nil {
			return err
		}
	}
	return nil
}

// specialiseTargetFromObject reads the legacy `_unclassified` marker's proposed
// type, used to scope-check reclassify before the service resolves the same
// marker itself.
func specialiseTargetFromObject(obj *graph.GraphObjectResponse) string {
	if obj == nil {
		return ""
	}
	marker, ok := obj.Properties[graph.UnclassifiedMarkerKey].(map[string]any)
	if !ok {
		return ""
	}
	proposed, _ := marker[graph.UnclassifiedProposedTypeKey].(string)
	return strings.TrimSpace(proposed)
}

func (s *Service) executeSpecialiseEntity(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if s.graphService == nil {
		return nil, fmt.Errorf("graph service unavailable")
	}
	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}
	target, _ := args["type"].(string)
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, toolArgErrorf("missing required parameter: type")
	}
	entityID, err := s.resolveSpecialisableEntityID(ctx, projectUUID, projectID, args)
	if err != nil {
		return nil, err
	}
	if err := s.checkSpecialiseScope(ctx, projectUUID, projectID, entityID, target, true); err != nil {
		return nil, err
	}

	result, err := s.graphService.SpecialiseObject(ctx, projectUUID, entityID, target, mcpActorIDFromContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("specialise entity: %w", err)
	}
	opts := responseOptsFromArgs(args)
	return envelopeResult(true, map[string]any{
		"entity": slimEntity(result, opts),
	}, nil, "")
}

func (s *Service) executeReclassifyEntity(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if s.graphService == nil {
		return nil, fmt.Errorf("graph service unavailable")
	}
	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}
	entityID, err := s.resolveSpecialisableEntityID(ctx, projectUUID, projectID, args)
	if err != nil {
		return nil, err
	}

	// Scope-check the current object first; then read the marker's proposed
	// target so a restricted agent cannot reclassify into an out-of-scope type.
	if err := s.checkSpecialiseScope(ctx, projectUUID, projectID, entityID, "", false); err != nil {
		return nil, err
	}
	obj, err := s.graphService.GetByID(ctx, projectUUID, entityID, false)
	if err != nil {
		return nil, fmt.Errorf("reclassify entity: %w", err)
	}
	if target := specialiseTargetFromObject(obj); target != "" {
		if err := s.checkSpecialiseScope(ctx, projectUUID, projectID, entityID, target, true); err != nil {
			return nil, err
		}
	}

	result, err := s.graphService.ReclassifyObject(ctx, projectUUID, entityID, mcpActorIDFromContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("reclassify entity: %w", err)
	}
	opts := responseOptsFromArgs(args)
	return envelopeResult(true, map[string]any{
		"entity": slimEntity(result, opts),
	}, nil, "")
}
