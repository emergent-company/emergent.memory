// Package catalog owns the built-in reference vocabulary (object types and the
// candidate relationships between them). It is a shipped, read-only dataset:
// never compiled into a project wholesale, never a blueprint. A project schema
// pack is produced from a projection only when types are installed.
package catalog

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

//go:embed data/*.yaml
var dataFS embed.FS

// Type is one catalog object type. It mirrors the subset of a schema pack's
// object type the catalog needs; unknown pack fields are ignored.
type Type struct {
	Name        string         `json:"name"`
	Label       string         `json:"label,omitempty"`
	Description string         `json:"description,omitempty"`
	Category    string         `json:"category,omitempty"`
	Parent      string         `json:"parent,omitempty"`
	Labels      []string       `json:"labels,omitempty"`
	UI          map[string]any `json:"ui,omitempty"`
	Properties  map[string]any `json:"properties,omitempty"`
	Required    []string       `json:"required,omitempty"`
}

// Relationship is one candidate relationship between two catalog types. Plural
// sourceTypes/targetTypes are expanded to singular pairs at load time.
type Relationship struct {
	Name        string         `json:"name"`
	Label       string         `json:"label,omitempty"`
	Description string         `json:"description,omitempty"`
	SourceType  string         `json:"sourceType,omitempty"`
	TargetType  string         `json:"targetType,omitempty"`
	SourceTypes []string       `json:"sourceTypes,omitempty"`
	TargetTypes []string       `json:"targetTypes,omitempty"`
	Properties  map[string]any `json:"properties,omitempty"`
	Required    []string       `json:"required,omitempty"`
}

// Catalog is the loaded reference vocabulary. Type names are unique
// case-insensitively — a dataset that declares two spellings of one name is
// refused, naming both spellings and the files, because every consumer of a
// name folds its case — and relationships are unique by (name, source, target)
// after plural expansion.
type Catalog struct {
	Version       string
	Types         []Type
	Relationships []Relationship
}

// fileDoc is the on-disk shape of one catalog data file. It deliberately reuses
// the pack spelling (objectTypeSchemas/relationshipTypeSchemas) so the data can
// be validated by the same shape.
type fileDoc struct {
	Name                    string         `json:"name"`
	Version                 string         `json:"version"`
	ObjectTypeSchemas       []Type         `json:"objectTypeSchemas"`
	ObjectTypes             []Type         `json:"objectTypes"`
	RelationshipTypeSchemas []Relationship `json:"relationshipTypeSchemas"`
	RelationshipTypes       []Relationship `json:"relationshipTypes"`
}

const (
	// maxExpandedPairs bounds one plural relationship's cross-product.
	maxExpandedPairs = 10_000
	// maxAncestryPairs bounds the whole catalog after ancestry expansion, so a
	// deep hierarchy and a wide edge set cannot multiply without limit.
	//
	// It is sized from a measurement rather than picked as a wall (#1849). At
	// pack 1.16.0 the shipped tip is 509 types, 47,686 pre-dedup pairs (46,286
	// deduped). The Organization tail the import plan has left is 103 classes
	// under a type sixteen declarations name, so it projects to ~120,400 pairs
	// at the tip (21,527 of them from parent_organization alone). Since Load()
	// memoizes the parse and expansion (#1850), that is a one-off per-process
	// cost, so the cap only has to keep a runaway expansion from allocating
	// without limit. On the dev sandbox BenchmarkLoadShippedTip measures the
	// shipped tip at ~150 ms and 67 MB allocated; a fixture carrying the tail's
	// shape (612 types, 116,223 deduped pairs) measures ~240 ms and 150 MB
	// (BenchmarkLoadOrganizationTail). 150,000 leaves ~25% headroom over the
	// projection; a batch that pushes the tip past it is a decision, not a
	// silent load failure.
	maxAncestryPairs = 150_000
)

