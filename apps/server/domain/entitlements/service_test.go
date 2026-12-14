package entitlements

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

type fakeStore struct {
	rows          map[string]*OrgEntitlement
	orgID         string
	orgIDErr      error
	getErr        error
	upsertErr     error
	insertErr     error
	exists        bool
	existsErr     error
	insertedOrg   string
	insertedSrc   string
	insertCalls   int
	orgLookupDone int
}

func newFakeStore() *fakeStore {
	return &fakeStore{rows: map[string]*OrgEntitlement{}, exists: true}
}

func (f *fakeStore) Get(_ context.Context, orgID string) (*OrgEntitlement, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	row := f.rows[orgID]
	if row == nil {
		return nil, nil
	}
	return row, nil
}

func (f *fakeStore) InsertDefault(_ context.Context, orgID, source string) error {
	f.insertCalls++
	f.insertedOrg = orgID
	f.insertedSrc = source
	if f.insertErr != nil {
		return f.insertErr
	}
	if _, ok := f.rows[orgID]; !ok {
		f.rows[orgID] = &OrgEntitlement{OrgID: orgID, Plan: PlanFree, Features: map[string]any{}, Source: source}
	}
	return nil
}

func (f *fakeStore) Upsert(_ context.Context, row *OrgEntitlement) error {
	if f.upsertErr != nil {
		return f.upsertErr
	}
	cp := *row
	f.rows[row.OrgID] = &cp
	return nil
}

func (f *fakeStore) OrgIDForProject(_ context.Context, _ string) (string, error) {
	f.orgLookupDone++
	if f.orgIDErr != nil {
		return "", f.orgIDErr
	}
	return f.orgID, nil
}

func (f *fakeStore) OrgExists(_ context.Context, _ string) (bool, error) {
	if f.existsErr != nil {
		return false, f.existsErr
	}
	return f.exists, nil
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func cloudConfig(upgradeURL string) *config.Config {
	return &config.Config{
		Sandbox: config.SandboxConfig{Enabled: true},
		Billing: config.BillingConfig{UpgradeURL: upgradeURL},
	}
}

func assertAppError(t *testing.T, err error, status int, code string) *apperror.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %q, got nil", code)
	}
	appErr, ok := errors.AsType[*apperror.Error](err)
	if !ok {
		t.Fatalf("expected *apperror.Error, got %T: %v", err, err)
	}
	if appErr.HTTPStatus != status || appErr.Code != code {
		t.Fatalf("error = (%d, %q), want (%d, %q): %v", appErr.HTTPStatus, appErr.Code, status, code, err)
	}
	return appErr
}

func TestCheckAgentSandboxes_StandaloneNeverGated(t *testing.T) {
	st := newFakeStore()
	st.orgIDErr = errors.New("store must not be consulted in standalone mode")
	cfg := cloudConfig("https://upgrade.test")
	cfg.Standalone.Enabled = true
	svc := newServiceWithStore(st, cfg, testLogger())

	if err := svc.CheckAgentSandboxes(context.Background(), "proj-1"); err != nil {
		t.Fatalf("standalone CheckAgentSandboxes returned error: %v", err)
	}
	if st.orgLookupDone != 0 {
		t.Fatalf("standalone mode consulted the entitlement store %d times, want 0", st.orgLookupDone)
	}
	status, err := svc.StatusForProject(context.Background(), "proj-1")
	if err != nil {
		t.Fatalf("StatusForProject: %v", err)
	}
	if !status.Standalone || !status.SandboxEnabled || status.Plan != PlanSelfHosted {
		t.Fatalf("standalone status = %+v", status)
	}
}

func TestCheckAgentSandboxes_KillSwitchWins(t *testing.T) {
	st := newFakeStore()
	st.rows["org-1"] = &OrgEntitlement{
		OrgID: "org-1", Plan: PlanPaid,
		Features: map[string]any{FeatureAgentSandboxes: true},
	}
	cfg := cloudConfig("")
	cfg.Sandbox.Enabled = false
	cfg.Standalone.Enabled = true
	svc := newServiceWithStore(st, cfg, testLogger())

	err := svc.CheckAgentSandboxes(context.Background(), "proj-1")
	appErr := assertAppError(t, err, http.StatusServiceUnavailable, "agent_sandboxes_disabled")
	if appErr.Message == "" {
		t.Fatal("kill-switch error has empty message")
	}
	status, statusErr := svc.StatusForOrg(context.Background(), "org-1")
	if statusErr != nil {
		t.Fatalf("StatusForOrg: %v", statusErr)
	}
	if status.SandboxEnabled {
		t.Fatalf("kill switch off must win over entitlement: %+v", status)
	}
	if status.Reason != "deployment_disabled" {
		t.Fatalf("reason = %q, want deployment_disabled", status.Reason)
	}
}

