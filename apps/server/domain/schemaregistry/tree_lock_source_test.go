package schemaregistry

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The project's type-tree advisory lock key lives in schemas.LockTypeTree, and
// every writer that serializes on it calls that function. #1323 was a lock that
// only one of several call sites spelled, and #1335 consolidated one copy; before
// #1345 three call sites still spelled hashtext(<project_id>) inline. A helper
// that differs between callers in one detail is how a lock stops being a lock, so
// this test fails the moment a fourth spelling appears.
//
// It scans the two packages that own the key — domain/schemas, where the one
// spelling lives, and domain/schemaregistry, whose write paths take it. Advisory
// locks for other keys (agents, graph, extraction, discovery-apply:<id>,
// hashtextextended variants) are correct and live in their own packages, so they
// are not in scope here.
func TestTheProjectTreeLockHasOneSpelling(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "locate this test file")
	domainDir := filepath.Dir(filepath.Dir(file))

	const (
		lockCall   = "pg_advisory_xact_lock("
		projectKey = "pg_advisory_xact_lock(hashtext(?)"
	)
	var lockSites, projectKeySites []string
	for _, pkg := range []string{"schemas", "schemaregistry"} {
		dir := filepath.Join(domainDir, pkg)
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			body, err := os.ReadFile(filepath.Join(dir, name))
			require.NoError(t, err)
			text := string(body)
			if !strings.Contains(text, lockCall) {
				continue
			}
			rel := filepath.Join(pkg, name)
			lockSites = append(lockSites, rel)
			if strings.Contains(text, projectKey) {
				projectKeySites = append(projectKeySites, rel)
			}
		}
	}

	require.Equal(t, []string{filepath.Join("schemas", "type_tree_install.go")}, lockSites,
		"the project's type-tree advisory lock is taken in exactly one place, schemas.LockTypeTree; "+
			"every other caller must call it instead of spelling the key itself (#1345)")
	require.Equal(t, []string{filepath.Join("schemas", "type_tree_install.go")}, projectKeySites,
		"the project-id tree key is spelled hashtext(? only inside schemas.LockTypeTree (#1345)")
}
