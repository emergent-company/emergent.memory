package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/emergent-company/go-daisy/components/ui"
	"github.com/labstack/echo/v4"
)

// --- project backups (memory /api/v1 backups domain) ---
//
// The backup routes live under the /api/v1 prefix (unlike the /api routes the
// rest of this client uses) and are organization-scoped except create, which
// is project-scoped. Memory gates the whole domain behind
// Config.Features.Backups: when the feature is off the routes are not mounted
// and every call returns 404 — the UI degrades that to an "unavailable" state
// (design D6) rather than an error.

// Backup statuses (memory's BackupStatus constants).
const (
	backupStatusCreating = "creating"
	backupStatusReady    = "ready"
	backupStatusFailed   = "failed"
	backupStatusDeleted  = "deleted"
)

// BackupType constants.
const (
	backupTypeFull        = "full"
	backupTypeIncremental = "incremental"
)

// Backup mirrors memory's backups.Backup entity (kb.backups). Field names are
// camelCase on the wire; nullable fields are pointers so "absent" is
// distinguishable from a zero value. Stats/Includes are free-form JSONB maps
// (object/chunk/chat counts etc.).
type Backup struct {
	ID               string         `json:"id"`
	OrganizationID   string         `json:"organizationId"`
	ProjectID        string         `json:"projectId"`
	ProjectName      string         `json:"projectName"`
	StorageKey       string         `json:"storageKey"`
	SizeBytes        int64          `json:"sizeBytes"`
	Status           string         `json:"status"`
	Progress         int            `json:"progress"`
	ErrorMessage     *string        `json:"errorMessage"`
	BackupType       string         `json:"backupType"`
	Includes         map[string]any `json:"includes"`
	Stats            map[string]any `json:"stats"`
	CreatedAt        time.Time      `json:"createdAt"`
	CreatedBy        *string        `json:"createdBy"`
	CompletedAt      *time.Time     `json:"completedAt"`
	ExpiresAt        *time.Time     `json:"expiresAt"`
	DeletedAt        *time.Time     `json:"deletedAt"`
	ManifestChecksum *string        `json:"manifestChecksum"`
	ContentChecksum  *string        `json:"contentChecksum"`
	ParentBackupID   *string        `json:"parentBackupId"`
	BaselineBackupID *string        `json:"baselineBackupId"`
	ChangeWindow     map[string]any `json:"changeWindow"`
}

// backupCursor is memory's ListResult.NextCursor — the pagination anchor of
// the last returned row. The gateway only needs it to distinguish "no more"
// from "truncated", so it is decoded for presence but never followed.
type backupCursor struct {
	CreatedAt time.Time `json:"createdAt"`
	ID        string    `json:"id"`
}

// backupListResult mirrors memory's backups.ListResult (GET
// /api/v1/organizations/:orgId/backups).
type backupListResult struct {
	Backups    []Backup      `json:"backups"`
	Total      int           `json:"total"`
	NextCursor *backupCursor `json:"nextCursor"`
}

// CreateBackupRequest mirrors memory's CreateBackupRequestDTO (POST
// /api/v1/projects/:projectId/backups). retentionDays defaults to 30 on the
// server; valid range is 1–365.
type CreateBackupRequest struct {
	IncludeDeleted bool `json:"includeDeleted"`
	IncludeChat    bool `json:"includeChat"`
	RetentionDays  int  `json:"retentionDays"`
}

