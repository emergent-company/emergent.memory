package entitlements

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// store is the persistence seam behind Service. *Repository implements it;
// tests substitute an in-memory store to exercise the resolution rules.
type store interface {
	Get(ctx context.Context, orgID string) (*OrgEntitlement, error)
	InsertDefault(ctx context.Context, orgID, source string) error
	Upsert(ctx context.Context, row *OrgEntitlement) error
	OrgIDForProject(ctx context.Context, projectID string) (string, error)
	OrgExists(ctx context.Context, orgID string) (bool, error)
}

// Service resolves plan entitlements and is the single gate every feature
// check consults. It enforces, in order: the deployment-wide feature kill
// switch (ENABLE_AGENT_SANDBOXES), self-hosted bypass (STANDALONE_MODE), then
// the organization's row in kb.org_entitlements. A missing row is the free
// plan; a lookup error fails closed.
type Service struct {
	store          store
	sandboxEnabled bool
	standalone     bool
	upgradeURL     string
	log            *slog.Logger
}

// NewService creates the entitlements service from fx dependencies.
func NewService(repo *Repository, cfg *config.Config, log *slog.Logger) *Service {
	return newServiceWithStore(repo, cfg, log)
}

func newServiceWithStore(st store, cfg *config.Config, log *slog.Logger) *Service {
	sandboxEnabled := cfg == nil || cfg.Sandbox.IsEnabled()
	standalone := cfg != nil && cfg.Standalone.IsEnabled()
	upgradeURL := ""
	if cfg != nil {
		upgradeURL = strings.TrimSpace(cfg.Billing.UpgradeURL)
	}
	return &Service{
		store:          st,
		sandboxEnabled: sandboxEnabled,
		standalone:     standalone,
		upgradeURL:     upgradeURL,
		log:            log.With(logger.Scope("entitlements.svc")),
	}
}

// CheckAgentSandboxes is the enforcement seam called before provisioning an
// agent sandbox. It returns a typed *apperror.Error on refusal:
//
//	503 agent_sandboxes_disabled  the deployment kill switch is off
//	402 plan_required             the organization is not entitled (fail closed)
//	503 service_unavailable       the entitlement lookup itself failed
//
// Self-hosted deployments skip the plan lookup entirely and never refuse on
// plan grounds. The kill switch still wins over self-hosted because the
// feature is not provisioned at all when ENABLE_AGENT_SANDBOXES=false.
func (s *Service) CheckAgentSandboxes(ctx context.Context, projectID string) error {
	if !s.sandboxEnabled {
		return apperror.New(http.StatusServiceUnavailable, "agent_sandboxes_disabled",
			"Agent sandboxes are disabled on this deployment.")
	}
	if s.standalone {
		return nil
	}
	orgID, err := s.store.OrgIDForProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apperror.NewNotFound("project", projectID)
		}
		return apperror.NewServiceUnavailable(
			"Could not verify your organization's plan entitlement. Try again shortly.", err)
	}
	row, err := s.store.Get(ctx, orgID)
	if err != nil {
		return apperror.NewServiceUnavailable(
			"Could not verify your organization's plan entitlement. Try again shortly.", err)
	}
	if !featureAllowed(row, FeatureAgentSandboxes) {
		return s.planRequiredError(row)
	}
	return nil
}

// StatusForProject returns the entitlement status for the project's owning
// organization.
func (s *Service) StatusForProject(ctx context.Context, projectID string) (*Status, error) {
	if s.standalone {
		// Self-hosted never needs the project → org lookup for a plan decision;
		// still resolve it when possible so the status carries the org id.
		if s.store != nil {
			if orgID, err := s.store.OrgIDForProject(ctx, projectID); err == nil {
				st := s.standaloneStatus(orgID)
				return st, nil
			}
		}
		return s.standaloneStatus(""), nil
	}
	orgID, err := s.store.OrgIDForProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, apperror.NewNotFound("project", projectID)
		}
		return nil, apperror.NewServiceUnavailable(
			"Could not verify your organization's plan entitlement. Try again shortly.", err)
	}
	return s.StatusForOrg(ctx, orgID)
}

// StatusForOrg resolves the entitlement status of an organization.
func (s *Service) StatusForOrg(ctx context.Context, orgID string) (*Status, error) {
	if s.standalone {
		return s.standaloneStatus(orgID), nil
	}
	row, err := s.store.Get(ctx, orgID)
	if err != nil {
		return nil, apperror.NewServiceUnavailable(
			"Could not verify your organization's plan entitlement. Try again shortly.", err)
	}
	return s.cloudStatus(orgID, row), nil
}

func (s *Service) standaloneStatus(orgID string) *Status {
	st := &Status{
		OrgID:           orgID,
		Plan:            PlanSelfHosted,
		Source:          SourceStandalone,
		DeploymentReady: s.sandboxEnabled,
		Standalone:      true,
		SandboxEnabled:  s.sandboxEnabled,
	}
	if !s.sandboxEnabled {
		st.Reason = "deployment_disabled"
	}
	st.RequiredPlan = PlanPaid
	return st
}

