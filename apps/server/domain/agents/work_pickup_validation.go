package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// WorkRuleType is the schema-side shape validation needs for one object type.
// Fields is the declared property-name set; AllowedStatuses the declared work
// vocabulary. Both empty means "unconstrained".
type WorkRuleType struct {
	AllowedStatuses []string
	Fields          []string
}

// ValidateWorkRules structurally validates a definition's per-type rules. When
// types is non-nil, allowed statuses and writable fields are checked against the
// type's declared vocabulary/properties; an unknown type is left to the caller
// (a nil types map skips schema-scoped checks). It returns the first error.
func ValidateWorkRules(def *AgentDefinition, types map[string]WorkRuleType) error {
	if def == nil || len(def.WorkConfig.ObjectRules) == 0 {
		return nil
	}
	seenTypes := make(map[string]bool, len(def.WorkConfig.ObjectRules))
	reviewRules := 0
	firstReviewType := ""
	for i := range def.WorkConfig.ObjectRules {
		r := &def.WorkConfig.ObjectRules[i]
		if strings.TrimSpace(r.ObjectType) == "" {
			return fmt.Errorf("object rule %d: object type is required", i+1)
		}
		if seenTypes[r.ObjectType] {
			return fmt.Errorf("object rule for %q is declared more than once", r.ObjectType)
		}
		seenTypes[r.ObjectType] = true

		var schema *WorkRuleType
		if types != nil {
			if t, ok := types[r.ObjectType]; ok {
				schema = &t
			}
		}

		phases := def.WorkConfig.EffectiveStatus(r.ObjectType)
		nonPickup := map[string]string{
			phases.InProgress: "in-progress",
			phases.Review:     "review",
			phases.Revision:   "revision",
			phases.Blocked:    "blocked",
			phases.Cancelled:  "cancelled",
			phases.Done:       "done",
		}
		seenClaimActions := make(map[WorkClaimAction]bool, len(r.ClaimActions))
		for j := range r.ClaimActions {
			action, ok := ParseWorkClaimAction(string(r.ClaimActions[j]))
			if !ok {
				return fmt.Errorf("%s: unknown claim action %q (must be take, hold or hand_off)", r.ObjectType, r.ClaimActions[j])
			}
			if seenClaimActions[action] {
				return fmt.Errorf("%s: claim action %q is declared more than once", r.ObjectType, action)
			}
			seenClaimActions[action] = true
			r.ClaimActions[j] = action
		}

		seenTriggers := make(map[string]bool, len(r.Triggers))
		for j := range r.Triggers {
			tr := &r.Triggers[j]
			if tr.Status == "" {
				return fmt.Errorf("%s: trigger status is required", r.ObjectType)
			}
			if phase, bad := nonPickup[tr.Status]; bad {
				return fmt.Errorf("%s: %q is the agent's %s status and cannot be a pickup trigger", r.ObjectType, tr.Status, phase)
			}
			if schema != nil && len(schema.AllowedStatuses) > 0 && !slices.Contains(schema.AllowedStatuses, tr.Status) {
				return fmt.Errorf("%s: trigger status %q is not in the type's allowed statuses", r.ObjectType, tr.Status)
			}
			if seenTriggers[tr.Status] {
				return fmt.Errorf("%s: trigger status %q is declared more than once", r.ObjectType, tr.Status)
			}
			seenTriggers[tr.Status] = true
			if err := ValidateInvocation(tr.Invocation); err != nil {
				return fmt.Errorf("%s: trigger %q: %w", r.ObjectType, tr.Status, err)
			}
		}

		for j := range r.Transitions {
			t := &r.Transitions[j]
			if t.From == "" || t.To == "" {
				return fmt.Errorf("%s: transition edges require both from and to statuses", r.ObjectType)
			}
			if t.From == t.To {
				return fmt.Errorf("%s: transition cannot move %q to itself", r.ObjectType, t.From)
			}
			if schema != nil && len(schema.AllowedStatuses) > 0 {
				if !slices.Contains(schema.AllowedStatuses, t.From) || !slices.Contains(schema.AllowedStatuses, t.To) {
					return fmt.Errorf("%s: transition %q → %q uses a status outside the type's allowed statuses", r.ObjectType, t.From, t.To)
				}
			}
		}

		if schema != nil && len(schema.Fields) > 0 {
			for _, f := range r.Fields {
				if !slices.Contains(schema.Fields, f) {
					return fmt.Errorf("%s: writable field %q is not a declared property of the type", r.ObjectType, f)
				}
			}
		}

		if r.Review != nil {
			reviewRules++
			if reviewRules > 1 {
				return fmt.Errorf("only one rule may review a parent object (already %q, then %q)", firstReviewType, r.ObjectType)
			}
			firstReviewType = r.ObjectType
			if len(r.Triggers) == 0 {
				return fmt.Errorf("%s: a review rule requires a pickup trigger, or the reviewer is never woken", r.ObjectType)
			}
			if strings.TrimSpace(r.Review.SubjectType) == "" {
				return fmt.Errorf("%s: a review rule requires the subject object type it reviews", r.ObjectType)
			}
			if r.ObjectType != ReviewLaneObjectType {
				return fmt.Errorf("%s: a review rule must use the review lane object type (%s), because that is the item the gate gives the reviewer", r.ObjectType, ReviewLaneObjectType)
			}
			for _, m := range r.Review.Match {
				if strings.TrimSpace(m.Path) == "" {
					return fmt.Errorf("%s: a review match requires a property path", r.ObjectType)
				}
				op := strings.ToLower(strings.TrimSpace(m.Operator))
				switch op {
				case "", "equals", "eq", "contains", "exists":
				default:
					return fmt.Errorf("%s: review match operator %q must be equals, contains or exists", r.ObjectType, m.Operator)
				}
				// equals/contains with nothing to compare against would only ever
				// match a missing property; `exists` is how that is expressed.
				if op != "exists" && matchValueMissing(m.Value) {
					return fmt.Errorf("%s: review match %q needs a value; use exists to test that a property is set", r.ObjectType, m.Path)
				}
			}
		}
	}
	return nil
}

