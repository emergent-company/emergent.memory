package sandboximages

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// =============================================================================
// Ref-ownership races (issue #1940 review)
// =============================================================================

// fakeCatalog is an in-memory imageCatalog that enforces the same
// ref-conditional semantics as the SQL: a pull's completion only lands while the
// row still points at the ref that pull was for. That lets a test interleave a
// repin with an in-flight pull, which a SQL-shape assertion cannot.
type fakeCatalog struct {
	mu  sync.Mutex
	img *SandboxImage
}

func newFakeCatalog(img *SandboxImage) *fakeCatalog {
	return &fakeCatalog{img: img}
}

func copyStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (f *fakeCatalog) copyLocked() *SandboxImage {
	c := *f.img
	c.DockerRef = copyStringPtr(f.img.DockerRef)
	c.ErrorMsg = copyStringPtr(f.img.ErrorMsg)
	return &c
}

func (f *fakeCatalog) Create(context.Context, *SandboxImage) (*SandboxImage, error) {
	return nil, errors.New("fakeCatalog: Create not implemented")
}

func (f *fakeCatalog) GetByIDForProject(_ context.Context, projectID, id string) (*SandboxImage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.img.ID != id || f.img.ProjectID != projectID {
		return nil, nil
	}
	return f.copyLocked(), nil
}

func (f *fakeCatalog) GetByName(context.Context, string, string) (*SandboxImage, error) {
	return nil, nil
}

func (f *fakeCatalog) ListByProject(context.Context, string) ([]*SandboxImage, error) {
	return nil, nil
}

func (f *fakeCatalog) UpdateDockerRefAndStatus(_ context.Context, id, dockerRef string, status ImageStatus, errMsg *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.img.ID != id {
		return nil
	}
	f.img.DockerRef = &dockerRef
	f.img.Status = status
	f.img.ErrorMsg = copyStringPtr(errMsg)
	return nil
}

func (f *fakeCatalog) UpdateStatusForRef(_ context.Context, id, dockerRef string, status ImageStatus, errMsg *string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.img.ID != id || f.img.DockerRef == nil || *f.img.DockerRef != dockerRef {
		return false, nil
	}
	f.img.Status = status
	f.img.ErrorMsg = copyStringPtr(errMsg)
	return true, nil
}

func (f *fakeCatalog) RollbackDockerRefIfCurrent(_ context.Context, id, currentRef, restoreRef string, errMsg *string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.img.ID != id || f.img.DockerRef == nil || *f.img.DockerRef != currentRef {
		return false, nil
	}
	f.img.DockerRef = &restoreRef
	f.img.Status = ImageStatusError
	f.img.ErrorMsg = copyStringPtr(errMsg)
	return true, nil
}

func (f *fakeCatalog) DeleteByIDForProject(context.Context, string, string) error {
	return nil
}

func (f *fakeCatalog) UpsertByName(context.Context, *SandboxImage) (*SandboxImage, error) {
	return nil, nil
}

func nextPull(t *testing.T, pulls <-chan repinPullCall) repinPullCall {
	t.Helper()
	select {
	case call := <-pulls:
		return call
	case <-time.After(2 * time.Second):
		t.Fatal("repin did not schedule a pull")
		return repinPullCall{}
	}
}

func newServiceWithFake(t *testing.T, fake *fakeCatalog) *Service {
	t.Helper()
	svc := NewService(nil, testLogger(), ServiceConfig{})
	svc.store = fake
	return svc
}