// BackupSchedule mirrors memory's backups.BackupSchedule
// (kb.backup_schedules): the project's one recurring backup configuration.
// cronSchedule is a 5-field expression evaluated in UTC.
type BackupSchedule struct {
	ID             string     `json:"id"`
	OrganizationID string     `json:"organizationId"`
	ProjectID      string     `json:"projectId"`
	Enabled        bool       `json:"enabled"`
	CronSchedule   string     `json:"cronSchedule"`
	Timezone       string     `json:"timezone"`
	RetentionDays  int        `json:"retentionDays"`
	IncludeChat    bool       `json:"includeChat"`
	IncludeJournal bool       `json:"includeJournal"`
	IncludeDeleted bool       `json:"includeDeleted"`
	NextRunAt      time.Time  `json:"nextRunAt"`
	LastRunAt      *time.Time `json:"lastRunAt"`
	LastBackupID   *string    `json:"lastBackupId"`
	CreatedBy      *string    `json:"createdBy"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

// BackupScheduleRequest mirrors memory's BackupScheduleRequestDTO
// (PUT /api/v1/projects/:projectId/backup-schedule). The API defaults
// retentionDays to 30 and rejects a cron that fires more often than every 15
// minutes.
type BackupScheduleRequest struct {
	Enabled        bool   `json:"enabled"`
	CronSchedule   string `json:"cronSchedule"`
	RetentionDays  int    `json:"retentionDays"`
	IncludeChat    bool   `json:"includeChat"`
	IncludeJournal bool   `json:"includeJournal"`
	IncludeDeleted bool   `json:"includeDeleted"`
}

// backupCadence is one entry of the cadence picker. The value posted is the
// cron expression itself, so the server needs no cadence vocabulary.
type backupCadence struct {
	Label string
	Cron  string
}

// backupCadencePresets are the human-friendly cadences offered ahead of the
// custom-cron field.
var backupCadencePresets = []backupCadence{
	{Label: "Every hour", Cron: "0 * * * *"},
	{Label: "Every 6 hours", Cron: "0 */6 * * *"},
	{Label: "Daily at 02:00 UTC", Cron: "0 2 * * *"},
	{Label: "Weekly (Sunday 02:00 UTC)", Cron: "0 2 * * 0"},
}

// listBackups lists the org's backups, filtered to the active project (most
// recent first). A 404/not-found means the Memory deployment has the backup
// feature gated off (design D6) — callers degrade it to an "unavailable"
// state via isMemoryNotFound.
func (m *MemoryClient) ListBackups(ctx context.Context, orgID string) ([]Backup, int, error) {
	q := url.Values{}
	q.Set("project_id", m.projectIDFor(ctx))
	q.Set("limit", "100")
	path := "/api/v1/organizations/" + url.PathEscape(orgID) + "/backups?" + q.Encode()
	var out backupListResult
	if err := m.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, 0, err
	}
	return out.Backups, out.Total, nil
}

// GetBackup fetches one backup's details (GET
// /api/v1/organizations/:orgId/backups/:backupId). The response is the bare
// Backup entity.
func (m *MemoryClient) GetBackup(ctx context.Context, orgID, backupID string) (*Backup, error) {
	path := "/api/v1/organizations/" + url.PathEscape(orgID) + "/backups/" + url.PathEscape(backupID)
	var out Backup
	if err := m.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateBackup initiates an async project backup (POST
// /api/v1/projects/:projectId/backups). Memory answers 202 with the Backup
// entity in status "creating"; progress is tracked by re-listing/polling.
// retentionDays is forwarded as-is (0 lets memory default it to 30); values
// outside 1–365 are rejected by memory and surface as errors.
func (m *MemoryClient) CreateBackup(ctx context.Context, includeDeleted, includeChat bool, retentionDays int) (*Backup, error) {
	body := CreateBackupRequest{
		IncludeDeleted: includeDeleted,
		IncludeChat:    includeChat,
		RetentionDays:  retentionDays,
	}
	path := "/api/v1/projects/" + url.PathEscape(m.projectIDFor(ctx)) + "/backups"
	var out Backup
	if err := m.do(ctx, http.MethodPost, path, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DownloadBackup returns the pre-signed download URL for a ready backup (GET
// .../download). Memory answers 302 with the signed URL in the Location
// header; the URL must reach the BROWSER, not be followed by this client, so
// the request is made with redirects disabled (http.ErrUseLastResponse) and
// the Location header is returned as-is. Memory rejects the call unless the
// backup is status "ready".
func (m *MemoryClient) DownloadBackup(ctx context.Context, orgID, backupID string) (string, error) {
	path := "/api/v1/organizations/" + url.PathEscape(orgID) + "/backups/" + url.PathEscape(backupID) + "/download"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+m.tokenFor(ctx))
	for k, v := range sessionHeaders(ctx) {
		req.Header.Set(k, v)
	}
	// Copy the short-timeout client but never follow the redirect: the 302
	// target is a presigned object-storage URL with a 1h expiry that must be
	// handed to the browser untouched.
	client := *m.http
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusFound {
		loc := resp.Header.Get("Location")
		if loc == "" {
			return "", fmt.Errorf("memory 302: download redirect carried no Location header")
		}
		return loc, nil
	}
	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return "", readErr
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Error apiError `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error.Code != "" {
			err := fmt.Errorf("memory %d %s: %s", resp.StatusCode, e.Error.Code, e.Error.Message)
			captureMemoryError(http.MethodGet, path, resp.StatusCode, err)
			return "", err
		}
		err := fmt.Errorf("memory %d: %s", resp.StatusCode, string(raw))
		captureMemoryError(http.MethodGet, path, resp.StatusCode, err)
		return "", err
	}
	return "", fmt.Errorf("memory %d: download did not redirect (expected 302)", resp.StatusCode)
}

