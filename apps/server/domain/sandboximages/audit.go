package sandboximages

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/uptrace/bun"
)

const (
	// repinEventType is the kb.audit_log event type for an in-place repin.
	repinEventType = "sandbox_image.repin"
	// repinEndpoint is the route that exposes the repin operation.
	repinEndpoint = "/api/admin/sandbox-images/:id"
)

// repinAuditEntry is the normalized audit record for one repin request or its
// pull outcome. The old and new refs are both captured: the image is the
// code-execution surface, so a silent swap is exactly what the audit trail must
// make visible (issue #1940).
type repinAuditEntry struct {
	Outcome      string // "success" | "error"
	UserID       string
	UserEmail    string
	ImageID      string
	ImageName    string
	ProjectID    string
	OldRef       string
	NewRef       string
	ErrorMessage string
}

// repinAuditor persists repin audit records. The DB implementation writes
// kb.audit_log; unit tests inject a recorder.
type repinAuditor interface {
	RecordRepin(ctx context.Context, e repinAuditEntry)
}

// dbRepinAuditor is the kb.audit_log-backed repinAuditor. The write is
// best-effort: auditing never fails the operation it records.
type dbRepinAuditor struct {
	db  bun.IDB
	log *slog.Logger
}

// RecordRepin inserts one audit row. The details carry the old and new refs;
// the identity columns name the operator and the image. A write failure is
// logged and swallowed (auditing must not become an availability bottleneck).
func (w *dbRepinAuditor) RecordRepin(ctx context.Context, e repinAuditEntry) {
	details, err := json.Marshal(map[string]any{
		"old_docker_ref": e.OldRef,
		"new_docker_ref": e.NewRef,
		"image_name":     e.ImageName,
		"project_id":     e.ProjectID,
	})
	if err != nil {
		w.log.Warn("sandbox image repin audit details marshal failed",
			slog.String("image_id", e.ImageID), slog.Any("error", err))
		return
	}

	var userID any
	if e.UserID != "" {
		userID = e.UserID
	}
	var errMsg any
	if e.ErrorMessage != "" {
		errMsg = e.ErrorMessage
	}

	_, err = w.db.NewRaw(`
		INSERT INTO kb.audit_log
			(event_type, outcome, user_id, user_email, resource_type, resource_id,
			 action, endpoint, http_method, error_message, details)
		VALUES (?, ?, ?::uuid, ?, 'sandbox_image', ?, 'repin', ?, 'PATCH', ?, ?::jsonb)`,
		repinEventType, e.Outcome, userID, e.UserEmail, e.ImageID,
		repinEndpoint, errMsg, string(details),
	).Exec(ctx)
	if err != nil {
		w.log.Warn("sandbox image repin audit write failed",
			slog.String("image_id", e.ImageID),
			slog.String("error", err.Error()),
		)
	}
}

// recordRepinAudit emits a structured log line and, best-effort, persists the
// audit record.
func (s *Service) recordRepinAudit(ctx context.Context, e repinAuditEntry) {
	s.log.Info("sandbox image repin",
		slog.String("outcome", e.Outcome),
		slog.String("image_id", e.ImageID),
		slog.String("image_name", e.ImageName),
		slog.String("project_id", e.ProjectID),
		slog.String("user_id", e.UserID),
		slog.String("old_docker_ref", e.OldRef),
		slog.String("new_docker_ref", e.NewRef),
		slog.String("error", e.ErrorMessage),
	)
	if s.auditor != nil {
		s.auditor.RecordRepin(ctx, e)
	}
}