func TestCheckAgentSandboxes_MissingRowIsFreeAndFailsClosed(t *testing.T) {
	st := newFakeStore()
	st.orgID = "org-free"
	svc := newServiceWithStore(st, cloudConfig("https://upgrade.test/pricing"), testLogger())

	err := svc.CheckAgentSandboxes(context.Background(), "proj-1")
	appErr := assertAppError(t, err, http.StatusPaymentRequired, "plan_required")
	if appErr.Details["feature"] != FeatureAgentSandboxes {
		t.Fatalf("details feature = %v", appErr.Details["feature"])
	}
	if appErr.Details["requiredPlan"] != PlanPaid {
		t.Fatalf("details requiredPlan = %v", appErr.Details["requiredPlan"])
	}
	if appErr.Details["upgradeUrl"] != "https://upgrade.test/pricing" {
		t.Fatalf("details upgradeUrl = %v", appErr.Details["upgradeUrl"])
	}
}

func TestCheckAgentSandboxes_FreePlanDenied(t *testing.T) {
	st := newFakeStore()
	st.orgID = "org-free"
	st.rows["org-free"] = &OrgEntitlement{OrgID: "org-free", Plan: PlanFree, Features: map[string]any{}, Source: SourceSignup}
	svc := newServiceWithStore(st, cloudConfig(""), testLogger())

	_ = assertAppError(t, svc.CheckAgentSandboxes(context.Background(), "proj-1"), http.StatusPaymentRequired, "plan_required")
}

func TestCheckAgentSandboxes_PaidPlanAllowed(t *testing.T) {
	st := newFakeStore()
	st.orgID = "org-paid"
	st.rows["org-paid"] = &OrgEntitlement{OrgID: "org-paid", Plan: PlanPaid, Features: map[string]any{}}
	svc := newServiceWithStore(st, cloudConfig(""), testLogger())

	if err := svc.CheckAgentSandboxes(context.Background(), "proj-1"); err != nil {
		t.Fatalf("paid plan was denied: %v", err)
	}
}

func TestCheckAgentSandboxes_ExplicitOverrideAllowed(t *testing.T) {
	st := newFakeStore()
	st.orgID = "org-gf"
	st.rows["org-gf"] = &OrgEntitlement{
		OrgID: "org-gf", Plan: PlanFree,
		Features: map[string]any{FeatureAgentSandboxes: true},
		Source:   SourceGrandfathered,
	}
	svc := newServiceWithStore(st, cloudConfig(""), testLogger())

	if err := svc.CheckAgentSandboxes(context.Background(), "proj-1"); err != nil {
		t.Fatalf("grandfathered override was denied: %v", err)
	}
}

func TestCheckAgentSandboxes_ExplicitFalseOverridesPaid(t *testing.T) {
	st := newFakeStore()
	st.orgID = "org-paid-off"
	st.rows["org-paid-off"] = &OrgEntitlement{
		OrgID: "org-paid-off", Plan: PlanPaid,
		Features: map[string]any{FeatureAgentSandboxes: false},
	}
	svc := newServiceWithStore(st, cloudConfig(""), testLogger())

	_ = assertAppError(t, svc.CheckAgentSandboxes(context.Background(), "proj-1"), http.StatusPaymentRequired, "plan_required")
}

func TestCheckAgentSandboxes_LookupFailureFailsClosed(t *testing.T) {
	st := newFakeStore()
	st.orgID = "org-1"
	st.getErr = errors.New("db unavailable")
	svc := newServiceWithStore(st, cloudConfig(""), testLogger())

	err := svc.CheckAgentSandboxes(context.Background(), "proj-1")
	_ = assertAppError(t, err, http.StatusServiceUnavailable, "service_unavailable")

	st2 := newFakeStore()
	st2.orgIDErr = errors.New("db unavailable")
	svc2 := newServiceWithStore(st2, cloudConfig(""), testLogger())
	_ = assertAppError(t, svc2.CheckAgentSandboxes(context.Background(), "proj-1"), http.StatusServiceUnavailable, "service_unavailable")
}