// DeleteBackup permanently deletes a backup (DELETE
// /api/v1/organizations/:orgId/backups/:backupId → 204 no body).
func (m *MemoryClient) DeleteBackup(ctx context.Context, orgID, backupID string) error {
	path := "/api/v1/organizations/" + url.PathEscape(orgID) + "/backups/" + url.PathEscape(backupID)
	return m.do(ctx, http.MethodDelete, path, nil, nil)
}

// GetBackupSchedule returns the project's recurring backup configuration, or
// nil when none is configured. Memory answers 404 for an unset schedule, which
// is the "not configured yet" state this page renders, not an error.
func (m *MemoryClient) GetBackupSchedule(ctx context.Context) (*BackupSchedule, error) {
	path := "/api/v1/projects/" + url.PathEscape(m.projectIDFor(ctx)) + "/backup-schedule"
	var out BackupSchedule
	if err := m.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		if isMemoryNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &out, nil
}

// SaveBackupSchedule creates or replaces the project's recurring backup
// configuration (PUT .../backup-schedule). Memory validates the cron expression
// and rejects one that fires more often than every 15 minutes.
func (m *MemoryClient) SaveBackupSchedule(ctx context.Context, req BackupScheduleRequest) (*BackupSchedule, error) {
	path := "/api/v1/projects/" + url.PathEscape(m.projectIDFor(ctx)) + "/backup-schedule"
	var out BackupSchedule
	if err := m.do(ctx, http.MethodPut, path, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteBackupSchedule removes the project's recurring backup configuration
// (DELETE .../backup-schedule → 204).
func (m *MemoryClient) DeleteBackupSchedule(ctx context.Context) error {
	path := "/api/v1/projects/" + url.PathEscape(m.projectIDFor(ctx)) + "/backup-schedule"
	return m.do(ctx, http.MethodDelete, path, nil, nil)
}

// --- org resolution (design D3) ---

// errBackupsNoOrg is the clear-error sentinel when the active project carries
// no organization id, so the org-scoped backup routes cannot be addressed.
// It surfaces as a page error state, never a 500.
var errBackupsNoOrg = errors.New("no organization is bound to the active project — backups are org-scoped in the connected Memory service")

// backupsOrgID resolves the organization id for the org-scoped backup routes
// (design D3). Web sessions carry the org directly (or can recover it from the
// active project via the tenancy listing); the API-key path resolves it from
// the token-bound current-project lookup. Callers render a clear error state
// when no org can be resolved (never a 500).
// backupsLoadErr sanitizes a backups load failure for the pageError surface so
// a raw transport or backend error cannot leak internal detail. The deliberate
// no-org sentinel (errBackupsNoOrg) is already safe, specific user copy and is
// returned unchanged.
func backupsLoadErr(err error) error {
	if errors.Is(err, errBackupsNoOrg) {
		return err
	}
	return userFacingError(err)
}

// backupActionError sanitizes a backup mutation failure for the ?err= flash. A
// 4xx from Memory carries actionable validation copy, so it is echoed back to
// the user — with the transport prefix ("memory 400 bad_request:") removed by
// memoryHTTPErrorMessage and the schedule write's internal "invalid backup
// schedule:" sentinel stripped, matching what the page-load paths surface. Any
// other failure (5xx, transport, timeout) is redacted so hosts, ports, URLs and
// the raw "memory <status> <code>:" prefix never reach the user.
func backupActionError(err error) error {
	if err == nil {
		return nil
	}
	if status := memoryStatus(err); status > 0 && status < http.StatusInternalServerError {
		if msg := memoryHTTPErrorMessage(err); msg != "" {
			return errors.New(strings.TrimPrefix(msg, "invalid backup schedule: "))
		}
	}
	return userFacingError(err)
}

func (s *Server) backupsOrgID(ctx context.Context) (string, error) {
	// Web session: the org is authoritative when present. When only the project
	// is known (the project picker stores just the id), recover the org from the
	// project record. A user access token is never project-bound, so the
	// current-project lookup below returns nothing for these callers.
	if sc, ok := sessionContextFrom(ctx); ok {
		if sc.OrgID != "" {
			return sc.OrgID, nil
		}
		if sc.ProjectID == "" {
			return "", errBackupsNoOrg
		}
		orgID, err := s.projectOrgID(ctx, sc.ProjectID)
		if err != nil {
			return "", err
		}
		if orgID == "" {
			return "", errBackupsNoOrg
		}
		return orgID, nil
	}
	// API-key path: the token is project-bound, so the current-project lookup
	// resolves the org authoritatively.
	project, err := s.memory.GetCurrentProject(ctx)
	if err != nil {
		return "", err
	}
	if project == nil || project.OrgID == "" {
		return "", errBackupsNoOrg
	}
	return project.OrgID, nil
}

// projectOrgID resolves a project's org id from the tenancy listing. The
// project picker stores only the project id in the session, so org-scoped
// routes must recover the org from the project record. A project that is
// missing (or carries no org) yields an empty string, which callers map to
// errBackupsNoOrg.
func (s *Server) projectOrgID(ctx context.Context, projectID string) (string, error) {
	projects, err := s.memory.ListProjects(ctx)
	if err != nil {
		return "", err
	}
	for _, p := range projects {
		if p.ID == projectID {
			return p.OrgID, nil
		}
	}
	return "", nil
}

// --- UI handlers ---

// uiBackupNewPage renders the create form as its own page (GET
// /backups/new): retention + archive includes, posting to POST /backups. It is
// the page the list's header action opens, mirroring
// /settings/mcp-servers/new. ?err= surfaces PRG feedback; the create flow's
// validation failures still redirect back to the list.
func (s *Server) uiBackupNewPage(c echo.Context) error {
	return s.page(c, pageTitle("New backup"), BackupNewPage(flashError(c)))
}

// uiBackups renders the backups page: the active project's backups, most
// recent first, with a header action linking to the create page
// (GET /backups/new). The list load is best-effort in the skills-page style: a
// 404/not-found from Memory (feature gated off, design D6) or an unresolved org
// degrades to an unavailable state; any other load failure (Memory unreachable,
// etc.) renders an error state. ?created=1 / ?deleted=1 / ?err=1 surface PRG
// feedback.
func (s *Server) uiBackups(c echo.Context) error {
	ctx := c.Request().Context()
	flashMsg := flashFromQuery(c, []flashParam{
		{key: "created", msg: "Backup started — progress updates automatically until it finishes."},
		{key: "deleted", msg: "Backup deleted."},
		{key: "schedule_saved", msg: "Backup schedule saved."},
		{key: "schedule_deleted", msg: "Backup schedule deleted."},
	})
	flashErr := flashError(c)

	orgID, err := s.backupsOrgID(ctx)
	if err != nil {
		// Unreachable/gated Memory or a project with no org: a clear error
		// state, never a 500.
		return s.page(c, pageTitle("Backups"), BackupsPage(nil, 0, nil, false, "", backupsLoadErr(err), flashMsg, flashErr))
	}
	backups, total, err := s.memory.ListBackups(ctx, orgID)
	if err != nil {
		if isMemoryNotFound(err) {
			// Memory deployment has backups disabled (design D6): degrade to
			// an unavailable state instead of a hard error.
			return s.page(c, pageTitle("Backups"), BackupsPage(nil, 0, nil, false, "The connected Memory service does not expose backups.", nil, flashMsg, flashErr))
		}
		return s.page(c, pageTitle("Backups"), BackupsPage(nil, 0, nil, false, "", userFacingError(err), flashMsg, flashErr))
	}
	if backups == nil {
		backups = []Backup{}
	}
	// The schedule load is best-effort: a failure here must not hide the backup
	// list that already loaded. An unset schedule is 404 → nil, not an error;
	// any other failure marks the card unavailable so its form (which would be
	// prefilled with defaults) cannot overwrite the schedule it could not read.
	// The card already renders that failure ("Could not load the saved backup
	// schedule"), so it is not also flashed here — a read failure must not show
	// the same error twice.
	schedule, schedErr := s.memory.GetBackupSchedule(ctx)
	return s.page(c, pageTitle("Backups"), BackupsPage(backups, total, schedule, schedErr != nil, "", nil, flashMsg, flashErr))
}

// uiBackupsPartial answers the backups list's own polling interval (see the
// hx-trigger in backupsListRegion) with just the list region. Polling GET
// /backups would re-render the whole page, which is what used to reload the
// page and re-fire the ?created=1 flash toast on every interval. The fragment
// stops carrying its interval as soon as no backup is creating, and a load
// failure renders the error/unavailable state inside the region (leaving the
// schedule card intact) so polling stops instead of hammering a broken backend.
func (s *Server) uiBackupsPartial(c echo.Context) error {
	ctx := c.Request().Context()
	orgID, err := s.backupsOrgID(ctx)
	if err != nil {
		renderPartial(c.Response(), c.Request(), backupsListRegion(nil, 0, backupsLoadErr(err), ""))
		return nil
	}
	backups, total, err := s.memory.ListBackups(ctx, orgID)
	if err != nil {
		if isMemoryNotFound(err) {
			renderPartial(c.Response(), c.Request(), backupsListRegion(nil, 0, nil, "The connected Memory service does not expose backups."))
			return nil
		}
		renderPartial(c.Response(), c.Request(), backupsListRegion(nil, 0, userFacingError(err), ""))
		return nil
	}
	if backups == nil {
		backups = []Backup{}
	}
	renderPartial(c.Response(), c.Request(), backupsListRegion(backups, total, nil, ""))
	return nil
}

// uiBackupDetail renders the dedicated backup page (GET /backups/:id): the
// overview, contents statistics, archive settings, a static archive-format
// explainer, and the integrity checksums. A load failure (including a missing
// backup or an unresolved org) renders the page's error state rather than a
// 500 — matching the list page's error handling.
func (s *Server) uiBackupDetail(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.Param("id")
	orgID, err := s.backupsOrgID(ctx)
	if err != nil {
		return s.page(c, pageTitle("Backup"), BackupDetailPage(nil, backupsLoadErr(err)))
	}
	b, err := s.memory.GetBackup(ctx, orgID, id)
	if err != nil {
		// A missing backup keeps its specific, safe "not found" copy; any other
		// failure is sanitized so it cannot leak transport/backend detail.
		if isMemoryNotFound(err) {
			return s.page(c, pageTitle("Backup"), BackupDetailPage(nil, fmt.Errorf("backup %s not found", shortID(id))))
		}
		return s.page(c, pageTitle("Backup"), BackupDetailPage(nil, userFacingError(err)))
	}
	if b == nil {
		return s.page(c, pageTitle("Backup"), BackupDetailPage(nil, fmt.Errorf("backup %s not found", shortID(id))))
	}
	return s.page(c, pageTitle("Backup"), BackupDetailPage(b, nil))
}

// uiBackupCreate handles the create form (PRG → POST /backups): it forwards
// includeDeleted/includeChat/retentionDays to memory and, on success, redirects
// back to the list. retentionDays defaults to 30 when blank (matching memory's
// default). A malformed/out-of-range retention is a validation failure of the
// create form, which now lives on GET /backups/new, so the error flashes there
// (where the field and its message are visible) instead of on the list — the
// same inline-feedback target as uiMCPCreate's re-render.
func (s *Server) uiBackupCreate(c echo.Context) error {
	ctx := c.Request().Context()
	includeDeleted := c.FormValue("includeDeleted") != ""
	includeChat := c.FormValue("includeChat") != ""
	retentionDays := 30
	if raw := c.FormValue("retentionDays"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return redirectWithError(c, "/backups/new", fmt.Errorf("retentionDays must be a number of days"))
		}
		retentionDays = n
	}
	if _, err := s.memory.CreateBackup(ctx, includeDeleted, includeChat, retentionDays); err != nil {
		return redirectWithError(c, "/backups/new", backupActionError(err))
	}
	return c.Redirect(http.StatusSeeOther, "/backups?created=1")
}

// uiBackupDownload handles a download click (GET /backups/:id/download): it
// resolves the org, verifies the backup is status "ready", asks memory for the
// pre-signed URL, and 302-redirects the BROWSER to it. A backup that is not
// ready (or gone) redirects back to the list with the error surfaced — the
// download link is only offered for ready backups in the first place.
func (s *Server) uiBackupDownload(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.Param("id")
	orgID, err := s.backupsOrgID(ctx)
	if err != nil {
		return redirectWithError(c, "/backups", backupsLoadErr(err))
	}
	b, err := s.memory.GetBackup(ctx, orgID, id)
	if err != nil {
		return redirectWithError(c, "/backups", backupActionError(err))
	}
	if b == nil || b.Status != backupStatusReady {
		return redirectWithError(c, "/backups", fmt.Errorf("backup %s is not ready for download", shortID(id)))
	}
	downloadURL, err := s.memory.DownloadBackup(ctx, orgID, id)
	if err != nil {
		return redirectWithError(c, "/backups", backupActionError(err))
	}
	return c.Redirect(http.StatusFound, downloadURL)
}

// uiBackupDelete handles the delete-confirm form (PRG → POST
// /backups/:id/delete). The row action opens a confirm dialog before posting,
// so a delete only happens on explicit confirmation.
func (s *Server) uiBackupDelete(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.Param("id")
	orgID, err := s.backupsOrgID(ctx)
	if err != nil {
		return redirectWithError(c, "/backups", backupsLoadErr(err))
	}
	if err := s.memory.DeleteBackup(ctx, orgID, id); err != nil {
		return redirectWithError(c, "/backups", backupActionError(err))
	}
	return c.Redirect(http.StatusSeeOther, "/backups?deleted=1")
}

// uiBackupScheduleSave handles the schedule form (PRG → POST
// /backups/schedule). The cadence select posts a cron expression directly;
// "custom" falls back to the free-text cron field. Memory validates the
// expression and the retention range, and its message surfaces through the
// ?err= flash instead of a 500.
func (s *Server) uiBackupScheduleSave(c echo.Context) error {
	ctx := c.Request().Context()

	cron := c.FormValue("cadence")
	if cron == "" || cron == "custom" {
		cron = c.FormValue("cron")
	}

	retentionDays := 30
	if raw := c.FormValue("retentionDays"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return redirectWithError(c, "/backups", fmt.Errorf("retentionDays must be a number of days"))
		}
		retentionDays = n
	}

	_, err := s.memory.SaveBackupSchedule(ctx, BackupScheduleRequest{
		// An unchecked checkbox posts nothing: absent means disabled.
		Enabled:        c.FormValue("enabled") != "",
		CronSchedule:   strings.TrimSpace(cron),
		RetentionDays:  retentionDays,
		IncludeChat:    c.FormValue("includeChat") != "",
		IncludeJournal: c.FormValue("includeJournal") != "",
		IncludeDeleted: c.FormValue("includeDeleted") != "",
	})
	if err != nil {
		return redirectWithError(c, "/backups", backupActionError(err))
	}
	redirectAfterMutation(c, "/backups?schedule_saved=1")
	return nil
}