// ValidateWorkPickupForDefinition validates a reaction config against the
// definition's work rules. A definition with no rules keeps the legacy
// one-type/one-signal contract; a rules-based definition may declare multiple
// object types (the reaction config is derived from the rules).
func ValidateWorkPickupForDefinition(def *AgentDefinition, rc *ReactionConfig) error {
	if def == nil || def.WorkConfig.IsZero() {
		return ValidateWorkPickup(false, rc)
	}
	if len(def.WorkConfig.ObjectRules) == 0 {
		return ValidateWorkPickup(true, rc)
	}
	if err := ValidateWorkRules(def, nil); err != nil {
		return err
	}
	if rc == nil {
		// The store keeps the reaction config as a derived cache; validate the
		// config the rules imply so a reviewer registration cannot persist in a
		// shape the pickup path would refuse.
		rc = DeriveReactionConfig(def)
	}
	if rc == nil {
		return nil
	}
	if rc.ConcurrencyStrategy != ConcurrencySkip {
		return fmt.Errorf("work agent must set concurrencyStrategy: skip (got %q)", rc.ConcurrencyStrategy)
	}
	for _, e := range rc.Events {
		if e == EventTypeDeleted {
			return fmt.Errorf("work agent pickup signal cannot be deleted")
		}
	}
	return nil
}

// definitionForID resolves a definition id within a project, or nil when
// absent/unresolvable. The lookup is project-scoped so a definition id from
// another project resolves to nil and its work config is never consulted for
// this project's agent.
func (h *Handler) definitionForID(ctx context.Context, projectID string, definitionID *string) *AgentDefinition {
	if definitionID == nil || *definitionID == "" {
		return nil
	}
	def, err := h.repo.FindDefinitionByID(ctx, *definitionID, &projectID)
	if err != nil {
		return nil
	}
	return def
}

// ValidateWorkPickup validates a reaction config against the object-driven work
// pickup constraints. When hasWorkConfig is false the config is an inline
// reaction agent and keeps its historical multi-type/multi-event shape. A work
// agent (hasWorkConfig true) must declare exactly one object type and exactly
// one pickup signal from created|updated|status_changed|assigned, must not use
// the deleted signal, and must set concurrencyStrategy: skip — a single-object
// work lane has no defined semantics for empty or parallel concurrency, and a
// reassign during a live run creates a new object version that the
// (agent, object, version, event) dedup cannot catch.
func ValidateWorkPickup(hasWorkConfig bool, rc *ReactionConfig) error {
	if !hasWorkConfig {
		return nil
	}
	if rc == nil {
		return errors.New("work agent requires a reaction config declaring exactly one object type and one pickup signal")
	}
	// A reviewer lane is a special work lane: it must be able to wake on both
	// creation and later head/label updates, so the single-pickup-signal rule
	// does not apply to it. Its gate still requires concurrencyStrategy skip.
	if rc.Reviewer {
		if rc.ConcurrencyStrategy != ConcurrencySkip {
			return fmt.Errorf("reviewer agent must set concurrencyStrategy: skip (got %q)", rc.ConcurrencyStrategy)
		}
		if len(rc.ObjectTypes) == 0 {
			return errors.New("reviewer agent must declare an object type")
		}
		return nil
	}
	if len(rc.ObjectTypes) != 1 {
		return fmt.Errorf("work agent must declare exactly one object type (got %d)", len(rc.ObjectTypes))
	}
	if len(rc.Events) != 1 {
		return fmt.Errorf("work agent must declare exactly one pickup signal (got %d)", len(rc.Events))
	}
	switch rc.Events[0] {
	case EventTypeCreated, EventTypeUpdated, EventTypeStatusChanged, EventTypeAssigned:
		// valid signal
	default:
		return fmt.Errorf("work agent pickup signal must be one of created, updated, status_changed, assigned (got %q)", rc.Events[0])
	}
	if rc.ConcurrencyStrategy != ConcurrencySkip {
		return fmt.Errorf("work agent must set concurrencyStrategy: skip (got %q)", rc.ConcurrencyStrategy)
	}
	return nil
}

// matchValueMissing reports whether a review condition has nothing to compare
// against. A numeric or boolean zero is a real value; only nil and a blank
// string mean the operator was left without one.
func matchValueMissing(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(x) == ""
	}
	return false
}
