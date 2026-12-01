package chat_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"

	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// ChatLifecycleSuite exercises the archive/unarchive/delete HTTP surface through
// the full in-process server (auth middleware + route table + handler) to prove
// the lifecycle operations are member-scoped (chat:use, not chat:admin), apply
// the owner-or-shared predicate, and that the list includeArchived query
// parameter is forwarded into the repository.
type ChatLifecycleSuite struct {
	testutil.BaseSuite

	// userBID is the user_profiles.id of a second org member who is NOT the
	// owner of the seeded conversations (the foreign caller).
	userBID string
}

func TestChatLifecycleSuite(t *testing.T) {
	suite.Run(t, new(ChatLifecycleSuite))
}

func (s *ChatLifecycleSuite) SetupSuite() {
	s.SetDBSuffix("chat_lifecycle")
	s.BaseSuite.SetupSuite()
}

func (s *ChatLifecycleSuite) SetupTest() {
	s.BaseSuite.SetupTest()

	s.userBID = "00000000-0000-0000-0000-00000000c0ff"
	s.Require().NoError(testutil.CreateTestUser(s.Ctx, s.DB(), testutil.TestUser{
		ID:            s.userBID,
		ZitadelUserID: "e2e-chat-lifecycle-b",
		Email:         "lifecycle-b@test.local",
		Scopes:        []string{"chat:use", "chat:admin"},
	}))
	s.Require().NoError(testutil.CreateTestOrgMembership(s.Ctx, s.DB(), s.OrgID, s.userBID, "member"))
}

// seedOwnedConversation inserts a private conversation owned by ownerID and
// returns its id string.
func (s *ChatLifecycleSuite) seedOwnedConversation(ownerID string) string {
	convID := uuid.New()
	_, err := s.DB().NewRaw(`
		INSERT INTO kb.chat_conversations (id, title, project_id, is_private, owner_user_id, created_at, updated_at)
		VALUES (?, ?, ?, true, ?, NOW(), NOW())
	`, convID, "owner-secret", s.ProjectID, ownerID).Exec(s.Ctx)
	s.Require().NoError(err)
	return convID.String()
}

// seedSharedConversation inserts a project-shared (is_private=false)
// conversation owned by ownerID. Under the owner-or-shared predicate any member
// of the same project may read and mutate it, even when they are not the owner.
func (s *ChatLifecycleSuite) seedSharedConversation(ownerID string) string {
	convID := uuid.New()
	_, err := s.DB().NewRaw(`
		INSERT INTO kb.chat_conversations (id, title, project_id, is_private, owner_user_id, created_at, updated_at)
		VALUES (?, ?, ?, false, ?, NOW(), NOW())
	`, convID, "member-shared", s.ProjectID, ownerID).Exec(s.Ctx)
	s.Require().NoError(err)
	return convID.String()
}

// conversationArchived reads the persisted archive state for a conversation id.
func (s *ChatLifecycleSuite) conversationArchived(id string) bool {
	var archived bool
	err := s.DB().NewRaw(`SELECT is_archived FROM kb.chat_conversations WHERE id = ?::uuid`, id).Scan(s.Ctx, &archived)
	s.Require().NoError(err)
	return archived
}

// conversationTitle reads the persisted title for a conversation id.
func (s *ChatLifecycleSuite) conversationTitle(id string) string {
	var title string
	err := s.DB().NewRaw(`SELECT title FROM kb.chat_conversations WHERE id = ?::uuid`, id).Scan(s.Ctx, &title)
	s.Require().NoError(err)
	return title
}

// conversationExists reports whether a conversation row is still present, used
// to prove a blocked delete was a no-op rather than merely absent from a read.
func (s *ChatLifecycleSuite) conversationExists(id string) bool {
	var count int
	err := s.DB().NewRaw(`SELECT count(*) FROM kb.chat_conversations WHERE id = ?::uuid`, id).Scan(s.Ctx, &count)
	s.Require().NoError(err)
	return count > 0
}

