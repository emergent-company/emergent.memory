package skills

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

// seedLoadAgent creates the three rows a load event's attribution points at: an
// agent definition, the runtime agent entity and one run. agent_definition_id has
// no FK on the event table, but the insights join resolves its name, so the row
// has to exist for the name to appear.
func seedLoadAgent(t *testing.T, db bun.IDB, projectID, name string) (defID, agentID, runID string) {
	t.Helper()
	ctx := context.Background()
	defID = uuid.NewString()
	agentID = uuid.NewString()
	runID = uuid.NewString()
	_, err := db.ExecContext(ctx,
		`INSERT INTO kb.agent_definitions (id, project_id, name, system_prompt) VALUES (?, ?, ?, '')`,
		defID, projectID, name)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx,
		`INSERT INTO kb.agents (id, project_id, name, strategy_type, cron_schedule) VALUES (?, ?, ?, 'single', '')`,
		agentID, projectID, name)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx,
		`INSERT INTO kb.agent_runs (id, agent_id, status, started_at) VALUES (?, ?, 'completed', now())`,
		runID, agentID)
	require.NoError(t, err)
	return defID, agentID, runID
}

func countLoadEvents(t *testing.T, db bun.IDB, skillID uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewSelect().
		TableExpr("kb.skill_load_events").
		ColumnExpr("count(*)").
		Where("skill_id = ?", skillID).
		Scan(context.Background(), &n))
	return n
}

func TestRecordSkillLoad_WritesEventRollupAndCounter(t *testing.T) {
	repo, db := newTestRepo(t)
	ctx := context.Background()
	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)

	sk := testSkill("deploy-checklist-"+uuid.NewString(), &projectID)
	require.NoError(t, repo.Create(ctx, sk))
	defID, agentID, runID := seedLoadAgent(t, db, projectID, "reviewer")

	load := SkillLoad{
		SkillID:           sk.ID,
		ProjectID:         projectID,
		AgentID:           agentID,
		AgentDefinitionID: defID,
		RunID:             runID,
		ActorType:         "agent",
		ActorID:           defID,
		Source:            LoadSourceAgentTool,
	}
	repo.RecordSkillLoad(ctx, load)
	repo.RecordSkillLoad(ctx, load)

	// One event per load, carrying the run's provenance.
	var events []SkillLoadEvent
	require.NoError(t, db.NewSelect().Model(&events).
		Where("skill_id = ?", sk.ID).
		OrderExpr("created_at ASC").Scan(ctx))
	require.Len(t, events, 2)
	assert.Equal(t, pid, events[0].ProjectID)
	require.NotNil(t, events[0].AgentID)
	assert.Equal(t, agentID, events[0].AgentID.String())
	require.NotNil(t, events[0].AgentDefinitionID)
	assert.Equal(t, defID, events[0].AgentDefinitionID.String())
	require.NotNil(t, events[0].RunID)
	assert.Equal(t, runID, events[0].RunID.String())
	assert.Equal(t, "agent", events[0].ActorType)
	// created_at comes from the DB default; a zero timestamp here would mean bun
	// inserted Go's zero time and the event's time axis is wrong.
	assert.WithinDuration(t, time.Now(), events[0].CreatedAt, time.Minute)
	assert.Equal(t, LoadSourceAgentTool, events[0].Source)

	// One rollup row, incremented in place.
	var rollup []*SkillUsageDaily
	require.NoError(t, db.NewSelect().Model(&rollup).
		Where("skill_id = ?", sk.ID).Scan(ctx))
	require.Len(t, rollup, 1)
	assert.Equal(t, int64(2), rollup[0].Loads)
	require.NotNil(t, rollup[0].AgentDefinitionID)
	assert.Equal(t, defID, rollup[0].AgentDefinitionID.String())
	assert.False(t, rollup[0].LastLoadAt.IsZero())

	// The curator's counter moves with it, in the same transaction.
	usage, err := repo.GetSkillUsage(ctx, sk.ID)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, int64(2), usage.UseCount)
	require.NotNil(t, usage.LastUsedAt)

	// An external MCP load has no agent, no definition and no run. It lands in
	// the NULL-attribution bucket, which the UNIQUE NULLS NOT DISTINCT constraint
	// keeps to one row: the same load twice must increment, not duplicate.
	external := SkillLoad{
		SkillID:   sk.ID,
		ProjectID: projectID,
		ActorType: "user",
		ActorID:   uuid.NewString(),
		Source:    LoadSourceMCPGet,
	}
	repo.RecordSkillLoad(ctx, external)
	repo.RecordSkillLoad(ctx, external)

	assert.Equal(t, 4, countLoadEvents(t, db, sk.ID))
	require.NoError(t, db.NewSelect().Model(&rollup).
		Where("skill_id = ?", sk.ID).Scan(ctx))
	require.Len(t, rollup, 2, "the NULL agent-definition bucket must collapse to ONE row")
	var nullBucket *SkillUsageDaily
	for _, row := range rollup {
		if row.AgentDefinitionID == nil {
			nullBucket = row
		}
	}
	require.NotNil(t, nullBucket)
	assert.Equal(t, int64(2), nullBucket.Loads)
	assert.Equal(t, LoadSourceMCPGet, nullBucket.Source)

	usage, err = repo.GetSkillUsage(ctx, sk.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(4), usage.UseCount)
}

