package main

import (
	"sort"
	"strings"
)

// Rendering an object page from its type's declared view.
//
// The resolver turns an object, its edges and the schema into the page's
// relationship groups: which edges belong to each declared section, in what
// order, how many rows, and which four facts a depth-1 preview of each
// neighbour shows. It is pure — every input is already fetched — so the same
// function backs the web page today and the JSON card (and any future surface)
// without a second rendering path.
//
// Two rules keep it honest against real data:
//
//   - Edges are matched on either endpoint, because most of them point AT the
//     object (a property is "concerned" by its documents, "served" by its
//     utilities). A renderer that only walked outgoing edges would show one row
//     where a real object has sixteen.
//   - Every group is bounded. A view is authored data, and a project with a
//     187-edge hub must not render a 187-row page just because an author wrote
//     no limit.

// viewFactMaxRunes bounds one preview fact, so a long `notes` value cannot
// turn a one-line preview into a paragraph.
const viewFactMaxRunes = 60

// viewMaxFactsPerRow is the preview depth-1 budget: a row shows at most four
// facts and never previews its neighbour's neighbours.
const viewMaxFactsPerRow = 4

// viewExpandLimit bounds a section the reader expanded. The collapsed page shows
// only the rows a section declares (default 8), which is honest but a dead end on
// a real hub — the measured worst case is 187 edges on one object. "Show all"
// therefore renders up to this many rows in place, and a section larger than
// this offers a filtered browse link instead of an unbounded page.
const viewExpandLimit = 200

// viewMoreTitle is the heading of the trailing group that collects relationship
// types no declared section claims. It is a constant so the expansion route can
// address it by index without re-deriving a title string.
const viewMoreTitle = "More connections"

// objectViewFact is one label/value pair of a preview. URL is the href when the
// value is an absolute http(s) link, so a declared `url` fact renders as a
// clickable anchor (with a link icon) instead of inert text (#2043); it stays
// empty for every other value.
type objectViewFact struct {
	Label string
	Value string
	URL   string
}

// objectViewItem is one neighbour of the object inside a section, with the
// preview facts the row renders.
type objectViewItem struct {
	// RelID and RelType identify the edge, so a client can deep-link or act on
	// it without re-deriving which edge a row came from.
	RelID   string
	RelType string
	// Neighbour is the object on the other end of the edge. Resolved reports
	// whether it was fetched: an unresolved neighbour renders as a plain
	// reference rather than a link to a page that may not exist.
	Neighbour GraphObject
	Resolved  bool
	// Facts is the depth-1 preview: at most four short label/value pairs.
	Facts []objectViewFact
	// incoming records which endpoint of the edge the object is, so a declared
	// section can filter on direction.
	incoming bool
}

// direction is the row's edge direction relative to the object: "in" when the
// edge points at it, "out" when it leaves.
func (r objectViewItem) direction() string {
	if r.incoming {
		return "in"
	}
	return "out"
}

// objectViewSection is one rendered group. Total is the row count before
// truncation, so the page can say how many it is not showing. Expanded is set on
// the card the reader opened: it renders the expanded budget and offers a way
// back instead of "show all".
type objectViewSection struct {
	Title string
	Rows  []objectViewItem
	Total int
	// Limit is the collapsed row budget the section declared (at least the
	// default). An expanded card keeps it so it can offer the way back: the
	// reader must be able to return to the page they left, not to some default
	// that may be larger than this section ever showed.
	Limit int
	// ShowDirection marks a group whose rows mix directions (a `dir: both`
	// section), so each row carries the arrow the flat list used to give it.
	ShowDirection bool
	Expanded      bool
}

// objectViewGroup is one group with every matching row, before truncation. The
// collapsed page and the expanded card are the same grouping truncated to
// different budgets, so both are built here once and cannot disagree.
type objectViewGroup struct {
	Title         string
	Rows          []objectViewItem
	Limit         int
	ShowDirection bool
}

// section truncates the group to limit rows. A limit of zero renders every row.
// The section keeps the declared budget, so an expanded card can still say how
// far it had to grow to show everything.
func (g objectViewGroup) section(limit int) objectViewSection {
	rows := g.Rows
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return objectViewSection{
		Title:         g.Title,
		Rows:          rows,
		Total:         len(g.Rows),
		Limit:         g.Limit,
		ShowDirection: g.ShowDirection,
	}
}

