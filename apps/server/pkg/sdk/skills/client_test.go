package skills_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/skills"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/testutil"
)

func newSkillsClient(t *testing.T, mockURL string) *skills.Client {
	t.Helper()
	client, err := sdk.New(sdk.Config{
		ServerURL: mockURL,
		Auth:      sdk.AuthConfig{Mode: "apikey", APIKey: "test_key"},
	})
	if err != nil {
		t.Fatalf("failed to create SDK client: %v", err)
	}
	return client.Skills
}

func TestListFiles(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	want := []skills.SkillFileMeta{{Path: "scripts/run.sh", Size: 12, Mode: 493, SHA256: "abc"}}
	mock.OnJSON("GET", "/api/skills/skill-1/files", http.StatusOK, skills.ListSkillFilesResponse{Files: want})

	got, err := newSkillsClient(t, mock.URL).ListFiles(context.Background(), "skill-1")
	if err != nil {
		t.Fatalf("ListFiles() error = %v", err)
	}
	if len(got) != 1 || got[0].Path != "scripts/run.sh" || got[0].Mode != 493 {
		t.Fatalf("ListFiles() = %+v, want %+v", got, want)
	}
}

func TestListProjectSkillFiles(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.OnJSON("GET", "/api/projects/proj-1/skills/skill-1/files", http.StatusOK,
		skills.ListSkillFilesResponse{Files: []skills.SkillFileMeta{}})

	got, err := newSkillsClient(t, mock.URL).ListProjectSkillFiles(context.Background(), "proj-1", "skill-1")
	if err != nil {
		t.Fatalf("ListProjectSkillFiles() error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ListProjectSkillFiles() = %+v, want empty", got)
	}
}

// TestDownloadFile_SendsDecodedPath pins the escaping rule: a path segment with a
// space is escaped on the wire and arrives at the server as the stored path, and
// the separators stay literal so the server's * parameter receives a/b/c.
func TestDownloadFile_SendsDecodedPath(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	want := []byte("#!/bin/sh\necho hi\n")
	mock.On("GET", "/api/skills/skill-1/files/scripts/my run.sh", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(want)
	})

	got, err := newSkillsClient(t, mock.URL).DownloadFile(context.Background(), "skill-1", "scripts/my run.sh")
	if err != nil {
		t.Fatalf("DownloadFile() error = %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("DownloadFile() = %q, want %q", got, want)
	}
}

func TestDownloadProjectSkillFile(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.On("GET", "/api/projects/proj-1/skills/skill-1/files/references/api.md", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("# API\n"))
	})

	got, err := newSkillsClient(t, mock.URL).DownloadProjectSkillFile(context.Background(), "proj-1", "skill-1", "references/api.md")
	if err != nil {
		t.Fatalf("DownloadProjectSkillFile() error = %v", err)
	}
	if string(got) != "# API\n" {
		t.Fatalf("DownloadProjectSkillFile() = %q", got)
	}
}

func TestPutFiles(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.On("PUT", "/api/skills/skill-1/files", func(w http.ResponseWriter, r *http.Request) {
		testutil.AssertMethod(t, r, http.MethodPut)
		var req skills.PutSkillFilesRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if len(req.Files) != 2 {
			t.Fatalf("sent %d files, want 2", len(req.Files))
		}
		if req.Files[0].Path != "a.txt" || req.Files[1].Path != "scripts/run.sh" {
			t.Fatalf("paths = %q, %q", req.Files[0].Path, req.Files[1].Path)
		}
		if req.Files[1].Mode != 493 {
			t.Fatalf("run.sh mode = %d, want 493", req.Files[1].Mode)
		}
		content, err := base64.StdEncoding.DecodeString(req.Files[1].ContentBase64)
		if err != nil || string(content) != "#!/bin/sh\n" {
			t.Fatalf("run.sh content = %q (err %v)", content, err)
		}
		testutil.JSONResponse(t, w, &skills.Skill{ID: "skill-1", Name: "sk"})
	})

	got, err := newSkillsClient(t, mock.URL).PutFiles(context.Background(), "skill-1", &skills.PutSkillFilesRequest{
		Files: []skills.PutSkillFile{
			{Path: "a.txt", ContentBase64: base64.StdEncoding.EncodeToString([]byte("a"))},
			{Path: "scripts/run.sh", ContentBase64: base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\n")), Mode: 493},
		},
	})
	if err != nil {
		t.Fatalf("PutFiles() error = %v", err)
	}
	if got.ID != "skill-1" {
		t.Fatalf("PutFiles() returned %+v", got)
	}
}

// TestReplaceFiles_ClearsBundle pins that an empty set is sent as `[]`, not
// omitted: the server treats a missing field as a bad request and an empty array
// as "delete every file".
func TestPutFiles_ClearsBundle(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.On("PUT", "/api/skills/skill-1/files", func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if string(raw["files"]) != "[]" {
			t.Fatalf("files = %s, want []", raw["files"])
		}
		testutil.JSONResponse(t, w, &skills.Skill{ID: "skill-1"})
	})

	if _, err := newSkillsClient(t, mock.URL).PutFiles(context.Background(), "skill-1", nil); err != nil {
		t.Fatalf("PutFiles() error = %v", err)
	}
}
