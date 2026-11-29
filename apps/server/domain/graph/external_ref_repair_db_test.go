package graph_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/migrations"
)

// repairStatements extracts the data-repair blocks of a migration: the goose
// blocks whose first statement is DML. The index blocks are skipped, so a test
// can seed the legacy shapes the index would refuse and then replay the repair.
func repairStatements(t *testing.T, name string) []string {
	t.Helper()
	raw, err := migrations.FS.ReadFile(name)
	require.NoError(t, err)

	var out []string
	for _, part := range strings.Split(string(raw), "-- +goose StatementBegin") {
		body, _, _ := strings.Cut(part, "-- +goose StatementEnd")
		lines := make([]string, 0, len(body))
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "--") {
				continue
			}
			lines = append(lines, line)
		}
		stmt := strings.TrimSpace(strings.Join(lines, "\n"))
		if stmt == "" {
			continue
		}
		upper := strings.ToUpper(stmt)
		if strings.HasPrefix(upper, "WITH") || strings.HasPrefix(upper, "UPDATE") {
			out = append(out, stmt)
		}
	}
	require.Len(t, out, 2, "%s should carry two repair statements", name)
	return out
}

type legacyRow struct {
	id        uuid.UUID
	canonical uuid.UUID
	typ       string
	status    string
	props     map[string]any
	minutes   int // minutes older than now
}

