package schemaregistry

// Object-type convergence discovery.
//
// A merge (merge.go) is an operator-authored conversion: they name a source type
// and a target, and the dry run tells them which of the source's properties their
// mapping still has to cover. That leaves two questions the primitive cannot
// answer for itself:
//
//   - which types can this project converge onto at all? The shipped catalogue is
//     the vocabulary a project *should* have used, so the catalogue as it applies
//     to this project is the first half of the answer (CatalogueTypes).
//   - for a named source, which candidates are plausible, and how much mapping
//     would each one cost? That is the second half (MergeCandidates): the
//     property overlap, and the source properties a mapping would have to cover.
//
// Both reads are derived, not stored: the catalogue is embedded, and the live
// rows are the project's registry. They rank candidates by the property overlap a
// dry run would have to map, and never write.

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

const (
	// CandidateOriginCatalog marks a candidate whose definition is the shipped
	// catalogue's. It is the vocabulary a project should converge onto.
	CandidateOriginCatalog = "catalog"
	// CandidateOriginProject marks a candidate the project authored (a live
	// registry row the catalogue does not ship).
	CandidateOriginProject = "project"

	// defaultMergeCandidateLimit bounds the ranked list a caller gets without
	// asking for a page. The catalogue is large, so an unbounded list would be a
	// type dump rather than a shortlist.
	defaultMergeCandidateLimit = 10
	// maxMergeCandidateLimit caps an explicit page size.
	maxMergeCandidateLimit = 100
	// maxCatalogueTypeLimit caps an explicit catalogue page size. Zero means
	// "the whole catalogue", which is the browse default.
	maxCatalogueTypeLimit = 1000
)

// MergeCandidate is one plausible target for a source type, with the property
// overlap a merge onto it would have to cover.
type MergeCandidate struct {
	Name        string `json:"name"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`
	Category    string `json:"category,omitempty"`
	Parent      string `json:"parent,omitempty"`
	// Origin names the vocabulary the candidate's definition comes from:
	// "catalog" (the shipped catalogue) or "project" (a live project-authored
	// type). A catalogue type the project has installed still reports
	// "catalog", with Installed set.
	Origin string `json:"origin"`
	// Installed reports whether the project holds a live row for the candidate.
	// A merge target must be live; an uninstalled catalogue candidate has to be
	// installed (or projected by a write) before a merge can name it.
	Installed bool `json:"installed"`
	// SharedProperties are the properties both types offer; they keep their
	// names and need no mapping.
	SharedProperties []string `json:"shared_properties"`
	// UnmappedSourceProperties are the source's properties the candidate does
	// not offer. A mapping has to cover every one of them (or the merge needs
	// force); the key matches the dry run's field of the same name.
	UnmappedSourceProperties []string `json:"unmapped_source_properties"`
	// AdditionalProperties are the candidate's properties the source does not
	// offer. They are informational: they do not have to be mapped.
	AdditionalProperties []string `json:"additional_properties,omitempty"`
	// PropertyOverlap is shared / source properties, rounded to three decimals.
	PropertyOverlap float64 `json:"property_overlap"`
}

// MergeCandidatesResult is the discovery read for one source type.
type MergeCandidatesResult struct {
	Source           string           `json:"source"`
	SourceOrigin     string           `json:"source_origin"`
	SourceProperties []string         `json:"source_properties"`
	Candidates       []MergeCandidate `json:"candidates"`
}

// CatalogueType is one shipped catalogue type as it applies to a project.
type CatalogueType struct {
	Name        string `json:"name"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`
	Category    string `json:"category,omitempty"`
	Parent      string `json:"parent,omitempty"`
	Origin      string `json:"origin"`
	// Installed reports whether the project holds a live row for this name.
	// Projected marks the installed row as ancestor scaffolding: it exists only
	// to make a descendant's chain resolvable and is not offered as a type.
	Installed  bool     `json:"installed"`
	Projected  bool     `json:"projected,omitempty"`
	Properties []string `json:"properties"`
}

// CatalogueTypesResult is the shipped catalogue as it applies to one project.
type CatalogueTypesResult struct {
	Version string          `json:"version,omitempty"`
	Total   int             `json:"total"`
	Types   []CatalogueType `json:"types"`
}

