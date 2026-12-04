package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/notifications/taxonomy"
	"github.com/emergent-company/emergent.memory/domain/skills"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// TestSkillNotifications_Lifecycle exercises the real seam between the skills
// domain and the notifications domain: the adapters in this package over a
// notifications service backed by Postgres, driven by the skills repository's
// own write paths. The skills-domain tests drive a recording notifier and the
// notifications-domain tests write rows directly; neither would catch an adapter
// that drops the action link, misses the actor exclusion, or a repository hook
// that announces a global skill.
func TestSkillNotifications_Lifecycle(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "skill_notify_adapter")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID, projectID := uuid.NewString(), uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?, 'Skill Notify Org', now(), now())`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?, 'Skill Notify Project', ?, now(), now())`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	// Two members: Ada writes, Bob should hear about it.
	adaID, bobID := uuid.NewString(), uuid.NewString()
	for _, u := range []struct{ id, name string }{{adaID, "Ada"}, {bobID, "Bob"}} {
		_, err = db.NewRaw(`INSERT INTO core.user_profiles (id, zitadel_user_id, display_name, created_at, updated_at)
			VALUES (?, ?, ?, now(), now())`, u.id, "zitadel-"+u.id, u.name).Exec(ctx)
		require.NoError(t, err)
		_, err = db.NewRaw(`INSERT INTO kb.project_memberships (project_id, user_id, role, created_at)
			VALUES (?, ?, 'member', now())`, projectID, u.id).Exec(ctx)
		require.NoError(t, err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := notifications.NewService(notifications.NewRepository(db, log), nil, log)
	repo := skills.NewRepository(db, log, skills.WithNotifier(newSkillEventNotifier(svc)))
	adaCtx := auth.ContextWithUser(ctx, &auth.AuthUser{ID: adaID})

	list := func() []notifications.Notification {
		t.Helper()
		var rows []notifications.Notification
		require.NoError(t, db.NewSelect().
			Model(&rows).
			Where("project_id = ?", projectID).
			Order("created_at ASC", "id ASC").
			Scan(ctx, &rows))
		return rows
	}

	// A member-authored create notifies the other member and links to the skill.
	sk := &skills.Skill{Name: "probe.one", Description: "d", Content: "c1", ProjectID: &projectID}
	require.NoError(t, repo.Create(adaCtx, sk))

	rows := list()
	require.Len(t, rows, 1, "the actor is skipped and only the other member is notified")
	created := rows[0]
	require.Equal(t, bobID, created.UserID)
	require.Equal(t, taxonomy.EventSkillCreated, *created.EventKey)
	require.Equal(t, "skills", *created.Category)
	require.False(t, created.RequiresAction)
	require.Equal(t, "/skills/"+sk.ID.String(), *created.ActionURL)
	require.Equal(t, "skill", *created.RelatedResourceType)
	require.Equal(t, sk.ID.String(), *created.RelatedResourceID)
	require.Contains(t, created.Message, "created by Ada")

	// An update is its own event: one row per write, not a coalesced one.
	content := "c2"
	_, err = repo.Update(adaCtx, sk.ID, &skills.UpdateSkillDTO{Content: &content})
	require.NoError(t, err)
	rows = list()
	require.Len(t, rows, 2)
	require.Equal(t, taxonomy.EventSkillUpdated, *rows[1].EventKey)
	require.Contains(t, rows[1].Message, "updated by Ada")

	// A member who opted out of skill activity stops receiving it.
	_, err = svc.SavePreference(ctx, bobID, &projectID, taxonomy.EventSkillCreated, "", false)
	require.NoError(t, err)
	require.NoError(t, repo.Create(adaCtx, &skills.Skill{Name: "probe.two", Description: "d", Content: "c", ProjectID: &projectID}))
	require.Len(t, list(), 2, "Bob suppressed skill.created")

	// A global skill (blueprint pack, superadmin write) has no members to notify.
	require.NoError(t, repo.Create(adaCtx, &skills.Skill{Name: "global.one", Description: "d", Content: "c"}))
	require.Len(t, list(), 2, "a global skill must not announce")

	// A staged proposal is required and actionable for every member, and points
	// at the review inbox rather than a skill page.
	proposalID := uuid.NewString()
	newSkillProposalNotifier(svc).NotifySkillProposal(ctx, projectID, "coding", proposalID, "create", "coding.lesson", 1)
	rows = list()
	require.Len(t, rows, 4, "both members, including the one who opted out of activity")
	for _, row := range rows[2:] {
		require.Equal(t, taxonomy.EventSkillProposalStaged, *row.EventKey)
		require.True(t, row.RequiresAction)
		require.Equal(t, "/skills?status=pending", *row.ActionURL)
		require.Equal(t, proposalID, *row.RelatedResourceID)
		require.Contains(t, row.Message, "coding")
	}
}

// TestSkillProposalQueue_OneRowPerProject pins the queue semantics of the
// staged-proposal notification: one row per project whose title carries the
// depth, reopened by a fresh staging, corrected (not reopened) by a shrinking
// queue, and resolved when the queue empties. One row per proposal produced 106
// action-required items for 99 pending proposals in a real project.
func TestSkillProposalQueue_OneRowPerProject(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "skill_proposal_queue")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID, projectID := uuid.NewString(), uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?, 'Queue Org', now(), now())`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?, 'Queue Project', ?, now(), now())`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)
	memberID := uuid.NewString()
	_, err = db.NewRaw(`INSERT INTO core.user_profiles (id, zitadel_user_id, display_name, created_at, updated_at)
		VALUES (?, ?, 'Ada', now(), now())`, memberID, "zitadel-"+memberID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`INSERT INTO kb.project_memberships (project_id, user_id, role, created_at)
		VALUES (?, ?, 'member', now())`, projectID, memberID).Exec(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := notifications.NewService(notifications.NewRepository(db, log), nil, log)
	notifier := newSkillProposalNotifier(svc)
	resolver := newSkillProposalResolver(svc)

	list := func() []notifications.Notification {
		t.Helper()
		var rows []notifications.Notification
		require.NoError(t, db.NewSelect().
			Model(&rows).
			Where("project_id = ?", projectID).
			Order("created_at ASC", "id ASC").
			Scan(ctx, &rows))
		return rows
	}

	p1, p2, p3 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	notifier.NotifySkillProposal(ctx, projectID, "coding", p1, "create", "coding.alpha", 1)
	rows := list()
	require.Len(t, rows, 1)
	require.Equal(t, "1 skill proposal waiting for review", rows[0].Title)
	require.Equal(t, skillProposalGroupKey(projectID), *rows[0].GroupKey)
	require.True(t, rows[0].RequiresAction)
	createdAt := rows[0].CreatedAt

	notifier.NotifySkillProposal(ctx, projectID, "coding", p2, "patch", "coding.beta", 2)
	rows = list()
	require.Len(t, rows, 1, "a second candidate updates the queue row instead of adding one")
	require.Equal(t, "2 skill proposals waiting for review", rows[0].Title)
	require.Equal(t, p2, *rows[0].RelatedResourceID)
	require.Contains(t, rows[0].Message, "coding.beta")
	require.True(t, rows[0].CreatedAt.Equal(createdAt), "the row keeps its identity and age")
	var details map[string]any
	require.NoError(t, json.Unmarshal(rows[0].Details, &details))
	require.Equal(t, float64(2), details["pending"])

	// A member who read and snoozed the queue is reopened by a fresh staging:
	// a new candidate is a new reason to look.
	_, err = db.NewRaw(`UPDATE kb.notifications
		SET read = true, snoozed_until = now() + interval '1 day'
		WHERE project_id = ?`, projectID).Exec(ctx)
	require.NoError(t, err)
	notifier.NotifySkillProposal(ctx, projectID, "coding", p3, "create", "coding.gamma", 3)
	rows = list()
	require.Len(t, rows, 1)
	require.False(t, rows[0].Read)
	require.Nil(t, rows[0].SnoozedUntil)
	require.Nil(t, rows[0].ActionStatus)

	// A decision that leaves work behind corrects the count without reopening:
	// the queue shrinking is not a new event.
	_, err = db.NewRaw(`UPDATE kb.notifications SET read = true WHERE project_id = ?`, projectID).Exec(ctx)
	require.NoError(t, err)
	require.NoError(t, resolver.ResolveSkillProposal(ctx, projectID, p3, 2))
	rows = list()
	require.Len(t, rows, 1)
	require.Equal(t, "2 skill proposals waiting for review", rows[0].Title)
	require.True(t, rows[0].Read, "a shrinking queue must not clear the member's read mark")
	require.Contains(t, rows[0].Message, "coding.gamma", "a count-only correction keeps the last candidate")
	require.Nil(t, rows[0].ActionStatus)

	// The last decision resolves the row.
	require.NoError(t, resolver.ResolveSkillProposal(ctx, projectID, p3, 0))
	rows = list()
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].ActionStatus)
	require.Equal(t, "resolved", *rows[0].ActionStatus)
}
