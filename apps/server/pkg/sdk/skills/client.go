// Package skills provides the Skills service client for the Memory API SDK.
// Skills are reusable Markdown workflow instructions that agents can load on demand.
package skills

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/auth"
	sdkerrors "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/errors"
)

// Client provides access to the Skills API.
type Client struct {
	http      *http.Client
	base      string
	auth      auth.Provider
	mu        sync.RWMutex
	orgID     string
	projectID string
}

// NewClient creates a new skills client.
func NewClient(httpClient *http.Client, baseURL string, authProvider auth.Provider, orgID, projectID string) *Client {
	return &Client{
		http:      httpClient,
		base:      baseURL,
		auth:      authProvider,
		orgID:     orgID,
		projectID: projectID,
	}
}

// SetContext sets the organization and project context.
func (c *Client) SetContext(orgID, projectID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.orgID = orgID
	c.projectID = projectID
}

// --- Types ---

// Skill is the full skill representation returned from the API.
type Skill struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Content     string         `json:"content"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	// Files is the bundle's file metadata (path, size, mode, sha256), never the
	// bytes: a list response carries it for every skill, so it cannot carry
	// every bundle's contents. Omitted for a body-only skill.
	Files     []SkillFileMeta `json:"files,omitempty"`
	ProjectID *string         `json:"projectId,omitempty"`
	OrgID     *string         `json:"orgId,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

// ListSkillsResponse is the response from list endpoints.
type ListSkillsResponse struct {
	Skills []*Skill `json:"skills"`
}

