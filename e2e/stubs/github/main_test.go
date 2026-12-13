package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestStub(t *testing.T) (*httptest.Server, *stub) {
	t.Helper()
	s := newStub("test-token")
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv, s
}

func do(t *testing.T, method, url, token string, payload any) *http.Response {
	t.Helper()
	var body *strings.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = strings.NewReader(string(encoded))
	} else {
		body = strings.NewReader("")
	}
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	return resp
}

func decode[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return out
}

func seed(t *testing.T, base, repo string, files []seedFile) {
	t.Helper()
	seedAt(t, base, repo, "main", files)
}

func seedAt(t *testing.T, base, repo, ref string, files []seedFile) {
	t.Helper()
	resp := do(t, "POST", base+"/_control/reset", "", map[string]any{
		"repo": repo, "ref": ref, "files": files,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

func TestStub_HealthAndAuth(t *testing.T) {
	srv, _ := newTestStub(t)

	resp := do(t, "GET", srv.URL+"/healthz", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	for _, path := range []string{"/user/repos", "/repos/acme/docs"} {
		resp = do(t, "GET", srv.URL+path, "", nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s without token status = %d, want 401", path, resp.StatusCode)
		}
		body := decode[map[string]any](t, resp)
		if body["message"] != "Bad credentials" {
			t.Errorf("%s message = %v", path, body["message"])
		}

		resp = do(t, "GET", srv.URL+path, "wrong-token", nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s with wrong token status = %d, want 401", path, resp.StatusCode)
		}
		_ = resp.Body.Close()
	}
}

func TestStub_RepoTreeBlob(t *testing.T) {
	srv, _ := newTestStub(t)
	seed(t, srv.URL, "acme/docs", []seedFile{
		{Path: "README.md", Content: "# Docs\n"},
		{Path: "docs/guide.md", Content: "# Guide\n"},
	})

	meta := decode[map[string]any](t, do(t, "GET", srv.URL+"/repos/acme/docs", "test-token", nil))
	if meta["full_name"] != "acme/docs" || meta["private"] != true || meta["default_branch"] != "main" {
		t.Fatalf("repo metadata = %v", meta)
	}

	tree := decode[struct {
		Truncated bool        `json:"truncated"`
		Tree      []treeEntry `json:"tree"`
	}](t, do(t, "GET", srv.URL+"/repos/acme/docs/git/trees/main?recursive=1", "test-token", nil))
	if tree.Truncated {
		t.Fatal("truncated = true")
	}
	types := map[string]string{}
	for _, entry := range tree.Tree {
		types[entry.Path] = entry.Type
	}
	if types["docs"] != "tree" {
		t.Errorf("docs entry type = %q, want tree", types["docs"])
	}
	for _, path := range []string{"README.md", "docs/guide.md"} {
		if types[path] != "blob" {
			t.Errorf("%s entry type = %q, want blob", path, types[path])
		}
	}

	var guide treeEntry
	for _, entry := range tree.Tree {
		if entry.Path == "docs/guide.md" {
			guide = entry
		}
	}
	if guide.SHA != blobSHA("# Guide\n") {
		t.Fatalf("guide sha = %q, want content-addressed blob sha", guide.SHA)
	}

	blob := decode[struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Size     int    `json:"size"`
	}](t, do(t, "GET", srv.URL+"/repos/acme/docs/git/blobs/"+guide.SHA, "test-token", nil))
	if blob.Encoding != "base64" || blob.Size != len("# Guide\n") {
		t.Fatalf("blob = %+v", blob)
	}
	if strings.Contains(blob.Content, "\r") {
		t.Fatal("blob content should be newline-wrapped base64, not CRLF")
	}
}

func TestStub_UpdateProducesNewRevision(t *testing.T) {
	srv, _ := newTestStub(t)
	seed(t, srv.URL, "acme/docs", []seedFile{{Path: "docs/guide.md", Content: "v1"}})

	tree := func() treeEntry {
		t.Helper()
		out := decode[struct {
			Tree []treeEntry `json:"tree"`
		}](t, do(t, "GET", srv.URL+"/repos/acme/docs/git/trees/main", "test-token", nil))
		for _, entry := range out.Tree {
			if entry.Path == "docs/guide.md" {
				return entry
			}
		}
		t.Fatal("guide.md missing from tree")
		return treeEntry{}
	}

	first := tree()
	if first.SHA != blobSHA("v1") {
		t.Fatalf("first sha = %q", first.SHA)
	}

	resp := do(t, "POST", srv.URL+"/_control/files", "", map[string]any{
		"repo": "acme/docs", "path": "docs/guide.md", "content": "v2",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	second := tree()
	if second.SHA == first.SHA {
		t.Fatal("revision unchanged after content update")
	}
	if second.SHA != blobSHA("v2") {
		t.Fatalf("second sha = %q, want sha of v2", second.SHA)
	}

	// Deleting the file removes it from the tree (drives deleted_from_source).
	resp = do(t, "DELETE", srv.URL+"/_control/files", "", map[string]any{
		"repo": "acme/docs", "path": "docs/guide.md",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	out := decode[struct {
		Tree []treeEntry `json:"tree"`
	}](t, do(t, "GET", srv.URL+"/repos/acme/docs/git/trees/main", "test-token", nil))
	for _, entry := range out.Tree {
		if entry.Path == "docs/guide.md" {
			t.Fatal("deleted file still present in tree")
		}
	}
}

func TestStub_ListReposIncludesPrivate(t *testing.T) {
	srv, _ := newTestStub(t)
	seed(t, srv.URL, "acme/private-docs", []seedFile{{Path: "README.md", Content: "# x"}})

	repos := decode[[]struct {
		FullName string `json:"full_name"`
		Private  bool   `json:"private"`
	}](t, do(t, "GET", srv.URL+"/user/repos", "test-token", nil))
	if len(repos) != 1 || repos[0].FullName != "acme/private-docs" || !repos[0].Private {
		t.Fatalf("repos = %+v, want the private repo", repos)
	}
}

func TestStub_UnknownRepoAndRef(t *testing.T) {
	srv, _ := newTestStub(t)
	seed(t, srv.URL, "acme/docs", []seedFile{{Path: "README.md", Content: "# x"}})

	resp := do(t, "GET", srv.URL+"/repos/acme/missing", "test-token", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown repo status = %d, want 404", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = do(t, "GET", srv.URL+"/repos/acme/docs/git/trees/nope", "test-token", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown ref status = %d, want 404", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

// TestStub_TarballServesSeededTree proves the codeload route the skill import's
// tarball hop downloads: the seeded tree at the pinned ref comes back as a
// gzipped tar under one wrapper directory, each file keeps its bytes and its
// executable bit, the route requires the token, and an unseeded ref is 404.
func TestStub_TarballServesSeededTree(t *testing.T) {
	srv, _ := newTestStub(t)
	const ref = "0123456789abcdef0123456789abcdef01234567"
	seedAt(t, srv.URL, "acme/skills", ref, []seedFile{
		{Path: "skills/hello/SKILL.md", Content: "---\nname: hello\n---\n\n# hi\n"},
		{Path: "skills/hello/run.sh", Content: "#!/bin/sh\necho hello\n", Mode: 0o755},
		{Path: "skills/hello/REFERENCE.md", Content: "# ref\n"},
	})

	resp := do(t, "GET", srv.URL+"/acme/skills/tar.gz/"+ref, "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tarball without token status = %d, want 401", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = do(t, "GET", srv.URL+"/acme/skills/tar.gz/missing", "test-token", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unseeded ref status = %d, want 404", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = do(t, "GET", srv.URL+"/acme/skills/tar.gz/"+ref, "test-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tarball status = %d, want 200", resp.StatusCode)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "application/x-gzip" {
		t.Errorf("tarball content type = %q, want application/x-gzip", ct)
	}

	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("open tarball gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	modes := map[string]int64{}
	contents := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tarball: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tarball entry %q: %v", hdr.Name, err)
		}
		modes[hdr.Name] = hdr.Mode
		contents[hdr.Name] = string(body)
	}

	// Every entry lives under the one wrapper directory a codeload archive has.
	const wrapper = "skills-" + ref + "/"
	for name := range modes {
		if !strings.HasPrefix(name, wrapper) {
			t.Errorf("tarball entry %q is outside the wrapper %q", name, wrapper)
		}
	}
	for _, path := range []string{"skills/hello/SKILL.md", "skills/hello/run.sh", "skills/hello/REFERENCE.md"} {
		if _, ok := modes[wrapper+path]; !ok {
			t.Errorf("tarball is missing %q", wrapper+path)
		}
	}
	if got := modes[wrapper+"skills/hello/run.sh"]; got != 0o755 {
		t.Errorf("run.sh mode in tarball = %#o, want 0755", got)
	}
	if got := modes[wrapper+"skills/hello/REFERENCE.md"]; got != 0o644 {
		t.Errorf("REFERENCE.md mode in tarball = %#o, want 0644", got)
	}
	if got := contents[wrapper+"skills/hello/run.sh"]; got != "#!/bin/sh\necho hello\n" {
		t.Errorf("run.sh bytes = %q", got)
	}

	// The tree reports the same split, so a plan and the tarball agree.
	tree := decode[struct {
		Tree []treeEntry `json:"tree"`
	}](t, do(t, "GET", srv.URL+"/repos/acme/skills/git/trees/"+ref+"?recursive=1", "test-token", nil))
	entryModes := map[string]string{}
	for _, entry := range tree.Tree {
		entryModes[entry.Path] = entry.Mode
	}
	if entryModes["skills/hello/run.sh"] != "100755" {
		t.Errorf("run.sh tree mode = %q, want 100755", entryModes["skills/hello/run.sh"])
	}
	if entryModes["skills/hello/REFERENCE.md"] != "100644" {
		t.Errorf("REFERENCE.md tree mode = %q, want 100644", entryModes["skills/hello/REFERENCE.md"])
	}
}
