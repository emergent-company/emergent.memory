package graph

import (
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestBuildExtractionBacklogResponseAggregatesAndTruncates pins the contract a
// caller relies on to decide whether a project's graph is invisible (#496): the
// aggregate counts cover every branch even when the returned branch list is
// capped, and the stranded flag is exactly "there is extraction output but the
// main graph is empty".
func TestBuildExtractionBacklogResponseAggregatesAndTruncates(t *testing.T) {
	now := time.Now().UTC()
	label := "Invoice.pdf"
	branches := []*PendingExtractionBranch{
		{ID: uuid.New(), Name: "extraction/a/1", OriginLabel: &label, CreatedAt: now, ObjectCount: 10, RelationshipCount: 20},
		{ID: uuid.New(), Name: "extraction/b/2", CreatedAt: now, ObjectCount: 5, RelationshipCount: 7},
		{ID: uuid.New(), Name: "extraction/c/3", CreatedAt: now, ObjectCount: 1, RelationshipCount: 0},
	}

	got := buildExtractionBacklogResponse(branches, 0, 2)

	if got.BranchCount != 3 {
		t.Errorf("BranchCount = %d, want 3", got.BranchCount)
	}
	if got.ObjectCount != 16 {
		t.Errorf("ObjectCount = %d, want 16", got.ObjectCount)
	}
	if got.RelationshipCount != 27 {
		t.Errorf("RelationshipCount = %d, want 27", got.RelationshipCount)
	}
	if len(got.Branches) != 2 {
		t.Fatalf("len(Branches) = %d, want the page size 2", len(got.Branches))
	}
	if !got.BranchesTruncated {
		t.Error("BranchesTruncated = false, want true")
	}
	if got.Branches[0].OriginLabel == nil || *got.Branches[0].OriginLabel != label {
		t.Errorf("first branch label not preserved: %+v", got.Branches[0])
	}
	if !got.Stranded {
		t.Error("Stranded = false, want true when objects exist and the main graph is empty")
	}
}

// TestBuildExtractionBacklogResponseNotStrandedWhenMainHasObjects is the
// no-false-positive case: a backlog still exists but default reads are not
// empty, so the "your graph is invisible" alarm must not fire.
func TestBuildExtractionBacklogResponseNotStrandedWhenMainHasObjects(t *testing.T) {
	branches := []*PendingExtractionBranch{
		{ID: uuid.New(), Name: "extraction/a/1", ObjectCount: 3},
	}

	got := buildExtractionBacklogResponse(branches, 1, extractionBacklogBranchPageSize)

	if got.Stranded {
		t.Error("Stranded = true, want false when the main graph has an object")
	}
	if got.BranchesTruncated {
		t.Error("BranchesTruncated = true, want false when the list fits")
	}
}

// TestBuildExtractionBacklogResponseEmptyIsQuiet covers a project with no
// extraction backlog: empty branch list, zero counts, not stranded.
func TestBuildExtractionBacklogResponseEmptyIsQuiet(t *testing.T) {
	got := buildExtractionBacklogResponse(nil, 0, extractionBacklogBranchPageSize)

	if got.BranchCount != 0 || got.ObjectCount != 0 || got.RelationshipCount != 0 {
		t.Errorf("expected zero counts, got %+v", got)
	}
	if got.Stranded {
		t.Error("Stranded = true, want false for an empty project")
	}
	if got.Branches == nil || len(got.Branches) != 0 {
		t.Errorf("Branches = %v, want an empty non-nil slice", got.Branches)
	}
}

// TestBuildExtractionBacklogResponsePageCursor pins the paging contract that lets
// a caller reach a backlog larger than one page (#1844): aggregate counts cover
// every branch, next_cursor continues from the oldest-first order, the final
// page has no cursor, and an offset past the end yields an empty page.
func TestBuildExtractionBacklogResponsePageCursor(t *testing.T) {
	now := time.Now().UTC()
	branches := make([]*PendingExtractionBranch, 0, 5)
	ids := make([]uuid.UUID, 0, 5)
	for i := 0; i < 5; i++ {
		id := uuid.New()
		ids = append(ids, id)
		branches = append(branches, &PendingExtractionBranch{
			ID:          id,
			Name:        "extraction/doc/" + strconv.Itoa(i),
			CreatedAt:   now.Add(time.Duration(i) * time.Second),
			ObjectCount: 1,
		})
	}

	first := buildExtractionBacklogResponsePage(branches, 1, 2, 0)
	if first.BranchCount != 5 || first.ObjectCount != 5 {
		t.Fatalf("aggregate counts must cover every branch, got count=%d objects=%d", first.BranchCount, first.ObjectCount)
	}
	if len(first.Branches) != 2 || first.Branches[0].ID != ids[0] || first.Branches[1].ID != ids[1] {
		t.Fatalf("first page = %v, want branches 0 and 1", branchIDs(first.Branches))
	}
	if !first.BranchesTruncated {
		t.Error("BranchesTruncated = false, want true when more branches remain")
	}
	if first.NextCursor != "2" {
		t.Errorf("NextCursor = %q, want %q", first.NextCursor, "2")
	}

	second := buildExtractionBacklogResponsePage(branches, 1, 2, 2)
	if len(second.Branches) != 2 || second.Branches[0].ID != ids[2] || second.Branches[1].ID != ids[3] {
		t.Fatalf("second page = %v, want branches 2 and 3", branchIDs(second.Branches))
	}
	if second.NextCursor != "4" {
		t.Errorf("second NextCursor = %q, want %q", second.NextCursor, "4")
	}

	last := buildExtractionBacklogResponsePage(branches, 1, 2, 4)
	if len(last.Branches) != 1 || last.Branches[0].ID != ids[4] {
		t.Fatalf("last page = %v, want branch 4", branchIDs(last.Branches))
	}
	if last.BranchesTruncated || last.NextCursor != "" {
		t.Errorf("last page must be complete: truncated=%v cursor=%q", last.BranchesTruncated, last.NextCursor)
	}

	past := buildExtractionBacklogResponsePage(branches, 1, 2, 9)
	if len(past.Branches) != 0 || past.NextCursor != "" {
		t.Errorf("offset past the end must be an empty page, got %v cursor=%q", branchIDs(past.Branches), past.NextCursor)
	}
}

func branchIDs(branches []*ExtractionBacklogBranch) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(branches))
	for _, b := range branches {
		out = append(out, b.ID)
	}
	return out
}

