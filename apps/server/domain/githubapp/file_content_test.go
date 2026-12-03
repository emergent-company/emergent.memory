package githubapp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestGetFileContentUsesRawMediaTypeAndRef pins the contents-API read the review
// tool relies on: the raw media type (so a file over the inline-encode limit is
// still returned whole), the reviewed commit as ref, and per-segment path
// escaping.
func TestGetFileContentUsesRawMediaTypeAndRef(t *testing.T) {
	const head = "cccccccccccccccccccccccccccccccccccccccc"
	var seenAccept, seenPath, seenRef, seenAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAccept = r.Header.Get("Accept")
		seenPath = r.URL.EscapedPath()
		seenRef = r.URL.Query().Get("ref")
		seenAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("hello\nworld\n"))
	}))
	defer server.Close()

	c := NewClient(server.URL, "ghs_test", server.Client())
	content, err := c.GetFileContent(context.Background(), "owner/repo", "docs/a b.txt", head)
	if err != nil {
		t.Fatalf("GetFileContent: %v", err)
	}
	if got, want := seenPath, "/repos/owner/repo/contents/docs/a%20b.txt"; got != want {
		t.Fatalf("request path = %q, want %q", got, want)
	}
	if seenAccept != "application/vnd.github.raw" {
		t.Fatalf("accept = %q, want the raw media type", seenAccept)
	}
	if seenRef != head {
		t.Fatalf("ref = %q, want the reviewed head", seenRef)
	}
	if seenAuth != "Bearer ghs_test" {
		t.Fatalf("authorization = %q", seenAuth)
	}
	if string(content.Data) != "hello\nworld\n" || content.Size != len(content.Data) || content.TooLarge {
		t.Fatalf("content = %#v", content)
	}
}

// TestGetFileContentRefusesNonRepositoryPaths keeps a path from the diff listing
// from becoming a request for somewhere else.
func TestGetFileContentRefusesNonRepositoryPaths(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "ghs_test", nil)
	for _, path := range []string{"", " ", "/", "../etc/passwd", "pkg/../../etc/passwd", "a//b", "a/./b"} {
		if _, err := c.GetFileContent(context.Background(), "owner/repo", path, "sha"); err == nil {
			t.Fatalf("path %q was accepted", path)
		}
	}
}

// TestGetFileContentReportsAPIError keeps GitHub's status and message instead of
// a body that might be a raw file.
func TestGetFileContentReportsAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	}))
	defer server.Close()

	c := NewClient(server.URL, "ghs_test", server.Client())
	_, err := c.GetFileContent(context.Background(), "owner/repo", "gone.txt", "sha")
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if apiErr.Status != http.StatusNotFound || apiErr.Message != "Not Found" {
		t.Fatalf("api error = %#v", apiErr)
	}
}
