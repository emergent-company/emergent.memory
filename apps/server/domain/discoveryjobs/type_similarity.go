package discoveryjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/blueprints"
	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/pkg/llmjson"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/emergent-company/emergent.memory/pkg/typehygiene"
)

// defaultTypeSimilarityThreshold is the confidence cutoff above which a
// discovered type is treated as the same concept as an existing type. It is
// deliberately conservative: a wrong merge silently collapses two real types,
// so only a confident classification acts and the rest is left to a human.
const defaultTypeSimilarityThreshold = 0.90

// TypeSimilarity resolves, for a set of discovered types, which existing
// project types they are semantically the same as. Implemented by
// *classifierTypeSimilarity; nil (or an empty result) keeps the spelling-only
// reconcile path. The result maps a discovered type's name to the existing type
// name it should adopt ("" entries are absent).
type TypeSimilarity interface {
	Resolve(ctx context.Context, discovered []DiscoveredType, existing []ExistingType) (map[string]string, error)
}

// ExistingType is one already-installed (or built-in taxonomy) type offered for
// comparison. Properties/Required/Tags are populated for built-in taxonomy
// types so a match can adopt the full canonical schema.
type ExistingType struct {
	Name string
	// Label is the human display label. Catalog types can carry one distinct
	// from Name (e.g. "TV Series" for TVSeries); it feeds lexical resolution
	// only. Empty falls back to Name.
	Label       string
	Description string
	// Category is the optional browse/grouping lens ("media", "commerce", …).
	// It is a disambiguation hint, not a subtyping edge.
	Category string
	// Parent is the optional canonical supertype (schema.org subClassOf), e.g.
	// Movie -> CreativeWork. A hint for alignment, not a compiled edge.
	Parent     string
	Tags       []string
	Properties map[string]any
	Required   []string
	// Icon and Color are the taxonomy type's declared UI accent (e.g.
	// "tabler--movie", "#DB2777"). A discovered type that adopts this canonical
	// type inherits them, so curated taxonomy styling reaches the installed
	// schema instead of a name-guessed icon.
	Icon  string
	Color string
}

// SetTypeSimilarity injects the semantic type classifier. Nil-safe: without it,
// discovery converges only on exact spelling/plural/synonym matches.
func (s *Service) SetTypeSimilarity(t TypeSimilarity) {
	s.typeSimilarity = t
}

// catalogResolveLimit bounds how many catalog candidates one discovered type
// contributes to the classifier's comparison set during narrowing.
const catalogResolveLimit = 8

// SetTaxonomy injects the built-in common-entity taxonomy that discovery aligns
// proposed types against before inventing new ones (t), and the built-in
// catalog's relationship vocabulary the relationship phase prefers (rels).
// Nil-safe: without t, the classifier matches only the project's installed
// types; without rels, the relationship phase invents names freely. It also
// derives the catalog.Type view the lexical resolver narrows candidates against.
func (s *Service) SetTaxonomy(t []ExistingType, rels []blueprints.RelationshipTypeDef) {
	s.taxonomy = t
	s.relationshipTaxonomy = rels
	s.taxonomyTypes = make([]catalog.Type, 0, len(t))
	for _, e := range t {
		label := e.Label
		if label == "" {
			label = e.Name
		}
		s.taxonomyTypes = append(s.taxonomyTypes, catalog.Type{
			Name:        e.Name,
			Label:       label,
			Description: e.Description,
			Category:    e.Category,
			Parent:      e.Parent,
			Labels:      e.Tags,
			Properties:  e.Properties,
			Required:    e.Required,
		})
	}
}

// taxonomyUIStyle returns the declared UI icon and color for a canonical
// taxonomy type. Empty strings mean the taxonomy did not declare that facet.
func (s *Service) taxonomyUIStyle(name string) (icon, color string, ok bool) {
	for _, t := range s.taxonomy {
		if t.Name == name {
			return t.Icon, t.Color, true
		}
	}
	return "", "", false
}

// taxonomyCategory returns the browse/grouping category declared by a canonical
// taxonomy type, if any.
func (s *Service) taxonomyCategory(name string) (string, bool) {
	for _, t := range s.taxonomy {
		if t.Name == name {
			return t.Category, true
		}
	}
	return "", false
}