// uiBackupScheduleDelete handles the delete-schedule form (PRG → POST
// /backups/schedule/delete).
func (s *Server) uiBackupScheduleDelete(c echo.Context) error {
	if err := s.memory.DeleteBackupSchedule(c.Request().Context()); err != nil {
		return redirectWithError(c, "/backups", backupActionError(err))
	}
	redirectAfterMutation(c, "/backups?schedule_deleted=1")
	return nil
}

// --- display helpers (shared with backups.templ) ---

// backupCadenceSelected reports whether a preset cadence is the picker's
// current selection. With no schedule yet the daily preset is preselected.
func backupCadenceSelected(schedule *BackupSchedule, cron string) bool {
	if schedule == nil {
		return cron == "0 2 * * *"
	}
	return schedule.CronSchedule == cron
}

// backupCadenceIsCustom reports whether the schedule holds an expression
// outside the preset list.
func backupCadenceIsCustom(schedule *BackupSchedule) bool {
	if schedule == nil {
		return false
	}
	for _, p := range backupCadencePresets {
		if p.Cron == schedule.CronSchedule {
			return false
		}
	}
	return true
}

// backupCustomCronValue is the custom-cron field's value: the stored expression
// only when it is not a preset.
func backupCustomCronValue(schedule *BackupSchedule) string {
	if !backupCadenceIsCustom(schedule) {
		return ""
	}
	return schedule.CronSchedule
}

