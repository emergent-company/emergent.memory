package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// --- MemoryClient skill-file methods ---

func TestListSkillFiles(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"files":[
			{"path":"scripts/run.sh","size":1536,"mode":493,"sha256":"abc"},
			{"path":"references/api.md","size":512,"mode":420,"sha256":"def"}
		]}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	files, err := m.ListSkillFiles(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/skills/s1/files" {
		t.Errorf("path = %q", gotPath)
	}
	if len(files) != 2 {
		t.Fatalf("got %d files, want 2", len(files))
	}
	if files[0].Path != "scripts/run.sh" || files[0].Size != 1536 || !files[0].Executable() {
		t.Errorf("files[0] = %+v", files[0])
	}
	if files[1].Executable() {
		t.Errorf("a 0644 file must not report executable: %+v", files[1])
	}
}

func TestListSkillFilesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"skill not found"}}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	if _, err := m.ListSkillFiles(context.Background(), "missing"); err == nil {
		t.Fatal("want error, got nil")
	} else if !isMemoryNotFound(err) {
		t.Errorf("404 should map to not-found, got %v", err)
	}
}

func TestDownloadSkillFile(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/x-shellscript")
		_, _ = io.WriteString(w, "#!/bin/sh\necho hi\n")
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	ctx := withSessionlessToken(context.Background(), "test-token")
	body, ct, err := m.DownloadSkillFile(ctx, "s1", "references/api notes.md")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	raw, _ := io.ReadAll(body)
	if string(raw) != "#!/bin/sh\necho hi\n" {
		t.Errorf("body = %q", raw)
	}
	if ct != "text/x-shellscript" {
		t.Errorf("content type = %q", ct)
	}
	// Each segment is escaped, the separators are not.
	if gotPath != "/api/skills/s1/files/references/api notes.md" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer test-token" {
		t.Errorf("authorization = %q", gotAuth)
	}
}

func TestDownloadSkillFileError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"file not found"}}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	if _, _, err := m.DownloadSkillFile(context.Background(), "s1", "missing.md"); err == nil {
		t.Fatal("want error, got nil")
	}
}

// --- helpers ---