// CatalogueTypesQuery narrows a catalogue browse. Zero values mean "no filter";
// a zero Limit means "the whole matching catalogue".
type CatalogueTypesQuery struct {
	Query         string
	Category      string
	InstalledOnly bool
	Limit         int
}

// catalogueMetadata is the browse metadata the catalogue's tree nodes do not
// carry: label, category and description. A row built from a hand-made fixture
// catalogue falls back to the definition's description.
type catalogueMetadata struct {
	Name        string
	Label       string
	Description string
	Category    string
	Parent      string
}

// CatalogueTypes returns the shipped catalogue as it applies to this project,
// marking which types the project already holds. It answers "what could this
// project converge onto" for an operator choosing a merge target.
func (r *Repository) CatalogueTypes(ctx context.Context, projectID string, query CatalogueTypesQuery) (*CatalogueTypesResult, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, apperror.NewBadRequest("projectId is required")
	}

	rows, err := loadLiveTreeRows(ctx, r.db, projectID)
	if err != nil {
		return nil, apperror.NewDatabase("read live object-type rows", err)
	}
	live := make(map[string]treeRow, len(rows))
	for _, row := range rows {
		live[row.Folded] = row
	}

	resolver, err := r.mergeResolver(rows)
	if err != nil {
		return nil, err
	}

	metadata := r.catalogueMetadata()
	entries := make([]CatalogueType, 0, len(r.catalogueNodes))
	for _, node := range r.catalogueNodes {
		folded := strings.ToLower(strings.TrimSpace(node.Name))
		if folded == "" || folded == strings.ToLower(catalog.RootTypeName) {
			// The reserved root is implicit: it is not installable and is never
			// installed, so it is not a convergence target.
			continue
		}
		meta := metadata[folded]
		row, installed := live[folded]
		if query.InstalledOnly && !installed {
			continue
		}
		if query.Category != "" && meta.Category != query.Category {
			continue
		}
		if query.Query != "" && !catalogueTypeMatches(meta, query.Query) {
			continue
		}
		properties, err := declaredProperties(resolver, node.Name)
		if err != nil {
			// A catalogue node always resolves against the catalogue-inclusive
			// resolver; a failure here would be a programming error, and dropping
			// the one entry is better than failing the whole browse.
			continue
		}
		entry := CatalogueType{
			Name:        node.Name,
			Label:       meta.Label,
			Description: meta.Description,
			Category:    meta.Category,
			Parent:      meta.Parent,
			Origin:      CandidateOriginCatalog,
			Installed:   installed && !row.Projected,
			Projected:   installed && row.Projected,
			Properties:  sortedKeys(properties),
		}
		if entry.Parent == "" {
			entry.Parent = node.Parent
		}
		entries = append(entries, entry)
	}

	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

	result := &CatalogueTypesResult{
		Version: r.catalogue.Version,
		Total:   len(entries),
		Types:   entries,
	}
	if query.Limit > 0 {
		limit := query.Limit
		if limit > maxCatalogueTypeLimit {
			limit = maxCatalogueTypeLimit
		}
		if limit < len(result.Types) {
			result.Types = result.Types[:limit]
		}
	}
	return result, nil
}

