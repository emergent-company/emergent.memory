package main

import (
	"context"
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
	newSkillProposalNotifier(svc).NotifySkillProposal(ctx, projectID, "coding", proposalID, "create", "coding.lesson")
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