// A repin that lands while an earlier pull is still in flight must not let that
// pull's completion publish the new ref: the new ref has not been pulled yet and
// the launch path would treat it as validated.
func TestRepinRace_InFlightPullCannotPublishTheNewRef(t *testing.T) {
	const (
		refA = "registry.example.com/coding-workspace:sha-a"
		refB = "registry.example.com/coding-workspace:sha-b"
	)
	ctx := context.Background()

	// The row is already pulling ref A: an initial create's background pull is
	// in flight when the repin arrives.
	fake := newFakeCatalog(customImage("img-1", refA, ImageStatusPulling))
	svc := newServiceWithFake(t, fake)
	pulls, _ := newPullRecorder(svc)

	refBReq := refB
	_, err := svc.Repin(ctx, "proj-1", "img-1",
		&UpdateSandboxImageRequest{DockerRef: &refBReq}, RepinActor{UserID: "user-1"})
	require.NoError(t, err)
	firstPull := nextPull(t, pulls)
	assert.Equal(t, refB, firstPull.dockerRef, "repin schedules a pull of the new ref")

	// The earlier pull of ref A finishes now. The row already points at ref B,
	// so this completion must be discarded rather than set status=ready.
	svc.handlePullSuccess(ctx, "img-1", refA)

	got, err := fake.GetByIDForProject(ctx, "proj-1", "img-1")
	require.NoError(t, err)
	require.NotNil(t, got.DockerRef)
	assert.Equal(t, refB, *got.DockerRef)
	assert.Equal(t, ImageStatusPulling, got.Status,
		"completing the ref-A pull must not publish ref B, which was never pulled")

	// The repin's own pull finishes and publishes ref B.
	svc.handlePullSuccess(ctx, "img-1", refB)

	got, err = fake.GetByIDForProject(ctx, "proj-1", "img-1")
	require.NoError(t, err)
	require.NotNil(t, got.DockerRef)
	assert.Equal(t, refB, *got.DockerRef)
	assert.Equal(t, ImageStatusReady, got.Status)
}

// If a failed pull belongs to a request that a newer repin has already
// superseded, rolling back would resurrect a stale ref over the newer request.
// The rollback must be skipped and the audit record must say so.
func TestRepinRace_FailedPullCannotRollBackANewerRepin(t *testing.T) {
	const (
		refA = "registry.example.com/coding-workspace:sha-a"
		refB = "registry.example.com/coding-workspace:sha-b"
		refC = "registry.example.com/coding-workspace:sha-c"
	)
	ctx := context.Background()

	fake := newFakeCatalog(customImage("img-1", refA, ImageStatusReady))
	svc := newServiceWithFake(t, fake)
	pulls, auditor := newPullRecorder(svc)

	refBReq := refB
	_, err := svc.Repin(ctx, "proj-1", "img-1",
		&UpdateSandboxImageRequest{DockerRef: &refBReq}, RepinActor{UserID: "user-1"})
	require.NoError(t, err)
	assert.Equal(t, refB, nextPull(t, pulls).dockerRef)

	// A second repin to ref C lands while the ref-B pull is still queued.
	refCReq := refC
	_, err = svc.Repin(ctx, "proj-1", "img-1",
		&UpdateSandboxImageRequest{DockerRef: &refCReq}, RepinActor{UserID: "user-1"})
	require.NoError(t, err)
	assert.Equal(t, refC, nextPull(t, pulls).dockerRef)

	// The ref-B pull now fails. Its rollback target (ref A) is stale.
	svc.handlePullFailure(ctx, "img-1", refB, "manifest unknown",
		&pullRollback{OldRef: refA, Audit: repinAuditEntry{
			ImageID:   "img-1",
			ImageName: "coding-workspace",
			ProjectID: "proj-1",
			OldRef:    refA,
			NewRef:    refB,
		}})

	got, err := fake.GetByIDForProject(ctx, "proj-1", "img-1")
	require.NoError(t, err)
	require.NotNil(t, got.DockerRef)
	assert.Equal(t, refC, *got.DockerRef, "the newer repin must own the row")
	assert.Equal(t, ImageStatusPulling, got.Status,
		"the superseded failure must not mark the newer ref error")

	entries := auditor.snapshot()
	require.NotEmpty(t, entries)
	last := entries[len(entries)-1]
	assert.Equal(t, "error", last.Outcome)
	assert.Equal(t, refB, last.NewRef)
	assert.Equal(t, repinRollbackSuperseded, last.RollbackOutcome)
}

