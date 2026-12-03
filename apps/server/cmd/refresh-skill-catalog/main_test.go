package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle/catalog"
)

const testSHA = "22f0b463e7a5e579904dd6211a520321035526f7"

const testSkillMD = "---\nname: sample-skill\ndescription: does a thing\n---\n\n# Sample\n\nBody.\n"

// fakeGitHub serves the three endpoints the refresh tool uses.
func fakeGitHub(t *testing.T, license string, files map[string]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/skills", func(w http.ResponseWriter, _ *http.Request) {
		if license == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"license": nil})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"license": map[string]any{"spdx_id": license},
		})
	})
	mux.HandleFunc("/repos/acme/skills/git/trees/"+testSHA, func(w http.ResponseWriter, _ *http.Request) {
		var tree []map[string]any
		for p, content := range files {
			mode := "100644"
			if strings.HasSuffix(p, ".sh") {
				mode = "100755"
			}
			tree = append(tree, map[string]any{
				"path": p, "mode": mode, "type": "blob", "size": len(content),
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tree": tree, "truncated": false})
	})
	mux.HandleFunc("/acme/skills/"+testSHA+"/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/acme/skills/"+testSHA+"/")
		content, ok := files[p]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(content))
	})
	return httptest.NewServer(mux)
}

func writeSources(t *testing.T, dir, ref string) string {
	t.Helper()
	p := filepath.Join(dir, "sources.txt")
	require.NoError(t, os.WriteFile(p, []byte("# comment\n\n"+ref+"\n"), 0o644))
	return p
}