// resolveObjectViewSections builds the page's relationship groups from the
// type's declared view, each capped at the rows it declares. It returns nil when
// the type declares no view, when the object has no edges, or when no group has
// a row — the caller decides what an empty result means (a view that opted out
// of `more` is not the same as no view).
func resolveObjectViewSections(view *typeUIView, obj *GraphObject, edges []GraphRelationship, related []GraphObject, typeUIByType map[string]typeUI) []objectViewSection {
	groups := objectViewGroups(view, obj, edges, related, typeUIByType)
	if len(groups) == 0 {
		return nil
	}
	out := make([]objectViewSection, 0, len(groups))
	for _, group := range groups {
		out = append(out, group.section(group.Limit))
	}
	return out
}

// viewSectionAt re-resolves one rendered group — by its index in the page's own
// list — at the requested budget: the declared collapsed budget, or
// viewExpandLimit when expanded. The collapsed card and the expanded card are
// therefore the same group truncated differently, and one request resolves the
// section exactly once. It reports false when the index names no group, which the
// route renders as a 404 rather than an empty card: an id that no longer matches
// (the object lost its edges, the pack changed) must not look like "this section
// is empty".
func viewSectionAt(view *typeUIView, index int, obj *GraphObject, edges []GraphRelationship, related []GraphObject, typeUIByType map[string]typeUI, expanded bool) (objectViewSection, bool) {
	groups := objectViewGroups(view, obj, edges, related, typeUIByType)
	if index < 0 || index >= len(groups) {
		return objectViewSection{}, false
	}
	group := groups[index]
	if !expanded {
		return group.section(group.Limit), true
	}
	section := group.section(viewExpandLimit)
	section.Expanded = true
	return section, true
}

// expandedViewSection is viewSectionAt pinned to the expanded budget, kept so the
// resolver's own tests read as the expansion case they name.
func expandedViewSection(view *typeUIView, index int, obj *GraphObject, edges []GraphRelationship, related []GraphObject, typeUIByType map[string]typeUI) (objectViewSection, bool) {
	return viewSectionAt(view, index, obj, edges, related, typeUIByType, true)
}

// objectViewGroups collects every row of every rendered group, in reading order,
// before any truncation.
func objectViewGroups(view *typeUIView, obj *GraphObject, edges []GraphRelationship, related []GraphObject, typeUIByType map[string]typeUI) []objectViewGroup {
	if view == nil || obj == nil || len(edges) == 0 {
		return nil
	}

	// used records every edge a declared section rendered, so the trailing
	// "more" group only offers what no section claimed.
	used := make(map[string]bool, len(edges))
	groups := make([]objectViewGroup, 0, len(view.Sections)+1)

	for _, section := range view.Sections {
		rows := make([]objectViewItem, 0, len(edges))
		for _, edge := range edges {
			if !section.matches(edge.Type) {
				continue
			}
			row, ok := objectViewItemFor(edge, obj, related, typeUIByType)
			if !ok {
				continue
			}
			// A section declares the direction it reads, because an edge
			// pointing at the object and one leaving it mean different things.
			if dir := section.direction(); dir != "both" && dir != row.direction() {
				continue
			}
			used[edge.ID] = true
			rows = append(rows, row)
		}
		if len(rows) == 0 {
			// A declared section with no rows stays hidden: an empty "Utilities"
			// card is noise on a page that has nineteen other things to say.
			continue
		}
		groups = append(groups, objectViewGroup{
			Title:         section.Title,
			Rows:          sortViewRows(rows, 0),
			Limit:         section.rowLimit(),
			ShowDirection: section.direction() == "both",
		})
	}

	if view.More {
		rest := make([]objectViewItem, 0, len(edges))
		for _, edge := range edges {
			if used[edge.ID] {
				continue
			}
			row, ok := objectViewItemFor(edge, obj, related, typeUIByType)
			if !ok {
				continue
			}
			rest = append(rest, row)
		}
		if len(rest) > 0 {
			groups = append(groups, objectViewGroup{
				Title: viewMoreTitle,
				Rows:  sortViewRows(rest, 0),
				Limit: viewDefaultLimit,
				// The fallback group mixes whatever the author did not claim,
				// so its rows need the direction cue.
				ShowDirection: true,
			})
		}
	}

	return groups
}

// dominantNeighbourType returns the most common object type among a group's
// rows, ties broken alphabetically, or "" when there are none. It is what a
// "browse all" escape hatch filters the object browser by when a group is still
// too large after expanding.
func dominantNeighbourType(rows []objectViewItem) string {
	counts := make(map[string]int, len(rows))
	for _, row := range rows {
		if row.Neighbour.Type != "" {
			counts[row.Neighbour.Type]++
		}
	}
	best, bestCount := "", 0
	for typ, n := range counts {
		if n > bestCount || (n == bestCount && typ < best) {
			best, bestCount = typ, n
		}
	}
	return best
}