func TestCheckAgentSandboxes_ProjectNotFound(t *testing.T) {
	st := newFakeStore()
	st.orgIDErr = sql.ErrNoRows
	svc := newServiceWithStore(st, cloudConfig(""), testLogger())

	_ = assertAppError(t, svc.CheckAgentSandboxes(context.Background(), "missing"), http.StatusNotFound, "not_found")
	if _, err := svc.StatusForProject(context.Background(), "missing"); err == nil {
		t.Fatal("StatusForProject should 404 for a missing project")
	}
}

func TestProvisionDefaultForOrg_RecordsFreeSignup(t *testing.T) {
	st := newFakeStore()
	svc := newServiceWithStore(st, cloudConfig(""), testLogger())

	if err := svc.ProvisionDefaultForOrg(context.Background(), "org-new"); err != nil {
		t.Fatalf("ProvisionDefaultForOrg: %v", err)
	}
	if st.insertCalls != 1 || st.insertedOrg != "org-new" || st.insertedSrc != SourceSignup {
		t.Fatalf("insert = (%d, %q, %q), want (1, org-new, signup)", st.insertCalls, st.insertedOrg, st.insertedSrc)
	}
	row := st.rows["org-new"]
	if row == nil || row.Plan != PlanFree {
		t.Fatalf("new org row = %+v, want free plan", row)
	}
	st.orgID = "org-new"
	_ = assertAppError(t, svc.CheckAgentSandboxes(context.Background(), "p1"), http.StatusPaymentRequired, "plan_required")
}

func TestGrantForOrg_OperatorOverrideEnablesFreeOrg(t *testing.T) {
	st := newFakeStore()
	st.exists = true
	st.rows["org-1"] = &OrgEntitlement{OrgID: "org-1", Plan: PlanFree, Features: map[string]any{}}
	svc := newServiceWithStore(st, cloudConfig("https://upgrade.test"), testLogger())

	grant := true
	status, err := svc.GrantForOrg(context.Background(), "org-1", UpdateRequest{
		AgentSandboxes: &grant,
		Note:           strPtr("support grant"),
	})
	if err != nil {
		t.Fatalf("GrantForOrg: %v", err)
	}
	if !status.SandboxEnabled || status.Source != SourceOperatorGrant {
		t.Fatalf("status = %+v, want sandbox enabled source operator_grant", status)
	}
	row := st.rows["org-1"]
	if row.Features[FeatureAgentSandboxes] != true {
		t.Fatalf("feature override = %v, want true", row.Features[FeatureAgentSandboxes])
	}
	st.orgID = "org-1"
	if err := svc.CheckAgentSandboxes(context.Background(), "p1"); err != nil {
		t.Fatalf("operator grant did not unlock sandboxes: %v", err)
	}
}

func TestGrantForOrg_PaidPlanClearsStaleOverride(t *testing.T) {
	st := newFakeStore()
	st.exists = true
	st.rows["org-1"] = &OrgEntitlement{
		OrgID: "org-1", Plan: PlanFree,
		Features: map[string]any{FeatureAgentSandboxes: false},
	}
	svc := newServiceWithStore(st, cloudConfig(""), testLogger())

	status, err := svc.GrantForOrg(context.Background(), "org-1", UpdateRequest{Plan: "PAID"})
	if err != nil {
		t.Fatalf("GrantForOrg: %v", err)
	}
	if status.Plan != PlanPaid || !status.SandboxEnabled {
		t.Fatalf("status = %+v, want paid and enabled", status)
	}
	if _, stillThere := st.rows["org-1"].Features[FeatureAgentSandboxes]; stillThere {
		t.Fatal("stale feature override should be cleared when plan is set without explicit override")
	}
}

func TestGrantForOrg_OrgNotFound(t *testing.T) {
	st := newFakeStore()
	st.exists = false
	svc := newServiceWithStore(st, cloudConfig(""), testLogger())

	_, err := svc.GrantForOrg(context.Background(), "missing", UpdateRequest{Plan: PlanPaid})
	_ = assertAppError(t, err, http.StatusNotFound, "not_found")
}

func TestStatusForOrg_CloudFreeShape(t *testing.T) {
	st := newFakeStore()
	st.orgID = "org-free"
	svc := newServiceWithStore(st, cloudConfig("https://upgrade.test"), testLogger())

	status, err := svc.StatusForOrg(context.Background(), "org-free")
	if err != nil {
		t.Fatalf("StatusForOrg: %v", err)
	}
	if status.Plan != PlanFree || status.SandboxEnabled || status.RequiredPlan != PlanPaid {
		t.Fatalf("status = %+v, want free with paid requirement", status)
	}
	if status.Reason != "plan_required" {
		t.Fatalf("reason = %q, want plan_required", status.Reason)
	}
}

func strPtr(s string) *string { return &s }
