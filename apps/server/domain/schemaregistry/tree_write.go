package schemaregistry

// Write-time enforcement of the object-type tree (design D7, plan task 3.2).
//
// A registry create or update is the first request path that can write
// parent_type, so it is the first place the tree has to be proved rather than
// merely repaired. There are three moving parts and they are deliberately not in
// the handler:
//
//   - the request edge normalises the parent value (omitted / whitespace-only
//     means "no parent named"; a case variant of the reserved root is the root),
//     because those are the shapes a client actually sends and two of them are
//     the ones issue #1268 was filed about;
//   - schemas.ValidateTypeTree proves the six invariants over the tree the write
//     would leave behind and returns the write set normalised to the spelling the
//     registry holds, which is what gets persisted — persisting the request's
//     spelling would store an edge the exact-spelling resolver walks past;
//   - the declared parent's catalogue chain is projected through the same
//     resolveAncestor the reconciliation uses (design D5), so a child of an
//     uninstalled catalogue type is resolvable by construction and the caller is
//     told which ancestors were added.
//
// All three run inside the write's transaction, under the same per-project
// advisory lock the reconciliation takes. The lock is what keeps two concurrent
// creates from each validating against a tree that does not yet contain the
// other, which would let them commit a cycle that only the next startup refuses.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// NewShippedCatalogue builds the catalogue view the registry needs from the
// embedded vocabulary. It is provided to the repository once (it reads the
// embedded data set, so loading it per request would be wasteful) and it is the
// same value the ancestry reconciliation and the collision repair use, so the
// three cannot disagree about a spelling or a definition.
func NewShippedCatalogue() (Catalogue, error) {
	catalogue, err := catalog.Load()
	if err != nil {
		return Catalogue{}, fmt.Errorf("load the shipped catalogue: %w", err)
	}
	return CatalogueFrom(catalogue), nil
}

// typeNodes renders the catalogue as the tree validator sees it. It goes through
// schemas.CatalogueView so the nodes, the definitions and the ancestor chain the
// install path plans are rendered by one implementation (D10).
func (c Catalogue) typeNodes() []schemas.TypeNode {
	return c.view().TypeNodes()
}

// view adapts the repair's Catalogue to the shared tree helpers.
func (c Catalogue) view() schemas.CatalogueView {
	return schemas.NewCatalogueViewFrom(c.Spelling, c.Parents, c.Definitions)
}

// decodeTypeDefinition extracts the two parts of a registry-shaped JSON schema
// the tree resolver reads: the type's own property declarations and its required
// list. Anything else in the object is irrelevant to the tree.
func decodeTypeDefinition(raw json.RawMessage) (map[string]json.RawMessage, []string) {
	if len(raw) == 0 {
		return nil, nil
	}
	var def struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(raw, &def); err != nil {
		// A stored definition the tree cannot read is not a tree question; the
		// validator treats the type as declaring no properties, and the read path
		// reports the definition separately.
		return nil, nil
	}
	return def.Properties, def.Required
}