// TestParseExtractionBacklogCursor rejects anything but an offset, so a typo
// cannot silently restart at page 0 and loop forever.
func TestParseExtractionBacklogCursor(t *testing.T) {
	if got, err := parseExtractionBacklogCursor(""); err != nil || got != 0 {
		t.Fatalf("empty cursor = (%d, %v), want (0, nil)", got, err)
	}
	if got, err := parseExtractionBacklogCursor("40"); err != nil || got != 40 {
		t.Fatalf("cursor 40 = (%d, %v), want (40, nil)", got, err)
	}
	for _, bad := range []string{"abc", "-1", "1.5"} {
		if _, err := parseExtractionBacklogCursor(bad); err == nil {
			t.Errorf("cursor %q must be rejected", bad)
		}
	}
}

// TestResolveBacklogMergePolicy pins the default-policy mapping: a valid named
// preset is honoured and anything unrecognised falls back to the non-destructive
// "partial".
func TestResolveBacklogMergePolicy(t *testing.T) {
	cases := map[string]string{
		"newest":         "newest",
		"partial_newest": "partial_newest",
		"mine_no_sim":    "mine_no_sim",
		"partial":        "partial",
		"":               "partial",
		"bogus":          "partial",
	}
	for in, want := range cases {
		if got := resolveBacklogMergePolicy(in); got != want {
			t.Errorf("resolveBacklogMergePolicy(%q) = %q, want %q", in, got, want)
		}
	}
}
