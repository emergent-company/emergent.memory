package sandbox

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

type stubAccessChecker struct {
	err   error
	calls []string
}

func (s *stubAccessChecker) CheckAgentSandboxes(_ context.Context, projectID string) error {
	s.calls = append(s.calls, projectID)
	return s.err
}

func TestAutoProvisioner_SandboxEntitlementDeniedFailsBeforeProvisioning(t *testing.T) {
	denied := apperror.New(http.StatusPaymentRequired, "plan_required",
		"Agent sandboxes require a paid plan.")
	checker := &stubAccessChecker{err: denied}
	ap := NewAutoProvisioner(nil, nil, nil, nil, nil, testLogger(), nil,
		WithSandboxAccessChecker(checker))

	result, err := ap.ProvisionForSession(t.Context(), "agent-def-1", "proj-1",
		map[string]any{"enabled": true},
		nil,
		"",
		nil,
	)

	require.Nil(t, result)
	require.ErrorIs(t, err, denied)
	require.Equal(t, []string{"proj-1"}, checker.calls)
}

func TestAutoProvisioner_SandboxEntitlementNotConsultedWhenDisabledOrNil(t *testing.T) {
	checker := &stubAccessChecker{err: apperror.New(http.StatusPaymentRequired, "plan_required", "denied")}
	ap := NewAutoProvisioner(nil, nil, nil, nil, nil, testLogger(), nil,
		WithSandboxAccessChecker(checker))

	result, err := ap.ProvisionForSession(t.Context(), "agent-def-1", "proj-1",
		map[string]any{"enabled": false}, nil, "", nil)
	require.NoError(t, err)
	require.Nil(t, result)
	require.Empty(t, checker.calls, "disabled sandbox config must not consult entitlement")

	require.ErrorIs(t, ap.CheckSandboxAccess(t.Context(), "proj-1"), checker.err)
	require.Equal(t, []string{"proj-1"}, checker.calls)
}

func TestAutoProvisioner_NilAccessCheckerIsNoop(t *testing.T) {
	ap := NewAutoProvisioner(nil, nil, nil, nil, nil, testLogger(), nil)
	require.NoError(t, ap.CheckSandboxAccess(t.Context(), "proj-1"))
}