// objectViewItemFor resolves the far endpoint of one edge and its preview facts.
// It reports false when the edge does not actually touch obj, which is how a
// caller-supplied edge list that mentions another object is ignored rather than
// rendered as a self-reference.
func objectViewItemFor(edge GraphRelationship, obj *GraphObject, related []GraphObject, typeUIByType map[string]typeUI) (objectViewItem, bool) {
	neighbourID, incoming, ok := objectViewNeighbour(edge, obj)
	if !ok {
		return objectViewItem{}, false
	}
	neighbour, resolved := relationshipEndpointObject(obj, related, neighbourID)
	row := objectViewItem{
		RelID:     edge.ID,
		RelType:   edge.Type,
		Neighbour: neighbour,
		Resolved:  resolved,
		incoming:  incoming,
	}
	if resolved {
		row.Facts = objectViewFacts(neighbour, typeUIByType)
	}
	return row, true
}

// objectViewNeighbour returns the id on the far side of an edge and whether the
// edge points at obj. Relationships are stored against canonical ids, so a
// version row (any object re-written after creation) matches on CanonicalID.
func objectViewNeighbour(edge GraphRelationship, obj *GraphObject) (string, bool, bool) {
	switch {
	case edge.SrcID == obj.ID || (obj.CanonicalID != "" && edge.SrcID == obj.CanonicalID):
		if edge.DstID == "" {
			return "", false, false
		}
		return edge.DstID, false, true
	case edge.DstID == obj.ID || (obj.CanonicalID != "" && edge.DstID == obj.CanonicalID):
		if edge.SrcID == "" {
			return "", false, false
		}
		return edge.SrcID, true, true
	default:
		return "", false, false
	}
}

// sortViewRows orders rows by neighbour label so the same page renders the same
// way twice, then truncates to limit. An unresolved neighbour keeps its id as
// the sort key, which is stable.
func sortViewRows(rows []objectViewItem, limit int) []objectViewItem {
	sort.SliceStable(rows, func(i, j int) bool {
		li, lj := strings.ToLower(graphObjectLabel(rows[i].Neighbour)), strings.ToLower(graphObjectLabel(rows[j].Neighbour))
		if li != lj {
			return li < lj
		}
		return rows[i].Neighbour.ID < rows[j].Neighbour.ID
	})
	if limit > 0 && len(rows) > limit {
		return rows[:limit]
	}
	return rows
}

// objectViewFacts selects the depth-1 preview facts for a neighbour.
//
// A row is a pointer to another object, not a summary of it. It shows the
// neighbour's identity, the relationship type, and — for a type that declares a
// workflow — the lane the object sits in, which is what a reader scanning a hub
// needs to pick which one to open.
//
// It does not print the neighbour's properties. An earlier version filled the
// remaining slots with the first scalar properties in key order, which turned
// every row into a truncated spec sheet ("Next due 2026-12-20", "Status active")
// and made a page of connections unreadable: the values were cut mid-token,
// unlabelled by any schema a reader knows, and repeated whatever the object page
// already says in full. A type that genuinely wants chosen fields on a
// relationship row declares them as `ui.view.inline`; nothing is inferred.
func objectViewFacts(o GraphObject, typeUIByType map[string]typeUI) []objectViewFact {
	out := make([]objectViewFact, 0, viewMaxFactsPerRow)
	if view := typeUIOf(typeUIByType, o.Type).View; view != nil && len(view.Inline) > 0 {
		for _, name := range view.Inline {
			if len(out) == viewMaxFactsPerRow {
				break
			}
			value := objectViewFactValue(o.Properties[name])
			if value == "" {
				continue
			}
			fact := objectViewFact{Label: objectPreviewFieldLabel(name), Value: value}
			// The href is resolved from the untruncated value: the display
			// text is capped for the row's one-line rhythm, but the link must
			// still point at the whole URL.
			if href, ok := objectURLHref(objectPreviewValue(o.Properties[name])); ok {
				fact.URL = href
			}
			out = append(out, fact)
		}
		return out
	}

	if typeUIOf(typeUIByType, o.Type).HasWorkflow {
		// The workflow status is a fact about the object's work process, not
		// about its data, and only a type that declares a workflow has one. It
		// is labelled "Workflow" so a `status` property — ordinary schema data,
		// which this row no longer prints at all — is never mistaken for it.
		if status := strings.TrimSpace(o.Status); status != "" {
			out = append(out, objectViewFact{Label: "Workflow", Value: truncateRunes(boardStatusLabel(status), viewFactMaxRunes)})
		}
	}
	return out
}

// objectViewFactValue renders one property value for a preview row, truncated
// so a long string cannot break the row's one-line rhythm.
func objectViewFactValue(v any) string {
	return truncateRunes(strings.TrimSpace(objectPreviewValue(v)), viewFactMaxRunes)
}