// Load reads the embedded catalog dataset. The dataset is static embedded data,
// so the parse and ancestry expansion are paid once per process: every caller
// gets the same *Catalog. Callers must not mutate the returned value, because
// it is shared with every other caller. load() itself is not memoized, so
// fixture tests can keep loading their own fs.FS.
func Load() (*Catalog, error) {
	return loadShipped()
}

var loadShipped = sync.OnceValues(func() (*Catalog, error) {
	cat, err := load(dataFS, "data")
	if err != nil {
		return nil, err
	}
	// The type model compares against RootTypeName, so the shipped vocabulary
	// must anchor its tree at exactly that name. The structural rules a dataset
	// cannot make optional — resolvable parents, no cycle, unique names — are
	// enforced in load(), so fixtures get them too; this assertion is only about
	// the data this build ships.
	if err := cat.validateRoot(); err != nil {
		return nil, err
	}
	return cat, nil
})

func load(fsys fs.FS, dir string) (*Catalog, error) {
	return loadWithLimit(fsys, dir, maxAncestryPairs)
}

// loadWithLimit is load() with an explicit pair budget. The shipped data is held
// to maxAncestryPairs; tests use the budget to exercise the bound itself --
// notably that the Organization tail's projected tip would have been refused by
// the pre-#1849 cap and is admitted by the current one.
func loadWithLimit(fsys fs.FS, dir string, limit int) (*Catalog, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".yaml") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)

	docs := make([]*fileDoc, 0, len(names))
	for _, name := range names {
		data, err := fs.ReadFile(fsys, dir+"/"+name)
		if err != nil {
			return nil, err
		}
		doc, err := decode(data)
		if err != nil {
			return nil, errors.New(name + ": " + err.Error())
		}
		docs = append(docs, doc)
	}

	// Pass 1: version and types. Types must be known before relationships can be
	// expanded along the is-a hierarchy.
	cat := &Catalog{}
	// Keyed by the folded name, holding the first spelling seen and the file it
	// came from. Every consumer of a catalogue name folds case (the registry's
	// lower(type_name) unique index, the pack collision check, NewCatalogueView's
	// spelling map), so "Person" and "person" are one name downstream; a dataset
	// that declares both is ambiguous no matter which definition load() keeps.
	type typeSource struct {
		name string
		file string
	}
	seenType := make(map[string]typeSource)
	for i, doc := range docs {
		if cat.Version == "" {
			cat.Version = doc.Version
		}
		types := doc.ObjectTypeSchemas
		if len(types) == 0 {
			types = doc.ObjectTypes
		}
		for _, t := range types {
			if t.Name == "" {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(t.Name))
			if prev, ok := seenType[key]; ok {
				// A duplicate name would make the tree ambiguous: one of the two
				// definitions would win by file order, and every parent edge
				// naming it would silently mean the other. Refuse the dataset
				// instead of choosing for it.
				switch {
				case prev.name == t.Name && prev.file == names[i]:
					return nil, fmt.Errorf("catalog: duplicate type %q appears twice in %s", t.Name, names[i])
				case prev.name == t.Name:
					return nil, fmt.Errorf("catalog: duplicate type %q in %s and %s", t.Name, prev.file, names[i])
				case prev.file == names[i]:
					return nil, fmt.Errorf("catalog: duplicate type %q and %q (case-insensitively equal) appears twice in %s", prev.name, t.Name, names[i])
				default:
					return nil, fmt.Errorf("catalog: duplicate type %q and %q (case-insensitively equal) in %s and %s", prev.name, t.Name, prev.file, names[i])
				}
			}
			seenType[key] = typeSource{name: t.Name, file: names[i]}
			cat.Types = append(cat.Types, t)
		}
	}

	// The relationships below are expanded along the hierarchy, so the hierarchy
	// has to be sound first: every parent resolvable, no cycle. This runs in
	// load() rather than Load() so fixtures are held to the same rule as the
	// shipped data (see validateTree).
	if err := validateTree(cat.Types); err != nil {
		return nil, err
	}

	// Pass 2: relationships, expanded to concrete endpoint subtypes. A declared
	// edge on an abstract parent (CreativeWork → Person) therefore applies to
	// every subtype actually installed (Movie → Person), without each subtype
	// re-declaring it.
	desc := descendants(cat.Types)
	seenRel := make(map[string]bool)
	expanded := 0
	for i, doc := range docs {
		rels := doc.RelationshipTypeSchemas
		if len(rels) == 0 {
			rels = doc.RelationshipTypes
		}
		for _, r := range rels {
			pairs, err := expandPairs(r)
			if err != nil {
				return nil, errors.New(names[i] + ": " + err.Error())
			}
			for _, pair := range pairs {
				for _, concrete := range expandAncestry(pair, desc) {
					expanded++
					if expanded > limit {
						return nil, errors.New("catalog relationships expand past the safe pair limit")
					}
					key := relationshipKey(concrete)
					if seenRel[key] {
						continue
					}
					seenRel[key] = true
					cat.Relationships = append(cat.Relationships, concrete)
				}
			}
		}
	}
	return cat, nil
}