// MergeCandidates ranks the types a source type could be folded into. Every live
// object type is a possible target in principle; the ranking is the property
// overlap a dry run would report, so the shortlist is the set of types whose
// declarations already cover most of the source.
func (r *Repository) MergeCandidates(ctx context.Context, projectID, typeName string, limit int) (*MergeCandidatesResult, error) {
	projectID = strings.TrimSpace(projectID)
	typeName = strings.TrimSpace(typeName)
	if projectID == "" {
		return nil, apperror.NewBadRequest("projectId is required")
	}
	if typeName == "" {
		return nil, apperror.NewBadRequest("typeName is required")
	}

	rows, err := loadLiveTreeRows(ctx, r.db, projectID)
	if err != nil {
		return nil, apperror.NewDatabase("read live object-type rows", err)
	}
	source, found := findLiveType(rows, typeName)
	if !found {
		return nil, apperror.NewNotFound("Type", typeName)
	}

	resolver, err := r.mergeResolver(rows)
	if err != nil {
		return nil, err
	}
	sourceProperties, err := declaredProperties(resolver, source.TypeName)
	if err != nil {
		return nil, err
	}

	metadata := r.catalogueMetadata()
	sourceOrigin := CandidateOriginProject
	if _, shipped := metadata[source.Folded]; shipped {
		sourceOrigin = CandidateOriginCatalog
	}

	type scored struct {
		candidate MergeCandidate
		shared    int
	}
	scoredCandidates := make([]scored, 0, len(r.catalogueNodes)+len(rows))
	for _, target := range mergeCandidateTargets(rows, source, r.catalogueNodes, metadata) {
		properties, err := declaredProperties(resolver, target.name)
		if err != nil {
			// A live row or a catalogue node always resolves; skipping one
			// candidate must not hide the rest of the shortlist.
			continue
		}
		shared, unmapped, additional := partitionProperties(sourceProperties, properties)
		candidate := MergeCandidate{
			Name:                     target.name,
			Label:                    target.metadata.Label,
			Description:              target.metadata.Description,
			Category:                 target.metadata.Category,
			Parent:                   target.metadata.Parent,
			Origin:                   target.origin,
			Installed:                target.installed,
			SharedProperties:         shared,
			UnmappedSourceProperties: unmapped,
			AdditionalProperties:     additional,
			PropertyOverlap:          propertyOverlap(len(shared), len(sourceProperties)),
		}
		scoredCandidates = append(scoredCandidates, scored{candidate: candidate, shared: len(shared)})
	}

	sort.SliceStable(scoredCandidates, func(i, j int) bool {
		if scoredCandidates[i].candidate.PropertyOverlap != scoredCandidates[j].candidate.PropertyOverlap {
			return scoredCandidates[i].candidate.PropertyOverlap > scoredCandidates[j].candidate.PropertyOverlap
		}
		if scoredCandidates[i].shared != scoredCandidates[j].shared {
			return scoredCandidates[i].shared > scoredCandidates[j].shared
		}
		if scoredCandidates[i].candidate.Installed != scoredCandidates[j].candidate.Installed {
			return scoredCandidates[i].candidate.Installed
		}
		if scoredCandidates[i].candidate.Origin != scoredCandidates[j].candidate.Origin {
			return scoredCandidates[i].candidate.Origin == CandidateOriginCatalog
		}
		return scoredCandidates[i].candidate.Name < scoredCandidates[j].candidate.Name
	})

	if limit <= 0 {
		limit = defaultMergeCandidateLimit
	}
	if limit > maxMergeCandidateLimit {
		limit = maxMergeCandidateLimit
	}

	result := &MergeCandidatesResult{
		Source:           source.TypeName,
		SourceOrigin:     sourceOrigin,
		SourceProperties: sortedKeys(sourceProperties),
		Candidates:       make([]MergeCandidate, 0, min(limit, len(scoredCandidates))),
	}
	for _, candidate := range scoredCandidates {
		if len(result.Candidates) == limit {
			break
		}
		result.Candidates = append(result.Candidates, candidate.candidate)
	}
	return result, nil
}

// mergeCandidateTarget is one type the shortlist is scored against.
type mergeCandidateTarget struct {
	name      string
	origin    string
	installed bool
	metadata  catalogueMetadata
}

