package catalog

import (
	"sort"
	"strings"
)

// Summary is the light list projection of a type for browsing: enough to draw a
// card (icon, color, category, aliases, parent) without the property payload.
type Summary struct {
	Name        string         `json:"name"`
	Label       string         `json:"label,omitempty"`
	Description string         `json:"description,omitempty"`
	Category    string         `json:"category,omitempty"`
	Parent      string         `json:"parent,omitempty"`
	Labels      []string       `json:"labels,omitempty"`
	UI          map[string]any `json:"ui,omitempty"`
}

// CategoryCount is one browse facet.
type CategoryCount struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// ListFilter narrows a browse listing. Zero values mean "no filter". A zero
// Limit means "the whole matching set": the catalogue is reference data rather
// than user content, so the browse surface must never silently drop its tail.
// An explicit Limit pages and is capped at maxListLimit.
type ListFilter struct {
	Query    string
	Category string
	Parent   string
	Limit    int
	Offset   int
}

// ListResult is one browse page: the filtered types plus the full category
// facets and the unpaginated match count.
type ListResult struct {
	Version    string          `json:"version"`
	Total      int             `json:"total"`
	Limit      int             `json:"limit"`
	Offset     int             `json:"offset"`
	Categories []CategoryCount `json:"categories"`
	Types      []Summary       `json:"types"`
}

// maxListLimit caps an explicit page size. The default is not a page at all: an
// omitted Limit returns every match, so the cap cannot truncate a browse page
// that never asked to be paged.
const maxListLimit = 1000

// List filters the catalog for browsing. Category facets are computed over the
// whole catalog so the UI can offer every category even while a filter is
// active; Types is the filtered set in catalog order, whole when Limit is zero
// and paged when the caller asks for a page.
func List(cat *Catalog, f ListFilter) ListResult {
	var res ListResult
	if cat == nil {
		return res
	}
	res.Version = cat.Version
	if f.Offset < 0 {
		f.Offset = 0
	}
	res.Offset = f.Offset

	counts := make(map[string]int)
	for _, t := range cat.Types {
		if t.Category != "" {
			counts[t.Category]++
		}
	}
	res.Categories = make([]CategoryCount, 0, len(counts))
	for k, n := range counts {
		res.Categories = append(res.Categories, CategoryCount{Key: k, Count: n})
	}
	sort.Slice(res.Categories, func(i, j int) bool { return res.Categories[i].Key < res.Categories[j].Key })

	q := strings.ToLower(strings.TrimSpace(f.Query))
	category := strings.TrimSpace(f.Category)
	parent := strings.TrimSpace(f.Parent)

	var matched []Summary
	for _, t := range cat.Types {
		if category != "" && t.Category != category {
			continue
		}
		if parent != "" && t.Parent != parent {
			continue
		}
		if q != "" && !typeMatchesQuery(t, q) {
			continue
		}
		matched = append(matched, summarize(t))
	}
	res.Total = len(matched)

	limit := f.Limit
	if limit <= 0 {
		limit = len(matched)
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	res.Limit = limit

	if f.Offset >= len(matched) {
		return res
	}
	end := f.Offset + limit
	if end > len(matched) {
		end = len(matched)
	}
	res.Types = matched[f.Offset:end]
	return res
}

func summarize(t Type) Summary {
	return Summary{
		Name:        t.Name,
		Label:       t.Label,
		Description: t.Description,
		Category:    t.Category,
		Parent:      t.Parent,
		Labels:      t.Labels,
		UI:          t.UI,
	}
}

func typeMatchesQuery(t Type, q string) bool {
	if strings.Contains(strings.ToLower(t.Name), q) ||
		strings.Contains(strings.ToLower(t.Label), q) ||
		strings.Contains(strings.ToLower(t.Description), q) ||
		strings.Contains(strings.ToLower(t.Category), q) ||
		strings.Contains(strings.ToLower(t.Parent), q) {
		return true
	}
	for _, l := range t.Labels {
		if strings.Contains(strings.ToLower(l), q) {
			return true
		}
	}
	return false
}