// backupScheduleTimeLabel renders an instant in UTC for the schedule card.
func backupScheduleTimeLabel(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// backupScheduleRetentionValue is the retention field's seed: the stored value,
// or the server default of 30 when there is no schedule yet.
func backupScheduleRetentionValue(schedule *BackupSchedule) string {
	if schedule == nil || schedule.RetentionDays <= 0 {
		return "30"
	}
	return strconv.Itoa(schedule.RetentionDays)
}

// backupScheduleStateLabel is the card badge's label.
func backupScheduleStateLabel(schedule *BackupSchedule, unavailable bool) string {
	if unavailable {
		return "Unavailable"
	}
	if schedule == nil {
		return "Not configured"
	}
	if schedule.Enabled {
		return "Enabled"
	}
	return "Disabled"
}

// backupScheduleStateIntent colours the schedule state badge.
func backupScheduleStateIntent(schedule *BackupSchedule, unavailable bool) ui.BadgeIntent {
	switch {
	case unavailable:
		return ui.BadgeWarning
	case schedule == nil:
		return ui.BadgeGhost
	case schedule.Enabled:
		return ui.BadgeSuccess
	default:
		return ui.BadgeNeutral
	}
}

// backupStatusIntent maps a backup status to a badge colour.
func backupStatusIntent(status string) ui.BadgeIntent {
	switch status {
	case backupStatusReady:
		return ui.BadgeSuccess
	case backupStatusFailed:
		return ui.BadgeError
	case backupStatusCreating:
		return ui.BadgeInfo
	case backupStatusDeleted:
		return ui.BadgeGhost
	default:
		return ui.BadgeNeutral
	}
}

// backupStatusLabel renders a friendly status label. An empty status from an
// older service degrades to "creating"-adjacent "unknown".
func backupStatusLabel(status string) string {
	switch status {
	case "":
		return "unknown"
	default:
		return status
	}
}

// backupStatusAnimate returns true for in-flight statuses so the badge dot
// pulses while the backup is being created.
func backupStatusAnimate(status string) bool {
	return status == backupStatusCreating
}

// backupTypeIntent maps a backup type to a badge colour: full reads as the
// stronger intent, incremental as informational.
func backupTypeIntent(t string) ui.BadgeIntent {
	switch t {
	case backupTypeFull:
		return ui.BadgeNeutral
	case backupTypeIncremental:
		return ui.BadgeInfo
	default:
		return ui.BadgeGhost
	}
}

// backupTypeLabel renders a friendly type label ("full" → "Full").
func backupTypeLabel(t string) string {
	switch t {
	case "":
		return "full" // every gateway-created backup is full today
	default:
		return t
	}
}

// backupSizeLabel renders a byte count compactly (bytes → GB).
func backupSizeLabel(n int64) string {
	switch {
	case n >= 1<<30:
		return strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64) + " GB"
	case n >= 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
	case n >= 1<<10:
		return strconv.FormatFloat(float64(n)/(1<<10), 'f', 1, 64) + " KB"
	default:
		return strconv.FormatInt(n, 10) + " B"
	}
}

