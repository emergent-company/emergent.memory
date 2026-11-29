package schemaregistry

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestRegistryLiveReadsCarryTheSupersededPredicate is the lint half of task 2.11:
// every raw query in this file that reads the live registry table must carry the
// live-row predicate, so a new list/count/resolve query added without it fails a
// test rather than silently surfacing a retired type. Reads of the versions
// table (`..._versions`) are historical and deliberately excluded: a version row
// keeps the spelling in force when it was written.
//
// The check reads the source rather than the database because its subject is the
// set of queries, including ones no test data happens to exercise. It fails open
// if it can no longer find a query, with an explicit stale-detector failure, so a
// refactor that removes the literal cannot quietly disable the guard.
func TestRegistryLiveReadsCarryTheSupersededPredicate(t *testing.T) {
	src, err := os.ReadFile("repository.go")
	if err != nil {
		t.Fatalf("read repository.go: %v", err)
	}

	liveTable := regexp.MustCompile(`kb\.project_object_schema_registry([^_]|$)`)
	segments := strings.Split(string(src), "`")

	checked := 0
	for i := 1; i < len(segments); i += 2 { // odd indices are raw string literals
		query := segments[i]
		if !liveTable.MatchString(query) {
			continue
		}
		checked++
		if !strings.Contains(query, "superseded_at IS NULL") {
			t.Errorf("query reads kb.project_object_schema_registry without superseded_at IS NULL:\n%s", query)
		}
	}
	if checked == 0 {
		t.Fatal("detector found no live registry query in repository.go; update the lint to match the current query shape")
	}
}
