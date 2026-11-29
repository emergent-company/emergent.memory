package graph_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/migrations"
)

// gooseBlocks returns the statements of a migration's Up section with goose
// annotations and SQL comments stripped, so a test replays the exact SQL a
// deploy runs rather than a paraphrase.
func gooseBlocks(t *testing.T, name string) []string {
	t.Helper()
	raw, err := migrations.FS.ReadFile(name)
	require.NoError(t, err)
	up, _, _ := strings.Cut(string(raw), "-- +goose Down")

	var out []string
	for _, part := range strings.Split(up, "-- +goose StatementBegin") {
		body, _, _ := strings.Cut(part, "-- +goose StatementEnd")
		lines := make([]string, 0, len(body))
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "--") {
				continue
			}
			lines = append(lines, line)
		}
		if stmt := strings.TrimSpace(strings.Join(lines, "\n")); stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}

// repairStatements is the DML half of a migration: the blocks that repair rows.
func repairStatements(t *testing.T, name string) []string {
	t.Helper()
	var out []string
	for _, stmt := range gooseBlocks(t, name) {
		upper := strings.ToUpper(stmt)
		if strings.HasPrefix(upper, "WITH") || strings.HasPrefix(upper, "UPDATE") {
			out = append(out, stmt)
		}
	}
	require.NotEmpty(t, out, "%s should carry a repair statement", name)
	return out
}

// uniqueIndexStatement is the block that enforces the identity, so a test can
// build it after replaying the repair.
func uniqueIndexStatement(t *testing.T, name string) string {
	t.Helper()
	for _, stmt := range gooseBlocks(t, name) {
		if strings.HasPrefix(strings.ToUpper(stmt), "CREATE UNIQUE INDEX") {
			return stmt
		}
	}
	t.Fatalf("%s carries no CREATE UNIQUE INDEX block", name)
	return ""
}

type legacyRow struct {
	id      uuid.UUID
	typ     string
	status  string
	props   map[string]any
	minutes int // minutes older than now
}

// TestRepairMigrationCollapsesLegacyLanes runs 00334's repair statements over
// the shapes the earlier passes left behind, on the real migrated schema, then
// builds migration's own unique index — which is the assertion that matters:
// the repair has to leave a set the index accepts.
//
// The cases are the ones review reproduced: a stale lane touched more recently
// than the live one (00331's ranking trap), a lane at an open pull request's
// head that 00334 must leave alone because 00332 owns re-opening, a lane
// cancelled by a closed pull request, rows whose coordinates are null or absent
// (the index treats a NULL expression as distinct, so they are not identities
// and must stay HEAD), and a group sharing an empty-string coordinate, which the
// index does constrain and the repair must therefore collapse.
func TestRepairMigrationCollapsesLegacyLanes(t *testing.T) {
	const migration = "00334_external_ref_identity_unique.sql"
	ctx, _, db, _, projectID := setupInitialStatusTest(t)

	// The unique index this migration builds would refuse the duplicates the
	// test exists to repair, and it is rebuilt by the migration on a real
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
		// #8: a lane 00332 would re-open. 00334 must not: re-opening is 00332's
		// job and it runs first, so this row's status is not this migration's
		// business.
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
		{typ: "ImportedTicket", status: "ready", minutes: 100, props: map[string]any{"external_id": "ABSENT_SOURCE"}},
		{typ: "ImportedTicket", status: "ready", minutes: 90, props: map[string]any{"external_id": "ABSENT_SOURCE"}},
		// Same for a null external_id.
		{typ: "ImportedTicket", status: "ready", minutes: 80, props: map[string]any{"source_id": src, "external_id": nil}},
		{typ: "ImportedTicket", status: "ready", minutes: 70, props: map[string]any{"source_id": src, "external_id": nil}},
		// But an empty string is a value the index does constrain: two rows
		// sharing it collide, so the repair must collapse them or the build
		// below fails.
		{typ: "ImportedTicket", status: "ready", minutes: 60, props: map[string]any{"source_id": "", "external_id": "EMPTY_SOURCE"}},
		{typ: "ImportedTicket", status: "ready", minutes: 50, props: map[string]any{"source_id": "", "external_id": "EMPTY_SOURCE"}},
	}

	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		r.id = uuid.New()
		ids[i] = r.id
		_, err := db.NewRaw(`
			INSERT INTO kb.graph_objects (id, canonical_id, project_id, type, status, version, properties, updated_at)
			VALUES (?, ?, ?, ?, ?, 1, ?, now() - make_interval(mins => ?))`,
			r.id, uuid.New(), projectID, r.typ, r.status, r.props, r.minutes).Exec(ctx)
		require.NoError(t, err)
	}

	repair := repairStatements(t, migration)
	for _, stmt := range repair {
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

	// #8 and #9: statuses are not this migration's business (00332 owns the
	// re-open), so a cancelled lane stays cancelled whether its pull request is
	// open or closed.
	for _, i := range []int{4, 6} {
		isHead, status, propStatus := head(i)
		require.True(t, isHead)
		require.Equal(t, "cancelled", status, "row %d must keep its status", i)
		require.Equal(t, "cancelled", propStatus)
	}

	// Null coordinates are not identities: both rows in each class stay HEAD.
	for _, pair := range [][2]int{{7, 8}, {9, 10}} {
		for _, i := range pair {
			isHead, _, _ = head(i)
			require.True(t, isHead, "row %d has no external reference and must not be retired", i)
		}
	}

	// An empty-string coordinate IS an identity to the index: one row survives.
	heads := 0
	for _, i := range []int{11, 12} {
		isHead, _, _ = head(i)
		if isHead {
			heads++
		}
	}
	require.Equal(t, 1, heads, "an empty-string coordinate is a value the index constrains, so it collapses")

	// A second run is a no-op.
	before := map[uuid.UUID]bool{}
	for i := range rows {
		h, _, _ := head(i)
		before[ids[i]] = h
	}
	for _, stmt := range repair {
		_, err := db.NewRaw(stmt).Exec(ctx)
		require.NoError(t, err)
	}
	for i := range rows {
		h, _, _ := head(i)
		require.Equal(t, before[ids[i]], h, "a re-run must not change row %d", i)
	}

	// The point of the repair: the migration's own unique index now builds. If
	// the empty-string group above had been left alone, this fails.
	_, err = db.NewRaw(uniqueIndexStatement(t, migration)).Exec(ctx)
	require.NoError(t, err, "the repaired set must satisfy the unique index")
}
