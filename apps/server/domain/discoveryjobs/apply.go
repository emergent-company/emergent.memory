package discoveryjobs

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/extraction"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// PipelinePolicyReader is the slice of the projects domain that auto-apply
// needs: the project's resolved pipeline policy, and a way to bump the schema
// generation after an install. Implemented by *projects.Service; discovery
// never imports projects, so the dependency is an interface.
type PipelinePolicyReader interface {
	Policy(ctx context.Context, projectID uuid.UUID) (pipeline.Policy, error)
	BumpSchemaGeneration(ctx context.Context, projectID uuid.UUID) error
}

// SetPipelinePolicyReader injects the project-policy reader. Nil-safe: without
// it, auto-apply never runs and discovery keeps its manual finalize-only path.
func (s *Service) SetPipelinePolicyReader(r PipelinePolicyReader) {
	s.policyReader = r
}

// appliedTypeDecision is one type's apply outcome in the job report.
type appliedTypeDecision struct {
	Type    string `json:"type"`
	Applied bool   `json:"applied"`
	Reason  string `json:"reason,omitempty"`
}

// gateApplyTypes applies the per-type acceptance gates: relationship-like types
// are always declined, malformed type names are declined, and a type below
// min_confidence is declined. It returns the accepted type names and the full
// decision list.
func gateApplyTypes(pol pipeline.Policy, types []DiscoveredType) (accepted []string, decisions []appliedTypeDecision) {
	accepted = make([]string, 0, len(types))
	decisions = make([]appliedTypeDecision, 0, len(types))
	for _, t := range types {
		switch {
		case extraction.IsRelationshipObjectType(t.TypeName):
			decisions = append(decisions, appliedTypeDecision{Type: t.TypeName, Reason: "relationship-like type"})
		case !validTypeName(t.TypeName):
			decisions = append(decisions, appliedTypeDecision{Type: t.TypeName, Reason: "invalid type name"})
		case t.Confidence < pol.Discovery.MinConfidence:
			decisions = append(decisions, appliedTypeDecision{Type: t.TypeName, Reason: "below min_confidence"})
		case t.Frequency < 1:
			// A type the model named but for which it produced no example
			// instance is not grounded in the documents: it is a hallucination
			// the confidence number alone would not catch, so it is declined
			// rather than installed as fact.
			decisions = append(decisions, appliedTypeDecision{Type: t.TypeName, Reason: "ungrounded (no example instances)"})
		default:
			accepted = append(accepted, t.TypeName)
			decisions = append(decisions, appliedTypeDecision{Type: t.TypeName, Applied: true})
		}
	}
	return accepted, decisions
}

// projectTypeCount reports how many of the accepted type names the shipped
// catalogue does not already declare, which is what discovery.max_total_types
// budgets. Catalogue types are baseline vocabulary, so counting them would make
// the budget decay with every catalogue batch: at the default 200 with a
// 192-type catalogue only eight types of headroom were left, and once the
// catalogue passed 200 a full-catalogue accept was refused no matter what the
// policy said, because the validate cap held the field at the same 200 (#1546).
// Only types the run would install beyond the catalogue consume the budget.
//
// Names are folded as the rest of the catalogue consumers fold them (the
// registry's type-name uniqueness is case-insensitive), so a discovered
// spelling that differs only in case from a catalogue type is still baseline.
// A service with no loaded catalogue (tests, or a build where the embedded
// dataset failed to load) falls back to counting every accepted type, the
// pre-#1546 behaviour.
func projectTypeCount(cat *catalog.Catalog, accepted []string) int {
	if cat == nil || len(cat.Types) == 0 {
		return len(accepted)
	}
	declared := make(map[string]struct{}, len(cat.Types))
	for _, t := range cat.Types {
		declared[strings.ToLower(strings.TrimSpace(t.Name))] = struct{}{}
	}
	n := 0
	for _, name := range accepted {
		if _, ok := declared[strings.ToLower(strings.TrimSpace(name))]; !ok {
			n++
		}
	}
	return n
}

