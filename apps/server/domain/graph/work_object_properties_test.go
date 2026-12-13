package graph

import "testing"

func TestWorkObjectHeadCarriesProperties(t *testing.T) {
	head := workObjectHead(&GraphObject{Type: "GitHubReviewLane", Properties: map[string]any{"repo": "acme/repo"}})
	if head.Properties["repo"] != "acme/repo" {
		t.Fatalf("properties = %#v", head.Properties)
	}
}

func TestReviewVerdictStatusMapsOnlyTheClosedSet(t *testing.T) {
	for verdict, want := range map[string]string{
		"MERGE":             ReviewVerdictApproved,
		" merge ":           ReviewVerdictApproved,
		"CHANGES_REQUESTED": ReviewVerdictChangesRequested,
		"changes_requested": ReviewVerdictChangesRequested,
	} {
		got, ok := reviewVerdictStatus(verdict)
		if !ok || got != want {
			t.Fatalf("reviewVerdictStatus(%q) = (%q, %v), want (%q, true)", verdict, got, ok, want)
		}
	}
	for _, verdict := range []string{"", "PENDING", "APPROVE"} {
		if _, ok := reviewVerdictStatus(verdict); ok {
			t.Fatalf("reviewVerdictStatus(%q) accepted a token outside the closed set", verdict)
		}
	}
}

func TestPropertyValuesEqualComparesJSONDecodedValues(t *testing.T) {
	if !propertyValuesEqual("abc", "abc") {
		t.Fatal("equal strings did not compare equal")
	}
	if !propertyValuesEqual(float64(7), 7) {
		t.Fatal("json number and int literal did not compare equal")
	}
	if propertyValuesEqual("abc", "abd") {
		t.Fatal("different strings compared equal")
	}
}