// mergeCandidateTargets is the candidate universe: every shipped catalogue type
// and every live project-authored row. The source itself is never a candidate,
// the reserved root is implicit, and a projected row cannot be a merge target
// (MergeType refuses it), so neither is offered. A catalogue name the project
// holds live is offered once, with the project's spelling and the catalogue's
// metadata.
func mergeCandidateTargets(rows []treeRow, source treeRow, catalogueNodes []schemas.TypeNode, metadata map[string]catalogueMetadata) []mergeCandidateTarget {
	live := make(map[string]treeRow, len(rows))
	for _, row := range rows {
		live[row.Folded] = row
	}
	seen := make(map[string]struct{}, len(catalogueNodes)+len(rows))
	targets := make([]mergeCandidateTarget, 0, len(catalogueNodes)+len(rows))

	for _, node := range catalogueNodes {
		folded := strings.ToLower(strings.TrimSpace(node.Name))
		if folded == "" || folded == source.Folded || folded == strings.ToLower(catalog.RootTypeName) {
			continue
		}
		if row, ok := live[folded]; ok && row.Projected {
			// The catalogue ancestor is installed only as scaffolding; a merge
			// onto it is refused, so it is not a candidate.
			continue
		}
		name := node.Name
		installed := false
		if row, ok := live[folded]; ok {
			name = row.TypeName
			installed = true
		}
		meta := metadata[folded]
		if meta.Name == "" {
			meta = catalogueMetadata{Name: node.Name, Parent: node.Parent}
		}
		if meta.Parent == "" {
			meta.Parent = node.Parent
		}
		seen[folded] = struct{}{}
		targets = append(targets, mergeCandidateTarget{
			name:      name,
			origin:    CandidateOriginCatalog,
			installed: installed,
			metadata:  meta,
		})
	}

	for _, row := range rows {
		if row.Folded == source.Folded || row.Projected {
			continue
		}
		if _, ok := seen[row.Folded]; ok {
			continue
		}
		seen[row.Folded] = struct{}{}
		targets = append(targets, mergeCandidateTarget{
			name:      row.TypeName,
			origin:    CandidateOriginProject,
			installed: true,
			metadata:  catalogueMetadata{Name: row.TypeName, Parent: row.parent()},
		})
	}
	return targets
}

// catalogueMetadata indexes the catalogue's browse metadata by folded name. The
// shipped catalogue carries it directly; a hand-made fixture gets whatever its
// definitions say, so the fallback keeps a unit fixture readable.
func (r *Repository) catalogueMetadata() map[string]catalogueMetadata {
	out := make(map[string]catalogueMetadata, len(r.catalogueNodes))
	for _, t := range r.catalogue.Types {
		folded := strings.ToLower(strings.TrimSpace(t.Name))
		if folded == "" {
			continue
		}
		out[folded] = catalogueMetadata{
			Name:        t.Name,
			Label:       t.Label,
			Description: t.Description,
			Category:    t.Category,
			Parent:      t.Parent,
		}
	}
	for _, node := range r.catalogueNodes {
		folded := strings.ToLower(strings.TrimSpace(node.Name))
		if folded == "" {
			continue
		}
		if _, ok := out[folded]; ok {
			continue
		}
		meta := catalogueMetadata{Name: node.Name, Parent: node.Parent}
		if raw := r.catalogue.Definitions[node.Name]; len(raw) > 0 {
			var def struct {
				Description string `json:"description"`
			}
			if err := json.Unmarshal(raw, &def); err == nil {
				meta.Description = def.Description
			}
		}
		out[folded] = meta
	}
	return out
}

// partitionProperties splits the source and target property sets into shared
// names, source-only names (what a mapping must cover), and target-only names.
// Each list is sorted so the response is stable.
func partitionProperties(source, target map[string]struct{}) (shared, unmappedSource, additional []string) {
	shared = make([]string, 0, len(source))
	unmappedSource = make([]string, 0, len(source))
	additional = make([]string, 0, len(target))
	for property := range source {
		if _, ok := target[property]; ok {
			shared = append(shared, property)
			continue
		}
		unmappedSource = append(unmappedSource, property)
	}
	for property := range target {
		if _, ok := source[property]; !ok {
			additional = append(additional, property)
		}
	}
	sort.Strings(shared)
	sort.Strings(unmappedSource)
	sort.Strings(additional)
	return shared, unmappedSource, additional
}

// propertyOverlap is the fraction of the source's properties a candidate already
// offers, rounded to three decimals.
func propertyOverlap(shared, total int) float64 {
	if total == 0 {
		return 0
	}
	return math.Round(float64(shared)/float64(total)*1000) / 1000
}

// catalogueTypeMatches is the browse query predicate: a case-insensitive
// substring match over the fields a card shows.
func catalogueTypeMatches(meta catalogueMetadata, query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return true
	}
	for _, field := range []string{meta.Name, meta.Label, meta.Description, meta.Category, meta.Parent} {
		if strings.Contains(strings.ToLower(field), q) {
			return true
		}
	}
	return false
}
