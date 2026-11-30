package schemas

// The shipped catalogue and the project's live rows, as every tree write path
// reads them.
//
// There are two write paths that can introduce a type: a registry create/update
// (domain/schemaregistry) and a pack install (this package, reached by the catalog
// install, the blueprint apply, the manifest import and the generic assign
// endpoint). Design D10 makes the registry the tree authority and this file is the
// one place both paths turn "the catalogue" and "the project's live rows" into the
// inputs ValidateTypeTree and the projection take, so a second loader with
// slightly different rules cannot disagree with the first about what a parent
// means.
//
// Three pieces are shared:
//
//   - CatalogueView: the shipped vocabulary rendered once (folded -> spelling,
//     each spelling's parent, its registry-shaped definition, and its TypeNode
//     form). domain/schemaregistry.CatalogueFrom builds its own Catalogue from
//     this, so the definition it stores and the definition this package writes
//     for a projected ancestor are byte-identical.
//   - LoadTypeTreeState: the project's live rows as tree nodes plus the folded ->
//     stored-spelling map an edge must be normalised against.
//   - The projection rule (design D5): resolveParentChain, which PlanTypeTree
//     (type_tree_plan.go) calls for a write set, and WriteProjectedAncestors,
//     which writes the catalogue rows it names. Neither path walks the catalogue
//     itself.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// CatalogueView is the shipped catalogue as the tree code reads it.
type CatalogueView struct {
	// Spelling maps lower(type name) to the catalogue's spelling.
	Spelling map[string]string
	// Parents maps a catalogue spelling to its declared parent ("" for the
	// reserved root, and for a run whose catalogue has no parent).
	Parents map[string]string
	// Definitions maps a catalogue spelling to its registry-shaped definition
	// ({"type":"object","properties":...,"required":...}), which is what a
	// projected ancestor row stores.
	Definitions map[string]json.RawMessage
}

// NewCatalogueView renders the shipped catalogue. It is the only place the
// registry-shaped definition is built, so the definition a projected row stores is
// the same one the collision repair merges and the read path decodes.
func NewCatalogueView(cat *catalog.Catalog) CatalogueView {
	view := CatalogueView{
		Spelling:    make(map[string]string, len(cat.Types)),
		Parents:     make(map[string]string, len(cat.Types)),
		Definitions: make(map[string]json.RawMessage, len(cat.Types)),
	}
	for _, t := range cat.Types {
		view.Spelling[strings.ToLower(t.Name)] = t.Name
		view.Parents[t.Name] = t.Parent
		def, err := json.Marshal(map[string]any{
			"type":        "object",
			"description": t.Description,
			"properties":  t.Properties,
			"required":    t.Required,
		})
		if err != nil {
			// The catalogue is embedded and validated at load; an encode failure
			// here is impossible for its map[string]any payloads, and dropping one
			// definition would be worse than the zero value.
			continue
		}
		view.Definitions[t.Name] = def
	}
	return view
}

// NewCatalogueViewFrom wraps a catalogue already split into the three maps the
// tree code reads. The registry's schemaregistry.Catalogue is built that way, so
// this is what lets it use the same node rendering, ancestor planning and row
// writer as the install path instead of a second copy (D10).
//
// The maps are used as given: the caller owns them, and this returns a view over
// them rather than a copy.
func NewCatalogueViewFrom(spelling, parents map[string]string, definitions map[string]json.RawMessage) CatalogueView {
	return CatalogueView{Spelling: spelling, Parents: parents, Definitions: definitions}
}

// TypeNodes renders the view as the tree validator's input, in a deterministic
// order so a refusal names the same types on every run.
func (v CatalogueView) TypeNodes() []TypeNode {
	spellings := make([]string, 0, len(v.Spelling))
	for _, spelling := range v.Spelling {
		spellings = append(spellings, spelling)
	}
	sort.Strings(spellings)

	nodes := make([]TypeNode, 0, len(spellings))
	for _, spelling := range spellings {
		node := TypeNodeFromDefinition(spelling, v.Definitions[spelling])
		// The catalogue's own parent map is authoritative for its nodes: the
		// registry-shaped definition deliberately carries no parent key, because the
		// column is the tree the read path walks (see LoadTypeTreeState).
		node.Parent = v.Parents[spelling]
		nodes = append(nodes, node)
	}
	return nodes
}

// Definition returns the registry-shaped definition of a catalogue spelling.
func (v CatalogueView) Definition(spelling string) (json.RawMessage, bool) {
	def, ok := v.Definitions[spelling]
	if !ok || len(def) == 0 {
		return nil, false
	}
	return def, true
}

// ProjectedAncestor is one catalogue type a write must materialise so a
// descendant's parent edge resolves (design D5).
type ProjectedAncestor struct {
	// Name is the catalogue spelling the row is written under.
	Name string
	// Parent is the row's parent: the ancestor's resolved catalogue parent, or the
	// reserved root when the catalogue declares none. The row stores it, so the
	// projected chain is itself a tree.
	Parent string
}

