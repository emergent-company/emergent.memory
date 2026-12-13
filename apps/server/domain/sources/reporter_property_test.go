package sources

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// withReporter is the single place the reporter carry-forward rule lives: every
// writer of GitHubIssue and GitHubReviewLane rebuilds the property bag and the
// upsert replaces it, so an identity this delivery cannot see must not erase the
// one an earlier delivery recorded.
func TestWithReporter(t *testing.T) {
	tests := []struct {
		name     string
		existing map[string]any
		login    string
		typ      string
		want     map[string]any
	}{
		{
			name:  "a fresh identity is recorded",
			login: "octocat",
			typ:   "User",
			want:  map[string]any{"reporter": "octocat", "reporter_type": "User"},
		},
		{
			name:  "a bot identity is recorded",
			login: "memory-coding[bot]",
			typ:   "Bot",
			want:  map[string]any{"reporter": "memory-coding[bot]", "reporter_type": "Bot"},
		},
		{
			name:     "an absent login keeps the recorded reporter and type",
			existing: map[string]any{"reporter": "octocat", "reporter_type": "User"},
			want:     map[string]any{"reporter": "octocat", "reporter_type": "User"},
		},
		{
			name:     "a login without a type keeps the recorded type",
			existing: map[string]any{"reporter": "octocat", "reporter_type": "User"},
			login:    "hubot",
			want:     map[string]any{"reporter": "hubot", "reporter_type": "User"},
		},
		{
			name:     "a new identity wins over the recorded one",
			existing: map[string]any{"reporter": "octocat", "reporter_type": "User"},
			login:    "memory-coding[bot]",
			typ:      "Bot",
			want:     map[string]any{"reporter": "memory-coding[bot]", "reporter_type": "Bot"},
		},
		{
			name:  "a login with surrounding spaces is trimmed",
			login: "  octocat  ",
			typ:   " User ",
			want:  map[string]any{"reporter": "octocat", "reporter_type": "User"},
		},
		{
			name: "a type without a login records nothing",
			typ:  "Bot",
			want: map[string]any{},
		},
		{
			// The helper records a type only alongside a login, so an incoherent
			// type-without-login delivery leaves the recorded pair intact instead
			// of pairing the old login with the new type.
			name:     "a type without a login keeps the recorded pair",
			existing: map[string]any{"reporter": "octocat", "reporter_type": "User"},
			typ:      "Bot",
			want:     map[string]any{"reporter": "octocat", "reporter_type": "User"},
		},
		{
			name:     "an identity-less delivery leaves a fresh bag untouched",
			existing: map[string]any{"repo": "acme/repo"},
			want:     map[string]any{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			props := map[string]any{"repo": "acme/repo"}
			withReporter(props, tc.existing, tc.login, tc.typ)

			for _, key := range []string{"reporter", "reporter_type"} {
				got, ok := props[key]
				want, wantOK := tc.want[key]
				require.Equal(t, wantOK, ok, "%s presence", key)
				require.Equal(t, want, got, "%s value", key)
			}
			// The rule reads the earlier bag, never writes it: a caller may still
			// be holding it for another purpose.
			require.Equal(t, "acme/repo", props["repo"])
		})
	}
}

// TestWithReporterDoesNotMutateExisting pins that carry-forward is a read of the
// earlier property bag, so a caller that keeps the object around cannot have its
// source of truth rewritten underneath it.
func TestWithReporterDoesNotMutateExisting(t *testing.T) {
	existing := map[string]any{"reporter": "octocat", "reporter_type": "User"}
	props := map[string]any{}

	withReporter(props, existing, "", "")

	require.Equal(t, "octocat", props["reporter"])
	require.Equal(t, "User", props["reporter_type"])
	require.Equal(t, "octocat", existing["reporter"])
	require.Equal(t, "User", existing["reporter_type"])
}

func TestObjectProperties(t *testing.T) {
	require.Nil(t, objectProperties(nil), "a missing object has no property bag")

	bag := map[string]any{"reporter": "octocat"}
	require.Equal(t, bag, objectProperties(&graph.GraphObject{Properties: bag}))
}
