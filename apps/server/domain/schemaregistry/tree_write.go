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

// typeNodes renders the catalogue as the tree validator sees it. A definition is
// the registry-shaped object CatalogueFrom builds, so the same decode the live
// rows use applies.
func (c Catalogue) typeNodes() []schemas.TypeNode {
	nodes := make([]schemas.TypeNode, 0, len(c.Spelling))
	for _, spelling := range c.Spelling {
		properties, required := decodeTypeDefinition(c.Definitions[spelling])
		nodes = append(nodes, schemas.TypeNode{
			Name:       spelling,
			Parent:     c.Parents[spelling],
			Properties: properties,
			Required:   required,
		})
	}
	return nodes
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
// the tree the validator sees is the tree the write is about to replace.
func (r *Repository) loadWriteTree(ctx context.Context, q bun.IDB, projectID string) (*writeTree, error) {
	rows, err := loadLiveTreeRows(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	wt := &writeTree{
		nodes: make([]schemas.TypeNode, 0, len(rows)),
		live:  make(map[string]string, len(rows)),
	}
	for _, row := range rows {
		properties, required := decodeTypeDefinition(row.JSONSchema)
		wt.nodes = append(wt.nodes, schemas.TypeNode{
			Name:       row.TypeName,
			Parent:     row.parent(),
			Properties: properties,
			Required:   required,
		})
		wt.live[row.Folded] = row.TypeName
	}
	return wt, nil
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

// validateWrite runs the shared tree validator over the proposed write set and
// returns the normalised set to persist. Its error is an apperror validation
// error naming the offending types, which the handler surfaces as a 400.
func (r *Repository) validateWrite(wt *writeTree, writes ...schemas.TypeNode) ([]schemas.TypeNode, error) {
	return schemas.ValidateTypeTree(wt.nodes, r.catalogueNodes, writes)
}

// projectParent projects the catalogue chain above parent and returns the
// spelling to store plus the ancestors that were added, in the order the chain
// was walked (deepest ancestor first). An empty parent (the reserved root has
// none) projects nothing. A parent the project already holds resolves to its live
// spelling without a write.
func (r *Repository) projectParent(
	ctx context.Context,
	tx bun.Tx,
	projectID, parent string,
	live map[string]string,
) (string, []string, error) {
	if strings.TrimSpace(parent) == "" {
		return "", nil, nil
	}
	result := &TreeReconcileResult{}
	resolved, err := r.tree.resolveAncestor(ctx, tx, projectID, parent, live, 0, result)
	if err != nil {
		return "", nil, err
	}
	if resolved == "" {
		// ValidateTypeTree accepted the parent because it resolves in the live
		// tree or the catalogue; reaching here would mean it vanished between the
		// two reads, which the transaction's advisory lock prevents.
		return "", nil, fmt.Errorf("parent %q resolves to no live or catalogue type", parent)
	}
	return resolved, result.Projected, nil
}
