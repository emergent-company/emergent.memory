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

// FindReviewerAgentsForObject returns enabled reviewer agents whose object type
// matches and whose value predicates accept the supplied HEAD properties.
// Reviewer agents with no Match are the default reviewers.
func (r *Repository) FindReviewerAgentsForObject(ctx context.Context, projectID, objectType string, properties map[string]any) ([]*Agent, error) {
	agents, err := r.FindEnabledByTriggerType(ctx, TriggerTypeReaction)
	if err != nil {
		return nil, err
	}
	out := make([]*Agent, 0)
	for _, agent := range agents {
		if agent == nil || agent.ProjectID != projectID || agent.ReactionConfig == nil || !agent.ReactionConfig.Reviewer {
			continue
		}
		subjectType := agent.ReactionConfig.ReviewSubjectType
		if subjectType == "" {
			subjectType = objectType
		}
		if !strings.EqualFold(subjectType, objectType) {
			continue
		}
		if !reactionMatchList(agent.ReactionConfig.ReviewMatch, properties) {
			continue
		}
		out = append(out, agent)
	}
	return out, nil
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
