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
// The review fields are derived here rather than authored on the runtime row so
// that a reviewer is configured exactly like every other pickup: on the rule
// row. `updated` is included when any trigger-reachable rule is a review rule,
// because a new pull-request head keeps the lane at `ready` and changes only
// properties, so a created/status_changed-only subscription would never wake
// the reviewer for the new commit. A single distinct pickup status is folded
// into a `status == ...` match; with several, the match is left empty because
// ReactionPropertyMatch predicates are AND-only and the per-type trigger rows
// already decide which statuses are actionable.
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
	var review *AgentObjectRule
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
		if r.Review != nil {
			needsUpdated = true
			if review == nil {
				review = r
			}
			continue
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
	if review != nil {
		subject := strings.TrimSpace(review.Review.SubjectType)
		if subject == "" {
			// The gate defaults an empty subject to the dispatch object type;
			// mirror that here so an unset subject still selects this agent for
			// its own lane type.
			subject = review.ObjectType
		}
		rc.Reviewer = true
		rc.ReviewSubjectType = subject
		rc.ReviewMatch = review.Review.Match
	}
	return rc
}
