package skills

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// insightsCtx builds the echo context for the insights route: the user is a
// member of the project's org and the org context is set, which is what
// requireProjectMember resolves.
func insightsCtx(t *testing.T, projectID, orgID string, user *auth.AuthUser, query string) (*echo.Context, *httptest.ResponseRecorder) {
	t.Helper()
	target := "/api/projects/" + projectID + "/skills/insights"
	if query != "" {
		target += "?" + query
	}
	c, rec := newEchoCtx(t, http.MethodGet, target, nil, user)
	c.SetPathValues(echo.PathValues{{Name: "projectId", Value: projectID}})
	reqCtx := auth.ContextWithOrgID(c.Request().Context(), orgID)
	c.SetRequest(c.Request().WithContext(auth.ContextWithUser(reqCtx, user)))
	return c, rec
}

func TestHandler_GetProjectSkillInsights_ReportAndWindow(t *testing.T) {
	db := connectTestDB(t)
	repo := NewRepository(db, slog.Default())
	h := NewHandler(repo, slog.Default(), nil)
	ctx := context.Background()
	orgID, projectID := seedProject(t, db)

	loaded := testSkill("loaded-"+uuid.NewString(), &projectID)
	unused := testSkill("unused-"+uuid.NewString(), &projectID)
	require.NoError(t, repo.Create(ctx, loaded))
	require.NoError(t, repo.Create(ctx, unused))
	seedRollupRow(t, db, loaded.ID, projectID, "", LoadSourceAgentTool, time.Now().UTC(), 3)

	user := &auth.AuthUser{ID: seedOrgMember(t, db, orgID), ProjectID: projectID}
	c, rec := insightsCtx(t, projectID, orgID, user, "")

	require.NoError(t, h.GetProjectSkillInsights(c))
	require.Equal(t, http.StatusOK, rec.Code)

	report := decodeResponse[SkillInsights](t, rec)
	assert.Equal(t, int64(3), report.Totals.Loads)
	assert.Equal(t, 1, report.Totals.SkillsLoaded)
	assert.Len(t, report.Daily, 30, "the default window is 30 filled days")
	require.Len(t, report.BySkill, 1)
	assert.Equal(t, loaded.Name, report.BySkill[0].Name)
	assert.Contains(t, namesOf(report.NeverLoaded), unused.Name)
	assert.NotContains(t, namesOf(report.NeverLoaded), loaded.Name)

	// A one-day window is honoured, and an explicit range is validated.
	yesterday := time.Now().UTC().AddDate(0, 0, -2).Format(time.RFC3339)
	c, rec = insightsCtx(t, projectID, orgID, user, "since="+yesterday)
	require.NoError(t, h.GetProjectSkillInsights(c))
	require.Equal(t, http.StatusOK, rec.Code)
	narrow := decodeResponse[SkillInsights](t, rec)
	assert.Len(t, narrow.Daily, 3)

	// 366 UTC days inclusive is the cap (exactly 365 days of difference).
	c, rec = insightsCtx(t, projectID, orgID, user,
		"since=2025-01-01T00:00:00Z&until=2026-01-01T00:00:00Z")
	require.NoError(t, h.GetProjectSkillInsights(c))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Len(t, decodeResponse[SkillInsights](t, rec).Daily, 366)

	// ?skillId= scopes the report to one skill for the detail page: the other
	// skill's loads disappear, and never-loaded is not answered.
	c, rec = insightsCtx(t, projectID, orgID, user, "skillId="+loaded.ID.String())
	require.NoError(t, h.GetProjectSkillInsights(c))
	require.Equal(t, http.StatusOK, rec.Code)
	scoped := decodeResponse[SkillInsights](t, rec)
	assert.Equal(t, int64(3), scoped.Totals.Loads)
	require.Len(t, scoped.BySkill, 1)
	assert.Equal(t, loaded.Name, scoped.BySkill[0].Name)
	assert.Empty(t, scoped.NeverLoaded)
}

func TestHandler_GetProjectSkillInsights_RejectsBadWindow(t *testing.T) {
	db := connectTestDB(t)
	repo := NewRepository(db, slog.Default())
	h := NewHandler(repo, slog.Default(), nil)
	orgID, projectID := seedProject(t, db)
	user := &auth.AuthUser{ID: seedOrgMember(t, db, orgID), ProjectID: projectID}

	cases := map[string]string{
		"malformed since":   "since=yesterday",
		"malformed until":   "until=2026-01-01",
		"since after until": "since=2026-02-01T00:00:00Z&until=2026-01-01T00:00:00Z",
		"window too wide":   "since=2020-01-01T00:00:00Z&until=2026-01-01T00:00:00Z",
		// One day over the 366-day cap (Dec 31 2024 → Jan 1 2026 is 366 days).
		"window one day over the cap": "since=2024-12-31T00:00:00Z&until=2026-01-01T00:00:00Z",
		"malformed skillId":           "skillId=not-a-uuid",
	}
	for name, query := range cases {
		t.Run(name, func(t *testing.T) {
			c, _ := insightsCtx(t, projectID, orgID, user, query)
			err := h.GetProjectSkillInsights(c)
			require.Error(t, err)
			assert.Equal(t, http.StatusBadRequest, statusOf(t, err))
		})
	}
}

func TestHandler_GetProjectSkillInsights_RefusesNonMember(t *testing.T) {
	db := connectTestDB(t)
	repo := NewRepository(db, slog.Default())
	h := NewHandler(repo, slog.Default(), nil)
	orgID, projectID := seedProject(t, db)
	// A user who is a member of a DIFFERENT org.
	otherOrgID, _ := seedProject(t, db)
	user := &auth.AuthUser{ID: seedOrgMember(t, db, otherOrgID), ProjectID: projectID}

	c, _ := insightsCtx(t, projectID, orgID, user, "")
	err := h.GetProjectSkillInsights(c)
	require.Error(t, err)
	assert.Equal(t, http.StatusForbidden, statusOf(t, err))
}

// statusOf returns the HTTP status an apperror carries.
func statusOf(t *testing.T, err error) int {
	t.Helper()
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	return appErr.HTTPStatus
}

func namesOf(rows []SkillNeverLoaded) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	return out
}