// typeSimilarityBatchTypes bounds how many discovered types one classification
// call is asked about. The classifier renders every discovered type and every
// candidate into one prompt and parses one JSON decision per discovered type, so
// an unbounded call at production scale (hundreds of types) overran the model's
// output budget and the decode failed — which used to discard the whole
// alignment. Batching bounds both the prompt and the answer.
const typeSimilarityBatchTypes = 40

// typeAlignmentFailureReasons caps how many per-batch failure reasons one job
// warning carries. The count of lost types is exact; the reasons are a sample,
// because a provider outage would otherwise paste one error per batch into the
// review card.
const typeAlignmentFailureReasons = 5

// mergeSemanticallySimilarTypes renames discovered types onto existing project
// types when the classifier is confident they are the same concept. It is the
// warning-less view of mergeSemanticallySimilarTypesWithWarning, for callers
// (finalize paths) that have no job progress to attach a partial result to.
func (s *Service) mergeSemanticallySimilarTypes(ctx context.Context, types []DiscoveredType, registered []string, current *DiscoveredSchemaSnapshot) []DiscoveredType {
	out, _ := s.mergeSemanticallySimilarTypesWithWarning(ctx, types, registered, current)
	return out
}

// mergeSemanticallySimilarTypesWithWarning is mergeSemanticallySimilarTypes plus
// the warning a discovery run records when the classifier could not decide some
// types. It only runs for types the spelling resolver does not already cover,
// and is a no-op when no TypeSimilarity is injected or there is nothing to
// compare against.
//
// The rename records the name the run proposed on DiscoveredType.ProposedName, so
// the reconcile that follows can report a redefinition under both spellings. The
// match itself is a candidate for reuse, not a merge of definitions: whether the
// proposal's definition is compatible with the registered type's declaration is
// decided by reconcileDiscoveredSchema against that declaration (task 5.4).
//
// It takes the registered type NAMES, not their rows: the classifier prompt has
// never carried a parent hint, and handing it definitions for a comparison it
// does not make would silently change model input (and therefore what merges)
// for the discovery run and for manual finalize. The parent edge is discovered
// by the reconcile and the catalogue pass, not by this classifier.
//
// The comparison is batched (typeSimilarityBatchTypes) and a batch whose answer
// cannot be decoded is retried on halves, so one oversized answer costs its own
// types instead of every type in the run. Whatever is still lost is returned as
// the warning so the finished job reports it instead of reading as a clean
// success.
func (s *Service) mergeSemanticallySimilarTypesWithWarning(ctx context.Context, types []DiscoveredType, registered []string, current *DiscoveredSchemaSnapshot) ([]DiscoveredType, string) {
	if s.typeSimilarity == nil || len(types) == 0 {
		return types, ""
	}

	existing := buildExistingTypes(registeredTypesFromNames(registered), current)
	installed := make(map[string]bool, len(existing))
	for _, e := range existing {
		installed[e.Name] = true
	}

	// A built-in taxonomy name adopts its full canonical schema on a match, but
	// only when the project has not already installed that name: the project's
	// own schema is authoritative and must not be replaced by the taxonomy one.
	taxonomyByName := make(map[string]ExistingType, len(s.taxonomy))
	for _, tx := range s.taxonomy {
		if installed[tx.Name] {
			continue
		}
		taxonomyByName[tx.Name] = tx
	}

	resolver := typehygiene.NewResolver(registered...)
	var toResolve, keep []DiscoveredType
	for _, t := range types {
		if _, ok := resolver.Resolve(t.TypeName); ok {
			keep = append(keep, t) // spelling match — the reconcile resolver owns it
		} else {
			toResolve = append(toResolve, t)
		}
	}
	if len(toResolve) == 0 {
		return types, ""
	}

	matches, warning := s.resolveTypeSimilarity(ctx, toResolve, existing, installed)
	if len(matches) == 0 {
		return types, warning
	}

	out := make([]DiscoveredType, 0, len(types))
	out = append(out, keep...)
	for _, t := range toResolve {
		match, ok := matches[t.TypeName]
		if !ok || match == "" {
			out = append(out, t)
			continue
		}
		t.ProposedName = t.TypeName
		t.TypeName = match
		// Adopt the full canonical schema when the match is a built-in taxonomy
		// type, so the well-described properties/tags replace the ad-hoc
		// discovered ones. The taxonomy is process-lived, so copy rather than
		// alias its maps/slices: a later in-place mutation of the discovered
		// type must never corrupt the shared canonical taxonomy.
		if tx, ok := taxonomyByName[match]; ok {
			if tx.Description != "" {
				t.Description = tx.Description
			}
			if len(tx.Properties) > 0 {
				t.Properties = cloneProperties(tx.Properties)
			}
			if len(tx.Required) > 0 {
				t.RequiredProperties = append([]string(nil), tx.Required...)
			}
		}
		out = append(out, t)
	}
	return out, warning
}

