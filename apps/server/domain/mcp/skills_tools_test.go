package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/skills"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// connectTestDB opens a throwaway test database owned by this test, so each
// test runs against a uniquely-named database it drops on cleanup. Skips when
// unavailable or in short mode; fails when REQUIRE_DB is set.
func connectTestDB(t *testing.T) *bun.DB {
	t.Helper()
	if testing.Short() {
		testdb.SkipOrFatal(t, "Skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "mcp_skills")
	t.Cleanup(tdb.Close)
	return tdb.DB
}

// fakeEmbedder implements skills.Embedder and graph.EmbeddingService for tests.
type fakeEmbedder struct {
	vec []float32
	err error
}

func (f *fakeEmbedder) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.vec, nil
}

// EmbedDocument satisfies graph.EmbeddingService. These tests build a graph
// service with this fake but never exercise relationship triplet embedding, so
// the document path returns the same vector as the query path.
func (f *fakeEmbedder) EmbedDocument(ctx context.Context, text string) ([]float32, error) {
	return f.EmbedQuery(ctx, text)
}

func testVector() []float32 {
	v := make([]float32, 768)
	for i := range v {
		v[i] = float32(i%5) / 10
	}
	return v
}

func uniqueName(prefix string) string {
	return prefix + "-" + uuid.NewString()
}

// seedProject creates a real org + project row (kb.skills has FK constraints on
// project_id and org_id) and returns their IDs.
func seedProject(t *testing.T, db bun.IDB) (orgID, projectID string) {
	t.Helper()
	ctx := context.Background()
	orgID = uuid.NewString()
	projectID = uuid.NewString()
	_, err := db.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "test-org-"+orgID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		projectID, orgID, "test-project-"+projectID)
	require.NoError(t, err)
	return orgID, projectID
}

// toolResultText extracts the JSON text from a ToolResult.
func toolResultText(t *testing.T, res *ToolResult, err error) string {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Len(t, res.Content, 1)
	return res.Content[0].Text
}

// seedMember creates a user profile plus an org membership for orgID and
// returns the user id, so a caller can be authorized against a project's
// owning org (mirrors the skills domain's seedOrgMember).
func seedMember(t *testing.T, db bun.IDB, orgID string) string {
	t.Helper()
	ctx := context.Background()
	userID := uuid.NewString()
	_, err := db.ExecContext(ctx,
		`INSERT INTO core.user_profiles (id, zitadel_user_id, display_name) VALUES (?, ?, ?)`,
		userID, "zitadel-"+userID, "Test User")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx,
		`INSERT INTO kb.organization_memberships (organization_id, user_id, role, created_at) VALUES (?, ?, 'org_admin', NOW())`,
		orgID, userID)
	require.NoError(t, err)
	return userID
}

// memberCtx returns a context carrying the given caller as the authenticated
// principal (the source AuthorizeSkillAccess/AuthorizeSkillWrite read via
// auth.RequireUser).
func memberCtx(userID string) context.Context {
	return auth.ContextWithUser(context.Background(), &auth.AuthUser{ID: userID})
}

