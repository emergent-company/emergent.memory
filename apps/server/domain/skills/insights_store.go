package skills

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// --- Write path ---

// RecordSkillLoad counts one skill body that was just served: an append-only
// event, the per-day rollup upsert the insights page reads, and the curator's
// use counter — in one transaction, so the three never disagree about a load.
//
// It is best-effort like the counter it replaces: telemetry must never fail a
// skill read. A failure is logged, and the caller serves the skill anyway.
//
// What is NOT a load: reading one supporting file (the native tool's `path`
// argument, MCP skill-file-get). A file read is only possible after the body was
// loaded, so counting it again would double-count the same decision.
func (r *Repository) RecordSkillLoad(ctx context.Context, load SkillLoad) {
	// No project, no row: the event's project drives the report, and the counter
	// is keyed on it too. The one caller that can pass an empty project is an
	// org-scoped MCP load served through a project in a different org, which has
	// no project to attribute the load to (the skill is still served).
	if load.SkillID == uuid.Nil || load.ProjectID == "" {
		return
	}
	projectID, err := uuid.Parse(load.ProjectID)
	if err != nil {
		r.log.Warn("skills: refusing to record a load for an unparseable project id",
			slog.String("project_id", load.ProjectID))
		return
	}

	event := &SkillLoadEvent{
		SkillID:           load.SkillID,
		ProjectID:         projectID,
		AgentID:           optionalUUID(load.AgentID),
		AgentDefinitionID: optionalUUID(load.AgentDefinitionID),
		RunID:             optionalUUID(load.RunID),
		ActorType:         normalizeActorType(load.ActorType),
		ActorID:           optionalUUID(load.ActorID),
		Source:            load.Source,
	}

	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewInsert().Model(event).Exec(ctx); err != nil {
			return err
		}
		// One statement, one row: the grain (skill, definition, project, source,
		// day) is a UNIQUE NULLS NOT DISTINCT constraint, so the NULL
		// agent-definition bucket (external MCP tokens) is a single row per day
		// too. now() is the transaction clock, so the event's created_at and the
		// rollup's day/last_load_at cannot fall on different sides of midnight.
		if _, err := tx.NewRaw(`
			INSERT INTO kb.skill_usage_daily
			    (skill_id, agent_definition_id, project_id, source, day, loads, last_load_at)
			VALUES (?, ?, ?, ?, (now() AT TIME ZONE 'UTC')::date, 1, now())
			ON CONFLICT (skill_id, agent_definition_id, project_id, source, day)
			DO UPDATE SET loads = kb.skill_usage_daily.loads + 1,
			              last_load_at = GREATEST(kb.skill_usage_daily.last_load_at, EXCLUDED.last_load_at)`,
			load.SkillID, event.AgentDefinitionID, projectID, load.Source).Exec(ctx); err != nil {
			return err
		}
		return recordSkillUseTx(ctx, tx, load.SkillID, load.ProjectID)
	})
	if err != nil {
		r.log.Warn("skills: failed to record skill load",
			slog.String("skill_id", load.SkillID.String()),
			slog.String("source", load.Source),
			logger.Error(err),
		)
	}
}

// normalizeActorType maps a provenance value onto the event table's CHECK
// vocabulary. An unknown value is bucketed as system rather than allowed to fail
// the insert: telemetry is best-effort and must not take the curator counter down
// with it.
func normalizeActorType(actorType string) string {
	switch actorType {
	case "agent", "user", "system", "source":
		return actorType
	default:
		return "system"
	}
}

// optionalUUID parses an attribution id, returning nil for the empty string.
// A malformed id drops that dimension only; the load itself is still counted.
func optionalUUID(s string) *uuid.UUID {
	if s == "" {
		return nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil
	}
	return &id
}

// --- Read path ---

// SkillLoadTotals is the window summary of the insights report.
type SkillLoadTotals struct {
	Loads        int64 `json:"loads"`
	SkillsLoaded int   `json:"skillsLoaded"`
	Agents       int   `json:"agents"`
}

// SkillLoadDay is one day of the series. Days with no load are present with
// zero so a chart does not have to fill gaps.
type SkillLoadDay struct {
	Day   string `json:"day"` // YYYY-MM-DD, UTC
	Loads int64  `json:"loads"`
}

// SkillLoadBySkill is one skill's loads inside the window.
type SkillLoadBySkill struct {
	SkillID      string     `json:"skillId"`
	Name         string     `json:"name"`
	Loads        int64      `json:"loads"`
	Agents       int        `json:"agents"`
	LastLoadedAt *time.Time `bun:"last_load_at" json:"lastLoadedAt,omitempty"`
}

