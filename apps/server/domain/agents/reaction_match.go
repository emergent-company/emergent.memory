package agents

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// ReactionMatchesProperties evaluates the value predicates in a reaction
// config against the current HEAD properties of an object. An empty Match list
// matches every object; every listed predicate must match.
func ReactionMatchesProperties(rc *ReactionConfig, properties map[string]any) bool {
	if rc == nil || len(rc.Match) == 0 {
		return true
	}
	for _, match := range rc.Match {
		value, ok := propertyAt(properties, match.Path)
		if !propertyMatch(value, ok, match) {
			return false
		}
	}
	return true
}

// reactionMatchesHead reports whether an agent's value predicates accept the
// object's HEAD. It is the single expression the dispatch path uses, so a test
// of it is a test of the wiring rather than of a parallel copy.
func reactionMatchesHead(rc *ReactionConfig, head *graph.WorkObjectHead) bool {
	if rc == nil || len(rc.Match) == 0 {
		return true
	}
	return ReactionMatchesProperties(rc, reactionProperties(head))
}

// reactionProperties builds the value-predicate input for an object's HEAD. A
// predicate may name a graph-object column as well as a nested property, because
// only some of them live in `properties`.
//
// `status` is the case that matters: a create writes the top-level status column
// from the validated properties (`graph.Create` sets obj.Status from
// statusForWrite), and never mirrors the column back into the property map. So an
// object created with `{"status":"ready"}` at the top level has no
// `properties.status`, and a `{"path":"/status"}` predicate — which is exactly
// what DeriveReactionConfig emits for a single-status pickup rule — would never
// match it, silently stopping queued pickup for items created directly in a
// pickup status (API create, the web-UI new-object form, blueprint seeds).
// Source-ingested lanes were never affected: those writers mirror
// `properties.status` themselves.
//
// Nested properties win: the column only fills a path the property map does not
// already carry, so an object that does store `status` in properties keeps the
// authored value.
func reactionProperties(head *graph.WorkObjectHead) map[string]any {
	if head == nil {
		return nil
	}
	props := make(map[string]any, len(head.Properties)+4)
	for k, v := range head.Properties {
		props[k] = v
	}
	for _, col := range []struct {
		name  string
		value string
	}{
		{"status", head.Status},
		{"type", head.Type},
		{"key", head.Key},
		{"assignee", head.Assignee},
	} {
		if _, ok := props[col.name]; ok || col.value == "" {
			continue
		}
		props[col.name] = col.value
	}
	return props
}

func propertyAt(properties map[string]any, path string) (any, bool) {
	path = strings.TrimSpace(path)
	if path == "" || path == "/" {
		return properties, properties != nil
	}
	// modelref:allow — this splits a JSON-pointer path into property segments,
	// not a routed model name.
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	var cur any = properties
	for _, part := range parts {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[part]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func propertyMatch(value any, found bool, match ReactionPropertyMatch) bool {
	op := strings.ToLower(strings.TrimSpace(match.Operator))
	switch op {
	case "", "equals", "eq":
		return found && valuesEqual(value, match.Value)
	case "contains":
		return found && valueContains(value, match.Value)
	case "exists":
		return found && value != nil
	default:
		return false
	}
}

func valuesEqual(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func valueContains(value, want any) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, fmt.Sprint(want))
	case []string:
		for _, item := range v {
			if valuesEqual(item, want) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if valuesEqual(item, want) {
				return true
			}
		}
	}
	return false
}

// FindAgentsForObject returns the enabled reaction agents in projectID whose
// rules select an object of objectType with the given current properties. It is
// the one query "which agent may work this object", used by the source review
// gate to find reviewers and by anything else that needs the same answer.
//
// A definition with per-type rules selects only through them (type, a declared
// pickup trigger, and the rule's own conditions). A legacy agent — one with no
// rules at all — falls back to its reaction config: it must still be a reviewer
// registration, the object type must be listed (or wildcarded), its value
// predicates must accept the properties, and its legacy ReviewMatch must hold.
// Definitions are loaded in one query and indexed by id, so this is not N+1.
func (r *Repository) FindAgentsForObject(ctx context.Context, projectID, objectType string, properties map[string]any) ([]*Agent, error) {
	agents, err := r.FindEnabledByTriggerType(ctx, TriggerTypeReaction)
	if err != nil {
		return nil, err
	}
	defs, err := r.FindAllDefinitions(ctx, projectID, true)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*AgentDefinition, len(defs))
	for _, def := range defs {
		if def != nil {
			byID[def.ID] = def
		}
	}
	out := make([]*Agent, 0)
	for _, agent := range agents {
		if agent == nil || agent.ProjectID != projectID {
			continue
		}
		var def *AgentDefinition
		if agent.AgentDefinitionID != nil {
			def = byID[*agent.AgentDefinitionID]
		}
		if def != nil && def.HasObjectRules() {
			if def.SelectsObject(objectType, properties) {
				out = append(out, agent)
			}
			continue
		}
		if !legacyReactionConfigSelects(agent.ReactionConfig, objectType, properties) {
			continue
		}
		out = append(out, agent)
	}
	return out, nil
}

// legacyReactionConfigSelects applies the pre-rules selection contract to an
// agent that authored no rules: the config must still be a reviewer
// registration, the object type must be listed (empty means wildcard), the
// config's own value predicates must hold, and the legacy ReviewMatch must
// accept the object too. Requiring the registration keeps an agent that merely
// subscribes to the lane type from silently becoming a required reviewer; a
// reviewer is a rule now, so anything meaningful authors one.
func legacyReactionConfigSelects(rc *ReactionConfig, objectType string, properties map[string]any) bool {
	if rc == nil || !rc.Reviewer || !reactionMatchesType(rc, objectType) {
		return false
	}
	if !reactionMatchList(rc.Match, properties) {
		return false
	}
	if !reactionMatchList(rc.ReviewMatch, properties) {
		return false
	}
	return true
}

// HasWorkRulePickup reports whether an enabled definition declares a pickup
// trigger for (objectType, status). The review path uses it to decide whether a
// configured work rule already owns rework: when one does, the source must not
// also enqueue the linked issue's coding agent, or one blocking verdict starts
// two runs for the same finding.
func (r *Repository) HasWorkRulePickup(ctx context.Context, projectID, objectType, status string) (bool, error) {
	if r == nil || strings.TrimSpace(projectID) == "" || strings.TrimSpace(objectType) == "" || strings.TrimSpace(status) == "" {
		return false, nil
	}
	defs, err := r.FindAllDefinitions(ctx, projectID, true)
	if err != nil {
		return false, err
	}
	for _, def := range defs {
		if def == nil || !def.Enabled {
			continue
		}
		if def.MatchWorkTrigger(objectType, status) != nil {
			return true, nil
		}
	}
	return false, nil
}

func reactionMatchList(matches []ReactionPropertyMatch, properties map[string]any) bool {
	if len(matches) == 0 {
		return true
	}
	return ReactionMatchesProperties(&ReactionConfig{Match: matches}, properties)
}
