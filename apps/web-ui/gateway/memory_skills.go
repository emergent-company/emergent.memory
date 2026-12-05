package main

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Branch is one graph branch (GET /api/graph/branches). The "main" branch is
// implicit (branch_id absent), so it is not part of this list.
type Branch struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
	// MergedAt is set once the branch has been merged into main; empty while
	// the branch is still open.
	MergedAt string `json:"merged_at,omitempty"`
	// Origin is who or what created the branch (extraction | agent | manual |
	// system); OriginLabel is the human-readable source (source document
	// filename, agent name, user name). Both are metadata for labels — every
	// branch is read the same way.
	Origin      string `json:"origin,omitempty"`
	OriginID    string `json:"origin_id,omitempty"`
	OriginLabel string `json:"origin_label,omitempty"`
}

// branchDisplayName is how a branch is presented to a person: its origin and
// source when known ("Extraction · Invoice.pdf"), else its name. Extraction
// branch names are opaque (extraction/<doc>/<job>) so the label is the only
// readable thing in a picker.
func branchDisplayName(b Branch) string {
	switch b.Origin {
	case "extraction":
		if b.OriginLabel != "" {
			return "Extraction · " + b.OriginLabel
		}
		return "Extraction · " + b.Name
	case "agent":
		if b.OriginLabel != "" {
			return "Agent · " + b.OriginLabel
		}
		return "Agent · " + b.Name
	case "system":
		if b.OriginLabel != "" {
			return "System · " + b.OriginLabel
		}
		return "System · " + b.Name
	}
	return b.Name
}