// SkillLoadByAgent is one agent definition's loads inside the window. A load
// with no agent definition (an external MCP token, a system caller) appears as
// an empty agentDefinitionId, so the rows always add up to the window total.
type SkillLoadByAgent struct {
	AgentDefinitionID string     `json:"agentDefinitionId"`
	AgentName         string     `json:"agentName"`
	Loads             int64      `json:"loads"`
	Skills            int        `json:"skills"`
	LastLoadedAt      *time.Time `bun:"last_load_at" json:"lastLoadedAt,omitempty"`
}

// SkillLoadBySource splits the window by counting site.
type SkillLoadBySource struct {
	Source string `json:"source"`
	Loads  int64  `json:"loads"`
}

// SkillNeverLoaded is a skill visible to the project that has never been loaded
// by anyone. It is all-time, not windowed: "never" is the actionable fact.
type SkillNeverLoaded struct {
	SkillID string `json:"skillId"`
	Name    string `json:"name"`
}

// SkillInsights is the report served by GET
// /api/projects/:projectId/skills/insights.
type SkillInsights struct {
	Since       time.Time           `json:"since"`
	Until       time.Time           `json:"until"`
	Totals      SkillLoadTotals     `json:"totals"`
	Daily       []SkillLoadDay      `json:"daily"`
	BySkill     []SkillLoadBySkill  `json:"bySkill"`
	ByAgent     []SkillLoadByAgent  `json:"byAgent"`
	BySource    []SkillLoadBySource `json:"bySource"`
	NeverLoaded []SkillNeverLoaded  `json:"neverLoaded"`
}

// SkillInsightsQuery selects the window — and optionally the single skill — of
// a SkillLoadInsights report.
type SkillInsightsQuery struct {
	ProjectID string
	Since     time.Time
	Until     time.Time
	// SkillID, when set, scopes every breakdown to one skill. That is the skill
	// detail page's read: the same window, the same zero-filled series, one
	// subject. NeverLoaded is left empty for a scoped query — "has this ever
	// been loaded" is a fact about the visible set, not about one skill.
	SkillID *uuid.UUID
	// Visible is the set of skills the project can see (the same
	// FindForProjectListing selection the skills page uses); it supplies the
	// never-loaded list so the visibility rule is not re-implemented in SQL.
	Visible []*Skill
}