// descendants maps every type name to itself plus all of its descendant type
// names. An endpoint absent from the catalog maps to nothing: callers keep it
// verbatim so the projection can report it as a problem.
func descendants(types []Type) map[string][]string {
	byName := make(map[string]Type, len(types))
	for _, t := range types {
		byName[t.Name] = t
	}
	desc := make(map[string][]string, len(types))
	for _, t := range types {
		seen := make(map[string]bool)
		cur := t.Name
		for depth := 0; cur != "" && depth < maxAncestorDepth; depth++ {
			if seen[cur] {
				break
			}
			seen[cur] = true
			desc[cur] = append(desc[cur], t.Name)
			parent, ok := byName[cur]
			if !ok {
				break
			}
			cur = parent.Parent
		}
	}
	return desc
}

// expandAncestry returns every concrete (source, target) pair implied by one
// declared pair. An endpoint the catalog does not define is preserved as-is so
// the projection still reports it.
func expandAncestry(pair Relationship, desc map[string][]string) []Relationship {
	sources := desc[pair.SourceType]
	if len(sources) == 0 {
		sources = []string{pair.SourceType}
	}
	targets := desc[pair.TargetType]
	if len(targets) == 0 {
		targets = []string{pair.TargetType}
	}
	out := make([]Relationship, 0, len(sources)*len(targets))
	for _, s := range sources {
		for _, t := range targets {
			p := pair
			p.SourceType = s
			p.TargetType = t
			p.SourceTypes = nil
			p.TargetTypes = nil
			out = append(out, p)
		}
	}
	return out
}

func decode(data []byte) (*fileDoc, error) {
	var raw any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var doc fileDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

// expandPairs flattens plural sourceTypes/targetTypes into singular pairs.
func expandPairs(r Relationship) ([]Relationship, error) {
	sources := r.SourceTypes
	if len(sources) == 0 && r.SourceType != "" {
		sources = []string{r.SourceType}
	}
	targets := r.TargetTypes
	if len(targets) == 0 && r.TargetType != "" {
		targets = []string{r.TargetType}
	}
	if len(sources) == 0 || len(targets) == 0 {
		return nil, nil
	}
	if int64(len(sources))*int64(len(targets)) > maxExpandedPairs {
		return nil, errors.New("relationship " + r.Name + " expands past the safe pair limit")
	}
	out := make([]Relationship, 0, len(sources)*len(targets))
	for _, s := range sources {
		for _, t := range targets {
			pair := r
			pair.SourceType = s
			pair.TargetType = t
			pair.SourceTypes = nil
			pair.TargetTypes = nil
			out = append(out, pair)
		}
	}
	return out, nil
}

func relationshipKey(r Relationship) string {
	return r.Name + "\x00" + r.SourceType + "\x00" + r.TargetType
}
