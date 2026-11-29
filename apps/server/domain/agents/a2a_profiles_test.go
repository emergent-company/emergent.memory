package agents

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The selected profile travels on message.metadata; a bare message is the
// default build profile.
func TestA2AProfileFromMetadata(t *testing.T) {
	cases := []struct {
		name     string
		metadata map[string]any
		want     string
	}{
		{"nil", nil, ""},
		{"absent", map[string]any{"skillId": "coding"}, ""},
		{"selected", map[string]any{a2aProfileMetadataKey: ProfilePlanID}, ProfilePlanID},
		{"trimmed", map[string]any{a2aProfileMetadataKey: "  plan  "}, ProfilePlanID},
		{"wrong type", map[string]any{a2aProfileMetadataKey: 42}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, a2aProfileFromMetadata(tc.metadata))
		})
	}
}

// A client learns the selectable profiles from the skill card; a definition
// without one publishes exactly the card it published before.
func TestAgentDefinitionToSkillAdvertisesProfiles(t *testing.T) {
	workspace := AgentDefinitionToSkill(workspaceDef())
	require.NotNil(t, workspace.Metadata, "a workspace skill must advertise its profiles")
	advertised, ok := workspace.Metadata[A2AProfileMetadataKey].([]A2ASkillProfile)
	require.True(t, ok, "profiles metadata = %T, want []A2ASkillProfile", workspace.Metadata[A2AProfileMetadataKey])
	require.Len(t, advertised, 1)
	assert.Equal(t, ProfilePlanID, advertised[0].ID)
	assert.NotEmpty(t, advertised[0].Label)

	plain := AgentDefinitionToSkill(&AgentDefinition{Name: "review"})
	assert.Nil(t, plain.Metadata, "a workspace-less skill must not gain a metadata key")
}

// The streaming path — the one `memory acp` uses — resolves the requested
// profile before it creates a run or reaches the executor: an unknown one is a
// client error, never a silent build fallback.
func TestStreamNewTask_UnknownProfile_Returns400(t *testing.T) {
	rootDriver.reset()
	repo := newRootCaptureRepository(t)
	h := &A2AHandler{repo: repo, executor: disabledExecutor(), log: testAgentLogger()}

	c, rec := newStreamContext(http.MethodPost, "/message:stream")
	err := h.streamNewTask(c, "proj-1", "user-1", "hello", "", "", "no-such-profile")
	require.NoError(t, err)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	env := mustA2AErr(t, rec)
	assert.Equal(t, "INVALID_ARGUMENT", env.Error.Details[0].Reason)
	assert.Contains(t, env.Error.Message, "no-such-profile")
}