func TestRunWritesPinnedSnapshot(t *testing.T) {
	dir := t.TempDir()
	srv := fakeGitHub(t, "MIT", map[string]string{
		"skills/sample-skill/SKILL.md":     testSkillMD,
		"skills/sample-skill/scripts/a.sh": "#!/bin/sh\n",
	})
	defer srv.Close()

	sources := writeSources(t, dir, "acme/skills@"+testSHA+"#skills/sample-skill")
	out := filepath.Join(dir, "curated")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-sources", sources, "-out", out, "-api-base", srv.URL, "-raw-base", srv.URL}, &stdout, &stderr)
	require.Equal(t, 0, code, stderr.String())

	// The snapshot is one directory per row plus an index naming their order,
	// so every reviewed artifact stays small enough for a diff to be returned.
	var idx struct {
		Entries []string `json:"entries"`
	}
	data, err := os.ReadFile(filepath.Join(out, "index.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &idx))
	require.Equal(t, []string{"sample-skill"}, idx.Entries)

	var meta struct {
		Name    string `json:"name"`
		License string `json:"license"`
		Ref     string `json:"ref"`
		Digest  string `json:"digest"`
		Files   []struct {
			Path string `json:"path"`
			Mode int    `json:"mode"`
		} `json:"files"`
	}
	data, err = os.ReadFile(filepath.Join(out, "entries", "sample-skill", "meta.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &meta))

	skillMD, err := os.ReadFile(filepath.Join(out, "entries", "sample-skill", "SKILL.md"))
	require.NoError(t, err)
	script, err := os.ReadFile(filepath.Join(out, "entries", "sample-skill", "files", "scripts", "a.sh"))
	require.NoError(t, err)

	files := make([]catalog.File, 0, len(meta.Files))
	for _, f := range meta.Files {
		files = append(files, catalog.File{Path: f.Path, Mode: f.Mode, Content: string(script)})
	}
	e := catalog.Entry{
		Name:    meta.Name,
		License: meta.License,
		Ref:     meta.Ref,
		Digest:  meta.Digest,
		SkillMD: string(skillMD),
		Files:   files,
	}
	assert.Equal(t, "sample-skill", e.Name)
	assert.Equal(t, "MIT", e.License)
	assert.Equal(t, "acme/skills@"+testSHA+"#skills/sample-skill", e.Ref)
	require.Len(t, e.Files, 1)
	assert.Equal(t, "scripts/a.sh", e.Files[0].Path)
	assert.Equal(t, 0o755, e.Files[0].Mode)
	assert.Equal(t, e.Digest, catalog.ComputeDigest(e.SkillMD, e.Files))
}

func TestRunReapsRowDroppedFromSources(t *testing.T) {
	dir := t.TempDir()
	srv := fakeGitHub(t, "MIT", map[string]string{
		"skills/sample-skill/SKILL.md": testSkillMD,
	})
	defer srv.Close()

	sources := writeSources(t, dir, "acme/skills@"+testSHA+"#skills/sample-skill")
	out := filepath.Join(dir, "curated")
	args := []string{"-sources", sources, "-out", out, "-api-base", srv.URL, "-raw-base", srv.URL}

	var stdout, stderr bytes.Buffer
	require.Equal(t, 0, run(args, &stdout, &stderr), stderr.String())

	// A row the source list no longer names must be removed, not left behind:
	// the loader rejects an unlisted entry directory, so a leftover would fail
	// every build instead of shrinking the catalog.
	stale := filepath.Join(out, "entries", "dropped-skill")
	require.NoError(t, os.MkdirAll(stale, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stale, "meta.json"), []byte("{}"), 0o644))

	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 0, run(args, &stdout, &stderr), stderr.String())
	_, err := os.Stat(stale)
	assert.True(t, os.IsNotExist(err), "a dropped row's directory must be removed")
}

func TestRunRefusesNonPermissiveLicence(t *testing.T) {
	for _, licence := range []string{"", "GPL-3.0", "NOASSERTION"} {
		t.Run(licence, func(t *testing.T) {
			dir := t.TempDir()
			srv := fakeGitHub(t, licence, map[string]string{
				"skills/sample-skill/SKILL.md": testSkillMD,
			})
			defer srv.Close()

			sources := writeSources(t, dir, "acme/skills@"+testSHA+"#skills/sample-skill")
			out := filepath.Join(dir, "curated")

			var stdout, stderr bytes.Buffer
			code := run([]string{"-sources", sources, "-out", out, "-api-base", srv.URL, "-raw-base", srv.URL}, &stdout, &stderr)
			assert.Equal(t, 1, code)
			assert.Contains(t, stderr.String(), "licence")
			_, err := os.Stat(filepath.Join(out, "index.json"))
			assert.True(t, os.IsNotExist(err), "a refused run must not write a catalog")
		})
	}
}

func TestRunRefusesBranchRef(t *testing.T) {
	dir := t.TempDir()
	sources := writeSources(t, dir, "acme/skills@main#skills/sample-skill")
	out := filepath.Join(dir, "curated")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-sources", sources, "-out", out}, &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "40-hex")
	_, err := os.Stat(filepath.Join(out, "index.json"))
	assert.True(t, os.IsNotExist(err))
}

func TestRunNeverOverwritesOnDownloadFailure(t *testing.T) {
	dir := t.TempDir()
	srv := fakeGitHub(t, "MIT", map[string]string{
		"skills/sample-skill/SKILL.md": testSkillMD,
	})
	defer srv.Close()
	// The tree names a file the raw endpoint does not serve.
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/skills", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"license": map[string]any{"spdx_id": "MIT"}})
	})
	mux.HandleFunc("/repos/acme/skills/git/trees/"+testSHA, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"tree": []map[string]any{
			{"path": "skills/sample-skill/SKILL.md", "mode": "100644", "type": "blob", "size": len(testSkillMD)},
			{"path": "skills/sample-skill/missing.md", "mode": "100644", "type": "blob", "size": 3},
		}})
	})
	mux.HandleFunc("/acme/skills/"+testSHA+"/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "SKILL.md") {
			_, _ = w.Write([]byte(testSkillMD))
			return
		}
		http.NotFound(w, r)
	})
	broken := httptest.NewServer(mux)
	defer broken.Close()

	sources := writeSources(t, dir, "acme/skills@"+testSHA+"#skills/sample-skill")
	out := filepath.Join(dir, "curated")
	require.NoError(t, os.MkdirAll(out, 0o755))
	index := filepath.Join(out, "index.json")
	require.NoError(t, os.WriteFile(index, []byte("keep me"), 0o644))

	var stdout, stderr bytes.Buffer
	code := run([]string{"-sources", sources, "-out", out, "-api-base", broken.URL, "-raw-base", broken.URL}, &stdout, &stderr)
	assert.Equal(t, 1, code)
	data, err := os.ReadFile(index)
	require.NoError(t, err)
	assert.Equal(t, "keep me", string(data), "a failed run must leave the reviewed snapshot untouched")
}
