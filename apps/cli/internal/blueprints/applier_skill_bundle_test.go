package blueprints

import (
	"bytes"
	"context"
	"encoding/base64"
	"testing"

	sdkskills "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/skills"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBlueprintSkillCreate_StoresSupportingFiles is the regression test for
// #1629: a created skill must carry its directory's sibling files to the
// server, with executable files kept executable.
func TestBlueprintSkillCreate_StoresSupportingFiles(t *testing.T) {
	srv, s := newBlueprintSkillTestServer(t)
	b := NewBlueprintsApplier(nil, "", nil, nil, nil, newTestSkillsClient(t, srv.URL), false, false, &bytes.Buffer{})

	sk := SkillFile{
		Name:        "deploy",
		Description: "Deploy skill",
		Content:     "# Deploy\n\nRun scripts/x.sh.",
		SourceFile:  "skills/deploy/SKILL.md",
		Files: []SkillBundleFile{
			{Path: "references/notes.md", Content: []byte("notes\n"), Mode: 0o644},
			{Path: "scripts/x.sh", Content: []byte("#!/bin/sh\n"), Mode: 0o755},
		},
	}

	r := b.blueprintSkill(context.Background(), sk, nil)
	require.Equal(t, BlueprintsActionCreated, r.Action, "result error: %v", r.Error)

	require.Len(t, s.puts, 1)
	require.Len(t, s.puts[0].Files, 2)
	byPath := map[string]sdkskills.PutSkillFile{}
	for _, f := range s.puts[0].Files {
		byPath[f.Path] = f
	}
	notes, ok := byPath["references/notes.md"]
	require.True(t, ok)
	assert.Equal(t, 0o644, notes.Mode)
	decoded, err := base64.StdEncoding.DecodeString(notes.ContentBase64)
	require.NoError(t, err)
	assert.Equal(t, "notes\n", string(decoded))

	script, ok := byPath["scripts/x.sh"]
	require.True(t, ok)
	assert.Equal(t, 0o755, script.Mode)
	decoded, err = base64.StdEncoding.DecodeString(script.ContentBase64)
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh\n", string(decoded))
}

// TestBlueprintSkillCreate_EmptyBundleStillStored pins that a directory with no
// siblings still describes its bundle explicitly, so the request is an
// authoritative empty set rather than an omitted one.
func TestBlueprintSkillCreate_EmptyBundleStillStored(t *testing.T) {
	srv, s := newBlueprintSkillTestServer(t)
	b := NewBlueprintsApplier(nil, "", nil, nil, nil, newTestSkillsClient(t, srv.URL), false, false, &bytes.Buffer{})

	sk := SkillFile{
		Name:        "plain",
		Description: "Plain skill",
		Content:     "body",
		SourceFile:  "skills/plain/SKILL.md",
		Files:       []SkillBundleFile{},
	}
	r := b.blueprintSkill(context.Background(), sk, nil)
	require.Equal(t, BlueprintsActionCreated, r.Action, "result error: %v", r.Error)

	require.Len(t, s.puts, 1)
	assert.NotNil(t, s.puts[0].Files, "an empty authoritative bundle must serialise as []")
	assert.Empty(t, s.puts[0].Files)
}

// TestBlueprintSkillUpdate_ReplacesBundle pins that upgrade replaces the stored
// bundle, which is what makes a removed file disappear.
func TestBlueprintSkillUpdate_ReplacesBundle(t *testing.T) {
	srv, s := newBlueprintSkillTestServer(t)
	b := NewBlueprintsApplier(nil, "", nil, nil, nil, newTestSkillsClient(t, srv.URL), false, true /* upgrade */, &bytes.Buffer{})

	sk := SkillFile{
		Name:        "deploy",
		Description: "d",
		Content:     "c",
		SourceFile:  "skills/deploy/SKILL.md",
		Files: []SkillBundleFile{
			{Path: "scripts/x.sh", Content: []byte("#!/bin/sh\n"), Mode: 0o755},
		},
	}
	existing := map[string]*sdkskills.Skill{"deploy": {ID: "skill-1", Name: "deploy"}}

	r := b.blueprintSkill(context.Background(), sk, existing)
	require.Equal(t, BlueprintsActionUpdated, r.Action, "result error: %v", r.Error)

	require.Len(t, s.puts, 1)
	require.Len(t, s.puts[0].Files, 1)
	assert.Equal(t, "scripts/x.sh", s.puts[0].Files[0].Path)
}

// TestBlueprintSkillUpdate_NoBundleDescriptionLeavesStoredFiles pins the nil
// contract: a SkillFile whose source did not describe a bundle (hand-written
// tests, legacy callers) must not clear the stored files.
func TestBlueprintSkillUpdate_NoBundleDescriptionLeavesStoredFiles(t *testing.T) {
	srv, s := newBlueprintSkillTestServer(t)
	b := NewBlueprintsApplier(nil, "", nil, nil, nil, newTestSkillsClient(t, srv.URL), false, true, &bytes.Buffer{})

	sk := SkillFile{Name: "deploy", Description: "d", Content: "c", SourceFile: "skills/deploy/SKILL.md"}
	existing := map[string]*sdkskills.Skill{"deploy": {ID: "skill-1", Name: "deploy"}}

	r := b.blueprintSkill(context.Background(), sk, existing)
	require.Equal(t, BlueprintsActionUpdated, r.Action, "result error: %v", r.Error)
	assert.Empty(t, s.puts, "a nil Files slice means the bundle was not described")
}