// TypeNodeFromDefinition builds the tree node for one type from the
// registry-shaped definition stored in a pack or in the registry's json_schema
// column: its own property declarations, its required list and the parent it
// declares.
//
// A definition the tree cannot read is not a tree question: the type is treated as
// declaring no parent and no properties, and the read path reports the definition
// separately.
func TypeNodeFromDefinition(name string, raw json.RawMessage) TypeNode {
	node := TypeNode{Name: name}
	if len(raw) == 0 {
		return node
	}
	var def struct {
		Parent     string                     `json:"parent"`
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(raw, &def); err != nil {
		return node
	}
	node.Parent = strings.TrimSpace(def.Parent)
	node.Properties = def.Properties
	node.Required = def.Required
	return node
}

// TypeTreeState is a project's live registry as the tree code reads it.
type TypeTreeState struct {
	// Nodes are the live rows: names and parents as stored, properties as
	// declared.
	Nodes []TypeNode
	// Live maps a folded type name to the spelling the registry holds for it.
	Live map[string]string
	// parents maps a folded type name to the parent stored on its row, trimmed.
	parents map[string]string
	// projected marks the live rows that exist only so a descendant's ancestor
	// chain resolves (design D5). A projected row is not a declaration, so an
	// explicit write of that name takes the row over instead of treating it as
	// one (task 4.8).
	projected map[string]bool
}

// ParentOf returns the parent stored on the live row for name, and whether the
// project holds the name at all. It folds case, because the registry does: a pack
// declaring "Person" must see the row a project holds as "person".
func (s TypeTreeState) ParentOf(name string) (parent string, live bool) {
	spelling, ok := s.Live[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return "", false
	}
	return s.parents[strings.ToLower(spelling)], true
}

// IsProjected reports whether the live row for name is a projection rather than a
// declaration, folding case the way Live does. A name the project does not hold is
// not projected: the caller's "not held" branch already covers it.
func (s TypeTreeState) IsProjected(name string) bool {
	return s.projected[strings.ToLower(strings.TrimSpace(name))]
}

// LoadTypeTreeState reads the project's live rows inside the caller's
// transaction, so the tree the validator sees is the tree a write is about to
// replace. Retired rows are excluded: they are not live types (D-rules on
// supersede).
func LoadTypeTreeState(ctx context.Context, q bun.IDB, projectID string) (TypeTreeState, error) {
	var rows []struct {
		TypeName   string          `bun:"type_name"`
		Folded     string          `bun:"folded"`
		ParentType *string         `bun:"parent_type"`
		JSONSchema json.RawMessage `bun:"json_schema"`
		Projected  bool            `bun:"projected"`
	}
	if err := q.NewRaw(`
		SELECT type_name, lower(type_name) AS folded, parent_type, json_schema, projected
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
		ORDER BY created_at, id
	`, projectID).Scan(ctx, &rows); err != nil {
		return TypeTreeState{}, fmt.Errorf("read live object-type rows: %w", err)
	}

	state := TypeTreeState{
		Nodes:     make([]TypeNode, 0, len(rows)),
		Live:      make(map[string]string, len(rows)),
		parents:   make(map[string]string, len(rows)),
		projected: make(map[string]bool, len(rows)),
	}
	for _, row := range rows {
		node := TypeNodeFromDefinition(row.TypeName, row.JSONSchema)
		// The column is the authority, not a "parent" key a pack's definition may
		// also carry: the resolver walks the column, and a validator reading the
		// definition would prove a tree the read path does not see. A definition
		// key left over from an install is ignored for the same reason.
		node.Parent = ""
		if row.ParentType != nil {
			node.Parent = strings.TrimSpace(*row.ParentType)
		}
		state.Nodes = append(state.Nodes, node)
		state.Live[row.Folded] = row.TypeName
		state.parents[row.Folded] = node.Parent
		state.projected[row.Folded] = row.Projected
	}
	return state, nil
}

// loadTypeTreeShape reads the project's live rows as names and parents only.
// It backs scope expansion, which needs the shape of the tree and never a type's
// json_schema: LoadTypeTreeState parses every live type's definition to build
// properties, which is wasted work once per agent run. The read is the same
// live-row predicate (superseded rows excluded, same order) so the two views
// cannot disagree about which types exist.
func loadTypeTreeShape(ctx context.Context, q bun.IDB, projectID string) (TypeTreeState, error) {
	var rows []struct {
		TypeName   string  `bun:"type_name"`
		Folded     string  `bun:"folded"`
		ParentType *string `bun:"parent_type"`
		Projected  bool    `bun:"projected"`
	}
	if err := q.NewRaw(`
		SELECT type_name, lower(type_name) AS folded, parent_type, projected
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
		ORDER BY created_at, id
	`, projectID).Scan(ctx, &rows); err != nil {
		return TypeTreeState{}, fmt.Errorf("read live object-type rows: %w", err)
	}

	state := TypeTreeState{
		Nodes:     make([]TypeNode, 0, len(rows)),
		Live:      make(map[string]string, len(rows)),
		parents:   make(map[string]string, len(rows)),
		projected: make(map[string]bool, len(rows)),
	}
	for _, row := range rows {
		node := TypeNode{Name: row.TypeName}
		if row.ParentType != nil {
			node.Parent = strings.TrimSpace(*row.ParentType)
		}
		state.Nodes = append(state.Nodes, node)
		state.Live[row.Folded] = row.TypeName
		state.parents[row.Folded] = node.Parent
		state.projected[row.Folded] = row.Projected
	}
	return state, nil
}
