package agents

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
)

// reactionMarkerStore is the repository surface the one-time derived-reaction
// marker backfill (#1903) needs. Keeping it narrow lets the runner be tested
// without a database, while *Repository satisfies it directly.
type reactionMarkerStore interface {
	ListAgentDefinitionsWithWorkRules(ctx context.Context) ([]*AgentDefinition, error)
	FindAgentsByDefinitionID(ctx context.Context, projectID, definitionID string) ([]*Agent, error)
	Update(ctx context.Context, agent *Agent) error
}

// backfillDerivedReactionMarkers marks a bound runtime agent's reaction config
// as derived when it still equals the shape the pre-#1898 hand-rolled
// rule→reaction derivation wrote for its definition.
//
// Before #1898 both the blueprint apply and the definition save rebuilt the
// runtime config by hand and did not mark it. Deleting the last rule therefore
// could not tell that config apart from one an operator authored directly on
// the runtime row, so the cleanup path skipped it and the stale
// created/status_changed listener kept dispatching.
//
// The comparison is exact against the legacy derivation (see
// legacyReactionConfigs): a config that merely overlaps the rules' object types
// is not enough, because clearing an operator's authored subscription would
// lose their work. The backfill is idempotent — an already-marked row is
// skipped — and does nothing for a definition with no rules.
func backfillDerivedReactionMarkers(ctx context.Context, store reactionMarkerStore, log *slog.Logger) (int, error) {
	if store == nil {
		return 0, nil
	}
	defs, err := store.ListAgentDefinitionsWithWorkRules(ctx)
	if err != nil {
		return 0, err
	}
	marked := 0
	for _, def := range defs {
		if def == nil || len(def.WorkConfig.ObjectRules) == 0 {
			continue
		}
		legacy := legacyReactionConfigs(def)
		if len(legacy) == 0 {
			continue
		}
		rows, err := store.FindAgentsByDefinitionID(ctx, def.ProjectID, def.ID)
		if err != nil {
			if log != nil {
				log.Warn("derived-reaction backfill: failed to list bound runtime agents",
					slog.String("definition_id", def.ID),
					slog.String("project_id", def.ProjectID),
					slog.String("error", err.Error()))
			}
			continue
		}
		for _, a := range rows {
			if a == nil || a.ReactionConfig == nil || ReactionConfigDerivedFromRules(a) {
				continue
			}
			if !matchesAnyLegacyReactionConfig(a.ReactionConfig, legacy) {
				continue
			}
			MarkReactionConfigDerived(a, true)
			if err := store.Update(ctx, a); err != nil {
				MarkReactionConfigDerived(a, false)
				if log != nil {
					log.Warn("derived-reaction backfill: failed to mark runtime agent",
						slog.String("agent_id", a.ID),
						slog.String("definition_id", def.ID),
						slog.String("error", err.Error()))
				}
				continue
			}
			marked++
		}
	}
	return marked, nil
}

// legacyReactionConfigs returns every reaction configuration the pre-#1898
// hand-rolled derivations could have written for def.
//
// Those derivations collected the rule rows' object types, always subscribed to
// created + status_changed, and set concurrencyStrategy skip; neither wrote
// reviewer fields, `updated`, or a property filter. The blueprint apply used
// every rule with an object type, while the definition save required the rule
// to carry a pickup trigger, so both type sets are in scope. Deployed builds
// also folded a single distinct pickup status into a `/status equals ...`
// match, so each type set appears with and without that match.
func legacyReactionConfigs(def *AgentDefinition) []*ReactionConfig {
	if def == nil || len(def.WorkConfig.ObjectRules) == 0 {
		return nil
	}
	allTypes := legacyRuleTypes(def, false)
	triggerTypes := legacyRuleTypes(def, true)
	allStatuses := legacyRuleStatuses(def, false)
	triggerStatuses := legacyRuleStatuses(def, true)

	var out []*ReactionConfig
	add := func(types, statuses []string) {
		if len(types) == 0 {
			return
		}
		base := legacyReactionConfig(types, "")
		out = append(out, base)
		if len(statuses) == 1 {
			withMatch := legacyReactionConfig(types, statuses[0])
			if !matchesAnyLegacyReactionConfig(withMatch, out) {
				out = append(out, withMatch)
			}
		}
	}
	add(allTypes, allStatuses)
	// The definition-save variant only counted rules that declared a trigger.
	// When it produced a different type set, accept that shape too.
	if !equalStringSlices(allTypes, triggerTypes) {
		add(triggerTypes, triggerStatuses)
	}
	return out
}

