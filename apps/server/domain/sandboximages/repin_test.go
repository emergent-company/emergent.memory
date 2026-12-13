package sandboximages

import (
	"context"
	"database/sql/driver"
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
// Repin request validation (issue #1940)
// =============================================================================

func TestUpdateSandboxImageRequest_Validate(t *testing.T) {
	ref := "registry.example.com/coding-workspace:sha-abc123"
	empty := "   "
	name := "renamed"
	typ := "built_in"
	provider := "firecracker"

	tests := []struct {
		name    string
		req     *UpdateSandboxImageRequest
		wantRef string
		wantErr error
	}{
		{
			name:    "docker_ref only",
			req:     &UpdateSandboxImageRequest{DockerRef: &ref},
			wantRef: ref,
		},
		{
			name:    "docker_ref is trimmed",
			req:     &UpdateSandboxImageRequest{DockerRef: strPtr("  " + ref + "  ")},
			wantRef: ref,
		},
		{name: "nil body", req: nil, wantErr: ErrDockerRefRequired},
		{name: "missing docker_ref", req: &UpdateSandboxImageRequest{}, wantErr: ErrDockerRefRequired},
		{name: "blank docker_ref", req: &UpdateSandboxImageRequest{DockerRef: &empty}, wantErr: ErrDockerRefRequired},
		{name: "refuses name", req: &UpdateSandboxImageRequest{DockerRef: &ref, Name: &name}, wantErr: ErrImmutableField},
		{name: "refuses type", req: &UpdateSandboxImageRequest{DockerRef: &ref, Type: &typ}, wantErr: ErrImmutableField},
		{name: "refuses provider", req: &UpdateSandboxImageRequest{DockerRef: &ref, Provider: &provider}, wantErr: ErrImmutableField},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.req.Validate()
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantRef, got)
		})
	}
}

// =============================================================================
// Repin service behaviour
// =============================================================================

type repinPullCall struct {
	imageID   string
	dockerRef string
	rollback  *pullRollback
}

type recordingRepinAuditor struct {
	mu      sync.Mutex
	entries []repinAuditEntry
}

func (r *recordingRepinAuditor) RecordRepin(_ context.Context, e repinAuditEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, e)
}

func (r *recordingRepinAuditor) snapshot() []repinAuditEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]repinAuditEntry, len(r.entries))
	copy(out, r.entries)
	return out
}

func newMockSandboxImagesService(t *testing.T) (*Service, sqlmock.Sqlmock) {
	t.Helper()
	sqldb, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	db := bun.NewDB(sqldb, pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	return NewService(NewStore(db), testLogger(), ServiceConfig{}), mock
}

func sandboxImageRowCols() []string {
	return []string{
		"id", "name", "type", "docker_ref", "provider", "status",
		"error_msg", "project_id", "created_at", "updated_at",
	}
}

func expectImageLookup(mock sqlmock.Sqlmock, img *SandboxImage) {
	var dockerRef, errMsg driver.Value
	if img.DockerRef != nil {
		dockerRef = *img.DockerRef
	}
	if img.ErrorMsg != nil {
		errMsg = *img.ErrorMsg
	}
	row := []driver.Value{
		img.ID, img.Name, string(img.Type), dockerRef, string(img.Provider),
		string(img.Status), errMsg, img.ProjectID, time.Now(), time.Now(),
	}
	mock.ExpectQuery(`SELECT[\s\S]*FROM "kb"\."sandbox_images"`).
		WillReturnRows(sqlmock.NewRows(sandboxImageRowCols()).AddRow(row...))
}

func expectImageLookupMissing(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`SELECT[\s\S]*FROM "kb"\."sandbox_images"`).
		WillReturnRows(sqlmock.NewRows(sandboxImageRowCols()))
}

func newPullRecorder(svc *Service) (<-chan repinPullCall, *recordingRepinAuditor) {
	calls := make(chan repinPullCall, 1)
	svc.pullFn = func(imageID, dockerRef string, rollback *pullRollback) {
		calls <- repinPullCall{imageID: imageID, dockerRef: dockerRef, rollback: rollback}
	}
	auditor := &recordingRepinAuditor{}
	svc.auditor = auditor
	return calls, auditor
}

func customImage(id, ref string, status ImageStatus) *SandboxImage {
	return &SandboxImage{
		ID:        id,
		Name:      "coding-workspace",
		Type:      ImageTypeCustom,
		DockerRef: &ref,
		Provider:  ProviderGVisor,
		Status:    status,
		ProjectID: "proj-1",
	}
}