// A failing pull that still owns the row must restore the previous ref and mark
// the row error, so the unvalidated ref is never left live.
func TestRepinRace_FailedPullStillCurrentRollsBack(t *testing.T) {
	const (
		refA = "registry.example.com/coding-workspace:sha-a"
		refB = "registry.example.com/coding-workspace:sha-b"
	)
	ctx := context.Background()

	fake := newFakeCatalog(customImage("img-1", refA, ImageStatusReady))
	svc := newServiceWithFake(t, fake)
	_, auditor := newPullRecorder(svc)

	refBReq := refB
	_, err := svc.Repin(ctx, "proj-1", "img-1",
		&UpdateSandboxImageRequest{DockerRef: &refBReq}, RepinActor{UserID: "user-1"})
	require.NoError(t, err)

	svc.handlePullFailure(ctx, "img-1", refB, "not found",
		&pullRollback{OldRef: refA, Audit: repinAuditEntry{
			ImageID:   "img-1",
			ImageName: "coding-workspace",
			ProjectID: "proj-1",
			OldRef:    refA,
			NewRef:    refB,
		}})

	got, err := fake.GetByIDForProject(ctx, "proj-1", "img-1")
	require.NoError(t, err)
	require.NotNil(t, got.DockerRef)
	assert.Equal(t, refA, *got.DockerRef, "the unvalidated ref must not stay live")
	assert.Equal(t, ImageStatusError, got.Status)
	require.NotNil(t, got.ErrorMsg)

	entries := auditor.snapshot()
	require.NotEmpty(t, entries)
	assert.Equal(t, repinRollbackApplied, entries[len(entries)-1].RollbackOutcome)
}

// =============================================================================
// Store guards: the ref-ownership predicate is in the SQL, not only the fake
// =============================================================================