// legacyRuleTypes returns the distinct, non-empty object types the pre-#1898
// derivation collected from def's rules. requireTriggers reproduces the
// definition-save variant, which skipped a rule with no pickup trigger.
func legacyRuleTypes(def *AgentDefinition, requireTriggers bool) []string {
	seen := make(map[string]bool, len(def.WorkConfig.ObjectRules))
	var types []string
	for i := range def.WorkConfig.ObjectRules {
		r := &def.WorkConfig.ObjectRules[i]
		if r.ObjectType == "" {
			continue
		}
		if requireTriggers && len(r.Triggers) == 0 {
			continue
		}
		if seen[r.ObjectType] {
			continue
		}
		seen[r.ObjectType] = true
		types = append(types, r.ObjectType)
	}
	return types
}

// legacyRuleStatuses returns the distinct pickup statuses named by def's rules,
// optionally only those on rules that declare a trigger.
func legacyRuleStatuses(def *AgentDefinition, requireTriggers bool) []string {
	seen := make(map[string]bool)
	var statuses []string
	for i := range def.WorkConfig.ObjectRules {
		r := &def.WorkConfig.ObjectRules[i]
		if requireTriggers && len(r.Triggers) == 0 {
			continue
		}
		for _, tr := range r.Triggers {
			status := strings.TrimSpace(tr.Status)
			if status == "" || seen[status] {
				continue
			}
			seen[status] = true
			statuses = append(statuses, status)
		}
	}
	return statuses
}

// legacyReactionConfig builds one legacy derivation shape. A non-empty status
// adds the single-status `/status equals ...` match an older deployed build
// produced.
func legacyReactionConfig(types []string, status string) *ReactionConfig {
	rc := &ReactionConfig{
		ObjectTypes:         append([]string(nil), types...),
		Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged},
		ConcurrencyStrategy: ConcurrencySkip,
	}
	if status != "" {
		rc.Match = []ReactionPropertyMatch{{Path: "/status", Operator: "equals", Value: status}}
	}
	return rc
}

// matchesAnyLegacyReactionConfig reports whether stored equals one of the
// legacy shapes. The stored side must not carry any field the hand-rolled code
// did not write — an `updated` event, reviewer registration, property filter,
// or a non-skip concurrency strategy — because those mark an authored config.
func matchesAnyLegacyReactionConfig(stored *ReactionConfig, legacy []*ReactionConfig) bool {
	if stored == nil {
		return false
	}
	for _, want := range legacy {
		if reactionConfigEqualsDerivation(stored, want) {
			return true
		}
	}
	return false
}

func reactionConfigEqualsDerivation(stored, want *ReactionConfig) bool {
	if stored == nil || want == nil {
		return false
	}
	if !equalStringSlices(stored.ObjectTypes, want.ObjectTypes) {
		return false
	}
	if !sameEventSet(stored.Events, want.Events) {
		return false
	}
	if stored.ConcurrencyStrategy != want.ConcurrencyStrategy {
		return false
	}
	if stored.Reviewer || strings.TrimSpace(stored.ReviewSubjectType) != "" || len(stored.ReviewMatch) > 0 {
		return false
	}
	if len(stored.Properties) > 0 {
		return false
	}
	return sameMatches(stored.Match, want.Match)
}

func sameEventSet(got, want []ReactionEventType) bool {
	if len(got) != len(want) {
		return false
	}
	for _, w := range want {
		found := false
		for _, g := range got {
			if g == w {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func sameMatches(got, want []ReactionPropertyMatch) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i].Path != want[i].Path || got[i].Operator != want[i].Operator {
			return false
		}
		if !reflect.DeepEqual(got[i].Value, want[i].Value) {
			return false
		}
	}
	return true
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