func TestExecuteCreateSkill_ProjectScopedWithEmbedding(t *testing.T) {
	db := connectTestDB(t)
	ctx := context.Background()

	t.Run("populates description embedding", func(t *testing.T) {
		repo := skills.NewRepository(db, slog.Default(), skills.WithEmbedder(&fakeEmbedder{vec: testVector()}))
		svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}

		orgID, projectID := seedProject(t, db)
		// A real MCP invocation carries the authenticated caller: the create
		// resolves the write tier against the project's owning org.
		res, err := svc.executeCreateSkill(memberCtx(seedMember(t, db, orgID)), projectID, map[string]any{
			"name":        uniqueName("agent-skill"),
			"description": "A skill created via MCP",
			"content":     "# Steps\n1. Do the thing",
		})
		text := toolResultText(t, res, err)

		var dto map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &dto))
		assert.Equal(t, "project", dto["scope"])
		assert.NotEmpty(t, dto["id"])

		// The stored skill must have a non-null description_embedding.
		id, perr := uuid.Parse(dto["id"].(string))
		require.NoError(t, perr)
		stored, ferr := repo.FindByID(ctx, id)
		require.NoError(t, ferr)
		assert.NotEmpty(t, stored.DescriptionEmbedding, "MCP create must produce a non-null description_embedding")
	})

	t.Run("embedding failure non-fatal with null embedding", func(t *testing.T) {
		repo := skills.NewRepository(db, slog.Default(), skills.WithEmbedder(&fakeEmbedder{err: errors.New("embeddings down")}))
		svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}

		orgID, projectID := seedProject(t, db)
		res, err := svc.executeCreateSkill(memberCtx(seedMember(t, db, orgID)), projectID, map[string]any{
			"name":        uniqueName("agent-skill"),
			"description": "skill created despite embedding failure",
			"content":     "# Still here",
		})
		text := toolResultText(t, res, err)

		var dto map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &dto))
		assert.NotEmpty(t, dto["id"], "skill must still be created when embedding fails")

		id, perr := uuid.Parse(dto["id"].(string))
		require.NoError(t, perr)
		stored, ferr := repo.FindByID(ctx, id)
		require.NoError(t, ferr)
		assert.Empty(t, stored.DescriptionEmbedding, "embedding must be null when generation fails")
	})

	t.Run("unauthenticated caller is refused before the write", func(t *testing.T) {
		// #1916 ran the shared authorizer *after* CreateWithFiles, so an
		// unauthorized caller received an error for a skill that had already
		// been stored. The refusal must come first and leave nothing behind.
		repo := skills.NewRepository(db, slog.Default())
		svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}

		_, projectID := seedProject(t, db)
		name := uniqueName("agent-skill")
		_, err := svc.executeCreateSkill(ctx, projectID, map[string]any{
			"name":        name,
			"description": "must not be created",
			"content":     "# Body",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unauthorized")

		var n int
		require.NoError(t, db.NewSelect().TableExpr("kb.skills").
			Where("name = ?", name).ColumnExpr("count(*)").
			Scan(ctx, &n))
		assert.Zero(t, n, "an unauthorized create must not leave a skill row behind")
	})

	t.Run("invalid name rejected via shared validation", func(t *testing.T) {
		repo := skills.NewRepository(db, slog.Default())
		svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}

		_, err := svc.executeCreateSkill(ctx, uuid.NewString(), map[string]any{
			"name":        "Invalid Name!",
			"description": "desc",
			"content":     "content",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "create_skill")
	})

	t.Run("empty content rejected", func(t *testing.T) {
		repo := skills.NewRepository(db, slog.Default())
		svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}

		_, err := svc.executeCreateSkill(ctx, uuid.NewString(), map[string]any{
			"name":        uniqueName("agent-skill"),
			"description": "desc",
			"content":     "",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "content")
	})
}

// TestExecuteCreateSkill_AgentProvenanceNamesAgent pins the actor attribution of
// a foreground agent write: Metadata.Author must be the agent definition's name,
// because the lifecycle announcement names the producer from provenance alone.
// Without it the message is the bare skill name instead of "created by agent
// coding".
func TestExecuteCreateSkill_AgentProvenanceNamesAgent(t *testing.T) {
	db := connectTestDB(t)
	ctx := context.Background()
	repo := skills.NewRepository(db, slog.Default())
	svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}

	orgID, projectID := seedProject(t, db)
	definitionID := uuid.New()
	_, err := db.ExecContext(ctx,
		`INSERT INTO kb.agent_definitions (id, project_id, name) VALUES (?, ?, ?)`,
		definitionID, projectID, "coding")
	require.NoError(t, err)

	// An agent write still carries the authenticated caller; the actor adds
	// provenance attribution on top of it.
	agentCtx := auth.WithActor(memberCtx(seedMember(t, db, orgID)), "agent", &definitionID)
	res, err := svc.executeCreateSkill(agentCtx, projectID, map[string]any{
		"name":        uniqueName("agent-skill"),
		"description": "A skill created by a foreground agent tool",
		"content":     "# Steps\n1. Do the thing",
	})
	text := toolResultText(t, res, err)

	var dto map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &dto))
	id, perr := uuid.Parse(dto["id"].(string))
	require.NoError(t, perr)

	stored, ferr := repo.FindByID(ctx, id)
	require.NoError(t, ferr)
	require.NotNil(t, stored.Metadata)
	assert.Equal(t, skills.SourceAgent, stored.Metadata.Source)
	assert.Equal(t, "agent", stored.Metadata.CreatedBy)
	assert.Equal(t, "coding", stored.Metadata.Author,
		"an agent-written skill must name its agent so the announcement is attributed")
}

