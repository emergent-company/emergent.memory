package entitlements

import (
	"time"

	"github.com/uptrace/bun"
)

// Plan and source vocabulary for the entitlement seam. Plan values are
// free-form strings; PlanFree is the only one that denies paid features by
// default. Source values explain why a row exists.
const (
	PlanFree       = "free"
	PlanPaid       = "paid"
	PlanSelfHosted = "self-hosted"

	SourceDefault       = "default"
	SourceSignup        = "signup"
	SourceGrandfathered = "grandfathered"
	SourceOperatorGrant = "operator_grant"
	SourceStandalone    = "standalone"
)

// Feature names checked through the entitlement seam.
const (
	// FeatureAgentSandboxes gates provisioning of agent sandbox workspaces.
	FeatureAgentSandboxes = "agent_sandboxes"
)

// OrgEntitlement is the per-organization entitlement record in
// kb.org_entitlements. A missing row resolves to the free plan with no
// features (fail-closed).
type OrgEntitlement struct {
	bun.BaseModel `bun:"table:kb.org_entitlements,alias:oe"`

	OrgID     string         `bun:"org_id,pk,type:uuid" json:"orgId"`
	Plan      string         `bun:"plan,notnull,default:'free'" json:"plan"`
	Features  map[string]any `bun:"features,type:jsonb,notnull,default:'{}'" json:"features"`
	Source    string         `bun:"source,notnull,default:'default'" json:"source"`
	Note      *string        `bun:"note" json:"note,omitempty"`
	CreatedAt time.Time      `bun:"created_at,notnull,default:now()" json:"createdAt"`
	UpdatedAt time.Time      `bun:"updated_at,notnull,default:now()" json:"updatedAt"`
}

// Status is the resolved entitlement view of an organization used by both the
// enforcement seam and the HTTP surfaces (UI and superadmin).
type Status struct {
	OrgID           string         `json:"orgId,omitempty"`
	Plan            string         `json:"plan"`
	Source          string         `json:"source,omitempty"`
	SandboxEnabled  bool           `json:"sandboxEnabled"`
	DeploymentReady bool           `json:"deploymentEnabled"`
	Standalone      bool           `json:"standalone"`
	RequiredPlan    string         `json:"requiredPlan,omitempty"`
	UpgradeURL      string         `json:"upgradeUrl,omitempty"`
	Reason          string         `json:"reason,omitempty"`
	Features        map[string]any `json:"features,omitempty"`
	Note            *string        `json:"note,omitempty"`
}