func TestRepin_UpdatesRefAndReschedulesPull(t *testing.T) {
	svc, mock := newMockSandboxImagesService(t)
	img := customImage("img-1", "registry.example.com/coding-workspace:sha-old", ImageStatusReady)
	expectImageLookup(mock, img)
	mock.ExpectExec(`UPDATE "kb"\."sandbox_images" AS "wi" SET docker_ref = 'registry\.example\.com/coding-workspace:sha-new', status = 'pulling', updated_at = '.*', error_msg = NULL WHERE \(id = 'img-1'\)`).
		WillReturnResult(sqlmock.NewResult(0, 1))

	pulls, auditor := newPullRecorder(svc)

	newRef := "registry.example.com/coding-workspace:sha-new"
	got, err := svc.Repin(context.Background(), "proj-1", "img-1",
		&UpdateSandboxImageRequest{DockerRef: &newRef},
		RepinActor{UserID: "user-1", UserEmail: "op@example.com"})
	require.NoError(t, err)

	require.NotNil(t, got.DockerRef)
	assert.Equal(t, newRef, *got.DockerRef)
	assert.Equal(t, ImageStatusPulling, got.Status)
	assert.Nil(t, got.ErrorMsg)
	assert.Equal(t, "coding-workspace", got.Name)
	assert.Equal(t, ImageTypeCustom, got.Type)
	assert.Equal(t, ProviderGVisor, got.Provider)

	select {
	case call := <-pulls:
		assert.Equal(t, "img-1", call.imageID)
		assert.Equal(t, newRef, call.dockerRef)
		require.NotNil(t, call.rollback)
		assert.Equal(t, "registry.example.com/coding-workspace:sha-old", call.rollback.OldRef)
	case <-time.After(2 * time.Second):
		t.Fatal("repin did not schedule a pull")
	}

	entries := auditor.snapshot()
	require.Len(t, entries, 1)
	assert.Equal(t, "success", entries[0].Outcome)
	assert.Equal(t, "registry.example.com/coding-workspace:sha-old", entries[0].OldRef)
	assert.Equal(t, newRef, entries[0].NewRef)
	assert.Equal(t, "user-1", entries[0].UserID)
	assert.Equal(t, "coding-workspace", entries[0].ImageName)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRepin_SameReadyRefIsNoOp(t *testing.T) {
	svc, mock := newMockSandboxImagesService(t)
	ref := "registry.example.com/coding-workspace:sha-old"
	expectImageLookup(mock, customImage("img-1", ref, ImageStatusReady))
	pulls, auditor := newPullRecorder(svc)

	got, err := svc.Repin(context.Background(), "proj-1", "img-1",
		&UpdateSandboxImageRequest{DockerRef: &ref}, RepinActor{})
	require.NoError(t, err)
	require.NotNil(t, got.DockerRef)
	assert.Equal(t, ref, *got.DockerRef)
	assert.Equal(t, ImageStatusReady, got.Status)
	assert.Empty(t, pulls)
	assert.Empty(t, auditor.snapshot())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRepin_SameFailedRefRetriesPull(t *testing.T) {
	svc, mock := newMockSandboxImagesService(t)
	ref := "registry.example.com/coding-workspace:sha-old"
	expectImageLookup(mock, customImage("img-1", ref, ImageStatusError))
	mock.ExpectExec(`UPDATE "kb"\."sandbox_images" AS "wi" SET docker_ref = 'registry\.example\.com/coding-workspace:sha-old', status = 'pulling', updated_at = '.*', error_msg = NULL WHERE \(id = 'img-1'\)`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	pulls, auditor := newPullRecorder(svc)

	_, err := svc.Repin(context.Background(), "proj-1", "img-1",
		&UpdateSandboxImageRequest{DockerRef: &ref}, RepinActor{})
	require.NoError(t, err)
	select {
	case call := <-pulls:
		assert.Equal(t, ref, call.dockerRef)
	case <-time.After(2 * time.Second):
		t.Fatal("retry of a failed image did not schedule a pull")
	}
	require.Len(t, auditor.snapshot(), 1)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRepin_RejectsBuiltInImage(t *testing.T) {
	svc, mock := newMockSandboxImagesService(t)
	ref := "registry.example.com/base:sha-new"
	img := &SandboxImage{
		ID: "img-1", Name: "base", Type: ImageTypeBuiltIn,
		Provider: ProviderFirecracker, Status: ImageStatusReady, ProjectID: "proj-1",
	}
	expectImageLookup(mock, img)
	pulls, auditor := newPullRecorder(svc)

	_, err := svc.Repin(context.Background(), "proj-1", "img-1",
		&UpdateSandboxImageRequest{DockerRef: &ref}, RepinActor{})
	require.ErrorIs(t, err, ErrBuiltInImmutable)
	assert.Empty(t, pulls)
	assert.Empty(t, auditor.snapshot())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRepin_NotFound(t *testing.T) {
	svc, mock := newMockSandboxImagesService(t)
	expectImageLookupMissing(mock)
	pulls, _ := newPullRecorder(svc)

	ref := "registry.example.com/x:sha-new"
	_, err := svc.Repin(context.Background(), "proj-1", "missing",
		&UpdateSandboxImageRequest{DockerRef: &ref}, RepinActor{})
	require.ErrorIs(t, err, ErrNotFound)
	assert.Empty(t, pulls)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRepin_InvalidRequestDoesNotTouchStore(t *testing.T) {
	svc, mock := newMockSandboxImagesService(t)
	pulls, _ := newPullRecorder(svc)

	_, err := svc.Repin(context.Background(), "proj-1", "img-1",
		&UpdateSandboxImageRequest{}, RepinActor{})
	require.ErrorIs(t, err, ErrDockerRefRequired)
	assert.Empty(t, pulls)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestHandlePullFailure_RestoresPreviousRef(t *testing.T) {
	svc, mock := newMockSandboxImagesService(t)
	auditor := &recordingRepinAuditor{}
	svc.auditor = auditor

	mock.ExpectExec(`UPDATE "kb"\."sandbox_images" AS "wi" SET docker_ref = 'registry\.example\.com/coding-workspace:sha-old', status = 'error', updated_at = '.*', error_msg = 'pull failed' WHERE \(id = 'img-1'\) AND \(docker_ref = 'registry\.example\.com/coding-workspace:sha-new'\)`).
		WillReturnResult(sqlmock.NewResult(0, 1))

	audit := repinAuditEntry{
		Outcome:   "success",
		ImageID:   "img-1",
		ImageName: "coding-workspace",
		ProjectID: "proj-1",
		OldRef:    "registry.example.com/coding-workspace:sha-old",
		NewRef:    "registry.example.com/coding-workspace:sha-new",
	}
	svc.handlePullFailure(context.Background(), "img-1",
		"registry.example.com/coding-workspace:sha-new", "pull failed",
		&pullRollback{OldRef: audit.OldRef, Audit: audit})

	entries := auditor.snapshot()
	require.Len(t, entries, 1)
	assert.Equal(t, "error", entries[0].Outcome)
	assert.Equal(t, audit.OldRef, entries[0].OldRef)
	assert.Equal(t, audit.NewRef, entries[0].NewRef)
	assert.Equal(t, "pull failed", entries[0].ErrorMessage)
	assert.Equal(t, repinRollbackApplied, entries[0].RollbackOutcome)
	require.NoError(t, mock.ExpectationsWereMet())
}

func strPtr(s string) *string { return &s }

func TestDBRepinAuditorWritesAuditRow(t *testing.T) {
	sqldb, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	db := bun.NewDB(sqldb, pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })

	mock.ExpectExec(`INSERT INTO kb\.audit_log[\s\S]*VALUES \('sandbox_image\.repin', 'success', 'user-1'::uuid, 'op@example\.com', 'sandbox_image', 'img-1', 'repin', '/api/admin/sandbox-images/:id', 'PATCH', NULL, .*new_docker_ref.*sha-new.*old_docker_ref.*sha-old.*\)`).
		WillReturnResult(sqlmock.NewResult(0, 1))

	w := &dbRepinAuditor{db: db, log: testLogger()}
	w.RecordRepin(context.Background(), repinAuditEntry{
		Outcome:   "success",
		UserID:    "user-1",
		UserEmail: "op@example.com",
		ImageID:   "img-1",
		ImageName: "coding-workspace",
		ProjectID: "proj-1",
		OldRef:    "registry.example.com/coding-workspace:sha-old",
		NewRef:    "registry.example.com/coding-workspace:sha-new",
	})
	require.NoError(t, mock.ExpectationsWereMet())
}