func TestExecuteGetSkill_NameResolution(t *testing.T) {
	db := connectTestDB(t)
	repo := skills.NewRepository(db, slog.Default())
	svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}
	ctx := context.Background()

	orgID, projectID := seedProject(t, db)
	name := uniqueName("shared-skill")

	// Global skill with the name.
	global := &skills.Skill{Name: name, Description: "global version", Content: "global content"}
	require.NoError(t, repo.Create(ctx, global))

	// Project-scoped skill with the same name (should win).
	project := &skills.Skill{Name: name, Description: "project version", Content: "project content", ProjectID: &projectID}
	require.NoError(t, repo.Create(ctx, project))

	memberID := seedMember(t, db, orgID)

	t.Run("resolves project-scoped skill by name", func(t *testing.T) {
		// The read is authorized in the caller's function (mcp-authz pairing), so
		// the call carries the authenticated member a real MCP invocation has.
		res, err := svc.executeGetSkill(memberCtx(memberID), projectID, map[string]any{"skill_id": name})
		text := toolResultText(t, res, err)
		var dto map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &dto))
		assert.Equal(t, "project", dto["scope"])
		assert.Equal(t, "project content", dto["content"])
	})

	t.Run("falls back to global when no project-scoped match", func(t *testing.T) {
		otherProject := uuid.NewString()
		res, err := svc.executeGetSkill(ctx, otherProject, map[string]any{"skill_id": name})
		text := toolResultText(t, res, err)
		var dto map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &dto))
		assert.Equal(t, "global", dto["scope"])
		assert.Equal(t, "global content", dto["content"])
	})

	t.Run("resolves by UUID", func(t *testing.T) {
		// UUID path is authorization-gated; a member of the owning org succeeds.
		res, err := svc.executeGetSkill(memberCtx(memberID), projectID, map[string]any{"skill_id": project.ID.String()})
		text := toolResultText(t, res, err)
		var dto map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &dto))
		assert.Equal(t, project.ID.String(), dto["id"])
	})

	t.Run("unknown name errors", func(t *testing.T) {
		_, err := svc.executeGetSkill(ctx, projectID, map[string]any{"skill_id": "does-not-exist"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})
}

// TestExecuteCreateSkill_AgentProvenanceIsProjectScoped pins that the agent name
// stamped on a skill comes from the skills repository's project-scoped lookup: a
// definition from another project never names the author, so the read cannot
// leak a definition name into a skill's provenance cross-project.
func TestExecuteCreateSkill_AgentProvenanceIsProjectScoped(t *testing.T) {
	db := connectTestDB(t)
	ctx := context.Background()
	repo := skills.NewRepository(db, slog.Default())
	svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}

	orgA, projectA := seedProject(t, db)
	_, projectB := seedProject(t, db)
	foreignDefinitionID := uuid.New()
	_, err := db.ExecContext(ctx,
		`INSERT INTO kb.agent_definitions (id, project_id, name) VALUES (?, ?, ?)`,
		foreignDefinitionID, projectB, "foreign-agent")
	require.NoError(t, err)

	agentCtx := auth.WithActor(memberCtx(seedMember(t, db, orgA)), "agent", &foreignDefinitionID)
	res, err := svc.executeCreateSkill(agentCtx, projectA, map[string]any{
		"name":        uniqueName("agent-skill"),
		"description": "A skill created with a foreign agent actor",
		"content":     "# Steps\n1. Do the thing",
	})
	text := toolResultText(t, res, err)

	var dto map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &dto))
	id, perr := uuid.Parse(dto["id"].(string))
	require.NoError(t, perr)

	stored, ferr := repo.FindByID(ctx, id)
	require.NoError(t, ferr)
	require.NotNil(t, stored.Metadata)
	assert.Equal(t, skills.SourceAgent, stored.Metadata.Source)
	assert.Empty(t, stored.Metadata.Author,
		"a definition outside the caller's project must not name the author")
}