// backupDate renders a time as a short date (for expiry) or "—" when absent.
func backupDate(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "—"
	}
	return t.Format("2006-01-02")
}

// backupCreatedLabel renders a backup's creation time with relTime. Memory
// timestamps are RFC3339 UTC.
func backupCreatedLabel(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return relTime(t.UTC().Format(time.RFC3339))
}

// backupsAnyCreating reports whether any listed backup is still creating —
// the list auto-refreshes (polls) while one is in flight.
func backupsAnyCreating(backups []Backup) bool {
	for _, b := range backups {
		if b.Status == backupStatusCreating {
			return true
		}
	}
	return false
}

// backupsProgress returns the progress of the first in-flight backup and
// whether it is a usable percentage. A creating backup reports 0 until memory
// has recorded an increment, so 0 means "not enough information yet": the list
// shows a spinner instead of an empty, misleading progress bar.
func backupsProgress(backups []Backup) (int, bool) {
	for _, b := range backups {
		if b.Status == backupStatusCreating {
			return b.Progress, b.Progress > 0
		}
	}
	return 0, false
}

// checksumLabel shortens a checksum for badge display, keeping the full value
// in the title attribute.
func checksumLabel(c *string) string {
	if c == nil || *c == "" {
		return ""
	}
	s := *c
	if len(s) <= 16 {
		return s
	}
	return s[:8] + "…" + s[len(s)-4:]
}