// exceedsTypeBudget reports whether the accepted types would take the project
// past its discovery.max_total_types budget, counting only types the shipped
// catalogue does not declare. See projectTypeCount.
func exceedsTypeBudget(cat *catalog.Catalog, accepted []string, budget int) bool {
	return projectTypeCount(cat, accepted) > budget
}

// validTypeName rejects discovered type names that would be unsafe to promote
// into live schema: they become the strict extraction allowlist and later feed
// prompts, so an LLM- or document-derived name must be a short, plain
// identifier. This closes the prompt-injection/data-poisoning path a fully
// automatic install would otherwise open.
func validTypeName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
			if i == 0 {
				return false
			}
		case r == ' ' || r == '_' || r == '-':
		default:
			return false
		}
	}
	return true
}

// maybeAutoApply runs the auto-apply gate after a discovery job has reconciled
// its pack. It is best-effort and never fails the job: when the policy is not
// "auto", there is no reader, or the gate declines the diff, the pack simply
// stays in pending review and the decision is recorded on the job.
func (s *Service) maybeAutoApply(ctx context.Context, projectID, jobID, schemaID uuid.UUID, refinedTypes []DiscoveredType, registeredTypes []string) {
	if s.policyReader == nil {
		return
	}
	pol, err := s.policyReader.Policy(ctx, projectID)
	if err != nil {
		s.log.Warn("auto-apply: policy lookup failed; leaving pack pending review",
			slog.String("job_id", jobID.String()), logger.Error(err))
		return
	}
	if pol.Mode != pipeline.ModeAuto {
		return
	}

	registered := make(map[string]bool, len(registeredTypes))
	for _, name := range registeredTypes {
		registered[name] = true
	}

	decline := func(reason string) {
		report := JSONMap{
			"mode":     pol.Mode,
			"applied":  false,
			"declined": reason,
			"pack_id":  schemaID.String(),
		}
		if _, err := s.repo.MarkAutoApplied(ctx, jobID, report); err != nil {
			s.log.Warn("auto-apply: failed to record decline", slog.String("job_id", jobID.String()), logger.Error(err))
		}
		s.log.Info("auto-apply: declined discovered schema",
			slog.String("job_id", jobID.String()), slog.String("reason", reason))
	}

	// Additive-only is a hard invariant in v1: apply never removes or retypes a
	// registered type. Quarantine of dropped extraction types is P3.
	if len(refinedTypes) == 0 {
		decline("no types discovered")
		return
	}

	accepted, decisions := gateApplyTypes(pol, refinedTypes)
	if len(accepted) == 0 {
		decline("all types declined by gates")
		return
	}

	// An installed discovered pack means this is an incremental extend; on the
	// first apply (no installed pack) the new-type cap would wrongly block the
	// bootstrap, so it is only enforced when extending.
	installed, err := s.repo.InstalledDiscoveredSchema(ctx, projectID)
	if err != nil {
		s.log.Warn("auto-apply: installed-pack lookup failed", logger.Error(err))
		return
	}
	isExtend := installed != nil

	// newTypes is the requested set minus what the project already holds. It
	// deliberately never includes the catalogue ancestors the apply projects: a
	// projected ancestor is a structural row that makes a requested type's
	// declared parent resolvable, not a new concept, and its addition is bounded
	// by the catalogue's depth (design D13). Counting it would charge a run twice
	// for one type and decline a run that is well inside the budget.
	newTypes := make([]string, 0, len(accepted))
	for _, name := range accepted {
		if !registered[name] {
			newTypes = append(newTypes, name)
		}
	}

	switch {
	case isExtend && len(newTypes) > pol.Apply.MaxNewTypesPerRun:
		decline("too many new types in one run")
		return
	// max_total_types bounds the types a run would install that the shipped
	// catalogue does not declare, not the accepted set: a catalogue type is
	// baseline vocabulary every project may carry, so counting it would make the
	// budget decay with every catalogue batch (#1546). The projected ancestors are
	// written after this gate and are counted by neither budget.
	case exceedsTypeBudget(s.catalog, accepted, pol.Discovery.MaxTotalTypes):
		decline("would exceed max_total_types")
		return
	}

	// Filter the reconciled pack down to the accepted types (dropping
	// relationship-like / low-confidence / invalid-name types) so a declined
	// type is never installed. The installed pack's definitions are carried
	// forward so an incremental extend stays additive: deactivating the prior
	// pack must never drop a type that still has objects on main.
	if err := s.filterDiscoveredPack(ctx, schemaID, accepted, installed); err != nil {
		s.log.Warn("auto-apply: filter pack failed", logger.Error(err))
		return
	}

	report := JSONMap{
		"mode":      pol.Mode,
		"applied":   true,
		"new_types": newTypes,
		"accepted":  accepted,
		"decisions": decisions,
		"pack_id":   schemaID.String(),
	}

	// Apply: fence + validate/project + review + deactivate + install run in one
	// serialized transaction; the fence is what makes a replay idempotent.
	applied, err := s.repo.ApplyDiscoveredSchema(ctx, projectID, schemaID, jobID, report)
	if err != nil {
		// A structural refusal of the pack's type tree (an unresolvable parent,
		// a cycle, an incompatible property override) installed nothing and
		// bumped nothing: record the reason as the decision, so the operator can
		// see why the pack stayed pending instead of it being retried silently.
		if refused, ok := errors.AsType[*ApplyRefusedError](err); ok {
			decline("type tree refused: " + refused.Reason)
			return
		}
		s.log.Warn("auto-apply: failed to apply pack", slog.String("pack_id", schemaID.String()), logger.Error(err))
		return
	}
	if !applied {
		s.log.Warn("auto-apply: apply already recorded; skipping generation bump",
			slog.String("job_id", jobID.String()))
		return
	}
	if err := s.policyReader.BumpSchemaGeneration(ctx, projectID); err != nil {
		s.log.Warn("auto-apply: failed to bump schema generation", logger.Error(err))
		return
	}
	s.maybeAutoBackfill(ctx, projectID, pol)
	s.log.Info("auto-applied discovered schema",
		slog.String("job_id", jobID.String()),
		slog.String("pack_id", schemaID.String()),
		slog.Int("accepted", len(accepted)),
		slog.Int("new_types", len(newTypes)))
}

