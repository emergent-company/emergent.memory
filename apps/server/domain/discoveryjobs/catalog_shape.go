package discoveryjobs

import (
	"strings"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// The type-phase catalog hints. A batch's documents are lexically resolved
// against the built-in catalog before the prompt is built, so the model is
// offered the canonical names the documents actually resemble instead of having
// to invent a name that alignment later has to undo. Bounded on every axis: the
// query text, how many candidates are resolved, and how many reach the prompt.
const (
	// catalogHintLimit caps the canonical types one prompt offers. Forty keeps the
	// section to roughly a thousand tokens while giving the model a realistic
	// chance to reuse a canonical name at mint time; raising it from fifteen is
	// part of making the alignment pass succeed at production scale, because a
	// name the prompt never sees is a name the model has to invent.
	catalogHintLimit = 40
	// catalogHintResolveLimit over-fetches lexical matches so that dropping the
	// ones the project already installed still leaves a full hint list. It is the
	// catalog resolver's own ceiling (maxResolveLimit); asking for more would be
	// silently clamped.
	catalogHintResolveLimit = 50
	// catalogHintDocRunes is how much of one document the query reads. The first
	// paragraph or so carries the entity vocabulary; the rest is detail.
	catalogHintDocRunes = 600
	// catalogHintTextCap bounds the whole query, so a hundred-document batch
	// cannot turn the hint lookup into a large allocation.
	catalogHintTextCap = 4000
)

// canonicalTypes returns the catalog types discovery aligns against: the loaded
// catalog when one was wired, otherwise the taxonomy view SetTaxonomy built.
func (s *Service) canonicalTypes() []catalog.Type {
	if s.catalog != nil {
		return s.catalog.Types
	}
	return s.taxonomyTypes
}

// catalogHintsForBatch returns the canonical catalog types the batch's documents
// lexically resemble, for the type-discovery prompt. It returns nil when hints
// are disabled, no catalog is wired, or nothing matches.
//
// installed is the project's existing type set: a type the model is already told
// to reuse in the installed section is not offered twice, and a name the project
// owns must not be re-proposed under the catalog's description.
func (s *Service) catalogHintsForBatch(docs []DocumentContent, purpose string, installed []ExistingType) []ExistingType {
	if s == nil || !s.catalogHints {
		return nil
	}
	types := s.canonicalTypes()
	if len(types) == 0 {
		return nil
	}
	query := catalogHintQuery(docs, purpose)
	if strings.TrimSpace(query) == "" {
		return nil
	}

	byName := make(map[string]catalog.Type, len(types))
	for _, t := range types {
		byName[t.Name] = t
	}
	known := make(map[string]bool, len(installed))
	for _, e := range installed {
		known[strings.ToLower(strings.TrimSpace(e.Name))] = true
	}

	hints := make([]ExistingType, 0, catalogHintLimit)
	for _, match := range catalog.ResolveTypesAgainst(types, query, catalogHintResolveLimit) {
		if known[strings.ToLower(match.Name)] {
			continue
		}
		t, ok := byName[match.Name]
		if !ok {
			continue
		}
		hints = append(hints, ExistingType{
			Name:        t.Name,
			Label:       t.Label,
			Description: t.Description,
			Category:    t.Category,
			Parent:      t.Parent,
			Tags:        t.Labels,
		})
		if len(hints) >= catalogHintLimit {
			break
		}
	}
	return hints
}

// catalogHintQuery builds the bounded text the hint lookup resolves against: the
// knowledge-base purpose (what the corpus is *about*), each document's filename,
// and its opening text. Resolving the purpose alone misses concepts the purpose
// does not name; resolving whole documents would cost more than the hints save.
func catalogHintQuery(docs []DocumentContent, purpose string) string {
	var b strings.Builder
	b.WriteString(purpose)
	b.WriteString("\n")
	for _, doc := range docs {
		b.WriteString(doc.Filename)
		b.WriteString("\n")
		runes := []rune(doc.Content)
		if len(runes) > catalogHintDocRunes {
			runes = runes[:catalogHintDocRunes]
		}
		b.WriteString(string(runes))
		b.WriteString("\n")
		if len([]rune(b.String())) >= catalogHintTextCap {
			break
		}
	}
	out := []rune(b.String())
	if len(out) > catalogHintTextCap {
		out = out[:catalogHintTextCap]
	}
	return string(out)
}

// catalogRelationshipPairs indexes the catalog's declared relationships by name.
// The flattened vocabulary the relationship phase is given is unique by name,
// which loses the fact that one name (located_at) is declared for several
// (source, target) pairs — exactly what the alias pass must check before it
// renames an invented edge onto it.
func (s *Service) catalogRelationshipPairs() map[string][]catalog.Relationship {
	if s == nil || s.catalog == nil {
		return nil
	}
	index := make(map[string][]catalog.Relationship, len(s.catalog.Relationships))
	for _, r := range s.catalog.Relationships {
		index[r.Name] = append(index[r.Name], r)
	}
	return index
}

// relationshipPairMatches reports whether the catalog declares name for the
// discovered endpoint pair. When the catalog has no declaration for name at all
// (a test fixture with a bare vocabulary, or a name the loaded catalog does not
// ship) there is no pair evidence to check, so the name alone decides. A
// declaration that names no endpoints at all is treated as "no pair evidence"
// too — the catalogue's endpoints are a hint, and refusing a rename the
// vocabulary cannot contradict would be stricter than the install gate, which
// accepts an edge whose endpoints the catalog does not know.
func relationshipPairMatches(declared []catalog.Relationship, source, target string) bool {
	if len(declared) == 0 {
		return true
	}
	src := strings.ToLower(strings.TrimSpace(source))
	dst := strings.ToLower(strings.TrimSpace(target))
	if src == "" || dst == "" {
		return true
	}
	for _, r := range declared {
		if relationshipDeclaresPair(r, src, dst) {
			return true
		}
		if len(r.SourceTypes) == 0 && r.SourceType == "" && len(r.TargetTypes) == 0 && r.TargetType == "" {
			// A declaration with no endpoints says nothing about the pair.
			return true
		}
	}
	return false
}

// relationshipDeclaresPair reports whether one catalog relationship declaration
// covers (src, dst). The declaration may name its endpoints singly or as plural
// lists; the catalog expands ancestry into concrete pairs at load time, so a
// match here is a concrete pair, not a subtype inference.
func relationshipDeclaresPair(r catalog.Relationship, src, dst string) bool {
	sources := r.SourceTypes
	if len(sources) == 0 && r.SourceType != "" {
		sources = []string{r.SourceType}
	}
	targets := r.TargetTypes
	if len(targets) == 0 && r.TargetType != "" {
		targets = []string{r.TargetType}
	}
	return containsFolded(sources, src) && containsFolded(targets, dst)
}

// containsFolded reports whether list holds value under case-insensitive
// comparison.
func containsFolded(list []string, value string) bool {
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), value) {
			return true
		}
	}
	return false
}

