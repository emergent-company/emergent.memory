package discoveryjobs

// The discovery review page's read (task 5.5).
//
// A discovery run leaves its result as a pending pack: a reviewable proposal,
// never an install. Installing is a separate, deliberate step (POST
// /schema/packs/:id/install), so the page a reviewer lands on has to answer, per
// type, what that install will do: where the type sits (its parent and ancestor
// chain), whether the project already holds it, which ancestors the install will
// materialise, and — the state that must block the install — a parent that
// resolves nowhere.
//
// Two reads make that answer, and each lives where its data does:
//
//   - the type tree is proved by schemas.ReviewPackTypes, which runs the pack
//     install's own preview over the project's live registry (domain/schemas
//     owns the tree code and the catalogue);
//   - the extension candidates are this package's kb.discovery_type_candidates
//     rows, split into added versus changed properties here, because the row
//     stores only the differing part of each proposal and the registered
//     definition has to be read to say which side a property falls on.
//
// Nothing here writes.

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// PackReviewType is one type the pack would install, as the page renders it.
type PackReviewType struct {
	Name string `json:"name"`
	// Parent is the parent the install stores ("" for the reserved root).
	Parent string `json:"parent,omitempty"`
	// Ancestors is the resolved chain, nearest-first, excluding the reserved
	// root. It includes ancestors the install projects.
	Ancestors []string `json:"ancestors"`
	// ProjectedAncestors is the subset of Ancestors the project does not hold, so
	// the install materialises them from the shipped catalogue.
	ProjectedAncestors []string `json:"projectedAncestors"`
	// Reused reports that the project already holds this type as a declaration,
	// so the install refreshes it instead of creating it.
	Reused bool `json:"reused"`
	// Action is the install's per-type decision: install, replace, merge, skip or
	// retired.
	Action string `json:"action"`
}

// PackReviewBlocked is one type the install gate refuses on its own — a parent
// that resolves nowhere, or a property it redeclares with a definition an
// ancestor contradicts — with the gate's own reason. A property conflict is
// attributed to the declaring type here rather than raised as the whole-set
// refusal, so a reviewer can see what to fix.
type PackReviewBlocked struct {
	TypeName string `json:"typeName"`
	Reason   string `json:"reason"`
}

// PackReviewExtension is one proposal the run refused as a redefinition of a
// registered type, split into what it would add and what it would change.
//
// The split is recomputed from the row: the candidate stores only the parts of
// the proposal the registered type does not carry under the same definition, so
// comparing each proposed property against the registered type's declared
// schema is what can still say "this property does not exist yet" from "this
// property exists with another definition".
type PackReviewExtension struct {
	// TypeName is the registered type the proposal would have extended.
	TypeName string `json:"typeName"`
	// Added lists proposed properties the registered type does not declare.
	Added []string `json:"added"`
	// Changed lists shared properties whose proposed definition differs from the
	// registered declaration.
	Changed []string `json:"changed"`
	// Required lists required entries the proposal declares that the registered
	// type's own required list does not.
	Required []string `json:"required"`
	// Confidence is the proposing type's confidence, so the page can order what
	// to look at first.
	Confidence float32 `json:"confidence"`
	// DefinitionOnly reports an extension whose row carries no property
	// difference at all: the proposal differed at the type level (for example a
	// `oneOf` or `additionalProperties` the registered declaration does not
	// carry), which the candidate row does not store per key.
	DefinitionOnly bool `json:"definitionOnly"`
	// Reasons lists the run's own sentences about the proposals behind this
	// entry — each candidate row's extraction_context, for example `proposal
	// "Organisation" differs from the registered definition: adds properties
	// founded`. They name the proposed type and the conflict in the run's own
	// words, which the property split cannot: two proposals can extend one type.
	Reasons []string `json:"reasons,omitempty"`
}

// PackReview is the review page's whole answer for one pending pack.
type PackReview struct {
	PackID        string `json:"packId"`
	PackName      string `json:"packName"`
	PendingReview bool   `json:"pendingReview"`
	// Installable is the page's enablement rule, computed once here so the page
	// and any other client cannot disagree about whether the button may be used.
	Installable bool                `json:"installable"`
	Types       []PackReviewType    `json:"types"`
	Blocked     []PackReviewBlocked `json:"blocked"`
	// Refusal is the whole-set refusal the install gate would raise when no one
	// type is at fault (a cycle, an over-deep chain, a reserved-root
	// declaration). A per-type refusal, including a property conflict, travels in
	// Blocked.
	Refusal string `json:"refusal,omitempty"`
	// Retired lists declarations the project has retired, which the install does
	// not re-materialise.
	Retired []string `json:"retired,omitempty"`
	// Projected lists the catalogue ancestors the install materialises, in the
	// order it writes them.
	Projected  []string              `json:"projected,omitempty"`
	Extensions []PackReviewExtension `json:"extensions"`
}

