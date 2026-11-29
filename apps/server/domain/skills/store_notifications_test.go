package skills

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestRepository_CreateAnnouncesOneEvent pins the insert hook: one announcement
// per create, carrying the new skill's identity.
func TestRepository_CreateAnnouncesOneEvent(t *testing.T) {
	db := connectTestDB(t)
	n := &recordingNotifier{}
	repo := NewRepository(db, slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithEmbedder(&fakeEmbedder{vec: testVector()}), WithNotifier(n))
	_, projectID := seedProject(t, db)

	sk := &Skill{Name: "coding.announce-" + uuid.NewString(), Description: "d", Content: "c", ProjectID: &projectID}
	require.NoError(t, repo.Create(context.Background(), sk))

	require.Len(t, n.events, 1)
	require.Equal(t, SkillEventCreated, n.events[0].EventKey)
	require.Equal(t, sk.ID.String(), n.events[0].SkillID)
	require.Equal(t, []string{projectID}, n.projects)
}

// TestRepository_UpdateAnnouncesOncePerCall pins the single exit of Update. The
// method has three write shapes — description changed with an embedding,
// description changed without one, and a plain update — and each must announce
// exactly one event, never zero and never two.
func TestRepository_UpdateAnnouncesOncePerCall(t *testing.T) {
	db := connectTestDB(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, projectID := seedProject(t, db)

	// With an embedder: a description change takes the embedding branch.
	n := &recordingNotifier{}
	repo := NewRepository(db, log, WithEmbedder(&fakeEmbedder{vec: testVector()}), WithNotifier(n))
	sk := &Skill{Name: "coding.update-" + uuid.NewString(), Description: "d1", Content: "c1", ProjectID: &projectID}
	require.NoError(t, repo.Create(ctx, sk))
	n.events = nil // ignore the create

	desc := "d2"
	_, err := repo.Update(ctx, sk.ID, &UpdateSkillDTO{Description: &desc})
	require.NoError(t, err)
	require.Len(t, n.events, 1, "description change with an embedding announces once")
	require.Equal(t, SkillEventUpdated, n.events[0].EventKey)

	content := "c2"
	_, err = repo.Update(ctx, sk.ID, &UpdateSkillDTO{Content: &content})
	require.NoError(t, err)
	require.Len(t, n.events, 2, "a plain update announces once more")

	// Without an embedder: a description change takes the clear-embedding branch.
	n2 := &recordingNotifier{}
	repo2 := NewRepository(db, log, WithNotifier(n2))
	sk2 := &Skill{Name: "coding.update-nov-" + uuid.NewString(), Description: "d1", Content: "c1", ProjectID: &projectID}
	require.NoError(t, repo2.Create(ctx, sk2))
	n2.events = nil

	desc2 := "d2"
	_, err = repo2.Update(ctx, sk2.ID, &UpdateSkillDTO{Description: &desc2})
	require.NoError(t, err)
	require.Len(t, n2.events, 1, "description change without an embedding announces once")
}