// trimmedParent normalises the parent a request names, at the request edge.
//
// It returns the trimmed declaration and whether the request named a parent at
// all. "Named" is not "non-empty": a create with an omitted parent, or with a
// whitespace-only one, is parented to the reserved root, while an update with
// either preserves the stored edge. Distinguishing the two is the whole reason
// the DTO field is a pointer (design D7), and treating whitespace as omitted is
// what keeps issue #1268's second value shape — a parent of "   " — from being
// reachable through this path.
func trimmedParent(parent *string) (declared string, named bool) {
	if parent == nil {
		return "", false
	}
	trimmed := strings.TrimSpace(*parent)
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

// writeTree is the project's live registry as the write validator needs it: the
// nodes ValidateTypeTree checks, and the folded-name -> live-spelling map that
// resolveAncestor walks (and extends as it projects ancestors).
type writeTree struct {
	nodes []schemas.TypeNode
	live  map[string]string
}

// loadWriteTree reads the project's live rows inside the write transaction, so
// the tree the validator sees is the tree the write is about to replace. The read
// is schemas.LoadTypeTreeState — the same one the pack install runs (D10), so both
// write paths agree on what a stored parent is.
func (r *Repository) loadWriteTree(ctx context.Context, q bun.IDB, projectID string) (*writeTree, error) {
	state, err := schemas.LoadTypeTreeState(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	return &writeTree{nodes: state.Nodes, live: state.Live}, nil
}

// stored returns the live node whose stored spelling is exactly name. Updates
// address a type by its stored spelling, so this is an exact match, not a folded
// one: a request for "person" does not update a row spelled "Person".
func (wt *writeTree) stored(name string) (schemas.TypeNode, bool) {
	for _, node := range wt.nodes {
		if node.Name == name {
			return node, true
		}
	}
	return schemas.TypeNode{}, false
}

// loadProjectedTypeNames returns the project's live rows that exist only as a
// structural projection, keyed by folded name. The batch writer asks this before
// refusing a name: a projected row carries no authored definition, so a write
// that names it adopts the row instead of colliding with it.
func loadProjectedTypeNames(ctx context.Context, q bun.IDB, projectID string) (map[string]bool, error) {
	var rows []struct {
		TypeName string `bun:"type_name"`
	}
	if err := q.NewRaw(`
		SELECT type_name
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND projected AND superseded_at IS NULL
	`, projectID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read the project's projected object types: %w", err)
	}
	projected := make(map[string]bool, len(rows))
	for _, row := range rows {
		projected[strings.ToLower(row.TypeName)] = true
	}
	return projected, nil
}

// PreparedTypeBatch is the outcome of PrepareTypeBatch: the rows to persist, the
// catalogue ancestors the batch projected, and the requested spellings whose live
// row is a structural projection the caller replaces.
type PreparedTypeBatch struct {
	// Writes are the batch's types, in the caller's order, with every parent
	// normalised to the spelling the registry holds.
	Writes []schemas.TypeNode
	// Projected are the catalogue ancestors materialised for the writes'
	// parents.
	Projected []string
	// Adopted are the requested spellings whose live row is a structural
	// projection. The caller updates each row with the write's definition and
	// clears the projected marker instead of inserting a duplicate.
	Adopted []string
}

// PrepareTypeBatch validates a set of object types a caller is about to insert
// as one batch, and returns the nodes to persist with their parents normalised.
// The catalogue chain above every parent is projected through the same
// resolveAncestor the reconciliation and CreateType use (design D5), so a batch
// that names a catalogue parent leaves the project with the hierarchy the
// caller declared, not a dangling edge repaired at the next startup.
//
// It is the batch counterpart of CreateType's first half. The create-schema MCP
// tool installs a whole pack's registry rows itself, outside the repository, and
// used to insert them with no parent_type at all (#1301): the declared hierarchy
// was dropped, and nothing validated the write. Running the same validator over
// the same live tree, in the caller's transaction and under the same per-project
// advisory lock, closes that bypass.
//
// The returned writes are in the order the caller passed, with one entry per
// name: ValidateTypeTree collapses a name written twice under the same parent
// (D10). A write that names no parent is parented to the reserved root, as a
// registry create is (D7). A name the project already holds live is refused here
// rather than left to the unique index, so the caller gets a validation error
// instead of a 500 and the batch writes nothing.
//
// The one held name the batch does not refuse is a structural projection: a row
// that exists only to make a descendant's ancestor chain resolvable
// (project_object_schema_registry.projected). Such a row carries no authored
// definition to preserve, so the batch adopts it — the requested definition
// replaces the catalogue copy, the projected marker is cleared by the caller, and
// the edge the row already stores is kept (D14: only a registry write re-parents
// a type). The adopted spellings are returned separately so the caller updates
// those rows instead of inserting duplicates; a non-projected live name is still
// refused.
//
// q must be a transaction: the advisory lock is transaction-scoped and the reads
// must see the tree the inserts are about to change. The caller owns that
// transaction and the insert (or adoption update) of the returned rows.
func (r *Repository) PrepareTypeBatch(ctx context.Context, q bun.IDB, projectID string, writes []schemas.TypeNode) (*PreparedTypeBatch, error) {
	if len(writes) == 0 {
		return &PreparedTypeBatch{}, nil
	}

	// Validate the spellings and apply the create default before reading the
	// tree, so a request that cannot be stored at all does no work under the
	// lock. A create that names no parent is a child of the reserved root
	// (D7); the root is the one type that may have none.
	writes = append([]schemas.TypeNode(nil), writes...)
	for i := range writes {
		if writes[i].Name == "" {
			return nil, apperror.NewValidation("a type write has an empty name")
		}
		// Validated before any trimming: a padded name is a different name to the
		// registry's folded uniqueness, and the caller's stored definition is
		// keyed by the spelling it passed, so silently trimming it here would
		// write a row under a key the caller's own pack does not carry. The
		// create-time rule also refuses the reserved root (#1555): this is a
		// create path, and the pack-definition guard that normally covers it is a
		// caller's, not this function's — a direct caller must not write a root
		// row either.
		if err := schemas.ValidateCreateTypeName(writes[i].Name); err != nil {
			return nil, apperror.NewBadRequest(err.Error())
		}
		if strings.TrimSpace(writes[i].Parent) == "" && writes[i].Name != schemas.RootTypeName {
			writes[i].Parent = schemas.RootTypeName
		}
	}

	if err := takeTreeLock(ctx, q, projectID); err != nil {
		return nil, err
	}
	wt, err := r.loadWriteTree(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	projected, err := loadProjectedTypeNames(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	var adopted []string
	for i := range writes {
		folded := strings.ToLower(writes[i].Name)
		spelling, exists := wt.live[folded]
		if !exists {
			continue
		}
		if !projected[folded] {
			return nil, apperror.NewValidationf("type %q is already registered in this project", writes[i].Name)
		}
		// Adoption keeps the edge the projection stored (D14): the caller named
		// the type, not a new parent for it, so the tree does not move. A
		// projected row the reconciliation has not given an edge keeps the
		// create default applied above.
		if stored, ok := wt.stored(spelling); ok {
			if storedParent := strings.TrimSpace(stored.Parent); storedParent != "" {
				writes[i].Parent = storedParent
			}
		}
		adopted = append(adopted, writes[i].Name)
	}

	// Validate and project through the one implementation every write path shares
	// (schemas.PlanTypeTree, design D10). The plan's writes are already normalised
	// — each parent resolved to the spelling the registry holds — and its ancestors
	// are the catalogue rows this batch needs; the batch's own names are held, so a
	// type it declares is never projected as its own ancestor.
	plan, err := schemas.PlanTypeTree(wt.nodes, r.catalogueNodes, writes)
	if err != nil {
		return nil, err
	}
	if err := schemas.WriteProjectedAncestors(ctx, q, projectID, r.catalogue.view(), plan.Ancestors); err != nil {
		return nil, err
	}
	return &PreparedTypeBatch{
		Writes:    plan.Writes,
		Projected: plan.ProjectedNames(),
		Adopted:   adopted,
	}, nil
}