// ReviewPack answers the review page for one pending pack of a project.
//
// It refuses a pack that is not pending review: an installed pack's definitions
// are not a proposal to review, and a page that described one would invite an
// install of something the project already holds.
func (s *Service) ReviewPack(ctx context.Context, projectID, packID uuid.UUID) (*PackReview, error) {
	pack, err := s.repo.ReviewPackRow(ctx, projectID, packID)
	if err != nil {
		return nil, err
	}
	if !pack.PendingReview {
		return nil, apperror.NewBadRequest("this pack has already been reviewed and installed; its types are part of the project")
	}

	tree, err := schemas.NewRepository(s.repo.db, s.log).ReviewPackTypes(ctx, projectID.String(), packID.String())
	if err != nil {
		return nil, err
	}

	review := &PackReview{
		PackID:        packID.String(),
		PackName:      pack.Name,
		PendingReview: pack.PendingReview,
		Installable:   tree.Installable(),
		Types:         make([]PackReviewType, 0, len(tree.Types)),
		Blocked:       make([]PackReviewBlocked, 0, len(tree.Blocked)),
		Retired:       tree.Retired,
		Projected:     tree.Projected,
		Refusal:       tree.Refusal,
		Extensions:    []PackReviewExtension{},
	}
	for _, t := range tree.Types {
		review.Types = append(review.Types, PackReviewType{
			Name:               t.Name,
			Parent:             t.Parent,
			Ancestors:          nonNilStrings(t.Ancestors),
			ProjectedAncestors: nonNilStrings(t.ProjectedAncestors),
			Reused:             t.Reused,
			Action:             t.Action,
		})
	}
	for _, b := range tree.Blocked {
		review.Blocked = append(review.Blocked, PackReviewBlocked{TypeName: b.TypeName, Reason: b.Reason})
	}

	// A pack with no producing run has no candidate rows by construction. One
	// that has a run gets whatever extension rows it recorded; a read failure
	// here must fail the page rather than silently drop the section, because a
	// reviewer who cannot see a refused redefinition would install a pack they
	// have not fully seen.
	if pack.DiscoveryJobID != nil {
		candidates, cerr := s.repo.GetCandidatesByJob(ctx, *pack.DiscoveryJobID, CandidateStatusExtension)
		if cerr != nil {
			return nil, cerr
		}
		registered, rerr := s.repo.RegisteredTypes(ctx, projectID)
		if rerr != nil {
			return nil, rerr
		}
		review.Extensions = extensionReview(candidates, registered)
	}
	return review, nil
}

// extensionReview splits the stored extension candidates against the registered
// definitions, one entry per extended type.
//
// Several candidate rows can name the same type (one per run, or one per
// proposal), so the entries are merged by folded type name: a reviewer reading
// the page wants one row per type with everything it would add or change, not
// the same type repeated.
func extensionReview(candidates []*DiscoveryTypeCandidate, registered []RegisteredType) []PackReviewExtension {
	declared := make(map[string]map[string]json.RawMessage, len(registered))
	for _, t := range registered {
		declared[strings.ToLower(strings.TrimSpace(t.Name))] = declaredProperties(t.Definition)
	}

	merged := make(map[string]*PackReviewExtension, len(candidates))
	order := make([]string, 0, len(candidates))
	added := make(map[string]map[string]bool, len(candidates))
	changed := make(map[string]map[string]bool, len(candidates))
	required := make(map[string]map[string]bool, len(candidates))
	reasons := make(map[string]map[string]bool, len(candidates))

	for _, candidate := range candidates {
		name := strings.TrimSpace(candidate.TypeName)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		entry, ok := merged[key]
		if !ok {
			entry = &PackReviewExtension{
				TypeName:   name,
				Added:      []string{},
				Changed:    []string{},
				Required:   []string{},
				Confidence: candidate.Confidence,
			}
			merged[key] = entry
			order = append(order, key)
			added[key] = map[string]bool{}
			changed[key] = map[string]bool{}
			required[key] = map[string]bool{}
			reasons[key] = map[string]bool{}
		}
		if candidate.Confidence > entry.Confidence {
			entry.Confidence = candidate.Confidence
		}

		declaration := declared[key]
		for property, proposed := range candidate.InferredSchema {
			current, exists := declaration[property]
			switch {
			case !exists:
				added[key][property] = true
			case !jsonValueEqual(current, proposed):
				changed[key][property] = true
			}
		}
		for _, name := range stringList(candidate.RequiredProperties) {
			required[key][name] = true
		}
		if candidate.ExtractionContext != nil {
			if context := strings.TrimSpace(*candidate.ExtractionContext); context != "" {
				reasons[key][context] = true
			}
		}
	}

	out := make([]PackReviewExtension, 0, len(order))
	for _, key := range order {
		entry := merged[key]
		entry.Added = sortedSet(added[key])
		entry.Changed = sortedSet(changed[key])
		entry.Required = sortedSet(required[key])
		entry.Reasons = sortedSet(reasons[key])
		entry.DefinitionOnly = len(entry.Added) == 0 && len(entry.Changed) == 0 && len(entry.Required) == 0
		out = append(out, *entry)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TypeName < out[j].TypeName })
	return out
}

// declaredProperties reads a registered type's declared property map. A
// definition this read cannot parse yields no properties, which makes every
// proposed property read as added — the honest answer for a declaration the
// page cannot read.
func declaredProperties(definition json.RawMessage) map[string]json.RawMessage {
	if len(definition) == 0 {
		return nil
	}
	var def struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(definition, &def); err != nil {
		return nil
	}
	return def.Properties
}

// sortedSet renders a membership set as a sorted slice, never nil, so a JSON
// response carries [] rather than null.
func sortedSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// nonNilStrings keeps an empty chain rendering as [] rather than null.
func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