func TestSkillsToolScopeFiltering(t *testing.T) {
	defs := skillsToolDefinitions()
	require.Len(t, defs, 8)

	t.Run("skills:write implies skills:read", func(t *testing.T) {
		expanded := expandScopesSet([]string{"skills:write"})
		assert.True(t, expanded["skills:read"], "skills:write must imply skills:read")
		assert.True(t, expanded["skills:write"])
	})

	t.Run("read scope exposes only read tools", func(t *testing.T) {
		filtered := FilterToolsForScopes(defs, []string{"skills:read"})
		names := toolNames(filtered)
		assert.ElementsMatch(t, []string{"skill-list", "skill-get", "skill-file-get"}, names)
	})

	t.Run("write scope exposes all skill tools", func(t *testing.T) {
		filtered := FilterToolsForScopes(defs, []string{"skills:write"})
		names := toolNames(filtered)
		assert.ElementsMatch(t, []string{"skill-list", "skill-get", "skill-file-get", "skill-file-put", "skill-create", "skill-update", "skill-patch", "skill-delete"}, names)
	})

	t.Run("no skills:read hides the file read", func(t *testing.T) {
		filtered := FilterToolsForScopes(defs, []string{"graph:read"})
		assert.NotContains(t, toolNames(filtered), "skill-file-get")
	})

	t.Run("no scope exposes nothing", func(t *testing.T) {
		filtered := FilterToolsForScopes(defs, nil)
		assert.Empty(t, filtered)
	})
}

func toolNames(defs []ToolDefinition) []string {
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

func TestExecuteUpdateSkill_SharedValidation(t *testing.T) {
	db := connectTestDB(t)
	repo := skills.NewRepository(db, slog.Default())
	svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}
	ctx := context.Background()

	orgID, pid := seedProject(t, db)
	sk := &skills.Skill{Name: uniqueName("update-me"), Description: "desc", Content: "content", ProjectID: &pid}
	require.NoError(t, repo.Create(ctx, sk))

	// The update UUID path is authorization-gated; a member of the owning org
	// reaches the shared validation / update logic.
	authCtx := memberCtx(seedMember(t, db, orgID))

	t.Run("empty description rejected", func(t *testing.T) {
		_, err := svc.executeUpdateSkill(authCtx, map[string]any{
			"skill_id":    sk.ID.String(),
			"description": "",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "description")
	})

	t.Run("valid update succeeds", func(t *testing.T) {
		res, err := svc.executeUpdateSkill(authCtx, map[string]any{
			"skill_id":    sk.ID.String(),
			"description": "updated via MCP",
			"content":     "updated content via MCP",
		})
		text := toolResultText(t, res, err)
		var dto map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &dto))
		assert.Equal(t, "updated via MCP", dto["description"])
	})
}

