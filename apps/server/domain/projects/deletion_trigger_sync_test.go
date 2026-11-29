package projects

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAgentTriggerSyncer struct {
	projects []string
	err      error
}

func (f *fakeAgentTriggerSyncer) SyncProjectAgents(_ context.Context, projectID string) error {
	f.projects = append(f.projects, projectID)
	return f.err
}

// TestRequestDeletion_StopsProjectAgents is the regression test for #1287:
// marking a project deleted must reconcile its agent trigger registrations in
// the same operation, not wait for the next server start.
func TestRequestDeletion_StopsProjectAgents(t *testing.T) {
	repo := &fakeDeletionRepo{
		stateFn: func(_ context.Context, _ string) (*time.Time, *time.Time, bool, error) {
			return nil, nil, true, nil
		},
		markFn: func(_ context.Context, _ string, _ string, _ time.Time) (bool, error) {
			return true, nil
		},
	}
	svc := newDeletionTestService(repo)
	syncer := &fakeAgentTriggerSyncer{}
	svc.SetAgentTriggerSyncer(syncer)

	_, err := svc.RequestDeletion(context.Background(), testProjectUUID, "user-1")
	require.NoError(t, err)
	assert.Equal(t, []string{testProjectUUID}, syncer.projects)
}

// TestRequestDeletion_ReconcilesOnIdempotentRetry: a repeated delete must heal
// a teardown that failed on the first request instead of silently leaving the
// agents registered.
func TestRequestDeletion_ReconcilesOnIdempotentRetry(t *testing.T) {
	existing := time.Now().Add(30 * time.Minute)
	repo := &fakeDeletionRepo{
		stateFn: func(_ context.Context, _ string) (*time.Time, *time.Time, bool, error) {
			return &existing, nil, true, nil
		},
	}
	svc := newDeletionTestService(repo)
	syncer := &fakeAgentTriggerSyncer{}
	svc.SetAgentTriggerSyncer(syncer)

	info, err := svc.RequestDeletion(context.Background(), testProjectUUID, "user-1")
	require.NoError(t, err)
	assert.True(t, info.AlreadyPending)
	assert.Equal(t, []string{testProjectUUID}, syncer.projects)
}

// TestCancelDeletion_ReRegistersProjectAgents: restoring a project within the
// grace period must bring its agents back, the mirror of the delete path.
func TestCancelDeletion_ReRegistersProjectAgents(t *testing.T) {
	repo := &fakeDeletionRepo{
		cancelFn: func(_ context.Context, _ string) (bool, error) { return true, nil },
	}
	svc := newDeletionTestService(repo)
	syncer := &fakeAgentTriggerSyncer{}
	svc.SetAgentTriggerSyncer(syncer)

	require.NoError(t, svc.CancelDeletion(context.Background(), testProjectUUID))
	assert.Equal(t, []string{testProjectUUID}, syncer.projects)
}

// TestCancelDeletion_NotPendingDoesNotTouchAgents keeps the reconcile tied to an
// actual state transition: a request that changed nothing must not re-sync.
func TestCancelDeletion_NotPendingDoesNotTouchAgents(t *testing.T) {
	repo := &fakeDeletionRepo{
		cancelFn: func(_ context.Context, _ string) (bool, error) { return false, nil },
	}
	svc := newDeletionTestService(repo)
	syncer := &fakeAgentTriggerSyncer{}
	svc.SetAgentTriggerSyncer(syncer)

	require.Error(t, svc.CancelDeletion(context.Background(), testProjectUUID))
	assert.Empty(t, syncer.projects)
}

// TestRequestDeletion_SyncFailureDoesNotFailTheDelete: the mark is already
// committed, so a reconciliation error must be logged and not reported as a
// failed deletion (the startup sync is the backstop).
func TestRequestDeletion_SyncFailureDoesNotFailTheDelete(t *testing.T) {
	repo := &fakeDeletionRepo{
		stateFn: func(_ context.Context, _ string) (*time.Time, *time.Time, bool, error) {
			return nil, nil, true, nil
		},
		markFn: func(_ context.Context, _ string, _ string, _ time.Time) (bool, error) {
			return true, nil
		},
	}
	svc := newDeletionTestService(repo)
	syncer := &fakeAgentTriggerSyncer{err: assert.AnError}
	svc.SetAgentTriggerSyncer(syncer)

	info, err := svc.RequestDeletion(context.Background(), testProjectUUID, "user-1")
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.False(t, info.AlreadyPending)
	assert.Equal(t, []string{testProjectUUID}, syncer.projects)
}

// TestServiceWithoutTriggerSyncerIsNilSafe keeps the optional hook honest: an
// unwired service (tests, standalone) performs the deletion with no panic and
// no reconcile call, and an explicit nil setter is the same as no setter.
func TestServiceWithoutTriggerSyncerIsNilSafe(t *testing.T) {
	repo := &fakeDeletionRepo{
		cancelFn: func(_ context.Context, _ string) (bool, error) { return true, nil },
	}
	svc := newDeletionTestService(repo)
	svc.SetAgentTriggerSyncer(nil)
	require.NoError(t, svc.CancelDeletion(context.Background(), testProjectUUID))
}