// TestArchiveUnarchiveHandler covers task 3.2: owner archives/unarchives (200),
// the archive state round-trips through the read path, and a foreign member
// archiving another user's private conversation receives 404.
func (s *ChatLifecycleSuite) TestArchiveUnarchiveHandler() {
	ownerToken := "e2e-test-user"
	foreignToken := "e2e-chat-lifecycle-b"

	convID := s.seedOwnedConversation(testutil.AdminUser.ID)

	resp := s.Client.POST("/api/chat/"+convID+"/archive",
		testutil.WithAuth(ownerToken), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, resp.StatusCode,
		"owner archive must be 200, got %d: %s", resp.StatusCode, resp.String())

	got := s.Client.GET("/api/chat/"+convID,
		testutil.WithAuth(ownerToken), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, got.StatusCode)
	s.Require().Contains(got.String(), `"isArchived":true`,
		"archived conversation must expose isArchived=true: %s", got.String())

	resp = s.Client.POST("/api/chat/"+convID+"/unarchive",
		testutil.WithAuth(ownerToken), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, resp.StatusCode,
		"owner unarchive must be 200, got %d: %s", resp.StatusCode, resp.String())

	got = s.Client.GET("/api/chat/"+convID,
		testutil.WithAuth(ownerToken), testutil.WithProjectID(s.ProjectID))
	s.Require().Contains(got.String(), `"isArchived":false`,
		"unarchived conversation must expose isArchived=false: %s", got.String())

	// Foreign member archiving another user's private conversation → 404.
	foreignConv := s.seedOwnedConversation(testutil.AdminUser.ID)
	resp = s.Client.POST("/api/chat/"+foreignConv+"/archive",
		testutil.WithAuth(foreignToken), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusNotFound, resp.StatusCode,
		"foreign member must get 404 archiving another user's private conversation, got %d: %s",
		resp.StatusCode, resp.String())
}

// TestListIncludeArchivedForwarding covers task 3.3: the includeArchived query
// parameter is forwarded into the list, defaults to false, and "false" matches
// the default-exclude behaviour.
func (s *ChatLifecycleSuite) TestListIncludeArchivedForwarding() {
	token := "e2e-test-user"

	active := s.seedOwnedConversation(testutil.AdminUser.ID)
	archived := s.seedOwnedConversation(testutil.AdminUser.ID)
	resp := s.Client.POST("/api/chat/"+archived+"/archive",
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, resp.StatusCode)

	// Default list excludes archived.
	list := s.Client.GET("/api/chat/conversations",
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, list.StatusCode)
	s.Require().Contains(list.String(), active, "active conversation must be listed by default")
	s.Require().NotContains(list.String(), archived, "archived conversation must be excluded by default")

	// includeArchived=true includes both.
	list = s.Client.GET("/api/chat/conversations?includeArchived=true",
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, list.StatusCode)
	s.Require().Contains(list.String(), active)
	s.Require().Contains(list.String(), archived, "includeArchived=true must include archived conversations")

	// includeArchived=false matches default (excluded).
	list = s.Client.GET("/api/chat/conversations?includeArchived=false",
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, list.StatusCode)
	s.Require().NotContains(list.String(), archived, "includeArchived=false must exclude archived conversations")
}

// TestNonAdminReachesLifecycleRoutes covers task 3.4: a project member with only
// chat:use (no chat:admin) reaches archive, unarchive, and delete — proving the
// DELETE route moved out of the chat:admin subgroup — and the delete handler
// still fails closed (404) for a foreign conversation.
func (s *ChatLifecycleSuite) TestNonAdminReachesLifecycleRoutes() {
	token := "emt_lifecycle_use_only"
	s.Require().NoError(testutil.CreateTestAPIToken(s.Ctx, s.DB(),
		testutil.AdminUser.ID, token, []string{"chat:use"}, s.ProjectID))

	convID := s.seedOwnedConversation(testutil.AdminUser.ID)

	resp := s.Client.POST("/api/chat/"+convID+"/archive",
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, resp.StatusCode,
		"chat:use-only caller must reach archive (not the admin gate), got %d: %s",
		resp.StatusCode, resp.String())

	resp = s.Client.POST("/api/chat/"+convID+"/unarchive",
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, resp.StatusCode,
		"chat:use-only caller must reach unarchive (not the admin gate), got %d: %s",
		resp.StatusCode, resp.String())

	resp = s.Client.DELETE("/api/chat/"+convID,
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, resp.StatusCode,
		"chat:use-only caller must reach delete (not the admin gate), got %d: %s",
		resp.StatusCode, resp.String())

	// Deleted conversation is gone.
	got := s.Client.GET("/api/chat/"+convID,
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusNotFound, got.StatusCode,
		"deleted conversation must be gone, got %d: %s", got.StatusCode, got.String())

	// Foreign conversation still 404 for a chat:use-only caller.
	foreignConv := s.seedOwnedConversation(s.userBID)
	resp = s.Client.DELETE("/api/chat/"+foreignConv,
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusNotFound, resp.StatusCode,
		"delete of a foreign private conversation must be 404, got %d: %s",
		resp.StatusCode, resp.String())
}