func TestEscapeFilePath(t *testing.T) {
	cases := map[string]string{
		"scripts/run.sh":          "scripts/run.sh",
		"references/api notes.md": "references/api%20notes.md",
		"a/b#c.md":                "a/b%23c.md",
		"a/100%.md":               "a/100%25.md",
		"notes.md":                "notes.md",
	}
	for in, want := range cases {
		if got := escapeFilePath(in); got != want {
			t.Errorf("escapeFilePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatFileSize(t *testing.T) {
	cases := map[int]string{
		0:             "0 B",
		512:           "512 B",
		1024:          "1.0 KiB",
		1536:          "1.5 KiB",
		5 << 20:       "5.0 MiB",
		1024*1024 - 1: "1024.0 KiB",
	}
	for in, want := range cases {
		if got := formatFileSize(in); got != want {
			t.Errorf("formatFileSize(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestSkillFileIsText(t *testing.T) {
	if !skillFileIsText([]byte("plain text\n")) {
		t.Error("plain UTF-8 must read as text")
	}
	if !skillFileIsText([]byte("héllo — ✓")) {
		t.Error("non-ASCII UTF-8 must read as text")
	}
	if skillFileIsText([]byte{0x00, 0x01, 0x02}) {
		t.Error("a NUL byte must read as binary")
	}
	if skillFileIsText([]byte{0xff, 0xfe, 0x00}) {
		t.Error("invalid UTF-8 must read as binary")
	}
	// A read that cut a multi-byte rune in half is not a binary file: the
	// dangling byte was the read boundary, not the content.
	cut := []byte("hé")[:2] // "hé" is h + two bytes of é; keep h + the first
	if !skillFileIsText(cut) {
		t.Error("a truncated trailing rune must still read as text")
	}
	if got := string(trimPartialRune(cut)); got != "h" {
		t.Errorf("trimPartialRune(%q) = %q, want %q", cut, got, "h")
	}
	// A valid buffer is returned untouched.
	if got := string(trimPartialRune([]byte("héll"))); got != "héll" {
		t.Errorf("trimPartialRune dropped a complete rune: %q", got)
	}
}

// --- panel rendering ---

func TestSkillFilesSectionStates(t *testing.T) {
	files := []SkillFileMeta{
		{Path: "scripts/run.sh", Size: 1536, Mode: 0o755},
		{Path: "references/api.md", Size: 512, Mode: 0o644},
	}
	html := renderHTML(t, skillFilesSection("s1", files, nil))
	for _, want := range []string{
		"Files", "scripts/run.sh", "references/api.md", "1.5 KiB", "512 B", "exec",
		`href="/skills/s1/files/references/api.md"`, `download="references/api.md"`,
		`hx-get="/skills/s1/file-preview/scripts/run.sh"`,
		`hx-target="#skill-file-preview"`,
		`hx-sync="#skill-file-preview-slot:replace"`,
		`id="skill-file-preview-slot"`,
		`id="skill-file-preview"`, `aria-live="polite"`,
		`id="skill-file-preview-live"`,
		`id="skill-file-preview-loading"`, "htmx-indicator",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("files section missing %q", want)
		}
	}

	// The live region must outlive the swap: aria-live on the node that
	// hx-swap="outerHTML" replaces is not an established region when the new
	// content lands, so the wrapper has to enclose the swapped region.
	liveWrapsRegion := regexp.MustCompile(`<div[^>]*id="skill-file-preview-live"[^>]*aria-live="polite"[^>]*>\s*<div[^>]*id="skill-file-preview"`)
	if !liveWrapsRegion.MatchString(html) {
		t.Errorf("the live region must wrap the swapped region: %s", html)
	}

	empty := renderHTML(t, skillFilesSection("s1", nil, nil))
	if !strings.Contains(empty, "ships no supporting files") {
		t.Error("empty state missing")
	}
	if strings.Contains(empty, "skill-files-table") {
		t.Error("an empty bundle must not render the table")
	}

	failed := renderHTML(t, skillFilesSection("s1", nil, errTest))
	if !strings.Contains(failed, "Supporting files could not be loaded") {
		t.Error("failed-load state missing")
	}
	if strings.Contains(failed, "ships no supporting files") {
		t.Error("a failed load must not render as an empty bundle")
	}
}

func TestSkillFilePreviewFragments(t *testing.T) {
	text := renderHTML(t, skillFilePreviewRegion(skillFilePreviewText("notes.md", "line one\nline two", 17, false)))
	for _, want := range []string{
		`id="skill-file-preview"`, "notes.md", "line one", "line two", "17 B", "<pre",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text preview missing %q", want)
		}
	}
	if strings.Contains(text, "Only the start of this file") {
		t.Error("a complete preview must not claim truncation")
	}
	// The fragment IS the swapped node, so it must not own the live region; the
	// persistent wrapper in the slot does, or the swap would swallow the
	// announcement.
	if strings.Contains(text, "aria-live") {
		t.Error("the swapped fragment must not carry aria-live — the wrapper outside it does")
	}

	truncated := renderHTML(t, skillFilePreviewRegion(skillFilePreviewText("big.log", "start", 300000, true)))
	if !strings.Contains(truncated, "Only the start of this file is shown") {
		t.Error("truncated preview must say it is truncated")
	}
	// A truncated read must not claim an exact file size.
	if !strings.Contains(truncated, "over 256.0 KiB") {
		t.Errorf("truncated preview size label missing: %q", truncated)
	}
	if strings.Contains(truncated, "300 B") || strings.Contains(truncated, "293.0 KiB") {
		t.Error("a truncated preview must not report a made-up exact size")
	}

	notice := renderHTML(t, skillFilePreviewRegion(skillFilePreviewNotice("blob.bin",
		"This file is binary — download it to open it.", "lucide--file-lock")))
	for _, want := range []string{`id="skill-file-preview"`, "blob.bin", "This file is binary"} {
		if !strings.Contains(notice, want) {
			t.Errorf("binary notice missing %q", want)
		}
	}

	// The idle region is an empty live region, not a stale preview.
	idle := renderHTML(t, skillFilePreviewRegion(skillFilePreviewIdle()))
	if !strings.Contains(idle, `id="skill-file-preview"`) || strings.Contains(idle, "<pre") {
		t.Errorf("idle region = %q", idle)
	}
}

// --- routes ---

// skillFileTestID is a UUID because the file routes validate the id shape before
// any outbound call.
const skillFileTestID = "3f2b6c1e-9d4a-4b7c-8a11-5c2d3e4f5a6b"

func TestSkillFileRoutes(t *testing.T) {
	f := &fakeMemory{
		skills: []Skill{{ID: skillFileTestID, Name: "ingest", Scope: "project"}},
		skillFiles: []SkillFileMeta{
			{Path: "scripts/run.sh", Size: 9, Mode: 0o755},
			{Path: "references/api notes.md", Size: 12, Mode: 0o644},
			{Path: "docs/café.md", Size: 6, Mode: 0o644},
			{Path: "blob.bin", Size: 3, Mode: 0o644},
			{Path: "big.log", Size: skillFilePreviewMaxBytes + 16, Mode: 0o644},
		},
		skillFileBodies: map[string][]byte{
			"scripts/run.sh":          []byte("echo hi\n\n"),
			"references/api notes.md": []byte("# api notes\n"),
			"docs/café.md":            []byte("# café\n"),
			"blob.bin":                {0x00, 0x01, 0x02},
			"big.log":                 []byte(strings.Repeat("x", skillFilePreviewMaxBytes+16)),
		},
		skillFileCT: "text/x-shellscript",
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/skills/:id/files/*", s.uiSkillFile)
	e.GET("/skills/:id/file-preview/*", s.uiSkillFilePreview)
	base := "/skills/" + skillFileTestID

	t.Run("download keeps the attachment and nosniff headers", func(t *testing.T) {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/files/scripts/run.sh", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("download = %d %s", rec.Code, rec.Body.String())
		}
		if got := rec.Body.String(); got != "echo hi\n\n" {
			t.Errorf("body = %q", got)
		}
		if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename=run.sh` {
			t.Errorf("content-disposition = %q", got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("nosniff = %q", got)
		}
		if got := rec.Header().Get("Content-Type"); got != "text/x-shellscript" {
			t.Errorf("content-type = %q", got)
		}
		if f.skillFileReadSkill != skillFileTestID || f.skillFileReadPath != "scripts/run.sh" {
			t.Errorf("read = %q %q", f.skillFileReadSkill, f.skillFileReadPath)
		}
	})

	t.Run("a nested path with a space addresses the stored file", func(t *testing.T) {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/files/references/api%20notes.md", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "# api notes\n" {
			t.Fatalf("download = %d %q", rec.Code, rec.Body.String())
		}
		if f.skillFileReadPath != "references/api notes.md" {
			t.Errorf("path passed upstream = %q", f.skillFileReadPath)
		}
		if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="api notes.md"` {
			t.Errorf("content-disposition = %q", got)
		}
	})

	t.Run("a non-ASCII name downloads with an RFC 2231 filename", func(t *testing.T) {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/files/docs/caf%C3%A9.md", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "# café\n" {
			t.Fatalf("download = %d %q", rec.Code, rec.Body.String())
		}
		if f.skillFileReadPath != "docs/café.md" {
			t.Errorf("path passed upstream = %q", f.skillFileReadPath)
		}
		if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename*=utf-8''caf%C3%A9.md` {
			t.Errorf("content-disposition = %q", got)
		}
	})

	// A stored file memory labels as active markup must still download as an
	// opaque stream: attachment + nosniff make it safe today, the allowlist
	// keeps the label honest if memory's sniffing changes.
	t.Run("an executable upstream type downloads as an opaque stream", func(t *testing.T) {
		f.skillFileCT = "text/html"
		defer func() { f.skillFileCT = "text/x-shellscript" }()
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/files/scripts/run.sh", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("download = %d", rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Errorf("content-type = %q, want application/octet-stream", got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("nosniff = %q", got)
		}
	})

	t.Run("a missing file is a 404, not a 502", func(t *testing.T) {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/files/missing.md", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("missing download = %d", rec.Code)
		}
	})

	t.Run("an upstream failure is a 502", func(t *testing.T) {
		f.skillFileErr = io.ErrUnexpectedEOF
		defer func() { f.skillFileErr = nil }()
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/files/scripts/run.sh", nil))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("failed download = %d", rec.Code)
		}
	})

	// A client error is about this request, so the proxy must not relabel it as
	// a gateway fault: the API's 4xx status survives.
	t.Run("an upstream 4xx keeps its status", func(t *testing.T) {
		f.skillFileErr = &memoryHTTPError{Status: http.StatusBadRequest, Code: "bad_request", Message: "invalid file path"}
		defer func() { f.skillFileErr = nil }()
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/files/scripts/run.sh", nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("client error = %d, want %d", rec.Code, http.StatusBadRequest)
		}
	})

	// A 5xx is the gateway's own "upstream unusable" answer, not a status to
	// relay verbatim.
	t.Run("an upstream 5xx is a 502", func(t *testing.T) {
		f.skillFileErr = &memoryHTTPError{Status: http.StatusInternalServerError, Message: "boom"}
		defer func() { f.skillFileErr = nil }()
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/files/scripts/run.sh", nil))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("server error = %d, want %d", rec.Code, http.StatusBadGateway)
		}
	})

	t.Run("the preview fragment is the region and nothing else", func(t *testing.T) {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/file-preview/scripts/run.sh", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("preview = %d %s", rec.Code, rec.Body.String())
		}
		body := strings.TrimSpace(rec.Body.String())
		if !strings.HasPrefix(body, `<div id="skill-file-preview"`) {
			t.Errorf("fragment must start with the region: %q", body)
		}
		for _, unwanted := range []string{"<html", "<main", "<body"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("fragment carries page chrome %q: %q", unwanted, body)
			}
		}
		if !strings.Contains(body, "echo hi") {
			t.Errorf("preview text missing: %q", body)
		}
		if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
			t.Errorf("fragment content type = %q", got)
		}
	})

	t.Run("a binary file renders a notice instead of bytes", func(t *testing.T) {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/file-preview/blob.bin", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("binary preview = %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "This file is binary") {
			t.Errorf("binary notice missing: %q", rec.Body.String())
		}
	})

	t.Run("an oversized file is truncated and says so", func(t *testing.T) {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/file-preview/big.log", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("big preview = %d", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "Only the start of this file is shown") {
			t.Errorf("truncation note missing")
		}
		if len(body) > 2*skillFilePreviewMaxBytes {
			t.Errorf("truncated preview is %d bytes — the cap did not apply", len(body))
		}
	})

	t.Run("a missing file replaces the region, never the page", func(t *testing.T) {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/file-preview/missing.md", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("missing preview = %d", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `id="skill-file-preview"`) || !strings.Contains(body, "no longer in the bundle") {
			t.Errorf("missing-file region = %q", body)
		}
	})
}

// TestSkillFileRoutesRejectPathsOutsideTheBundle pins the proxy's boundary: a
// path that is not one of the skill's listed files must never be fetched, and a
// traversal attempt must not even reach the listing. url.PathEscape("..") is
// "..", so a shape check is the only thing standing between a route parameter
// and a generic GET proxy into the memory API.
func TestSkillFileRoutesRejectPathsOutsideTheBundle(t *testing.T) {
	newServer := func() (*fakeMemory, *echo.Echo) {
		f := &fakeMemory{
			skills: []Skill{{ID: skillFileTestID, Name: "ingest", Scope: "project"}},
			skillFiles: []SkillFileMeta{
				{Path: "notes.md", Size: 5, Mode: 0o644},
			},
			skillFileBodies: map[string][]byte{"notes.md": []byte("hello")},
			skillFileCT:     "text/plain",
		}
		s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
		e := echo.New()
		e.GET("/skills/:id/files/*", s.uiSkillFile)
		e.GET("/skills/:id/file-preview/*", s.uiSkillFilePreview)
		return f, e
	}
	base := "/skills/" + skillFileTestID

	// rawTarget builds a request whose URL.Path is exactly what the client sent,
	// with no client-side normalisation — curl --path-as-is semantics. The
	// encoded cases go through httptest.NewRequest so Echo performs the single
	// percent-decode a real request gets.
	assertRejected := func(t *testing.T, req *http.Request, route string) {
		t.Helper()
		f, e := newServer()
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404 (%q)", route, rec.Code, rec.Body.String())
		}
		if f.skillFileListCalls != 0 || f.skillFileDownloadCalls != 0 {
			t.Fatalf("%s: rejected request reached the backend (list=%d download=%d)",
				route, f.skillFileListCalls, f.skillFileDownloadCalls)
		}
	}

	for _, route := range []string{"files", "file-preview"} {
		t.Run(route+" rejects encoded traversal", func(t *testing.T) {
			assertRejected(t, httptest.NewRequest(http.MethodGet,
				base+"/"+route+"/..%2f..%2f..%2fprojects%2fp1%2fobjects%2f", nil), route)
		})
		t.Run(route+" rejects literal dot segments", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.URL.Path = base + "/" + route + "/../../projects/p1/objects"
			req.URL.RawPath = ""
			assertRejected(t, req, route)
		})
		t.Run(route+" rejects an absolute path", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.URL.Path = base + "/" + route + "//etc/passwd"
			req.URL.RawPath = ""
			assertRejected(t, req, route)
		})
		t.Run(route+" rejects an empty segment", func(t *testing.T) {
			assertRejected(t, httptest.NewRequest(http.MethodGet,
				base+"/"+route+"/dir//notes.md", nil), route)
		})
		t.Run(route+" rejects a NUL byte", func(t *testing.T) {
			assertRejected(t, httptest.NewRequest(http.MethodGet,
				base+"/"+route+"/notes%00.md", nil), route)
		})
		t.Run(route+" rejects a non-UUID skill id", func(t *testing.T) {
			assertRejected(t, httptest.NewRequest(http.MethodGet,
				"/skills/not-a-uuid/"+route+"/notes.md", nil), route)
		})
		t.Run(route+" rejects a traversal in the skill id", func(t *testing.T) {
			assertRejected(t, httptest.NewRequest(http.MethodGet,
				"/skills/..%2fadmin/"+route+"/notes.md", nil), route)
		})
	}

	t.Run("a well-formed path the bundle does not list is a 404 with no read", func(t *testing.T) {
		f, e := newServer()
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/files/secrets.env", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unlisted path = %d, want 404", rec.Code)
		}
		if f.skillFileListCalls != 1 {
			t.Errorf("list calls = %d, want the listing consulted once", f.skillFileListCalls)
		}
		if f.skillFileDownloadCalls != 0 {
			t.Errorf("download calls = %d, a path the bundle does not list must not be read", f.skillFileDownloadCalls)
		}
	})

	t.Run("a listed path still reads", func(t *testing.T) {
		f, e := newServer()
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/files/notes.md", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
			t.Fatalf("listed download = %d %q", rec.Code, rec.Body.String())
		}
		if f.skillFileDownloadCalls != 1 {
			t.Errorf("download calls = %d, want 1", f.skillFileDownloadCalls)
		}
	})
}

func TestSkillFileContentType(t *testing.T) {
	cases := map[string]string{
		"text/plain":                    "text/plain",
		"image/png":                     "image/png",
		"application/json":              "application/json",
		"application/pdf":               "application/pdf",
		"application/octet-stream":      "application/octet-stream",
		"application/x-shockwave-flash": "application/octet-stream",
		"garbage-without-a-slash":       "application/octet-stream",
		"":                              "application/octet-stream",
		// Types a browser parses as a document — the proxy never echoes these,
		// even with a parameter attached to them. text/xml and application/xml
		// are RFC 7303 siblings and both can carry an executable XSLT
		// stylesheet, so neither is ever served as itself.
		"image/svg+xml":                        "application/octet-stream",
		"text/html":                            "application/octet-stream",
		"text/html; charset=utf-8":             "application/octet-stream",
		"text/xml":                             "application/octet-stream",
		"text/xml; charset=utf-8":              "application/octet-stream",
		"application/xml":                      "application/octet-stream",
		"application/xml; charset=utf-8":       "application/octet-stream",
		"application/xhtml+xml":                "application/octet-stream",
		"application/xhtml+xml; charset=utf-8": "application/octet-stream",
		"TEXT/HTML":                            "application/octet-stream",
	}
	for in, want := range cases {
		if got := skillFileContentType(in); got != want {
			t.Errorf("skillFileContentType(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSkillFileContentDisposition(t *testing.T) {
	cases := map[string]string{
		// A token-safe name stays bare, which is what a browser reads.
		"run.sh":  "attachment; filename=run.sh",
		"100%.md": "attachment; filename=100%.md",
		"a#b.md":  "attachment; filename=a#b.md",
		// A name with a space is a quoted string.
		"api notes.md": `attachment; filename="api notes.md"`,
		// A non-ASCII name goes out as RFC 6266's filename* (RFC 2231
		// encoding). Raw UTF-8 in a quoted-string has no defined meaning and
		// clients render it as mojibake or ignore it.
		"café.md": "attachment; filename*=utf-8''caf%C3%A9.md",
		"日本語.txt": "attachment; filename*=utf-8''%E6%97%A5%E6%9C%AC%E8%AA%9E.txt",
	}
	for in, want := range cases {
		if got := skillFileContentDisposition(in); got != want {
			t.Errorf("skillFileContentDisposition(%q) = %q, want %q", in, got, want)
		}
	}
}