// resolveTypeSimilarity classifies the unresolved types in bounded batches and
// returns the confident matches plus a warning naming what could not be
// classified. A decode failure (a truncated or malformed answer) is retried on
// halved batches down to a single type; a transport or provider error is not
// split, because halving every batch during an outage would multiply the failed
// calls without changing the outcome.
func (s *Service) resolveTypeSimilarity(ctx context.Context, discovered []DiscoveredType, existing []ExistingType, installed map[string]bool) (map[string]string, string) {
	matches := make(map[string]string, len(discovered))
	failed := 0
	omitted := false
	reasons := make([]string, 0, typeAlignmentFailureReasons)

	var resolve func(group []DiscoveredType)
	resolve = func(group []DiscoveredType) {
		if len(group) == 0 {
			return
		}
		candidates := s.similarityCandidates(group, existing, installed)
		if len(candidates) == 0 {
			return
		}
		got, err := s.typeSimilarity.Resolve(ctx, group, candidates)
		if err == nil {
			for name, match := range got {
				if match != "" {
					matches[name] = match
				}
			}
			return
		}
		if _, isDecode := errors.AsType[*typeClassificationDecodeError](err); isDecode && len(group) > 1 {
			mid := len(group) / 2
			resolve(group[:mid])
			resolve(group[mid:])
			return
		}
		failed += len(group)
		if len(reasons) < typeAlignmentFailureReasons {
			if len(group) == 1 {
				reasons = append(reasons, fmt.Sprintf("%s: %v", group[0].TypeName, err))
			} else {
				reasons = append(reasons, fmt.Sprintf("%d types: %v", len(group), err))
			}
		} else {
			omitted = true
		}
		s.log.Warn("type similarity classification failed for a batch",
			logger.Error(err),
			slog.Int("types", len(group)))
	}

	for _, group := range chunkTypes(discovered, typeSimilarityBatchTypes) {
		resolve(group)
	}
	if failed == 0 {
		return matches, ""
	}
	return matches, typeAlignmentIncompleteMessage(failed, len(discovered), reasons, omitted)
}

// similarityCandidates builds the comparison set for one batch: the project's
// installed types plus the taxonomy types this batch lexically resembles. When
// narrowing finds nothing (an unusual name), the whole taxonomy is offered to
// preserve recall. A taxonomy type the project already installed is not offered
// twice; its installed entry is the one the classifier compares against.
func (s *Service) similarityCandidates(batch []DiscoveredType, existing []ExistingType, installed map[string]bool) []ExistingType {
	taxonomyCandidates := s.taxonomy
	if narrowed, ok := s.narrowTaxonomy(batch); ok {
		taxonomyCandidates = narrowed
	}
	candidates := append([]ExistingType(nil), existing...)
	for _, tx := range taxonomyCandidates {
		if installed[tx.Name] {
			continue
		}
		candidates = append(candidates, tx)
	}
	return candidates
}

// typeAlignmentIncompleteMessage words the warning a run carries when the
// classifier could not decide some discovered types. They are kept under the
// invented name, so the run still produces a pack — the warning says how much
// cross-project comparability it lost.
func typeAlignmentIncompleteMessage(failed, total int, reasons []string, omitted bool) string {
	msg := fmt.Sprintf("type alignment incomplete (%d of %d discovered types could not be classified): %s",
		failed, total, strings.Join(reasons, "; "))
	if omitted {
		msg += "; further failures omitted"
	}
	return msg
}

