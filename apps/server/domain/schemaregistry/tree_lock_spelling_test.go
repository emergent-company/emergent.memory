package schemaregistry

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// projectIDTreeLock matches the one expression that spells the project-id
// type-tree lock key: pg_advisory_xact_lock(hashtext(?)) bound to projectID.
// pg_advisory_xact_lock for OTHER keys (agents, graph, extraction,
// discovery-apply:<id>, and the hashtextextended variants) deliberately does not
// match: those lock different keys, they are not copies of this one.
var projectIDTreeLock = regexp.MustCompile("pg_advisory_xact_lock\\(hashtext\\(\\?\\)\\)`,\\s*projectID\\)")

// TestProjectIDTreeLockHasOneSpelling pins #1345: the project-id tree lock is
// spelled once, by schemas.LockTypeTree, and every registry-side caller delegates
// to it. #1323 was a helper that differed between callers in one detail — a second
// spelling is that drift waiting to happen.
func TestProjectIDTreeLockHasOneSpelling(t *testing.T) {
	const domain = ".."
	const wantFile = "schemas/type_tree_install.go"

	var sites []string
	err := filepath.WalkDir(domain, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(domain, path)
		if err != nil {
			return err
		}
		if projectIDTreeLock.Match(body) {
			sites = append(sites, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan apps/server/domain for the project-id tree lock: %v", err)
	}
	if len(sites) != 1 || sites[0] != wantFile {
		t.Fatalf("project-id tree lock spelled in %v, want only %q (delegate to schemas.LockTypeTree)", sites, wantFile)
	}
}