// applyCatalogParents sets the declared parent of every discovered type that
// names (or is an alias of) a canonical catalog type the project does not
// already own.
//
// The model never chooses a parent: it is the catalog's own edge, so a
// discovered Movie installs under CreativeWork and the tree the registry walks
// is the catalog's tree, not a flat set of roots. A type the project already
// holds keeps whatever edge the project shaped — the apply is additive-only, and
// re-parenting a live type is the project's decision, not discovery's.
func (s *Service) applyCatalogParents(types []DiscoveredType, registered []string) []DiscoveredType {
	if len(types) == 0 || len(s.taxonomy) == 0 {
		return types
	}
	installed := make(map[string]bool, len(registered))
	for _, name := range registered {
		installed[strings.ToLower(strings.TrimSpace(name))] = true
	}
	byName := make(map[string]ExistingType, len(s.taxonomy))
	byAlias := make(map[string]ExistingType, len(s.taxonomy))
	for _, tx := range s.taxonomy {
		byName[strings.ToLower(tx.Name)] = tx
		for _, label := range tx.Tags {
			if key := strings.ToLower(strings.TrimSpace(label)); key != "" {
				byAlias[key] = tx
			}
		}
	}

	out := make([]DiscoveredType, len(types))
	copy(out, types)
	for i := range out {
		if out[i].Parent != "" {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(out[i].TypeName))
		if key == "" || installed[key] {
			continue
		}
		tx, ok := byName[key]
		if !ok {
			tx, ok = byAlias[key]
		}
		if !ok || tx.Parent == "" {
			continue
		}
		out[i].Parent = tx.Parent
	}
	return out
}

// deriveIncludedParents fills in the catalog's declared parent for every type a
// finalize request selects without one.
//
// The catalogue is the authority for a discovered type's edge, not the caller:
// a finalize whose request omits `parent` (an MCP tool call assembled by a
// model, a third-party client) would otherwise install a flat pack — every type
// a child of the reserved root — with no refusal and no record. Running the same
// pass the discovery run's reconcile applies makes a caller-supplied parent an
// override rather than the only source, and a project-registered type still
// keeps whatever edge the project shaped.
func (s *Service) deriveIncludedParents(types []IncludedType, registered []string) []IncludedType {
	if len(types) == 0 {
		return types
	}
	derived := make([]DiscoveredType, len(types))
	for i, t := range types {
		derived[i] = DiscoveredType{TypeName: t.TypeName, Parent: t.Parent}
	}
	derived = s.applyCatalogParents(derived, registered)
	out := make([]IncludedType, len(types))
	copy(out, types)
	for i := range out {
		out[i].Parent = derived[i].Parent
	}
	return out
}