// narrowTaxonomy resolves each unresolved discovered type against the catalog
// view of the taxonomy and returns the union of their top lexical matches as
// ExistingType values. ok is false when no discovered type matched anything (the
// caller then keeps the full taxonomy, preserving recall for names the lexical
// resolver cannot place).
func (s *Service) narrowTaxonomy(toResolve []DiscoveredType) ([]ExistingType, bool) {
	if len(s.taxonomyTypes) == 0 || len(s.taxonomy) == 0 {
		return nil, false
	}
	names := make(map[string]bool)
	for _, t := range toResolve {
		for _, m := range catalog.ResolveTypesAgainst(s.taxonomyTypes, t.TypeName, catalogResolveLimit) {
			names[m.Name] = true
		}
	}
	if len(names) == 0 {
		return nil, false
	}
	out := make([]ExistingType, 0, len(names))
	for _, tx := range s.taxonomy {
		if names[tx.Name] {
			out = append(out, tx)
		}
	}
	return out, len(out) > 0
}

// cloneProperties deep-copies a taxonomy property map (including nested maps
// and slices) so a per-run discovered type never aliases the process-lived
// taxonomy schema.
func cloneProperties(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = clonePropertyValue(v)
	}
	return out
}

// clonePropertyValue recursively copies the container values a decoded
// taxonomy property can hold. Scalars are immutable and returned as-is.
func clonePropertyValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return cloneProperties(val)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = clonePropertyValue(item)
		}
		return out
	case []string:
		return append([]string(nil), val...)
	default:
		return v
	}
}

// buildExistingTypes assembles the comparison set: registered types first, then
// the current discovered pack's names plus their descriptions.
//
// registered arrives in the order the query returned it (type name ascending),
// so the rendered list is stable across runs; the pack's own names come from
// sortedMapKeys for the same reason. No branch here may iterate a map.
func buildExistingTypes(registered []RegisteredType, current *DiscoveredSchemaSnapshot) []ExistingType {
	existing := make([]ExistingType, 0, len(registered))
	seen := make(map[string]bool, len(registered))
	for _, reg := range registered {
		seen[reg.Name] = true
		existing = append(existing, ExistingType{
			Name:   reg.Name,
			Parent: promptParent(reg.Parent),
		})
	}
	if current != nil {
		for _, name := range sortedMapKeys(current.UIConfigs) {
			if seen[name] {
				continue
			}
			desc := ""
			if cfg, ok := current.UIConfigs[name].(map[string]any); ok {
				if d, ok := cfg["description"].(string); ok {
					desc = d
				}
			}
			existing = append(existing, ExistingType{Name: name, Description: desc})
			seen[name] = true
		}
	}
	return existing
}

// promptParent returns the parent a discovery prompt may name for a type, or ""
// when it has none to name.
//
// The reserved root is never named: it is implicit, it is not a registry row
// unless a type needed it projected, and it must not be offered to discovery as
// a name to reuse (design D3). The registry backfill writes it explicitly on a
// top-level type, so a row can hold it as readily as hold NULL — both mean "a
// child of the root", and neither is information the model can act on. Matched
// case-insensitively because a name is only offered here, never resolved.
func promptParent(parent string) string {
	if strings.EqualFold(parent, catalog.RootTypeName) {
		return ""
	}
	return parent
}

// registeredTypesFromNames adapts a bare name list to the entry shape, for the
// semantic merge, which compares names and never the tree. The parent is left
// empty on purpose: that path has no parent edge to offer, and the classifier
// prompt it renders must stay byte-identical to what it rendered before
// definitions were threaded through the reconcile (task 5.4).
func registeredTypesFromNames(names []string) []RegisteredType {
	out := make([]RegisteredType, 0, len(names))
	for _, name := range names {
		out = append(out, RegisteredType{Name: name})
	}
	return out
}

// typeClassificationDecodeError marks a classifier answer that could not be
// decoded — truncated or malformed JSON — as opposed to a transport failure.
// Only this kind is retried on a split batch: a provider outage would be made
// worse (and more expensive) by halving every batch.
type typeClassificationDecodeError struct{ err error }

func (e *typeClassificationDecodeError) Error() string {
	return "parse type classification: " + e.err.Error()
}

func (e *typeClassificationDecodeError) Unwrap() error { return e.err }

// classifierTypeSimilarity judges type equivalence with a generative model: one
// batched classification per discovery run, returning a calibrated confidence
// the merge gate uses. It is the "same concept?" decision a pure embedding
// cosine cannot make reliably ("Character" vs "Person" vs "Episode").
type classifierTypeSimilarity struct {
	complete  func(ctx context.Context, prompt string) (string, error)
	threshold float32
	log       *slog.Logger
}