// SkillLoadInsights builds the windowed report from kb.skill_usage_daily — the
// rollup, never the events table, so the page's cost does not grow with the
// audit trail.
func (r *Repository) SkillLoadInsights(ctx context.Context, q SkillInsightsQuery) (*SkillInsights, error) {
	// The grain is a UTC calendar day, so widen the requested instants to the
	// whole start/end day: filtering by ::date would otherwise include loads
	// earlier on the `since` day while echoing a `since` that claims not to.
	sinceDay := startOfUTCDay(q.Since)
	untilDay := startOfUTCDay(q.Until)

	// One filter builder for every breakdown: the totals, the series and the
	// per-skill/per-agent/per-source rows must describe the same window. day is
	// a UTC calendar date, so the boundary does not depend on the server zone.
	where := "d.project_id = ? AND d.day >= ?::date AND d.day <= ?::date"
	args := []any{q.ProjectID, sinceDay.Format("2006-01-02"), untilDay.Format("2006-01-02")}
	if q.SkillID != nil {
		where += " AND d.skill_id = ?"
		args = append(args, *q.SkillID)
	}

	rep := &SkillInsights{
		// Echo the covered range, not the requested instants: [start of since day,
		// end of until day], so a consumer's range label matches the data.
		Since:       sinceDay,
		Until:       untilDay.AddDate(0, 0, 1).Add(-time.Nanosecond),
		Daily:       []SkillLoadDay{},
		BySkill:     []SkillLoadBySkill{},
		ByAgent:     []SkillLoadByAgent{},
		BySource:    []SkillLoadBySource{},
		NeverLoaded: []SkillNeverLoaded{},
	}

	var totals []SkillLoadTotals
	if err := r.db.NewRaw(`
		SELECT COALESCE(sum(d.loads), 0)::bigint AS loads,
		       count(DISTINCT d.skill_id)::int AS skills_loaded,
		       count(DISTINCT d.agent_definition_id)::int AS agents
		  FROM kb.skill_usage_daily d
		 WHERE `+where, args...).Scan(ctx, &totals); err != nil {
		return nil, apperror.NewInternal("failed to read skill load totals", err)
	}
	if len(totals) > 0 {
		rep.Totals = totals[0]
	}

	// kb.skills is joined by primary key from the project-filtered rollup: a
	// skill's own scope may be global (project_id NULL), so a project predicate
	// on the join would hide a global skill this project did load.
	var bySkill []SkillLoadBySkill
	if err := r.db.NewRaw(`
		SELECT d.skill_id::text AS skill_id, s.name,
		       sum(d.loads)::bigint AS loads,
		       count(DISTINCT d.agent_definition_id)::int AS agents,
		       max(d.last_load_at) AS last_load_at
		  FROM kb.skill_usage_daily d
		  JOIN kb.skills s ON s.id = d.skill_id
		 WHERE `+where+`
		 GROUP BY d.skill_id, s.name
		 ORDER BY loads DESC, s.name ASC`, args...).Scan(ctx, &bySkill); err != nil {
		return nil, apperror.NewInternal("failed to read skill loads by skill", err)
	}
	if bySkill != nil {
		rep.BySkill = bySkill
	}

	// Same join-by-key reasoning for kb.agent_definitions; a definition deleted
	// after its loads leaves the id in place and the name empty. The NULL bucket
	// is the empty id, so the rows partition the total.
	var byAgent []SkillLoadByAgent
	if err := r.db.NewRaw(`
		SELECT COALESCE(d.agent_definition_id::text, '') AS agent_definition_id,
		       COALESCE(ad.name, '') AS agent_name,
		       sum(d.loads)::bigint AS loads,
		       count(DISTINCT d.skill_id)::int AS skills,
		       max(d.last_load_at) AS last_load_at
		  FROM kb.skill_usage_daily d
		  LEFT JOIN kb.agent_definitions ad ON ad.id = d.agent_definition_id
		 WHERE `+where+`
		 GROUP BY d.agent_definition_id, ad.name
		 ORDER BY loads DESC, agent_name ASC`, args...).Scan(ctx, &byAgent); err != nil {
		return nil, apperror.NewInternal("failed to read skill loads by agent", err)
	}
	if byAgent != nil {
		rep.ByAgent = byAgent
	}

	if err := r.db.NewRaw(`
		SELECT d.source, sum(d.loads)::bigint AS loads
		  FROM kb.skill_usage_daily d
		 WHERE `+where+`
		 GROUP BY d.source
		 ORDER BY loads DESC, d.source ASC`, args...).Scan(ctx, &rep.BySource); err != nil {
		return nil, apperror.NewInternal("failed to read skill loads by source", err)
	}

	// The series is filled server-side so every consumer sees the same
	// zero-load days. The window is capped by the handler, so this loop is
	// bounded.
	var days []SkillLoadDay
	if err := r.db.NewRaw(`
		SELECT to_char(d.day, 'YYYY-MM-DD') AS day, sum(d.loads)::bigint AS loads
		  FROM kb.skill_usage_daily d
		 WHERE `+where+`
		 GROUP BY d.day`, args...).Scan(ctx, &days); err != nil {
		return nil, apperror.NewInternal("failed to read skill load series", err)
	}
	rep.Daily = fillLoadDays(sinceDay, untilDay, days)

	if q.SkillID == nil && len(q.Visible) > 0 {
		ids := make([]uuid.UUID, len(q.Visible))
		for i, s := range q.Visible {
			ids[i] = s.ID
		}
		// All-time, deliberately not windowed: a skill loaded once last year is
		// not "never loaded".
		var loaded []struct {
			SkillID uuid.UUID `bun:"skill_id"`
		}
		if err := r.db.NewSelect().
			TableExpr("kb.skill_usage_daily AS d").
			ColumnExpr("DISTINCT d.skill_id").
			Where("d.skill_id IN (?)", bun.In(ids)).
			Scan(ctx, &loaded); err != nil {
			return nil, apperror.NewInternal("failed to list loaded skills", err)
		}
		isLoaded := make(map[uuid.UUID]struct{}, len(loaded))
		for _, row := range loaded {
			isLoaded[row.SkillID] = struct{}{}
		}
		for _, s := range q.Visible {
			if _, ok := isLoaded[s.ID]; ok {
				continue
			}
			rep.NeverLoaded = append(rep.NeverLoaded, SkillNeverLoaded{SkillID: s.ID.String(), Name: s.Name})
		}
	}

	return rep, nil
}

// startOfUTCDay truncates an instant to 00:00 UTC of its calendar day, which is
// the grain of kb.skill_usage_daily.day.
func startOfUTCDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

// fillLoadDays returns one entry per UTC day in [since, until], carrying the
// measured count where there is one and zero elsewhere.
func fillLoadDays(since, until time.Time, measured []SkillLoadDay) []SkillLoadDay {
	byDay := make(map[string]int64, len(measured))
	for _, d := range measured {
		byDay[d.Day] = d.Loads
	}
	start := time.Date(since.Year(), since.Month(), since.Day(), 0, 0, 0, 0, time.UTC)
	end := time.Date(until.Year(), until.Month(), until.Day(), 0, 0, 0, 0, time.UTC)
	out := make([]SkillLoadDay, 0, int(end.Sub(start).Hours()/24)+1)
	for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
		key := day.Format("2006-01-02")
		out = append(out, SkillLoadDay{Day: key, Loads: byDay[key]})
	}
	return out
}