// ListBranches lists the project's graph branches (excluding the implicit main
// branch).
func (m *MemoryClient) ListBranches(ctx context.Context) ([]Branch, error) {
	var out []Branch
	if err := m.doH(ctx, http.MethodGet, "/api/graph/branches", nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// --- skills ---

// SkillMetadata is the optional provenance block of a skill. All fields are
// recorded by the source that authored the skill (registry, file, …) and are
// read-only from the gateway's perspective.
type SkillMetadata struct {
	Source      string `json:"source,omitempty"`
	License     string `json:"license,omitempty"`
	Version     string `json:"version,omitempty"`
	SourceURL   string `json:"source_url,omitempty"`
	OriginID    string `json:"origin_id,omitempty"`
	ContentHash string `json:"content_hash,omitempty"`
	// OriginCommit is the 40-hex commit a source import resolved when the
	// source has a revision identity (a GitHub source does; an archive or a
	// well-known raw file does not, so it stays empty for those).
	OriginCommit string `json:"origin_commit,omitempty"`
	Location     string `json:"location,omitempty"`
	// LifecycleState is maintained by memory's curator for agent-created
	// skills: active | stale | archived. Archived skills are not auto-loaded
	// or semantically retrieved; they remain readable by name.
	LifecycleState string `json:"lifecycle_state,omitempty"`
	// Capture provenance, present on agent-created skills: the display name of
	// the agent that wrote it, the run it learned from, and whether a person or
	// an agent created it. The Skills page shows the author and run so a learned
	// row can be traced back to the run that produced it.
	Author    string `json:"author,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	CreatedBy string `json:"created_by,omitempty"`

	// Pinned skills are never aged by the curator; locked skills refuse
	// agent-initiated writes.
	Pinned bool `json:"pinned,omitempty"`
	Locked bool `json:"locked,omitempty"`
}

// Skill mirrors memory's SkillDTO. Skills responses are BARE JSON (a list is
// {"skills":[...]}, a single object is the DTO directly) — unlike the
// agent-definition routes there is no {success,data,error} envelope.
type Skill struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	Content      string         `json:"content"`
	Metadata     *SkillMetadata `json:"metadata,omitempty"`
	HasEmbedding bool           `json:"hasEmbedding"`
	ProjectID    string         `json:"projectId,omitempty"`
	OrgID        string         `json:"orgId,omitempty"`
	Scope        string         `json:"scope"`
	CreatedAt    string         `json:"createdAt,omitempty"`
	UpdatedAt    string         `json:"updatedAt,omitempty"`
}

// LifecycleState returns the stored lifecycle state, defaulting to active
// (mirrors memory's Skill.LifecycleStateOrDefault).
func (s Skill) LifecycleState() string {
	if s.Metadata == nil || s.Metadata.LifecycleState == "" {
		return "active"
	}
	return s.Metadata.LifecycleState
}

// Archived reports whether the curator has aged this skill out. Archived
// skills stay visible here but are hidden from agents until restored.
func (s Skill) Archived() bool { return s.LifecycleState() == "archived" }

// IsPinned reports whether the curator is barred from ageing this skill.
func (s Skill) IsPinned() bool { return s.Metadata != nil && s.Metadata.Pinned }

// InstalledFromSource reports whether this row came from a source import
// (GitHub, an archive, or a well-known index) rather than being written by
// hand. An import always records at least one of origin_id, origin_commit or
// source_url; a hand-written row records none of them, which is the same
// distinction memory uses to refuse adopting a hand-written skill on re-import.
// The detail page gates its provenance block on this, so a hand-written skill
// shows no provenance table rather than an empty one.
func (s Skill) InstalledFromSource() bool {
	if s.Metadata == nil {
		return false
	}
	m := s.Metadata
	return m.OriginID != "" || m.OriginCommit != "" || m.SourceURL != ""
}

// ListSkills lists the project's skills merged with org- and global-scope
// skills (GET /api/projects/{projectID}/skills).
func (m *MemoryClient) ListSkills(ctx context.Context) ([]Skill, error) {
	var out struct {
		Skills []Skill `json:"skills"`
	}
	if err := m.do(ctx, http.MethodGet, "/api/projects/"+m.projectIDFor(ctx)+"/skills", nil, &out); err != nil {
		return nil, err
	}
	return out.Skills, nil
}

// ListSkillsIncludingArchived lists the project's skills merged with org- and
// global-scope skills, including archived ones (GET
// /api/projects/{projectID}/skills?includeArchived=true). Only the skills
// management page uses this: archived skills must stay visible and restorable
// there, while agent retrieval keeps excluding them on the server.
func (m *MemoryClient) ListSkillsIncludingArchived(ctx context.Context) ([]Skill, error) {
	var out struct {
		Skills []Skill `json:"skills"`
	}
	if err := m.do(ctx, http.MethodGet, "/api/projects/"+m.projectIDFor(ctx)+"/skills?includeArchived=true", nil, &out); err != nil {
		return nil, err
	}
	return out.Skills, nil
}

// GetSkill fetches a single skill by id (GET /api/skills/{id}). Unlike the
// other skill routes this one is global, not project-scoped.
func (m *MemoryClient) GetSkill(ctx context.Context, id string) (*Skill, error) {
	var out Skill
	if err := m.do(ctx, http.MethodGet, "/api/skills/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateSkill creates a project-scoped skill (POST
// /api/projects/{projectID}/skills). The name must be a slug
// (^[a-z0-9]+(-[a-z0-9]+)*$, 1–64 chars); description and content must be
// non-empty and content is capped at 1 MiB — memory enforces all of these.
func (m *MemoryClient) CreateSkill(ctx context.Context, name, description, content string) (*Skill, error) {
	body := map[string]any{"name": name, "description": description, "content": content}
	var out Skill
	if err := m.do(ctx, http.MethodPost, "/api/projects/"+m.projectIDFor(ctx)+"/skills", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateSkill partially updates a skill (PATCH
// /api/projects/{projectID}/skills/{id}). Only description and content are
// updatable — name and scope are immutable on the server.
func (m *MemoryClient) UpdateSkill(ctx context.Context, id, description, content string) (*Skill, error) {
	body := map[string]any{"description": description, "content": content}
	var out Skill
	if err := m.do(ctx, http.MethodPatch, "/api/projects/"+m.projectIDFor(ctx)+"/skills/"+id, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteSkill removes a project-scoped skill (DELETE
// /api/projects/{projectID}/skills/{id}, 204 no body).
func (m *MemoryClient) DeleteSkill(ctx context.Context, id string) error {
	return m.do(ctx, http.MethodDelete, "/api/projects/"+m.projectIDFor(ctx)+"/skills/"+id, nil, nil)
}

// RestoreSkill returns an archived skill to the active lifecycle state (POST
// /api/projects/{projectID}/skills/{id}/restore). Memory changes only the
// lifecycle state; every other metadata field is preserved. pin=true also pins
// the skill, the durable form that stops the curator from archiving it again.
func (m *MemoryClient) RestoreSkill(ctx context.Context, id string, pin bool) (*Skill, error) {
	path := "/api/projects/" + m.projectIDFor(ctx) + "/skills/" + url.PathEscape(id) + "/restore"
	body := map[string]any{"pin": pin}
	var out Skill
	if err := m.do(ctx, http.MethodPost, path, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- skill proposals ---

// SkillCaptureFinding mirrors memory's skills.LintFinding: one linter or
// security-scanner finding on a proposal. The list endpoint recomputes these
// live for pending proposals, so they are the current verdict rather than a
// snapshot taken when the proposal was staged.
type SkillCaptureFinding struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Message  string `json:"message"`
}

// SkillCaptureFile is one file of an install proposal's staged bundle. It is
// metadata only: memory never sends the bytes to the review page.
type SkillCaptureFile struct {
	Path       string `json:"path"`
	Size       int    `json:"size"`
	Mode       int    `json:"mode"`
	SHA256     string `json:"sha256"`
	Executable bool   `json:"executable"`
}

// SkillCaptureProposal mirrors memory's skills.ProposalDTO: an agent-captured skill
// change or an agent-initiated install waiting for a human decision. Proposals
// responses are BARE JSON (a list is {"proposals":[...]}), like the other skills
// routes and unlike the agent-definition {success,data,error} envelope.
type SkillCaptureProposal struct {
	ID          string                `json:"id"`
	ProjectID   string                `json:"projectId"`
	AgentID     string                `json:"agentId,omitempty"`
	AgentName   string                `json:"agentName,omitempty"`
	Kind        string                `json:"kind"`
	Name        string                `json:"name"`
	Description string                `json:"description"`
	Content     string                `json:"content"`
	BaseSkillID string                `json:"baseSkillId,omitempty"`
	Files       []SkillCaptureFile    `json:"files,omitempty"`
	SourceRef   string                `json:"sourceRef,omitempty"`
	Evidence    string                `json:"evidence,omitempty"`
	Confidence  float64               `json:"confidence"`
	Source      string                `json:"source"`
	Status      string                `json:"status"`
	AutoApplied bool                  `json:"autoApplied"`
	Findings    []SkillCaptureFinding `json:"findings,omitempty"`
	CreatedAt   string                `json:"createdAt"`
}

// Skill-capture proposal statuses as memory reports them. "applying" is a
// transient state (a reviewer claimed the row and the write is running) and is
// not offered as a filter: it lasts only for the duration of an approve.
const (
	proposalStatusPending  = "pending"
	proposalStatusApplied  = "applied"
	proposalStatusRejected = "rejected"
	proposalStatusFailed   = "failed"
	// proposalStatusAll asks memory for every status (the server maps "all" to
	// "no status filter").
	proposalStatusAll = "all"
)

// ListSkillCaptureProposals lists the project's skill proposals (GET
// /api/projects/{projectID}/skills/proposals?status=...&limit=...). status is
// pending, applied, rejected, failed or all; limit is the server's row cap
// (default 50, max 200 — the server clamps it). Pending is the only state the
// review controls act on; the other statuses are read-only history.
func (m *MemoryClient) ListSkillCaptureProposals(ctx context.Context, status string, limit int) ([]SkillCaptureProposal, error) {
	var out struct {
		Proposals []SkillCaptureProposal `json:"proposals"`
	}
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/api/projects/" + m.projectIDFor(ctx) + "/skills/proposals"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	if err := m.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Proposals, nil
}

// GetSkillCaptureProposal fetches one proposal (GET
// /api/projects/{projectID}/skills/proposals/{id}).
func (m *MemoryClient) GetSkillCaptureProposal(ctx context.Context, id string) (*SkillCaptureProposal, error) {
	var out SkillCaptureProposal
	path := "/api/projects/" + m.projectIDFor(ctx) + "/skills/proposals/" + url.PathEscape(id)
	if err := m.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ApproveSkillCaptureProposal approves and applies a pending proposal (POST
// /api/projects/{projectID}/skills/proposals/{id}/approve). memory re-runs the
// security scan on this path and can still block the write, so a failed call
// means the proposal stayed pending — the panel's redirect re-reads the list
// rather than assuming success.
func (m *MemoryClient) ApproveSkillCaptureProposal(ctx context.Context, id string) error {
	path := "/api/projects/" + m.projectIDFor(ctx) + "/skills/proposals/" + url.PathEscape(id) + "/approve"
	return m.do(ctx, http.MethodPost, path, map[string]any{}, nil)
}

// RejectSkillCaptureProposal marks a pending proposal rejected without touching the
// skill library (POST
// /api/projects/{projectID}/skills/proposals/{id}/reject).
func (m *MemoryClient) RejectSkillCaptureProposal(ctx context.Context, id string) error {
	path := "/api/projects/" + m.projectIDFor(ctx) + "/skills/proposals/" + url.PathEscape(id) + "/reject"
	return m.do(ctx, http.MethodPost, path, map[string]any{}, nil)
}

// --- skill import from a source ---

// Skill-import candidate actions, as memory reports them. A plan's action is the
// action its confirm would take, derived from the same predicate, so the review
// panel can promise the outcome it renders.
const (
	skillImportActionCreate    = "create"
	skillImportActionReplace   = "replace"
	skillImportActionUnchanged = "unchanged"
)

// SkillImportRequest mirrors memory's skills.ImportSkillRequest: the body of
// POST /api/skills/import.
//
// Token is a GitHub credential. It is sent only to memory (which forwards it to
// the GitHub hops and nothing else) and is never rendered, put in the URL, or
// logged by the gateway — see skills_install.go.
type SkillImportRequest struct {
	// Source is one of the four accepted forms: the github:owner/repo[@ref][#path]
	// shorthand, a github.com tree URL, an https archive URL on an allowed host,
	// or a well-known index URL with the entry id in the fragment.
	Source string `json:"source"`
	// Scope is "project", "org" or "global". Empty derives the organisation of
	// the caller's resolved project, which is what the gateway always asks for.
	Scope string `json:"scope,omitempty"`
	// ScopeID is the project or organisation id for a scope of project/org.
	ScopeID string `json:"scope_id,omitempty"`
	// Confirm installs. Without it memory only plans; the two client methods
	// below set it, so a caller cannot ask for a plan and get a write.
	Confirm bool `json:"confirm"`
	// Select narrows the install to the named candidate names. Absent installs
	// every candidate the plan offered.
	Select []string `json:"select,omitempty"`
	// Name renames the skill, legal only when exactly one candidate is selected.
	Name string `json:"name,omitempty"`
	// Commit is the commit the plan reported. Sending it back on confirm is what
	// makes the plan enforceable (design D3): memory refuses with 409 when the
	// source no longer resolves to it. A client that drops it silently loses
	// that guarantee, so InstallSkillSource always forwards it.
	Commit string `json:"commit,omitempty"`
	// Token is a GitHub credential. See the type comment.
	Token string `json:"token,omitempty"`
}

// SkillImportSource names what was resolved, with no revision detail beyond the
// commit. Identity is stable across revisions.
type SkillImportSource struct {
	Kind     string `json:"kind"`
	Identity string `json:"identity"`
	Commit   string `json:"commit,omitempty"`
	URL      string `json:"url,omitempty"`
}

// SkillImportFile is one file as the install would store it.
type SkillImportFile struct {
	Path string `json:"path"`
	Size int    `json:"size"`
	Mode int    `json:"mode"`
}

// SkillImportCandidate is one skill a plan offers. Conflict is true when a
// confirm would refuse this candidate (the name belongs to a skill that is not
// this source); the confirm is all-or-nothing, so one conflicted candidate
// refuses the request and every Action in that response is then counterfactual.
// Render Conflict first.
type SkillImportCandidate struct {
	Path          string            `json:"path"`
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	License       string            `json:"license"`
	Files         []SkillImportFile `json:"files"`
	FileCount     int               `json:"file_count"`
	TotalBytes    int               `json:"total_bytes"`
	HasExecutable bool              `json:"has_executable"`
	Conflict      bool              `json:"conflict"`
	// Action is what the confirm would do: create, replace or unchanged.
	Action   string   `json:"action"`
	Warnings []string `json:"warnings"`
}

// SkillImportScope is the tier an install targets. Derived is true when the body
// named no scope and memory took the organisation from the caller's project.
type SkillImportScope struct {
	Kind    string `json:"kind"`
	ID      string `json:"id,omitempty"`
	Derived bool   `json:"derived,omitempty"`
}

// SkillImportPlan is the 200 a plan answers with. Plan is always true, so a
// caller can tell the two response bodies apart without reading the request it
// made.
type SkillImportPlan struct {
	Plan       bool                   `json:"plan"`
	Source     SkillImportSource      `json:"source"`
	Commit     string                 `json:"commit,omitempty"`
	Scope      SkillImportScope       `json:"scope"`
	Candidates []SkillImportCandidate `json:"candidates"`
	Warnings   []string               `json:"warnings"`
}

// SkillImportInstalled is one skill a confirm created, replaced or left alone.
type SkillImportInstalled struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Created bool   `json:"created"`
}

// SkillImportResult is the 201 a confirm answers with.
type SkillImportResult struct {
	Installed []SkillImportInstalled `json:"installed"`
	Scope     SkillImportScope       `json:"scope"`
	Source    SkillImportSource      `json:"source"`
	Commit    string                 `json:"commit,omitempty"`
}

// PlanSkillImport resolves a source and returns what an install would do, without
// writing anything (POST /api/skills/import, confirm=false). It runs on the
// longer-bounded import client: one call re-resolves a ref, fetches and extracts
// a tree.
func (m *MemoryClient) PlanSkillImport(ctx context.Context, req SkillImportRequest) (*SkillImportPlan, error) {
	req.Confirm = false
	var out SkillImportPlan
	if err := m.doImport(ctx, http.MethodPost, "/api/skills/import", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// InstallSkillSource confirms a plan (POST /api/skills/import, confirm=true) and
// returns the installed rows.
//
// req.Commit is forwarded verbatim: memory compares it with what the source
// resolves to now and refuses with 409 naming the new commit, so a ref that moved
// between the plan and this call installs nothing (design D3). Dropping the field
// would silently degrade that into "install whatever the ref points at now", so
// this method never clears it.
func (m *MemoryClient) InstallSkillSource(ctx context.Context, req SkillImportRequest) (*SkillImportResult, error) {
	req.Confirm = true
	var out SkillImportResult
	if err := m.doImport(ctx, http.MethodPost, "/api/skills/import", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- Load insights ---

// SkillInsights is the skill load report (GET
// /api/projects/{projectID}/skills/insights): how often each skill body was
// actually served in one window, split by skill, agent, counting site and UTC
// day. Counts come from the load events recorded when a body is served, so a
// skill that is assigned to agents but never loads reads 0 rather than "used".
type SkillInsights struct {
	Since       string              `json:"since"`
	Until       string              `json:"until"`
	Totals      SkillLoadTotals     `json:"totals"`
	Daily       []SkillLoadDay      `json:"daily"`
	BySkill     []SkillLoadBySkill  `json:"bySkill"`
	ByAgent     []SkillLoadByAgent  `json:"byAgent"`
	BySource    []SkillLoadBySource `json:"bySource"`
	NeverLoaded []SkillNeverLoaded  `json:"neverLoaded"`
}

// SkillLoadTotals is the window summary.
type SkillLoadTotals struct {
	Loads        int64 `json:"loads"`
	SkillsLoaded int   `json:"skillsLoaded"`
	Agents       int   `json:"agents"`
}

// SkillLoadDay is one UTC day of the series; zero-load days are present.
type SkillLoadDay struct {
	Day   string `json:"day"`
	Loads int64  `json:"loads"`
}

// SkillLoadBySkill is one skill's loads in the window.
type SkillLoadBySkill struct {
	SkillID      string `json:"skillId"`
	Name         string `json:"name"`
	Loads        int64  `json:"loads"`
	Agents       int    `json:"agents"`
	LastLoadedAt string `json:"lastLoadedAt"`
}

// SkillLoadByAgent is one agent definition's loads in the window. An empty
// AgentDefinitionID holds loads no agent run produced (external MCP clients and
// system callers), so the rows add up to the window total.
type SkillLoadByAgent struct {
	AgentDefinitionID string `json:"agentDefinitionId"`
	AgentName         string `json:"agentName"`
	Loads             int64  `json:"loads"`
	Skills            int    `json:"skills"`
	LastLoadedAt      string `json:"lastLoadedAt"`
}

// SkillLoadBySource splits the window by counting site (agent-tool, mcp-get,
// backfill).
type SkillLoadBySource struct {
	Source string `json:"source"`
	Loads  int64  `json:"loads"`
}

// SkillNeverLoaded is a skill visible to the project that has never been
// loaded. All-time, not windowed.
type SkillNeverLoaded struct {
	SkillID string `json:"skillId"`
	Name    string `json:"name"`
}

// GetSkillInsights reads the project's load report for the last days calendar
// days, inclusive of today. An empty skillID asks for the whole project; a
// non-empty one scopes every breakdown to that skill, which is the detail
// page's read.
func (m *MemoryClient) GetSkillInsights(ctx context.Context, skillID string, days int) (*SkillInsights, error) {
	if days <= 0 {
		days = skillInsightsDefaultDays
	}
	until := time.Now().UTC()
	since := until.AddDate(0, 0, -(days - 1))
	q := url.Values{}
	q.Set("since", since.Format(time.RFC3339))
	q.Set("until", until.Format(time.RFC3339))
	if skillID != "" {
		q.Set("skillId", skillID)
	}
	reqURL := "/api/projects/" + m.projectIDFor(ctx) + "/skills/insights?" + q.Encode()
	var out SkillInsights
	if err := m.do(ctx, http.MethodGet, reqURL, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
