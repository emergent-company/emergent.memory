package agents

import "strings"

// DeriveReactionConfig builds the runtime reaction configuration that a
// definition's per-type work rules describe. The definition's rules are the
// authored authority; kb.agents.reaction_config is a derived cache read by the
// listener registry and the source review gate.
//
// It returns nil when no rule declares a pickup trigger: such a definition has
// nothing to wake, and the caller should clear any previously derived
// subscription.
//
// `updated` is included when any trigger-reachable rule names the review lane
// object type, because a producer updates a lane in place: a new pull-request
// head keeps the lane at its pickup status and changes only properties, so a
// created/status_changed-only subscription would never wake the reviewer for
// the new commit. It is not a general content-edit signal. A single distinct
// pickup status is folded into a `status == ...` match; with several, the match
// is left empty because ReactionPropertyMatch predicates are AND-only and the
// per-type trigger rows already decide which statuses are actionable.
func DeriveReactionConfig(def *AgentDefinition) *ReactionConfig {
	if def == nil {
		return nil
	}
	types := make([]string, 0, len(def.WorkConfig.ObjectRules))
	seenTypes := make(map[string]bool, len(def.WorkConfig.ObjectRules))
	statuses := make(map[string]bool)
	pickups := 0
	needsStatusChanged := false
	needsUpdated := false
	for i := range def.WorkConfig.ObjectRules {
		r := &def.WorkConfig.ObjectRules[i]
		if strings.TrimSpace(r.ObjectType) == "" || len(r.Triggers) == 0 {
			continue
		}
		if !seenTypes[r.ObjectType] {
			seenTypes[r.ObjectType] = true
			types = append(types, r.ObjectType)
		}
		pickups++
		for _, tr := range r.Triggers {
			if status := strings.TrimSpace(tr.Status); status != "" {
				statuses[status] = true
			}
		}
		if r.ObjectType == ReviewLaneObjectType {
			needsUpdated = true
			continue
		}
		if ruleHasPropertyCondition(r.Match) {
			// A rule conditioned on a property is woken when a fact changes
			// that property (a failing check mirroring checks_state, for
			// example); the source never dispatches that reaction itself.
			needsUpdated = true
		}
		needsStatusChanged = true
	}
	if pickups == 0 {
		return nil
	}

	rc := &ReactionConfig{
		ObjectTypes:         types,
		ConcurrencyStrategy: ConcurrencySkip,
	}
	rc.Events = append(rc.Events, EventTypeCreated)
	if needsStatusChanged {
		rc.Events = append(rc.Events, EventTypeStatusChanged)
	}
	if needsUpdated {
		rc.Events = append(rc.Events, EventTypeUpdated)
	}
	if len(statuses) == 1 {
		for status := range statuses {
			rc.Match = []ReactionPropertyMatch{{Path: "/status", Operator: "equals", Value: status}}
		}
	}
	return rc
}

// ruleHasPropertyCondition reports whether any predicate names a property other
// than the built-in status/assignee columns, i.e. a fact a producer can update
// in place without a status transition.
func ruleHasPropertyCondition(matches []ReactionPropertyMatch) bool {
	for _, match := range matches {
		path := strings.TrimSpace(match.Path)
		if path == "" || path == "/" {
			continue
		}
		if path == "/status" || path == "/assignee" {
			continue
		}
		return true
	}
	return false
}
