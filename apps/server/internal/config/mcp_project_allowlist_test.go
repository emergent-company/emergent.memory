package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMCPProjectAllowlistNormalize pins the deployment boundary for issue #2035:
// the allowlist accepts comma- or whitespace-separated UUIDs, canonicalizes
// case, drops duplicates and preserves order, and a non-UUID entry is a hard
// error rather than a silently different (or silently empty) gate.
func TestMCPProjectAllowlistNormalize(t *testing.T) {
	const (
		a = "11111111-1111-1111-1111-111111111111"
		b = "22222222-2222-2222-2222-222222222222"
	)

	t.Run("empty stays unrestricted", func(t *testing.T) {
		m := MCPConfig{}
		require.NoError(t, m.Normalize())
		require.Empty(t, m.AllowedProjectIDs())
	})

	t.Run("blank is empty", func(t *testing.T) {
		m := MCPConfig{ProjectAllowlist: "  ,  "}
		require.NoError(t, m.Normalize())
		require.Empty(t, m.ProjectAllowlist)
		require.Empty(t, m.AllowedProjectIDs())
	})

	t.Run("comma and whitespace are both separators", func(t *testing.T) {
		m := MCPConfig{ProjectAllowlist: " " + a + " ,\n" + b + " "}
		require.NoError(t, m.Normalize())
		require.Equal(t, []string{a, b}, m.AllowedProjectIDs())
		require.Equal(t, a+","+b, m.ProjectAllowlist)
	})

	t.Run("uppercase canonicalizes and duplicates collapse", func(t *testing.T) {
		upper := "AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA"
		lower := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		m := MCPConfig{ProjectAllowlist: upper + "," + lower}
		require.NoError(t, m.Normalize())
		require.Equal(t, []string{lower}, m.AllowedProjectIDs())
	})

	t.Run("non-UUID entry fails startup", func(t *testing.T) {
		m := MCPConfig{ProjectAllowlist: a + ",not-a-project"}
		require.Error(t, m.Normalize())
		require.Contains(t, m.Normalize().Error(), "MCP_PROJECT_ALLOWLIST")
	})

	t.Run("accessor on an unvalidated config is unrestricted", func(t *testing.T) {
		m := MCPConfig{ProjectAllowlist: "not-a-project"}
		require.Empty(t, m.AllowedProjectIDs())
	})
}