// filterDiscoveredPack rewrites the pending discovered pack's object and
// relationship schemas so only the accepted type names remain, so a type the
// gate declined is never installed. When carryOver is non-nil (an incremental
// extend), the installed pack's definitions are merged in first, so deactivating
// the prior pack never drops a type that still has objects on main — the
// additive-only invariant (apply.go). This run's accepted types overlay, and win
// on, any same-named definition.
func (s *Service) filterDiscoveredPack(ctx context.Context, packID uuid.UUID, accepted []string, carryOver *MemorySchema) error {
	pack, err := s.repo.GetMemorySchema(ctx, packID)
	if err != nil {
		return err
	}
	keep := make(map[string]bool, len(accepted))
	for _, name := range accepted {
		keep[name] = true
	}
	// Carried-over types are part of the installed set too, so a relationship
	// this run discovered that references one is kept rather than dropped.
	if carryOver != nil {
		for name := range carryOver.ObjectTypeSchemas {
			keep[name] = true
		}
	}

	obj := make(JSONMap, len(keep))
	rel := make(JSONMap)
	ui := make(JSONMap)
	if carryOver != nil {
		for name, schema := range carryOver.ObjectTypeSchemas {
			obj[name] = schema
		}
		for name, raw := range carryOver.RelationshipTypeSchemas {
			rel[name] = raw
		}
		for name, cfg := range carryOver.UIConfigs {
			ui[name] = cfg
		}
	}

	for name, schema := range pack.ObjectTypeSchemas {
		if keep[name] {
			obj[name] = schema
		}
	}

	for name, raw := range pack.RelationshipTypeSchemas {
		if !pruneRelationshipEndpoints(raw, keep) {
			continue
		}
		rel[name] = raw
	}

	for name, cfg := range pack.UIConfigs {
		if keep[name] {
			ui[name] = cfg
		}
	}

	return s.repo.UpdateMemorySchema(ctx, packID, obj, rel, ui)
}