// seedRollupRow writes one measured rollup row. The insights read path is tested
// against the rollup directly, so the window can be placed on past days without
// depending on the write path's now().
func seedRollupRow(t *testing.T, db bun.IDB, skillID uuid.UUID, projectID, defID, source string, day time.Time, loads int64) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO kb.skill_usage_daily
		    (skill_id, agent_definition_id, project_id, source, day, loads, last_load_at)
		VALUES (?, NULLIF(?, '')::uuid, ?, ?, ?, ?, ?)`,
		skillID, defID, projectID, source, day.Format("2006-01-02"), loads, day.Add(12*time.Hour))
	require.NoError(t, err)
}

func TestSkillLoadInsights_BreakdownsAndNeverLoaded(t *testing.T) {
	repo, db := newTestRepo(t)
	ctx := context.Background()
	orgID, projectID := seedProject(t, db)

	// Two project skills, plus one global skill visible everywhere and never
	// loaded — the actionable row the report exists to surface.
	sk1 := testSkill("code-review-"+uuid.NewString(), &projectID)
	sk2 := testSkill("release-notes-"+uuid.NewString(), &projectID)
	global := testSkill("house-style-"+uuid.NewString(), nil)
	for _, s := range []*Skill{sk1, sk2, global} {
		require.NoError(t, repo.Create(ctx, s))
	}
	defID, _, _ := seedLoadAgent(t, db, projectID, "reviewer")

	today := time.Now().UTC()
	d3 := today.AddDate(0, 0, -3)
	d1 := today.AddDate(0, 0, -1)

	seedRollupRow(t, db, sk1.ID, projectID, defID, LoadSourceAgentTool, d3, 4)
	seedRollupRow(t, db, sk1.ID, projectID, "", LoadSourceMCPGet, d3, 1)
	seedRollupRow(t, db, sk2.ID, projectID, defID, LoadSourceAgentTool, d1, 2)
	seedRollupRow(t, db, sk1.ID, projectID, defID, LoadSourceAgentTool, today, 1)

	visible, err := repo.FindForProjectListing(ctx, projectID, orgID, false)
	require.NoError(t, err)

	since := today.AddDate(0, 0, -29)
	rep, err := repo.SkillLoadInsights(ctx, SkillInsightsQuery{
		ProjectID: projectID, Since: since, Until: today, Visible: visible,
	})
	require.NoError(t, err)

	assert.Equal(t, int64(8), rep.Totals.Loads)
	assert.Equal(t, 2, rep.Totals.SkillsLoaded)
	assert.Equal(t, 1, rep.Totals.Agents, "the unattributed bucket is not an agent")

	require.Len(t, rep.BySkill, 2)
	assert.Equal(t, sk1.ID.String(), rep.BySkill[0].SkillID)
	assert.Equal(t, sk1.Name, rep.BySkill[0].Name)
	assert.Equal(t, int64(6), rep.BySkill[0].Loads)
	assert.Equal(t, 1, rep.BySkill[0].Agents)
	require.NotNil(t, rep.BySkill[0].LastLoadedAt)
	assert.Equal(t, sk2.Name, rep.BySkill[1].Name)
	assert.Equal(t, int64(2), rep.BySkill[1].Loads)

	require.Len(t, rep.ByAgent, 2)
	assert.Equal(t, defID, rep.ByAgent[0].AgentDefinitionID)
	assert.Equal(t, "reviewer", rep.ByAgent[0].AgentName)
	assert.Equal(t, int64(7), rep.ByAgent[0].Loads)
	assert.Equal(t, 2, rep.ByAgent[0].Skills)
	assert.Equal(t, "", rep.ByAgent[1].AgentDefinitionID, "unattributed loads keep a row so the rows add up")
	assert.Equal(t, int64(1), rep.ByAgent[1].Loads)

	require.Len(t, rep.BySource, 2)
	sources := map[string]int64{}
	for _, row := range rep.BySource {
		sources[row.Source] = row.Loads
	}
	assert.Equal(t, int64(7), sources[LoadSourceAgentTool])
	assert.Equal(t, int64(1), sources[LoadSourceMCPGet])

	// A 30-day window is returned day by day, zero-load days included.
	require.Len(t, rep.Daily, 30)
	byDay := map[string]int64{}
	for _, d := range rep.Daily {
		byDay[d.Day] = d.Loads
	}
	assert.Equal(t, int64(5), byDay[d3.Format("2006-01-02")])
	assert.Equal(t, int64(2), byDay[d1.Format("2006-01-02")])
	assert.Equal(t, int64(1), byDay[today.Format("2006-01-02")])
	assert.Equal(t, int64(0), byDay[today.AddDate(0, 0, -10).Format("2006-01-02")])

	require.Len(t, rep.NeverLoaded, 1)
	assert.Equal(t, global.Name, rep.NeverLoaded[0].Name)

	// The window excludes the older loads.
	narrow, err := repo.SkillLoadInsights(ctx, SkillInsightsQuery{
		ProjectID: projectID, Since: d1, Until: today, Visible: visible,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(3), narrow.Totals.Loads)
	assert.Len(t, narrow.Daily, 2)
	assert.Len(t, narrow.NeverLoaded, 1, "never-loaded is all-time, not windowed")

	// A project with no loads still answers with the full zero-filled series.
	_, emptyProject := seedProject(t, db)
	emptyRep, err := repo.SkillLoadInsights(ctx, SkillInsightsQuery{
		ProjectID: emptyProject, Since: since, Until: today,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), emptyRep.Totals.Loads)
	assert.Empty(t, emptyRep.BySkill)
	assert.Len(t, emptyRep.Daily, 30)
	assert.Empty(t, emptyRep.NeverLoaded)
}

func TestSkillLoadInsights_OrderStableAndSourceBreakdown(t *testing.T) {
	repo, db := newTestRepo(t)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	// Two skills with equal loads: the tie breaks on name, so a page does not
	// shuffle rows between requests.
	a := testSkill(fmt.Sprintf("aaa-%s", uuid.NewString()[:8]), &projectID)
	b := testSkill(fmt.Sprintf("bbb-%s", uuid.NewString()[:8]), &projectID)
	for _, s := range []*Skill{a, b} {
		require.NoError(t, repo.Create(ctx, s))
	}
	today := time.Now().UTC()
	seedRollupRow(t, db, a.ID, projectID, "", LoadSourceBackfill, today, 3)
	seedRollupRow(t, db, b.ID, projectID, "", LoadSourceBackfill, today, 3)

	rep, err := repo.SkillLoadInsights(ctx, SkillInsightsQuery{
		ProjectID: projectID, Since: today, Until: today,
	})
	require.NoError(t, err)
	require.Len(t, rep.BySkill, 2)
	assert.Equal(t, a.Name, rep.BySkill[0].Name)
	assert.Equal(t, b.Name, rep.BySkill[1].Name)
	require.Len(t, rep.BySource, 1)
	assert.Equal(t, LoadSourceBackfill, rep.BySource[0].Source)
}

// TestSkillLoadInsights_ScopedToSkill pins the ?skillId= read the skill detail
// page uses: the same window and zero-filled series, but every breakdown
// describes one skill, and never-loaded is not answered because it is a fact
// about the visible set rather than about one skill.
func TestSkillLoadInsights_ScopedToSkill(t *testing.T) {
	repo, db := newTestRepo(t)
	ctx := context.Background()
	orgID, projectID := seedProject(t, db)

	subject := testSkill("scoped-"+uuid.NewString(), &projectID)
	other := testSkill("other-"+uuid.NewString(), &projectID)
	never := testSkill("never-"+uuid.NewString(), &projectID)
	for _, s := range []*Skill{subject, other, never} {
		require.NoError(t, repo.Create(ctx, s))
	}
	defID, _, _ := seedLoadAgent(t, db, projectID, "reviewer")

	today := time.Now().UTC()
	d2 := today.AddDate(0, 0, -2)
	seedRollupRow(t, db, subject.ID, projectID, defID, LoadSourceAgentTool, d2, 4)
	seedRollupRow(t, db, subject.ID, projectID, "", LoadSourceMCPGet, d2, 2)
	seedRollupRow(t, db, other.ID, projectID, defID, LoadSourceAgentTool, today, 9)

	visible, err := repo.FindForProjectListing(ctx, projectID, orgID, false)
	require.NoError(t, err)

	since := today.AddDate(0, 0, -29)
	rep, err := repo.SkillLoadInsights(ctx, SkillInsightsQuery{
		ProjectID: projectID,
		Since:     since,
		Until:     today,
		SkillID:   &subject.ID,
		Visible:   visible,
	})
	require.NoError(t, err)

	assert.Equal(t, int64(6), rep.Totals.Loads, "the other skill's 9 loads are outside the scope")
	assert.Equal(t, 1, rep.Totals.SkillsLoaded)
	assert.Equal(t, 1, rep.Totals.Agents)

	require.Len(t, rep.BySkill, 1)
	assert.Equal(t, subject.ID.String(), rep.BySkill[0].SkillID)
	assert.Equal(t, int64(6), rep.BySkill[0].Loads)

	// The agent split for THIS skill keeps the unattributed bucket, so the
	// detail page can label it "external MCP" rather than dropping it.
	require.Len(t, rep.ByAgent, 2)
	assert.Equal(t, defID, rep.ByAgent[0].AgentDefinitionID)
	assert.Equal(t, int64(4), rep.ByAgent[0].Loads)
	assert.Equal(t, "", rep.ByAgent[1].AgentDefinitionID)
	assert.Equal(t, int64(2), rep.ByAgent[1].Loads)

	require.Len(t, rep.BySource, 2)
	assert.Len(t, rep.Daily, 30)
	assert.Empty(t, rep.NeverLoaded, "a scoped read does not answer never-loaded")

	// The unscoped read of the same window still sees both skills and the
	// never-loaded one, so the filter narrows rather than replaces.
	all, err := repo.SkillLoadInsights(ctx, SkillInsightsQuery{
		ProjectID: projectID, Since: since, Until: today, Visible: visible,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(15), all.Totals.Loads)
	require.Len(t, all.NeverLoaded, 1)
	assert.Equal(t, never.Name, all.NeverLoaded[0].Name)
}