// CreateSkillRequest is the request to create a new skill.
//
// Files is optional: when non-nil the server writes the skill and its bundle in
// one transaction, so a rejected file fails the whole create. When nil the
// request is a body-only create.
type CreateSkillRequest struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Content     string         `json:"content"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	Files       []PutSkillFile `json:"files,omitempty"`
}

// UpdateSkillRequest is the request to partially update a skill.
// Only non-nil fields are sent.
//
// Files is the bundle's complete replacement set: a non-nil pointer (including a
// pointer to an empty slice) replaces the stored files in the same transaction
// as the body update, while nil leaves the bundle untouched.
type UpdateSkillRequest struct {
	Description *string         `json:"description,omitempty"`
	Content     *string         `json:"content,omitempty"`
	Metadata    map[string]any  `json:"metadata,omitempty"`
	Files       *[]PutSkillFile `json:"files,omitempty"`
}

// PutSkillFilesRequest replaces a skill's whole supporting-file bundle. It is
// the complete new file set: a file absent from it is deleted, and an empty
// (non-nil) Files array clears the bundle.
type PutSkillFilesRequest struct {
	Files []PutSkillFile `json:"files"`
}

// PutSkillFile is one file in a bundle replacement. Content is base64 because a
// bundle may hold bytes that are not valid UTF-8. Mode is 0644 (the default
// when omitted) or 0755.
type PutSkillFile struct {
	Path          string `json:"path"`
	ContentBase64 string `json:"content_base64"`
	Mode          int    `json:"mode,omitempty"`
}

// SkillFileMeta is one stored file's metadata, as returned by a bundle
// listing.
type SkillFileMeta struct {
	Path   string `json:"path"`
	Size   int    `json:"size"`
	Mode   int    `json:"mode"`
	SHA256 string `json:"sha256"`
}

// ListSkillFilesResponse is the response of a skill bundle file listing.
type ListSkillFilesResponse struct {
	Files []SkillFileMeta `json:"files"`
}

// --- Internal helpers ---

func (c *Client) prepareRequest(ctx context.Context, method, reqURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, reqURL, body)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	if err := c.auth.Authenticate(req); err != nil {
		return nil, fmt.Errorf("authenticate: %w", err)
	}
	c.mu.RLock()
	orgID := c.orgID
	projectID := c.projectID
	c.mu.RUnlock()
	if orgID != "" {
		req.Header.Set("X-Org-ID", orgID)
	}
	if projectID != "" {
		req.Header.Set("X-Project-ID", projectID)
	}
	return req, nil
}

func (c *Client) doJSON(req *http.Request, result any) error {
	return c.doJSONWith(c.http, req, result)
}

// doJSONWith sends req through client and decodes the JSON result. A call whose
// bound has to differ from the client's own — an import, which must outlive the
// server's whole-request budget — supplies a derived client here rather than
// replacing Client.http, so the rest of the package keeps the caller's client.
// A non-2xx is parsed into *sdkerrors.Error whoever sent the request.
func (c *Client) doJSONWith(client *http.Client, req *http.Request, result any) error {
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return sdkerrors.ParseErrorResponse(resp)
	}
	if result != nil {
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	return nil
}

func (c *Client) getJSON(ctx context.Context, reqURL string, result any) error {
	req, err := c.prepareRequest(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return err
	}
	return c.doJSON(req, result)
}

func (c *Client) postJSON(ctx context.Context, reqURL string, reqBody any, result any) error {
	return c.postJSONWithClient(ctx, c.http, reqURL, reqBody, result)
}

// postJSONWithClient is postJSON through an explicit client, for the one call
// that needs a bound other than the SDK client's own.
func (c *Client) postJSONWithClient(ctx context.Context, client *http.Client, reqURL string, reqBody any, result any) error {
	body, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}
	req, err := c.prepareRequest(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.doJSONWith(client, req, result)
}

func (c *Client) patchJSON(ctx context.Context, reqURL string, reqBody any, result any) error {
	body, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}
	req, err := c.prepareRequest(ctx, http.MethodPatch, reqURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.doJSON(req, result)
}

func (c *Client) doDelete(ctx context.Context, reqURL string) error {
	req, err := c.prepareRequest(ctx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return err
	}
	return c.doJSON(req, nil)
}

// doPutJSON sends a PUT and decodes the JSON response. A bundle replacement has
// no other verb: the body is the complete new file set.
func (c *Client) doPutJSON(ctx context.Context, reqURL string, reqBody any, result any) error {
	body, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}
	req, err := c.prepareRequest(ctx, http.MethodPut, reqURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.doJSON(req, result)
}

// getRaw reads a non-JSON response as bytes. The bundle download route answers
// with the file's own content type, so this is the only read that does not
// decode JSON.
func (c *Client) getRaw(ctx context.Context, reqURL string) ([]byte, error) {
	req, err := c.prepareRequest(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}
	return io.ReadAll(resp.Body)
}

func (c *Client) skillsPath() string {
	return c.base + "/api/skills"
}

func (c *Client) projectSkillsPath(projectID string) string {
	if projectID == "" {
		c.mu.RLock()
		projectID = c.projectID
		c.mu.RUnlock()
	}
	return c.base + "/api/projects/" + url.PathEscape(projectID) + "/skills"
}

// --- Global skill methods ---

// List returns all global skills (project-independent).
// Pass an empty projectID to list global skills.
// Pass a non-empty projectID to list merged global + project-scoped skills.
func (c *Client) List(ctx context.Context, projectID string) ([]*Skill, error) {
	var result ListSkillsResponse
	var reqURL string
	if projectID == "" {
		reqURL = c.skillsPath()
	} else {
		reqURL = c.projectSkillsPath(projectID)
	}
	if err := c.getJSON(ctx, reqURL, &result); err != nil {
		return nil, err
	}
	return result.Skills, nil
}

// Get retrieves a skill by ID.
func (c *Client) Get(ctx context.Context, id string) (*Skill, error) {
	var result Skill
	if err := c.getJSON(ctx, c.skillsPath()+"/"+url.PathEscape(id), &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Create creates a new skill. Pass an empty projectID to create a global skill.
func (c *Client) Create(ctx context.Context, projectID string, req *CreateSkillRequest) (*Skill, error) {
	var result Skill
	var reqURL string
	if projectID == "" {
		reqURL = c.skillsPath()
	} else {
		reqURL = c.projectSkillsPath(projectID)
	}
	if err := c.postJSON(ctx, reqURL, req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Update partially updates a skill by ID.
func (c *Client) Update(ctx context.Context, id string, req *UpdateSkillRequest) (*Skill, error) {
	var result Skill
	if err := c.patchJSON(ctx, c.skillsPath()+"/"+url.PathEscape(id), req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Delete deletes a skill by ID.
func (c *Client) Delete(ctx context.Context, id string) error {
	return c.doDelete(ctx, c.skillsPath()+"/"+url.PathEscape(id))
}

// ListFiles returns the metadata of a global skill's stored bundle files.
func (c *Client) ListFiles(ctx context.Context, id string) ([]SkillFileMeta, error) {
	var result ListSkillFilesResponse
	if err := c.getJSON(ctx, c.skillsPath()+"/"+url.PathEscape(id)+"/files", &result); err != nil {
		return nil, err
	}
	return result.Files, nil
}

// PutFiles replaces a global skill's whole bundle. The request is authoritative:
// files absent from it are deleted, and an empty (non-nil) Files array clears
// the bundle. A nil request means "clear it" — it is sent as `[]`, never as
// `null`, because the server rejects a null file list.
func (c *Client) PutFiles(ctx context.Context, id string, req *PutSkillFilesRequest) (*Skill, error) {
	return c.putFiles(ctx, c.skillsPath()+"/"+url.PathEscape(id)+"/files", req)
}

// --- Insights ---

// SkillInsights mirrors the server's skill load insights report: what was
// loaded, by whom, how often, in one window.
type SkillInsights struct {
	Since       time.Time              `json:"since"`
	Until       time.Time              `json:"until"`
	Totals      SkillLoadTotals        `json:"totals"`
	Daily       []SkillLoadDay         `json:"daily"`
	BySkill     []SkillLoadBySkill     `json:"bySkill"`
	ByAgent     []SkillLoadByAgent     `json:"byAgent"`
	BySource    []SkillLoadBySource    `json:"bySource"`
	NeverLoaded []SkillNeverLoadedItem `json:"neverLoaded"`
}

// SkillLoadTotals is the window summary.
type SkillLoadTotals struct {
	Loads        int64 `json:"loads"`
	SkillsLoaded int   `json:"skillsLoaded"`
	Agents       int   `json:"agents"`
}

// SkillLoadDay is one day of the series (UTC date, YYYY-MM-DD).
type SkillLoadDay struct {
	Day   string `json:"day"`
	Loads int64  `json:"loads"`
}

// SkillLoadBySkill is one skill's loads in the window.
type SkillLoadBySkill struct {
	SkillID      string     `json:"skillId"`
	Name         string     `json:"name"`
	Loads        int64      `json:"loads"`
	Agents       int        `json:"agents"`
	LastLoadedAt *time.Time `json:"lastLoadedAt,omitempty"`
}

// SkillLoadByAgent is one agent definition's loads in the window. The row with
// an empty AgentDefinitionID holds loads that no agent run produced (external
// MCP clients), so the rows add up to the window total.
type SkillLoadByAgent struct {
	AgentDefinitionID string     `json:"agentDefinitionId"`
	AgentName         string     `json:"agentName"`
	Loads             int64      `json:"loads"`
	Skills            int        `json:"skills"`
	LastLoadedAt      *time.Time `json:"lastLoadedAt,omitempty"`
}

// SkillLoadBySource splits the window by counting site (agent-tool, mcp-get,
// backfill).
type SkillLoadBySource struct {
	Source string `json:"source"`
	Loads  int64  `json:"loads"`
}

// SkillNeverLoadedItem is a skill visible to the project that has never been
// loaded.
type SkillNeverLoadedItem struct {
	SkillID string `json:"skillId"`
	Name    string `json:"name"`
}

// Insights returns the project's skill load insights for [since, until]. A zero
// bound is omitted so the server applies its own default window (30 days).
func (c *Client) Insights(ctx context.Context, projectID string, since, until time.Time) (*SkillInsights, error) {
	return c.insights(ctx, projectID, "", since, until)
}

// InsightsForSkill returns the same report scoped to one skill: the detail
// page's read. Every breakdown describes that skill alone, and NeverLoaded is
// empty because "has this ever been loaded" is a fact about the visible set.
func (c *Client) InsightsForSkill(ctx context.Context, projectID, skillID string, since, until time.Time) (*SkillInsights, error) {
	return c.insights(ctx, projectID, skillID, since, until)
}

func (c *Client) insights(ctx context.Context, projectID, skillID string, since, until time.Time) (*SkillInsights, error) {
	q := url.Values{}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	if !until.IsZero() {
		q.Set("until", until.UTC().Format(time.RFC3339))
	}
	if skillID != "" {
		q.Set("skillId", skillID)
	}
	reqURL := c.projectSkillsPath(projectID) + "/insights"
	if len(q) > 0 {
		reqURL += "?" + q.Encode()
	}
	var result SkillInsights
	if err := c.getJSON(ctx, reqURL, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// --- Org-scoped skill methods ---

func (c *Client) orgSkillsPath(orgID string) string {
	return c.base + "/api/orgs/" + url.PathEscape(orgID) + "/skills"
}

// ListOrgSkills returns all org-scoped skills for the given organization.
func (c *Client) ListOrgSkills(ctx context.Context, orgID string) ([]*Skill, error) {
	var result ListSkillsResponse
	if err := c.getJSON(ctx, c.orgSkillsPath(orgID), &result); err != nil {
		return nil, err
	}
	return result.Skills, nil
}

// CreateOrgSkill creates a new skill scoped to the given organization.
func (c *Client) CreateOrgSkill(ctx context.Context, orgID string, req *CreateSkillRequest) (*Skill, error) {
	var result Skill
	if err := c.postJSON(ctx, c.orgSkillsPath(orgID), req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpdateOrgSkill partially updates an org-scoped skill by ID.
func (c *Client) UpdateOrgSkill(ctx context.Context, orgID string, id string, req *UpdateSkillRequest) (*Skill, error) {
	var result Skill
	if err := c.patchJSON(ctx, c.orgSkillsPath(orgID)+"/"+url.PathEscape(id), req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// DeleteOrgSkill deletes an org-scoped skill by ID.
func (c *Client) DeleteOrgSkill(ctx context.Context, orgID string, id string) error {
	return c.doDelete(ctx, c.orgSkillsPath(orgID)+"/"+url.PathEscape(id))
}

// --- Bundle file methods ---
//
// ListFiles and PutFiles are the global-scope calls; the org- and
// project-scoped twins below exist because a listing returns skills from all
// three scopes and each scope's files live on its own route.

// ListOrgSkillFiles returns the metadata of an org-scoped skill's bundle files.
func (c *Client) ListOrgSkillFiles(ctx context.Context, orgID, id string) ([]SkillFileMeta, error) {
	return c.listFiles(ctx, c.orgSkillsPath(orgID)+"/"+url.PathEscape(id)+"/files")
}

// ListProjectSkillFiles returns the metadata of a project-scoped skill's bundle
// files.
func (c *Client) ListProjectSkillFiles(ctx context.Context, projectID, id string) ([]SkillFileMeta, error) {
	return c.listFiles(ctx, c.projectSkillsPath(projectID)+"/"+url.PathEscape(id)+"/files")
}

func (c *Client) listFiles(ctx context.Context, reqURL string) ([]SkillFileMeta, error) {
	var result ListSkillFilesResponse
	if err := c.getJSON(ctx, reqURL, &result); err != nil {
		return nil, err
	}
	return result.Files, nil
}

// DownloadFile returns the raw bytes of one file of a global skill.
func (c *Client) DownloadFile(ctx context.Context, id, path string) ([]byte, error) {
	return c.getRaw(ctx, c.skillsPath()+"/"+url.PathEscape(id)+"/files/"+escapeSkillFilePath(path))
}

// DownloadOrgSkillFile returns the raw bytes of one file of an org-scoped skill.
func (c *Client) DownloadOrgSkillFile(ctx context.Context, orgID, id, path string) ([]byte, error) {
	return c.getRaw(ctx, c.orgSkillsPath(orgID)+"/"+url.PathEscape(id)+"/files/"+escapeSkillFilePath(path))
}

// DownloadProjectSkillFile returns the raw bytes of one file of a
// project-scoped skill.
func (c *Client) DownloadProjectSkillFile(ctx context.Context, projectID, id, path string) ([]byte, error) {
	return c.getRaw(ctx, c.projectSkillsPath(projectID)+"/"+url.PathEscape(id)+"/files/"+escapeSkillFilePath(path))
}

// PutOrgSkillFiles replaces the whole file set of an org-scoped skill. The
// request is the complete new set: a stored file absent from it is deleted.
func (c *Client) PutOrgSkillFiles(ctx context.Context, orgID, id string, req *PutSkillFilesRequest) (*Skill, error) {
	return c.putFiles(ctx, c.orgSkillsPath(orgID)+"/"+url.PathEscape(id)+"/files", req)
}

// PutProjectSkillFiles replaces the whole file set of a project-scoped skill.
func (c *Client) PutProjectSkillFiles(ctx context.Context, projectID, id string, req *PutSkillFilesRequest) (*Skill, error) {
	return c.putFiles(ctx, c.projectSkillsPath(projectID)+"/"+url.PathEscape(id)+"/files", req)
}

func (c *Client) putFiles(ctx context.Context, reqURL string, req *PutSkillFilesRequest) (*Skill, error) {
	if req == nil {
		req = &PutSkillFilesRequest{}
	}
	if req.Files == nil {
		// A nil slice marshals to null, which the server rejects: an empty
		// (non-nil) array is how a bundle is cleared.
		req.Files = []PutSkillFile{}
	}
	var result Skill
	if err := c.doPutJSON(ctx, reqURL, req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// escapeSkillFilePath escapes each segment of a skill-relative path and keeps
// the separators literal, so the server's `*` route parameter receives the path
// it stored rather than a percent-encoded copy of it.
func escapeSkillFilePath(p string) string {
	// modelref:allow — this splits a skill-relative file path into segments to
	// escape each one; it is not reconstructing provider identity.
	segments := strings.Split(p, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}