// TestRepairMigrationCollapsesLegacyLanes runs 00332's repair statements over
// the shapes 00331 left behind, on the real migrated schema. Each case is a
// class the reviewer reproduced: a stale lane touched more recently than the
// live one, a lane 00331 cancelled at the current head, a lane legitimately
// cancelled by a closed pull request, and rows whose properties are not an
// identity at all (no source_id, or a null external_id), which the btree index
// cannot constrain and the repair must therefore leave alone.
func TestRepairMigrationCollapsesLegacyLanes(t *testing.T) {
	ctx, _, db, _, projectID := setupInitialStatusTest(t)

	// The unique index 00332 builds would refuse the duplicates this test
	// exists to repair, and it is rebuilt by the migration itself on a real
	// deploy. Drop it for the seed and replay the repair's DML only.
	_, err := db.NewRaw(`DROP INDEX kb.idx_graph_objects_external_ref`).Exec(ctx)
	require.NoError(t, err)

	const src = "357590e8-6cbf-46bb-8c29-d8f839dd4ba8"
	rows := []legacyRow{
		// #7: an open pull request whose live lane was touched first, and whose
		// retired per-head lane was touched last — 00331's exact trap.
		{typ: "GitHubPullRequest", status: "open", minutes: 300, props: map[string]any{
			"source_id": src, "external_id": "acme/repo#7", "head_sha": "newsha", "status": "open"}},
		{typ: "GitHubReviewLane", status: "ready", minutes: 240, props: map[string]any{
			"source_id": src, "external_id": "acme/repo#7", "lane": "security",
			"head_sha": "newsha", "status": "ready"}},
		{typ: "GitHubReviewLane", status: "cancelled", minutes: 180, props: map[string]any{
			"source_id": src, "external_id": "acme/repo#7", "lane": "security",
			"head_sha": "oldsha", "status": "cancelled"}},
		// #8: an open pull request whose only lane 00331 cancelled at the
		// current head. It must be re-opened, column AND properties mirror.
		{typ: "GitHubPullRequest", status: "open", minutes: 300, props: map[string]any{
			"source_id": src, "external_id": "acme/repo#8", "head_sha": "h8", "status": "open"}},
		{typ: "GitHubReviewLane", status: "cancelled", minutes: 200, props: map[string]any{
			"source_id": src, "external_id": "acme/repo#8", "lane": "qa",
			"head_sha": "h8", "status": "cancelled"}},
		// #9: a closed pull request. A same-head cancellation here is the
		// provider's, so the lane stays cancelled.
		{typ: "GitHubPullRequest", status: "closed", minutes: 300, props: map[string]any{
			"source_id": src, "external_id": "acme/repo#9", "head_sha": "h9", "status": "closed"}},
		{typ: "GitHubReviewLane", status: "cancelled", minutes: 200, props: map[string]any{
			"source_id": src, "external_id": "acme/repo#9", "lane": "perf",
			"head_sha": "h9", "status": "cancelled"}},
		// Two imported objects that share an external_id but carry no source
		// reference. The index's expression is NULL for them, so a btree never
		// refuses a duplicate — the repair must not retire either.
		{typ: "ImportedTicket", status: "ready", minutes: 100, props: map[string]any{"external_id": "SHARED"}},
		{typ: "ImportedTicket", status: "ready", minutes: 90, props: map[string]any{"external_id": "SHARED"}},
		// Same for a null external_id.
		{typ: "ImportedTicket", status: "ready", minutes: 80, props: map[string]any{"source_id": src, "external_id": nil}},
		{typ: "ImportedTicket", status: "ready", minutes: 70, props: map[string]any{"source_id": src, "external_id": nil}},
	}

	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		r.id, r.canonical = uuid.New(), uuid.New()
		ids[i] = r.id
		_, err := db.NewRaw(`
			INSERT INTO kb.graph_objects (id, canonical_id, project_id, type, status, version, properties, updated_at)
			VALUES (?, ?, ?, ?, ?, 1, ?, now() - make_interval(mins => ?))`,
			r.id, r.canonical, projectID, r.typ, r.status, r.props, r.minutes).Exec(ctx)
		require.NoError(t, err)
	}

	for _, stmt := range repairStatements(t, "00332_external_ref_identity_unique.sql") {
		_, err := db.NewRaw(stmt).Exec(ctx)
		require.NoError(t, err)
	}

	head := func(i int) (bool, string, string) {
		var isHead bool
		var status string
		var propStatus *string
		require.NoError(t, db.NewRaw(`
			SELECT supersedes_id IS NULL, COALESCE(status, ''), properties->>'status'
			  FROM kb.graph_objects WHERE id = ?`, ids[i]).Scan(ctx, &isHead, &status, &propStatus))
		s := ""
		if propStatus != nil {
			s = *propStatus
		}
		return isHead, status, s
	}

	// #7: the live lane survives, the stale per-head lane is retired from HEAD.
	isHead, status, _ := head(1)
	require.True(t, isHead, "the lane at the pull request's head must survive")
	require.Equal(t, "ready", status)
	isHead, _, _ = head(2)
	require.False(t, isHead, "the retired per-head lane must be superseded")
	var surrogate uuid.UUID
	require.NoError(t, db.NewRaw(`SELECT supersedes_id FROM kb.graph_objects WHERE id = ?`, ids[2]).Scan(ctx, &surrogate))
	require.Equal(t, ids[1], surrogate, "the stale lane points at the surviving lane")

	// #8: the lane 00331 cancelled at an open pull request's head is re-opened,
	// and its properties mirror too, or the next update would flip it back.
	isHead, status, propStatus := head(4)
	require.True(t, isHead)
	require.Equal(t, "ready", status)
	require.Equal(t, "ready", propStatus, "the properties mirror must be repaired with the column")

	// #9: a closed pull request's lane stays cancelled.
	isHead, status, _ = head(6)
	require.True(t, isHead)
	require.Equal(t, "cancelled", status)

	// Rows the index cannot constrain are untouched: both in each class stay HEAD.
	for _, pair := range [][2]int{{7, 8}, {9, 10}} {
		for _, i := range pair {
			isHead, _, _ = head(i)
			require.True(t, isHead, "row %d is not an external-reference identity and must not be retired", i)
		}
	}

	// A second run is a no-op on the same data.
	before := map[uuid.UUID]bool{}
	for i := range rows {
		h, _, _ := head(i)
		before[ids[i]] = h
	}
	for _, stmt := range repairStatements(t, "00332_external_ref_identity_unique.sql") {
		_, err := db.NewRaw(stmt).Exec(ctx)
		require.NoError(t, err)
	}
	for i := range rows {
		h, _, _ := head(i)
		require.Equal(t, before[ids[i]], h, "a re-run must not change row %d", i)
	}
}