func (s *Service) cloudStatus(orgID string, row *OrgEntitlement) *Status {
	st := &Status{
		OrgID:           orgID,
		Plan:            PlanFree,
		Source:          SourceDefault,
		DeploymentReady: s.sandboxEnabled,
		RequiredPlan:    PlanPaid,
		UpgradeURL:      s.upgradeURL,
	}
	if row != nil {
		if row.Plan != "" {
			st.Plan = row.Plan
		}
		if row.Source != "" {
			st.Source = row.Source
		}
		st.Note = row.Note
		if len(row.Features) > 0 {
			st.Features = cloneFeatures(row.Features)
		}
	}
	allowed := featureAllowed(row, FeatureAgentSandboxes)
	st.SandboxEnabled = s.sandboxEnabled && allowed
	switch {
	case !s.sandboxEnabled:
		st.Reason = "deployment_disabled"
	case !allowed:
		st.Reason = "plan_required"
	}
	return st
}

// ProvisionDefaultForOrg creates the explicit free-tier entitlement row for a
// newly auto-provisioned organization. Until a paid plan or operator grant is
// recorded, agent sandboxes stay disabled for it.
func (s *Service) ProvisionDefaultForOrg(ctx context.Context, orgID string) error {
	if strings.TrimSpace(orgID) == "" {
		return apperror.NewBadRequest("organization id is required")
	}
	if s.store == nil {
		return nil
	}
	return s.store.InsertDefault(ctx, orgID, SourceSignup)
}

// UpdateRequest describes an operator entitlement grant/update.
type UpdateRequest struct {
	Plan           string  `json:"plan"`
	AgentSandboxes *bool   `json:"agentSandboxes"`
	Note           *string `json:"note"`
}

// GrantForOrg writes an operator grant/override for an organization: a plan
// name (e.g. "paid"), an explicit per-feature override for agent sandboxes, or
// both. Rows written this way carry source=operator_grant so they are
// distinguishable from signup defaults and the migration's grandfather rows.
func (s *Service) GrantForOrg(ctx context.Context, orgID string, req UpdateRequest) (*Status, error) {
	if strings.TrimSpace(orgID) == "" {
		return nil, apperror.NewBadRequest("organization id is required")
	}
	plan := strings.ToLower(strings.TrimSpace(req.Plan))
	if plan == "" && req.AgentSandboxes == nil && req.Note == nil {
		return nil, apperror.NewBadRequest("plan, agentSandboxes or note is required")
	}
	if s.store == nil {
		return nil, apperror.NewServiceUnavailable("entitlement storage is not configured", nil)
	}
	exists, err := s.store.OrgExists(ctx, orgID)
	if err != nil {
		return nil, apperror.NewServiceUnavailable(
			"Could not verify the organization. Try again shortly.", err)
	}
	if !exists {
		return nil, apperror.NewNotFound("organization", orgID)
	}
	row, err := s.store.Get(ctx, orgID)
	if err != nil {
		return nil, apperror.NewServiceUnavailable(
			"Could not read the organization's entitlement. Try again shortly.", err)
	}
	if row == nil {
		row = &OrgEntitlement{OrgID: orgID, Plan: PlanFree, Features: map[string]any{}}
	}
	if row.Features == nil {
		row.Features = map[string]any{}
	} else {
		row.Features = cloneFeatures(row.Features)
	}
	if plan != "" {
		row.Plan = plan
		// A plan change without an explicit sandbox override lets the plan
		// default govern, so upgrading free → paid is not shadowed by a stale
		// explicit false from an earlier operator grant.
		if req.AgentSandboxes == nil {
			delete(row.Features, FeatureAgentSandboxes)
		}
	}
	if req.AgentSandboxes != nil {
		row.Features[FeatureAgentSandboxes] = *req.AgentSandboxes
	}
	if req.Note != nil {
		row.Note = req.Note
	}
	row.Source = SourceOperatorGrant
	if err := s.store.Upsert(ctx, row); err != nil {
		return nil, apperror.NewServiceUnavailable(
			"Could not update the organization's entitlement. Try again shortly.", err)
	}
	return s.StatusForOrg(ctx, orgID)
}

func (s *Service) planRequiredError(row *OrgEntitlement) *apperror.Error {
	plan := PlanFree
	if row != nil && row.Plan != "" {
		plan = row.Plan
	}
	err := apperror.New(http.StatusPaymentRequired, "plan_required",
		"Agent sandboxes require a paid plan. Upgrade your organization's plan or ask an operator to grant sandbox access.")
	details := map[string]any{
		"feature":      FeatureAgentSandboxes,
		"requiredPlan": PlanPaid,
		"currentPlan":  plan,
	}
	if s.upgradeURL != "" {
		details["upgradeUrl"] = s.upgradeURL
	}
	return err.WithDetails(details)
}

// featureAllowed resolves a feature flag for a row: an explicit boolean in
// features wins, otherwise any plan other than "free" grants paid features. A
// missing row is the free plan and grants nothing (fail closed).
func featureAllowed(row *OrgEntitlement, feature string) bool {
	if row == nil {
		return false
	}
	if row.Features != nil {
		if raw, ok := row.Features[feature]; ok {
			if enabled, ok := raw.(bool); ok {
				return enabled
			}
		}
	}
	plan := strings.ToLower(strings.TrimSpace(row.Plan))
	return plan != "" && plan != PlanFree
}

func cloneFeatures(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