func newMockStore(t *testing.T) (*Store, sqlmock.Sqlmock) {
	t.Helper()
	sqldb, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	db := bun.NewDB(sqldb, pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	return NewStore(db), mock
}

func TestStore_UpdateStatusForRefGuardsOnDockerRef(t *testing.T) {
	store, mock := newMockStore(t)
	ref := "registry.example.com/coding-workspace:sha-a"

	mock.ExpectExec(`UPDATE "kb"\."sandbox_images" AS "wi" SET status = 'ready', updated_at = '.*', error_msg = NULL WHERE \(id = 'img-1'\) AND \(docker_ref = 'registry\.example\.com/coding-workspace:sha-a'\)`).
		WillReturnResult(sqlmock.NewResult(0, 1))

	updated, err := store.UpdateStatusForRef(context.Background(), "img-1", ref, ImageStatusReady, nil)
	require.NoError(t, err)
	assert.True(t, updated)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestStore_UpdateStatusForRefReportsSupersededWrite(t *testing.T) {
	store, mock := newMockStore(t)
	ref := "registry.example.com/coding-workspace:sha-a"

	mock.ExpectExec(`UPDATE "kb"\."sandbox_images" AS "wi" SET status = 'ready'[\s\S]*AND \(docker_ref = 'registry\.example\.com/coding-workspace:sha-a'\)`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	updated, err := store.UpdateStatusForRef(context.Background(), "img-1", ref, ImageStatusReady, nil)
	require.NoError(t, err)
	assert.False(t, updated, "a row owned by a newer ref must report as superseded")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestStore_RollbackDockerRefIfCurrentGuardsOnDockerRef(t *testing.T) {
	store, mock := newMockStore(t)
	errMsg := "pull failed"

	mock.ExpectExec(`UPDATE "kb"\."sandbox_images" AS "wi" SET docker_ref = 'registry\.example\.com/coding-workspace:sha-old', status = 'error', updated_at = '.*', error_msg = 'pull failed' WHERE \(id = 'img-1'\) AND \(docker_ref = 'registry\.example\.com/coding-workspace:sha-new'\)`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	restored, err := store.RollbackDockerRefIfCurrent(context.Background(), "img-1",
		"registry.example.com/coding-workspace:sha-new",
		"registry.example.com/coding-workspace:sha-old", &errMsg)
	require.NoError(t, err)
	assert.False(t, restored)
	require.NoError(t, mock.ExpectationsWereMet())
}

// A failure to write the rollback must surface as an error, not be discarded:
// the caller logs it and records rollback_outcome=failed in the audit trail.
func TestStore_RollbackDockerRefIfCurrentSurfacesWriteFailure(t *testing.T) {
	store, mock := newMockStore(t)
	errMsg := "pull failed"

	mock.ExpectExec(`UPDATE "kb"\."sandbox_images"`).
		WillReturnError(sql.ErrConnDone)

	restored, err := store.RollbackDockerRefIfCurrent(context.Background(), "img-1",
		"registry.example.com/coding-workspace:sha-new",
		"registry.example.com/coding-workspace:sha-old", &errMsg)
	require.Error(t, err)
	assert.False(t, restored)
	require.NoError(t, mock.ExpectationsWereMet())
}

// =============================================================================
// docker_ref validation is identical on create and repin
// =============================================================================

func TestDockerRefValidationIsSharedByCreateAndRepin(t *testing.T) {
	invalid := []string{
		"has space",
		"registry.example.com/a b:tag",
		"python\t3.12",
		"python\x003.12",
		"-rm-rf",
		"https://registry.example.com/x:tag",
		"registry.example.com/a?b",
		"registry.example.com/a#b",
		`registry.example.com\a`,
		strings.Repeat("a", maxDockerRefLen+1),
	}
	for _, ref := range invalid {
		t.Run("invalid "+ref, func(t *testing.T) {
			_, repinErr := (&UpdateSandboxImageRequest{DockerRef: &ref}).Validate()
			require.ErrorIs(t, repinErr, ErrDockerRefInvalid)

			createErr := (&CreateSandboxImageRequest{Name: "img", DockerRef: ref}).Validate()
			require.ErrorIs(t, createErr, ErrDockerRefInvalid)
		})
	}

	valid := []string{
		"python:3.12-slim",
		"ghcr.io/org/img:v1",
		"registry.example.com:5000/team/img@sha256:abc123",
		"  registry.example.com/padded:tag  ",
	}
	for _, ref := range valid {
		t.Run("valid "+ref, func(t *testing.T) {
			got, err := (&UpdateSandboxImageRequest{DockerRef: &ref}).Validate()
			require.NoError(t, err)
			assert.Equal(t, strings.TrimSpace(ref), got)

			createErr := (&CreateSandboxImageRequest{Name: "img", DockerRef: ref}).Validate()
			require.NoError(t, createErr)
		})
	}

	// An omitted ref still means "built-in variant" on create; repin requires one.
	assert.NoError(t, (&CreateSandboxImageRequest{Name: "coder"}).Validate())
	empty := "   "
	_, err := (&UpdateSandboxImageRequest{DockerRef: &empty}).Validate()
	require.ErrorIs(t, err, ErrDockerRefRequired)
}

// TestHandlePullFailure_RollbackFailureIsAudited proves the discarded-write
// path now records rollback_outcome=failed instead of silently leaving the
// unvalidated ref live.
func TestHandlePullFailure_RollbackFailureIsAudited(t *testing.T) {
	svc, mock := newMockSandboxImagesService(t)
	auditor := &recordingRepinAuditor{}
	svc.auditor = auditor

	mock.ExpectExec(`UPDATE "kb"\."sandbox_images"`).WillReturnError(sql.ErrConnDone)

	svc.handlePullFailure(context.Background(), "img-1",
		"registry.example.com/coding-workspace:sha-new", "pull failed",
		&pullRollback{OldRef: "registry.example.com/coding-workspace:sha-old", Audit: repinAuditEntry{
			ImageID: "img-1", ImageName: "coding-workspace", ProjectID: "proj-1",
		}})

	entries := auditor.snapshot()
	require.Len(t, entries, 1)
	assert.Equal(t, repinRollbackFailed, entries[0].RollbackOutcome)
	assert.Equal(t, "error", entries[0].Outcome)
	require.NoError(t, mock.ExpectationsWereMet())
}

var _ imageCatalog = (*fakeCatalog)(nil)