// backupStatsSummary flattens a backup's Stats map into a short one-line
// summary of the counts memory records (documents, chunks, graph objects/
// relationships, chat, files). Unknown keys are ignored; empty maps yield "".
func backupStatsSummary(stats map[string]any) string {
	if len(stats) == 0 {
		return ""
	}
	labels := []struct {
		key   string
		label string
	}{
		{"documents", "docs"},
		{"chunks", "chunks"},
		{"graphObjects", "objects"},
		{"graphRelationships", "relations"},
		{"chatConversations", "chats"},
		{"chatMessages", "messages"},
		{"files", "files"},
	}
	parts := make([]string, 0, 4)
	for _, l := range labels {
		v, ok := stats[l.key]
		if !ok {
			continue
		}
		n := 0
		switch t := v.(type) {
		case float64:
			n = int(t)
		case int:
			n = t
		case int64:
			n = int(t)
		case json.Number:
			if i, err := t.Int64(); err == nil {
				n = int(i)
			}
		default:
			continue
		}
		if n > 0 {
			parts = append(parts, strconv.Itoa(n)+" "+l.label)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

// --- detail-page helpers ---

// backupStatRow is one labelled statistics entry on the backup details page.
type backupStatRow struct {
	Label string
	Key   string
	Value string
}

// backupStatRowDefs fixes the display order and labelling of the Stats keys
// memory records (object/chunk/chat counts). Unknown keys are ignored.
var backupStatRowDefs = []struct {
	key   string
	label string
}{
	{"documents", "Documents"},
	{"chunks", "Chunks"},
	{"graphObjects", "Objects"},
	{"graphRelationships", "Relationships"},
	{"chatConversations", "Conversations"},
	{"chatMessages", "Messages"},
	{"extractionJobs", "Extraction jobs"},
	{"projectMemberships", "Memberships"},
	{"files", "Files"},
	{"totalSizeBytes", "Total size"},
}

// backupStatRows flattens a backup's Stats map into labelled rows for the
// details page: known keys only, in a fixed display order, absent keys omitted.
// totalSizeBytes is formatted with backupSizeLabel; every other key renders as
// an integer count. Empty/absent maps yield no rows.
func backupStatRows(stats map[string]any) []backupStatRow {
	rows := make([]backupStatRow, 0, len(backupStatRowDefs))
	for _, def := range backupStatRowDefs {
		raw, ok := stats[def.key]
		if !ok {
			continue
		}
		n, ok := backupStatNumber(raw)
		if !ok {
			continue
		}
		value := strconv.FormatInt(n, 10)
		if def.key == "totalSizeBytes" {
			value = backupSizeLabel(n)
		}
		rows = append(rows, backupStatRow{Label: def.label, Key: def.key, Value: value})
	}
	return rows
}

// backupStatNumber coerces one Stats value to an int64. JSON decoding yields
// float64 (or json.Number when UseNumber is set); Go callers may pass int/int64.
func backupStatNumber(raw any) (int64, bool) {
	switch v := raw.(type) {
	case float64:
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i, true
		}
	}
	return 0, false
}

// backupIncludeRow is one archive include flag rendered as an on/off row.
type backupIncludeRow struct {
	Label string
	Key   string
	On    bool
}

// backupIncludeDefs fixes the display order of the include flags. Documents,
// chunks and graph are always captured; chat, journal and deleted items are
// opt-in per create request.
var backupIncludeDefs = []struct {
	key      string
	label    string
	alwaysOn bool
}{
	{"documents", "Documents", true},
	{"chunks", "Chunks", true},
	{"graph", "Graph", true},
	{"chat", "Chat", false},
	{"journal", "Journal", false},
	{"deleted", "Deleted items", false},
}

// backupIncludeRows resolves a backup's include flags for display. An absent
// always-on flag defaults to true (it is always captured); an absent opt-in
// flag defaults to false. An explicit boolean in the map always wins.
func backupIncludeRows(includes map[string]any) []backupIncludeRow {
	rows := make([]backupIncludeRow, 0, len(backupIncludeDefs))
	for _, def := range backupIncludeDefs {
		on := def.alwaysOn
		if v, ok := includes[def.key]; ok {
			if b, isBool := v.(bool); isBool {
				on = b
			}
		}
		rows = append(rows, backupIncludeRow{Label: def.label, Key: def.key, On: on})
	}
	return rows
}

// backupHasChecksum reports whether a checksum is present and non-empty.
func backupHasChecksum(c *string) bool {
	return c != nil && *c != ""
}

// backupLoadErr resolves the error shown on the details page: the original
// load error when present, otherwise a not-found error for a nil backup.
func backupLoadErr(b *Backup, loadErr error) error {
	if loadErr != nil {
		return loadErr
	}
	if b == nil {
		return errors.New("backup not found")
	}
	return nil
}

// backupTextOrDash renders a possibly-empty string field as "—".
func backupTextOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

// backupCreatedBy renders the creator id, or "—" when unknown.
func backupCreatedBy(c *string) string {
	if c == nil {
		return "—"
	}
	return backupTextOrDash(*c)
}

// backupDetailTime renders a nullable timestamp for the details overview as a
// UTC date-time, or "—" when absent.
func backupDetailTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "—"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// backupErrorMessage renders a failed backup's error, with a neutral fallback
// so the integrity alert is never empty.
func backupErrorMessage(b *Backup) string {
	if b.ErrorMessage == nil || strings.TrimSpace(*b.ErrorMessage) == "" {
		return "The backup failed without an error message."
	}
	return *b.ErrorMessage
}

// backupIncludesLabel summarises the Includes map the way the manifest
// describes the backup (documents, chunks, graph always true; chat/deleted
// per request).
func backupIncludesLabel(includes map[string]any) string {
	if len(includes) == 0 {
		return ""
	}
	on := func(k string) bool {
		v, ok := includes[k]
		if !ok {
			return false
		}
		b, _ := v.(bool)
		return b
	}
	parts := make([]string, 0, 3)
	if on("chat") {
		parts = append(parts, "chat")
	}
	if on("deleted") {
		parts = append(parts, "deleted items")
	}
	return strings.Join(parts, ", ")
}
