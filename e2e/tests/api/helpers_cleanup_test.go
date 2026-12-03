// Package api_test — helpers_cleanup_test.go
//
// Pure unit tests for the org-cleanup status classifier behind deleteOrg.
// These do not touch the server, so they run wherever `go test` runs.
package api_test

import "testing"

func TestClassifyOrgCleanupStatus(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		status     int
		wantRetry  bool
		wantReport bool
	}{
		{"200 ok is quiet", 200, false, false},
		{"202 accepted is quiet", 202, false, false},
		{"204 no content is quiet", 204, false, false},
		{"403 already gone is quiet", 403, false, false},
		{"404 already gone is quiet", 404, false, false},
		{"502 bad gateway is retried and reported", 502, true, true},
		{"500 internal error is retried and reported", 500, true, true},
		{"503 unavailable is retried and reported", 503, true, true},
		{"400 is reported without retry", 400, false, true},
		{"401 is reported without retry", 401, false, true},
		{"409 is reported without retry", 409, false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			retry, report := classifyOrgCleanupStatus(tc.status)
			if retry != tc.wantRetry || report != tc.wantReport {
				t.Fatalf("classifyOrgCleanupStatus(%d) = (retry=%t, report=%t), want (retry=%t, report=%t)",
					tc.status, retry, report, tc.wantRetry, tc.wantReport)
			}
		})
	}
}