// TestMemberCanRenameConversation covers issue #1723: rename is a member action
// (chat:use), not an admin one, so the device credential — whose agents:read
// expands to chat:use — can rename the conversation it is looking at. A
// chat:use-only caller renames a project-shared conversation (200, title
// persisted) and still fails closed (404, title untouched) on another user's
// private conversation.
func (s *ChatLifecycleSuite) TestMemberCanRenameConversation() {
	token := "emt_lifecycle_rename"
	s.Require().NoError(testutil.CreateTestAPIToken(s.Ctx, s.DB(),
		testutil.AdminUser.ID, token, []string{"chat:use"}, s.ProjectID))

	shared := s.seedSharedConversation(s.userBID)
	resp := s.Client.PATCH("/api/chat/"+shared,
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID),
		testutil.WithJSONBody(map[string]any{"title": "Renamed from the chats list"}))
	s.Require().Equal(http.StatusOK, resp.StatusCode,
		"chat:use-only caller must reach rename (not the admin gate), got %d: %s",
		resp.StatusCode, resp.String())
	s.Require().Equal("Renamed from the chats list", s.conversationTitle(shared),
		"rename must persist the new title")

	// The private conversation of another user stays unreachable: 404 and no
	// title change, so the predicate is enforced rather than merely hidden.
	private := s.seedOwnedConversation(s.userBID)
	resp = s.Client.PATCH("/api/chat/"+private,
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID),
		testutil.WithJSONBody(map[string]any{"title": "hijacked"}))
	s.Require().Equal(http.StatusNotFound, resp.StatusCode,
		"renaming a foreign private conversation must be 404, got %d: %s",
		resp.StatusCode, resp.String())
	s.Require().Equal("owner-secret", s.conversationTitle(private),
		"a blocked rename must leave the foreign private title untouched")
}

// TestNonOwnerMemberSharedConversationLifecycle covers the spec's
// "Member with access can delete" scenario end to end: a non-owner project
// member acting on a project-shared (is_private=false) conversation owned by
// another user may archive, unarchive, and permanently delete it under the
// owner-or-shared predicate. The private counterpart proves the predicate is
// still enforced: the same non-owner gets 404 and, crucially, the blocked
// operations leave the row untouched (is_archived stays false).
func (s *ChatLifecycleSuite) TestNonOwnerMemberSharedConversationLifecycle() {
	// testutil.AdminUser is a member of s.OrgID/s.ProjectID but is NOT the
	// owner of the conversation seeded below — the non-owner project member.
	token := "e2e-test-user"
	shared := s.seedSharedConversation(s.userBID)

	// Archive a shared conversation the caller does not own → 200.
	resp := s.Client.POST("/api/chat/"+shared+"/archive",
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, resp.StatusCode,
		"non-owner member must be able to archive a shared conversation, got %d: %s",
		resp.StatusCode, resp.String())
	s.Require().True(s.conversationArchived(shared), "shared conversation must persist archive state")

	got := s.Client.GET("/api/chat/"+shared,
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, got.StatusCode)
	s.Require().Contains(got.String(), `"isArchived":true`)

	// Unarchive the shared conversation the caller does not own → 200.
	resp = s.Client.POST("/api/chat/"+shared+"/unarchive",
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, resp.StatusCode,
		"non-owner member must be able to unarchive a shared conversation, got %d: %s",
		resp.StatusCode, resp.String())
	s.Require().False(s.conversationArchived(shared), "unarchive must clear the archive state")

	// Delete the shared conversation the caller does not own → 200, gone.
	resp = s.Client.DELETE("/api/chat/"+shared,
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusOK, resp.StatusCode,
		"non-owner member must be able to delete a shared conversation, got %d: %s",
		resp.StatusCode, resp.String())
	got = s.Client.GET("/api/chat/"+shared,
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusNotFound, got.StatusCode,
		"deleted shared conversation must be gone, got %d: %s", got.StatusCode, got.String())

	// Private conversation owned by the other user: a non-owner member must
	// fail closed with 404, and the blocked ops must not mutate the row.
	private := s.seedOwnedConversation(s.userBID)
	resp = s.Client.POST("/api/chat/"+private+"/archive",
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusNotFound, resp.StatusCode,
		"non-owner member archiving a foreign private conversation must be 404, got %d: %s",
		resp.StatusCode, resp.String())
	resp = s.Client.DELETE("/api/chat/"+private,
		testutil.WithAuth(token), testutil.WithProjectID(s.ProjectID))
	s.Require().Equal(http.StatusNotFound, resp.StatusCode,
		"non-owner member deleting a foreign private conversation must be 404, got %d: %s",
		resp.StatusCode, resp.String())
	s.Require().False(s.conversationArchived(private),
		"a blocked archive must leave the foreign private conversation unarchived")
	s.Require().True(s.conversationExists(private),
		"a blocked delete must leave the foreign private conversation in place")
}