// pruneRelationshipEndpoints narrows a relationship schema's endpoint lists to
// the types the apply keeps, in place, and reports whether the edge survives.
// Source/target names may be single strings or arrays under the
// sourceType(s)/targetType(s) keys.
//
// The endpoint lists are the set of types the relationship may connect — a
// union, not a conjunction — so a dropped endpoint is removed from the list
// rather than failing the whole edge, and the edge is dropped only when one side
// is left with no endpoint at all. Conjunctive pruning would drop every
// multi-endpoint catalog relationship whose subtypes were not all accepted in
// the same run.
func pruneRelationshipEndpoints(raw any, keep map[string]bool) bool {
	m, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	src, srcKey, srcPlural, ok := relationshipEndpoints(m, "sourceType", "sourceTypes")
	if !ok {
		return false
	}
	dst, dstKey, dstPlural, ok := relationshipEndpoints(m, "targetType", "targetTypes")
	if !ok {
		return false
	}
	src, ok = intersectEndpoints(src, keep)
	if !ok {
		return false
	}
	dst, ok = intersectEndpoints(dst, keep)
	if !ok {
		return false
	}
	m[srcKey] = endpointValue(src, srcPlural)
	m[dstKey] = endpointValue(dst, dstPlural)
	// The sibling key was not consulted; leaving it behind would install a
	// definition whose two endpoint keys disagree.
	deleteEndpointSibling(m, srcKey)
	deleteEndpointSibling(m, dstKey)
	return true
}

// deleteEndpointSibling removes the other spelling of an endpoint key when a
// definition carries both, so the pruned value cannot be undercut by a stale
// singular/plural twin.
func deleteEndpointSibling(m map[string]any, key string) {
	switch key {
	case "sourceTypes":
		delete(m, "sourceType")
	case "targetTypes":
		delete(m, "targetType")
	}
}

// endpointValue writes a pruned endpoint list back in the shape it was read:
// a plural list stays a list, a singular string stays a string (there is exactly
// one surviving endpoint in that case).
func endpointValue(names []string, plural bool) any {
	if plural {
		return names
	}
	return names[0]
}

// relationshipEndpoints reads one side of a relationship definition, preferring
// the plural array over the singular string, and reports the key and shape so
// the pruned value can be written back unchanged.
func relationshipEndpoints(m map[string]any, singular, plural string) ([]string, string, bool, bool) {
	if v, ok := m[plural]; ok {
		switch t := v.(type) {
		case []string:
			return t, plural, true, len(t) > 0
		case []any:
			out := make([]string, 0, len(t))
			for _, e := range t {
				if s, ok := e.(string); ok {
					out = append(out, s)
				}
			}
			return out, plural, true, len(out) > 0
		}
		return nil, plural, true, false
	}
	if v, ok := m[singular]; ok {
		if s, ok := v.(string); ok && s != "" {
			return []string{s}, singular, false, true
		}
		return nil, singular, false, false
	}
	return nil, singular, false, false
}

// intersectEndpoints keeps the endpoint names in keep, preserving order. ok is
// false when nothing survives.
func intersectEndpoints(names []string, keep map[string]bool) ([]string, bool) {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if keep[name] {
			out = append(out, name)
		}
	}
	return out, len(out) > 0
}