// NewClassifierTypeSimilarity builds the semantic type classifier. A nil
// complete yields a classifier that never matches (spelling-only converge).
func NewClassifierTypeSimilarity(complete func(ctx context.Context, prompt string) (string, error), threshold float32, log *slog.Logger) *classifierTypeSimilarity {
	if threshold <= 0 || threshold > 1 {
		threshold = defaultTypeSimilarityThreshold
	}
	return &classifierTypeSimilarity{complete: complete, threshold: threshold, log: log.With(logger.Scope("type-similarity"))}
}

// Resolve classifies every discovered type against the existing types in one
// call and returns the confident matches.
func (m *classifierTypeSimilarity) Resolve(ctx context.Context, discovered []DiscoveredType, existing []ExistingType) (map[string]string, error) {
	if m.complete == nil || len(discovered) == 0 || len(existing) == 0 {
		return map[string]string{}, nil
	}

	response, err := m.complete(ctx, buildTypeClassificationPrompt(discovered, existing))
	if err != nil {
		return nil, fmt.Errorf("classify types: %w", err)
	}

	clean := extractJSON(response, "matches")
	var result struct {
		Matches []struct {
			Type       string  `json:"type"`
			SameAs     *string `json:"same_as"`
			Confidence float32 `json:"confidence"`
		} `json:"matches"`
	}
	if err := llmjson.Decode(clean, &result); err != nil {
		return nil, &typeClassificationDecodeError{err: err}
	}

	existingNames := make(map[string]bool, len(existing))
	for _, e := range existing {
		existingNames[e.Name] = true
	}

	out := map[string]string{}
	for _, mrow := range result.Matches {
		if mrow.SameAs == nil || *mrow.SameAs == "" || mrow.Confidence < m.threshold {
			continue
		}
		if !existingNames[*mrow.SameAs] {
			continue // model hallucinated an existing type name; ignore
		}
		out[mrow.Type] = *mrow.SameAs
		if mrow.Type != *mrow.SameAs {
			m.log.Debug("merged discovered type onto existing type by classification",
				slog.String("discovered", mrow.Type),
				slog.String("existing", *mrow.SameAs),
				slog.Float64("confidence", float64(mrow.Confidence)))
		}
	}
	return out, nil
}

// buildTypeClassificationPrompt renders the deterministic classification
// prompt: discovered types (with descriptions) against existing types, both
// sorted by name so the same inputs produce the same prompt.
func buildTypeClassificationPrompt(discovered []DiscoveredType, existing []ExistingType) string {
	ds := append([]DiscoveredType(nil), discovered...)
	sort.Slice(ds, func(i, j int) bool { return ds[i].TypeName < ds[j].TypeName })
	es := append([]ExistingType(nil), existing...)
	sort.Slice(es, func(i, j int) bool { return es[i].Name < es[j].Name })

	var b strings.Builder
	b.WriteString(`You are classifying whether discovered knowledge-graph types are the same concept as existing types. A "same concept" means the two types describe the same kind of entity (e.g. "Company" and "Organization"; "TV Show" and "Show"). They are NOT the same when they describe different kinds (e.g. a person vs a location, a show vs an episode). A fictional character is NOT a real human being: "Character" (a fictional persona in a story) and "Person" (a real, specific human) are deliberately DISTINCT types, as are "Character" and "Actor". Never match a fictional character onto a real person or vice versa. Use the description and tags of each existing type to decide.

Discovered types:
`)
	for _, t := range ds {
		fmt.Fprintf(&b, "- %s: %s\n", t.TypeName, t.Description)
	}
	b.WriteString("\nExisting types:\n")
	for _, e := range es {
		fmt.Fprintf(&b, "- %s: %s", e.Name, e.Description)
		if e.Category != "" {
			fmt.Fprintf(&b, " [category: %s]", e.Category)
		}
		if e.Parent != "" {
			fmt.Fprintf(&b, " [parent: %s]", e.Parent)
		}
		if len(e.Tags) > 0 {
			fmt.Fprintf(&b, " [tags: %s]", strings.Join(e.Tags, ", "))
		}
		b.WriteString("\n")
	}
	b.WriteString(`
For each discovered type, decide whether it is the same concept as an existing type. If none matches, same_as must be null. Return ONLY JSON:
{"matches": [{"type": "<discovered name>", "same_as": "<existing name or null>", "confidence": 0.0}]}

confidence is your confidence in the decision, from 0 to 1.`)
	return b.String()
}
