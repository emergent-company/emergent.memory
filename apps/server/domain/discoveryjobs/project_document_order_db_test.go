package discoveryjobs_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/discoveryjobs"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TestProjectDocumentIDsPrefersUnseenAndRotates is issue #1795: a project-wide
// discovery run must not keep returning the same newest N documents. Never
// discovered documents come first (newest first among them); once a completed
// job has covered a document its last coverage time places it after unseen
// documents, rotating the corpus on repeated runs. Failed and cancelled runs
// cover nothing, so their documents stay preferred.
func TestProjectDocumentIDsPrefersUnseenAndRotates(t *testing.T) {
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "discoveryjobs_project_documents")
	t.Cleanup(testDB.Close)
	require.NoError(t, testutil.TruncateTables(ctx, testDB.DB))
	require.NoError(t, testutil.SetupTestFixtures(ctx, testDB.DB))

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	require.NoError(t, testutil.SetupFullTestProject(ctx, testDB.DB, orgID, projectID))
	projectUUID := uuid.MustParse(projectID)

	base := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	mime := "text/plain"
	seedDoc := func(name string, createdAt time.Time) uuid.UUID {
		id := uuid.New()
		filename := name + ".txt"
		content := "content of " + name
		require.NoError(t, testutil.CreateTestDocumentWithTimestamp(ctx, testDB.DB, testutil.TestDocument{
			ID:        id.String(),
			ProjectID: projectID,
			Filename:  &filename,
			MimeType:  &mime,
			Content:   &content,
		}, createdAt))
		return id
	}

	newest := seedDoc("newest", base.Add(4*time.Hour))
	second := seedDoc("second", base.Add(3*time.Hour))
	third := seedDoc("third", base.Add(2*time.Hour))
	oldest := seedDoc("oldest", base.Add(1*time.Hour))

	repo := discoveryjobs.NewRepository(testDB.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	insertJob := func(status string, ids []uuid.UUID, completedAt *time.Time) {
		t.Helper()
		docIDs := make([]string, len(ids))
		for i, id := range ids {
			docIDs[i] = id.String()
		}
		job := &discoveryjobs.DiscoveryJob{
			ID:             uuid.New(),
			OrganizationID: uuid.MustParse(orgID),
			ProjectID:      projectUUID,
			Status:         status,
			Config:         discoveryjobs.JSONMap{"document_ids": docIDs},
			CompletedAt:    completedAt,
			CreatedAt:      base,
		}
		require.NoError(t, repo.Create(ctx, job))
	}
	at := func(offset time.Duration) *time.Time {
		ts := base.Add(offset)
		return &ts
	}

	// No coverage yet: newest first, as before.
	got, err := repo.ProjectDocumentIDs(ctx, projectUUID, 2)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{newest, second}, got)

	// A completed run covered the newest document; unseen documents take its
	// place at the head of the next run.
	insertJob(discoveryjobs.StatusCompleted, []uuid.UUID{newest}, at(5*time.Hour))
	got, err = repo.ProjectDocumentIDs(ctx, projectUUID, 2)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{second, third}, got)

	// A failed or cancelled run covers nothing: its documents stay preferred.
	insertJob(discoveryjobs.StatusFailed, []uuid.UUID{second}, nil)
	insertJob(discoveryjobs.StatusCancelled, []uuid.UUID{third}, nil)
	got, err = repo.ProjectDocumentIDs(ctx, projectUUID, 2)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{second, third}, got)

	// Another completed run covers the second document; the two remaining
	// unseen documents come next.
	insertJob(discoveryjobs.StatusCompleted, []uuid.UUID{second}, at(6*time.Hour))
	got, err = repo.ProjectDocumentIDs(ctx, projectUUID, 2)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{third, oldest}, got)

	// The last completed run covers the tail. Every document is now seen, so
	// ordering falls back to least-recently-discovered first: the corpus rotates
	// instead of pinning the newest documents.
	insertJob(discoveryjobs.StatusCompleted, []uuid.UUID{third, oldest}, at(7*time.Hour))
	got, err = repo.ProjectDocumentIDs(ctx, projectUUID, 2)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{newest, second}, got)

	all, err := repo.ProjectDocumentIDs(ctx, projectUUID, 0)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{newest, second, third, oldest}, all,
		"ties on the last coverage time break by newest document first")

	total, err := repo.CountProjectDocuments(ctx, projectUUID)
	require.NoError(t, err)
	require.Equal(t, 4, total)
}
