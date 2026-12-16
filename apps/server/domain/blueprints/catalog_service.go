package blueprints

import (
	"context"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// browsableCatalog returns the shipped catalog without the implicit reserved
// root. The raw catalog keeps Thing as the tree anchor so projections and
// installs can walk ancestor chains, but browse output treats Thing as implicit
// top-level: it is not a card, not a detail page, not a resolution match, and
// not listed as an ancestor. A direct child's public parent is blank.
func browsableCatalog(cat *catalog.Catalog) *catalog.Catalog {
	if cat == nil {
		return nil
	}
	filtered := make([]catalog.Type, 0, len(cat.Types))
	for _, t := range cat.Types {
		if catalog.IsRootTypeName(t.Name) {
			continue
		}
		t.Parent = browseParent(t.Parent)
		filtered = append(filtered, t)
	}
	out := *cat
	out.Types = filtered
	return &out
}

func browseParent(parent string) string {
	if catalog.IsRootTypeName(parent) {
		return ""
	}
	return parent
}

// browsableCatalogWithRawParents is browsableCatalog without blanking the
// root parent on direct children, so a caller filtering ?parent=Thing selects
// the implicit top-level types before the response blanks that parent.
func browsableCatalogWithRawParents(cat *catalog.Catalog) *catalog.Catalog {
	if cat == nil {
		return nil
	}
	filtered := make([]catalog.Type, 0, len(cat.Types))
	for _, t := range cat.Types {
		if catalog.IsRootTypeName(t.Name) {
			continue
		}
		filtered = append(filtered, t)
	}
	out := *cat
	out.Types = filtered
	return &out
}

// ResolveCatalogTypes runs lexical resolution against the built-in catalog.
func (s *Service) ResolveCatalogTypes(query string, limit int) ([]catalog.TypeMatch, error) {
	cat, err := catalog.Load()
	if err != nil {
		return nil, err
	}
	return catalog.ResolveTypes(browsableCatalog(cat), query, limit), nil
}

// ResolveCatalogSemantic runs embedding-based resolution using the project's
// embedding model. Returns catalog.ErrEmbeddingsUnavailable when unavailable.
func (s *Service) ResolveCatalogSemantic(ctx context.Context, query string, limit int) ([]catalog.TypeMatch, error) {
	cat, err := catalog.Load()
	if err != nil {
		return nil, err
	}
	return catalog.Semantic(ctx, browsableCatalog(cat), s.catalogEmbedder, query, limit)
}

// ResolveCatalogHybrid fuses lexical and semantic resolution, degrading to
// lexical when the embedder is unavailable or the call fails.
func (s *Service) ResolveCatalogHybrid(ctx context.Context, query string, limit int) ([]catalog.TypeMatch, error) {
	cat, err := catalog.Load()
	if err != nil {
		return nil, err
	}
	return catalog.Hybrid(ctx, browsableCatalog(cat), s.catalogEmbedder, query, limit)
}

// ListBuiltinRelationshipTypes returns the built-in catalog's relationship
// vocabulary (unique by name) as manifest definitions, so discovery's
// relationship phase can prefer a canonical edge name (works_for, located_at, …)
// over an invented synonym. Endpoints are carried as a hint, not a constraint.
func ListBuiltinRelationshipTypes() ([]RelationshipTypeDef, error) {
	cat, err := catalog.Load()
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(cat.Relationships))
	out := make([]RelationshipTypeDef, 0, len(cat.Relationships))
	for _, r := range cat.Relationships {
		if r.Name == "" || seen[r.Name] {
			continue
		}
		seen[r.Name] = true
		out = append(out, RelationshipTypeDef{
			Name:        r.Name,
			Label:       r.Label,
			Description: r.Description,
			SourceType:  r.SourceType,
			TargetType:  r.TargetType,
		})
	}
	return out, nil
}

// CatalogDetail loads the built-in catalog and returns one type's detail.
func (s *Service) CatalogDetail(name string) (*catalog.TypeDetail, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	cat, err := catalog.Load()
	if err != nil {
		return nil, err
	}
	detail, ok := catalog.Detail(cat, name)
	if !ok || catalog.IsRootTypeName(detail.Type.Name) {
		return nil, nil
	}
	// Browse presentation omits the implicit root from the hierarchy: a direct
	// child reads as top-level and no ancestor chain ends at Thing.
	detail.Type.Parent = browseParent(detail.Type.Parent)
	ancestors := make([]string, 0, len(detail.Ancestors))
	for _, ancestor := range detail.Ancestors {
		if catalog.IsRootTypeName(ancestor) {
			continue
		}
		ancestors = append(ancestors, ancestor)
	}
	detail.Ancestors = ancestors
	children := make([]string, 0, len(detail.Children))
	for _, child := range detail.Children {
		if catalog.IsRootTypeName(child) {
			continue
		}
		children = append(children, child)
	}
	detail.Children = children
	return detail, nil
}
