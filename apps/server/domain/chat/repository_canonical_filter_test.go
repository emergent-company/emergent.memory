package chat_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/chat"
)

// TestRepositoryListConversationsByCanonicalID pins the object filter: a
// canonical-id query returns exactly the conversation linked to that object,
// with the same project/owner/archive predicates as the unfiltered list. The
// object page depends on this because it cannot page a busy project's whole
// conversation list to find one older object chat.
func TestRepositoryListConversationsByCanonicalID(t *testing.T) {
	env := newRepoEnv(t)
	canonical := uuid.New()
	otherCanonical := uuid.New()

	insert := func(canonicalID *uuid.UUID, title string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		_, err := env.db.DB.NewRaw(`
			INSERT INTO kb.chat_conversations (id, title, project_id, is_private, owner_user_id, canonical_id, created_at, updated_at)
			VALUES (?, ?, ?, false, ?, ?, NOW(), NOW())
		`, id, title, env.projectID, env.ownerID, canonicalID).Exec(env.ctx)
		require.NoError(t, err)
		return id
	}

	linked := insert(&canonical, "object chat")
	insert(&otherCanonical, "another object chat")
	insert(nil, "plain chat")

	list := func(includeArchived bool) *chat.ListConversationsResult {
		t.Helper()
		res, err := env.repo.ListConversations(env.ctx, chat.ListConversationsParams{
			ProjectID:       env.projectID,
			OwnerUserID:     &env.ownerID,
			Limit:           10,
			IncludeArchived: includeArchived,
			CanonicalID:     canonical.String(),
		})
		require.NoError(t, err)
		return res
	}

	res := list(false)
	require.Len(t, res.Conversations, 1, "the canonical filter must return only the linked conversation")
	require.Equal(t, linked, res.Conversations[0].ID)
	require.Equal(t, 1, res.Total)

	// Archive state still applies: a hidden object chat is only returned when the
	// caller opts in (the object page does, so its Archived marker can show).
	_, err := env.db.DB.NewRaw(`UPDATE kb.chat_conversations SET is_archived = true WHERE id = ?`, linked).Exec(env.ctx)
	require.NoError(t, err)
	require.Empty(t, list(false).Conversations)
	require.Len(t, list(true).Conversations, 1)
}