// TestExecuteSkillTools_CrossProjectScoped is the fail-first for issue #1041's
// MCP leg: the UUID-keyed get/update/delete tools must match the REST tier
// resolution (shared helper), so a caller in project A cannot read or mutate a
// project B skill by UUID, and global writes are refused (no superadmin on the
// project-scoped MCP surface). The legitimate paths (own project, global read)
// still work.
func TestExecuteSkillTools_CrossProjectScoped(t *testing.T) {
	db := connectTestDB(t)
	repo := skills.NewRepository(db, slog.Default())
	svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}
	ctx := context.Background()

	orgA, projectA := seedProject(t, db)
	_, projectB := seedProject(t, db)

	skillA := &skills.Skill{Name: uniqueName("proj-a"), Description: "A", Content: "content A", ProjectID: &projectA}
	require.NoError(t, repo.Create(ctx, skillA))

	skillB := &skills.Skill{Name: uniqueName("proj-b"), Description: "B", Content: "TOP-SECRET-B", ProjectID: &projectB}
	require.NoError(t, repo.Create(ctx, skillB))

	global := &skills.Skill{Name: uniqueName("global"), Description: "G", Content: "global content"}
	require.NoError(t, repo.Create(ctx, global))

	attacker := memberCtx(seedMember(t, db, orgA)) // member of org A only

	t.Run("cross-project get by UUID refused (404)", func(t *testing.T) {
		_, err := svc.executeGetSkill(attacker, projectA, map[string]any{"skill_id": skillB.ID.String()})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("cross-project update by UUID refused (404)", func(t *testing.T) {
		_, err := svc.executeUpdateSkill(attacker, map[string]any{
			"skill_id": skillB.ID.String(),
			"content":  "pwned",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("cross-project delete by UUID refused (404)", func(t *testing.T) {
		_, err := svc.executeDeleteSkill(attacker, map[string]any{"skill_id": skillB.ID.String()})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("global update refused (no superadmin on MCP)", func(t *testing.T) {
		_, err := svc.executeUpdateSkill(attacker, map[string]any{
			"skill_id": global.ID.String(),
			"content":  "pwned global",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forbidden")
	})

	t.Run("global delete refused (no superadmin on MCP)", func(t *testing.T) {
		_, err := svc.executeDeleteSkill(attacker, map[string]any{"skill_id": global.ID.String()})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forbidden")
	})

	t.Run("own-project delete succeeds", func(t *testing.T) {
		_, err := svc.executeDeleteSkill(attacker, map[string]any{"skill_id": skillA.ID.String()})
		require.NoError(t, err)
		_, ferr := repo.FindByID(ctx, skillA.ID)
		require.Error(t, ferr, "own-project skill must actually be deleted")
	})

	t.Run("global read by any authenticated caller succeeds", func(t *testing.T) {
		stranger := memberCtx(uuid.NewString()) // belongs to no org
		res, err := svc.executeGetSkill(stranger, projectA, map[string]any{"skill_id": global.ID.String()})
		text := toolResultText(t, res, err)
		var dto map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &dto))
		assert.Equal(t, "global", dto["scope"])
	})
}

// TestExecuteGetSkill_IncludesFileList pins that skill-get reports the bundle's
// file metadata (so the caller can ask skill-file-get for one) without inlining
// any file bytes.
func TestExecuteGetSkill_IncludesFileList(t *testing.T) {
	db := connectTestDB(t)
	repo := skills.NewRepository(db, slog.Default())
	svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}
	ctx := context.Background()

	orgID, projectID := seedProject(t, db)
	sk := &skills.Skill{Name: uniqueName("bundle"), Description: "d", Content: "body", ProjectID: &projectID}
	require.NoError(t, repo.Create(ctx, sk))
	_, err := repo.ReplaceFiles(ctx, sk.ID, []skills.SkillFile{
		{Path: "references/api.md", Content: []byte("# secret-api-body\n"), Mode: skills.FileModeData},
	})
	require.NoError(t, err)

	ctx = memberCtx(seedMember(t, db, orgID))

	res, err := svc.executeGetSkill(ctx, projectID, map[string]any{"skill_id": sk.ID.String()})
	text := toolResultText(t, res, err)

	var dto struct {
		Files []struct {
			Path string `json:"path"`
			Size int    `json:"size"`
		} `json:"files"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &dto))
	require.Len(t, dto.Files, 1)
	assert.Equal(t, "references/api.md", dto.Files[0].Path)
	assert.Equal(t, len("# secret-api-body\n"), dto.Files[0].Size)
	assert.NotContains(t, text, "secret-api-body", "the DTO carries file metadata, never bytes")
}

// TestExecuteGetSkillFile covers the sandbox-less text read: text comes back,
// binary is reported by path and size, and a missing path is an error.
func TestExecuteGetSkillFile(t *testing.T) {
	db := connectTestDB(t)
	repo := skills.NewRepository(db, slog.Default())
	svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}

	orgID, projectID := seedProject(t, db)
	sk := &skills.Skill{Name: uniqueName("bundle"), Description: "d", Content: "body", ProjectID: &projectID}
	require.NoError(t, repo.Create(context.Background(), sk))
	_, err := repo.ReplaceFiles(context.Background(), sk.ID, []skills.SkillFile{
		{Path: "references/api.md", Content: []byte("# API\n"), Mode: skills.FileModeData},
		{Path: "assets/blob.bin", Content: []byte{0xff, 0xfe, 0x00}, Mode: skills.FileModeData},
	})
	require.NoError(t, err)

	ctx := memberCtx(seedMember(t, db, orgID))

	t.Run("text is returned", func(t *testing.T) {
		res, err := svc.executeGetSkillFile(ctx, projectID, map[string]any{
			"skill_id": sk.ID.String(), "path": "references/api.md",
		})
		text := toolResultText(t, res, err)
		var got skills.TextFileRead
		require.NoError(t, json.Unmarshal([]byte(text), &got))
		assert.Equal(t, "references/api.md", got.Path)
		assert.Equal(t, "# API\n", got.Content)
		assert.False(t, got.Binary)
		assert.False(t, got.Truncated)
	})

	t.Run("binary is refused as text", func(t *testing.T) {
		res, err := svc.executeGetSkillFile(ctx, projectID, map[string]any{
			"skill_id": sk.ID.String(), "path": "assets/blob.bin",
		})
		text := toolResultText(t, res, err)
		var got skills.TextFileRead
		require.NoError(t, json.Unmarshal([]byte(text), &got))
		assert.True(t, got.Binary)
		assert.Empty(t, got.Content)
		assert.Equal(t, 3, got.Size)
	})

	t.Run("unknown path errors rather than returning empty text", func(t *testing.T) {
		_, err := svc.executeGetSkillFile(ctx, projectID, map[string]any{
			"skill_id": sk.ID.String(), "path": "missing.txt",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("a missing path argument is a validation error", func(t *testing.T) {
		_, err := svc.executeGetSkillFile(ctx, projectID, map[string]any{"skill_id": sk.ID.String()})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "'path' is required")
	})
}

// TestExecuteGetSkill_RecordsMCPLoad pins the load counter on the MCP surface:
// get_skill counts one mcp-get load under the skill's own project, and a
// skill-file-get is not a second load.
func TestExecuteGetSkill_RecordsMCPLoad(t *testing.T) {
	db := connectTestDB(t)
	repo := skills.NewRepository(db, slog.Default())
	svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}

	orgID, projectID := seedProject(t, db)
	// A second project in the same org: a token for it can reach a skill by id
	// (org membership is what AuthorizeSkillAccess checks), so the load must be
	// attributed to the skill's project, not to the token's.
	otherProject := uuid.NewString()
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		otherProject, orgID, "other-"+otherProject)
	require.NoError(t, err)

	sk := &skills.Skill{Name: uniqueName("counted"), Description: "d", Content: "body", ProjectID: &projectID}
	require.NoError(t, repo.Create(context.Background(), sk))
	_, err = repo.ReplaceFiles(context.Background(), sk.ID, []skills.SkillFile{
		{Path: "references/api.md", Content: []byte("# API\n"), Mode: skills.FileModeData},
	})
	require.NoError(t, err)

	ctx := memberCtx(seedMember(t, db, orgID))

	_, err = svc.executeGetSkill(ctx, otherProject, map[string]any{"skill_id": sk.ID.String()})
	require.NoError(t, err)
	_, err = svc.executeGetSkillFile(ctx, otherProject, map[string]any{
		"skill_id": sk.ID.String(), "path": "references/api.md",
	})
	require.NoError(t, err)

	type loadRow struct {
		ProjectID         string  `bun:"project_id"`
		AgentDefinitionID *string `bun:"agent_definition_id"`
		ActorType         string  `bun:"actor_type"`
		Source            string  `bun:"source"`
	}
	var rows []loadRow
	require.NoError(t, db.NewSelect().
		TableExpr("kb.skill_load_events").
		ColumnExpr("project_id::text AS project_id, agent_definition_id, actor_type, source").
		Where("skill_id = ?", sk.ID).
		Scan(context.Background(), &rows))
	require.Len(t, rows, 1, "the file read must not be a second load")
	assert.Equal(t, projectID, rows[0].ProjectID, "attributed to the skill's project, not the token's")
	assert.Nil(t, rows[0].AgentDefinitionID)
	assert.Equal(t, "user", rows[0].ActorType)
	assert.Equal(t, skills.LoadSourceMCPGet, rows[0].Source)
}

// TestExecuteGetSkill_StampedActorAttribution pins the per-agent MCP endpoint
// path: the endpoint stamps actor_type='agent' with the agent DEFINITION id, so
// that load is attributed to the agent, and a stamp whose type the event CHECK
// does not know is bucketed as system rather than failing the write and rolling
// back the curator counter with it.
func TestExecuteGetSkill_StampedActorAttribution(t *testing.T) {
	db := connectTestDB(t)
	repo := skills.NewRepository(db, slog.Default())
	svc := &Service{skillsRepo: repo, db: db, log: slog.Default()}
	orgID, projectID := seedProject(t, db)
	baseCtx := memberCtx(seedMember(t, db, orgID))

	newSkill := func(t *testing.T) *skills.Skill {
		t.Helper()
		sk := &skills.Skill{Name: uniqueName("stamped"), Description: "d", Content: "body", ProjectID: &projectID}
		require.NoError(t, repo.Create(context.Background(), sk))
		return sk
	}
	loadsOf := func(t *testing.T, skillID uuid.UUID) (actorType string, defID *string, n int) {
		t.Helper()
		var rows []struct {
			ActorType         string  `bun:"actor_type"`
			AgentDefinitionID *string `bun:"agent_definition_id"`
		}
		require.NoError(t, db.NewSelect().
			TableExpr("kb.skill_load_events").
			ColumnExpr("actor_type, agent_definition_id").
			Where("skill_id = ?", skillID).
			Scan(context.Background(), &rows))
		if len(rows) > 0 {
			actorType, defID = rows[0].ActorType, rows[0].AgentDefinitionID
		}
		return actorType, defID, len(rows)
	}

	t.Run("agent stamp carries the definition id", func(t *testing.T) {
		sk := newSkill(t)
		defID := uuid.NewString()
		ctx := auth.WithActor(baseCtx, graph.ActorAgent, ptrUUID(defID))
		_, err := svc.executeGetSkill(ctx, projectID, map[string]any{"skill_id": sk.ID.String()})
		require.NoError(t, err)

		actorType, gotDef, n := loadsOf(t, sk.ID)
		require.Equal(t, 1, n)
		assert.Equal(t, graph.ActorAgent, actorType)
		require.NotNil(t, gotDef)
		assert.Equal(t, defID, *gotDef)
	})

	t.Run("unknown stamp is counted as system", func(t *testing.T) {
		sk := newSkill(t)
		ctx := auth.WithActor(baseCtx, "not-a-known-actor", ptrUUID(uuid.NewString()))
		_, err := svc.executeGetSkill(ctx, projectID, map[string]any{"skill_id": sk.ID.String()})
		require.NoError(t, err)

		actorType, gotDef, n := loadsOf(t, sk.ID)
		require.Equal(t, 1, n)
		assert.Equal(t, graph.ActorSystem, actorType)
		assert.Nil(t, gotDef)

		usage, err := repo.GetSkillUsage(context.Background(), sk.ID)
		require.NoError(t, err)
		require.NotNil(t, usage)
		assert.Equal(t, int64(1), usage.UseCount, "the counter must not roll back with an unknown stamp")
	})
}

func ptrUUID(s string) *uuid.UUID {
	id := uuid.MustParse(s)
	return &id
}
