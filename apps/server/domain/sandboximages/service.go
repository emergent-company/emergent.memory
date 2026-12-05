package sandboximages

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/image"
	dockerclient "github.com/docker/docker/client"
)

// builtInVariants maps known Firecracker rootfs variant names to their rootfs file suffix.
// The auto-seed scanner looks for files matching "rootfs-{variant}.ext4".
var builtInVariants = map[string]string{
	"base":       "rootfs-base.ext4",
	"coder":      "rootfs-coder.ext4",
	"researcher": "rootfs-researcher.ext4",
	"reviewer":   "rootfs-reviewer.ext4",
}

// ServiceConfig holds configuration for the workspace images service.
type ServiceConfig struct {
	// FirecrackerDataDir is the directory where rootfs files live.
	// Defaults to /var/lib/firecracker.
	FirecrackerDataDir string
}

// pullRollback carries what a failed repin pull needs to fail closed: the ref
// that was live before the request and the audit context to record the failure.
type pullRollback struct {
	OldRef string
	Audit  repinAuditEntry
}

// imageCatalog is the persistence surface the service needs. Store is the
// production implementation; tests inject an in-memory fake to exercise the
// interleaving between a repin and an in-flight pull, which SQL-shape
// assertions alone cannot demonstrate.
type imageCatalog interface {
	Create(ctx context.Context, img *SandboxImage) (*SandboxImage, error)
	GetByIDForProject(ctx context.Context, projectID, id string) (*SandboxImage, error)
	GetByName(ctx context.Context, projectID, name string) (*SandboxImage, error)
	ListByProject(ctx context.Context, projectID string) ([]*SandboxImage, error)
	UpdateStatusForRef(ctx context.Context, id, dockerRef string, status ImageStatus, errMsg *string) (bool, error)
	UpdateDockerRefAndStatus(ctx context.Context, id, dockerRef string, status ImageStatus, errMsg *string) error
	RollbackDockerRefIfCurrent(ctx context.Context, id, currentRef, restoreRef string, errMsg *string) (bool, error)
	DeleteByIDForProject(ctx context.Context, projectID, id string) error
	UpsertByName(ctx context.Context, img *SandboxImage) (*SandboxImage, error)
}

// Service provides business logic for workspace image management.
type Service struct {
	store   imageCatalog
	config  ServiceConfig
	log     *slog.Logger
	mu      sync.Mutex // serialises Docker pulls, not catalog writes
	auditor repinAuditor
	// pullFn performs the background pull. It is a field so tests can observe
	// the scheduling decision without a Docker daemon.
	pullFn func(imageID, dockerRef string, rollback *pullRollback)
}

// NewService creates a new workspace images service.
func NewService(store *Store, log *slog.Logger, cfg ServiceConfig) *Service {
	if cfg.FirecrackerDataDir == "" {
		cfg.FirecrackerDataDir = "/var/lib/firecracker"
	}
	svc := &Service{
		config: cfg,
		log:    log.With(slog.String("component", "workspaceimages.service")),
	}
	if store != nil {
		svc.store = store
	}
	svc.pullFn = svc.pullDockerImage
	if store != nil && store.db != nil {
		svc.auditor = &dbRepinAuditor{db: store.db, log: svc.log}
	}
	return svc
}

// Resolve looks up an image by name in a project's catalog.
// Returns the image if found and ready, or an error explaining why it can't be used.
// This is the method called by the auto-provisioner at provision time.
func (s *Service) Resolve(ctx context.Context, projectID, name string) (*SandboxImage, error) {
	img, err := s.store.GetByName(ctx, projectID, name)
	if err != nil {
		return nil, fmt.Errorf("failed to look up image %q: %w", name, err)
	}
	if img == nil {
		return nil, fmt.Errorf("image %q not found in project catalog: %w", name, ErrNotFound)
	}
	if img.Status != ImageStatusReady {
		return nil, fmt.Errorf("image %q is not ready (status: %s)", name, img.Status)
	}
	return img, nil
}

// Create registers a new custom workspace image.
// If docker_ref is provided, the image is marked as "pulling" and a background goroutine
// does `docker pull`. If no docker_ref, the image is assumed to be a known Firecracker
// variant and marked ready immediately if the rootfs file exists.
func (s *Service) Create(ctx context.Context, projectID string, req *CreateSandboxImageRequest) (*SandboxImage, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Check for duplicate name in project
	existing, err := s.store.GetByName(ctx, projectID, req.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to check existing image: %w", err)
	}
	if existing != nil {
		return nil, ErrNameConflict
	}

	img := &SandboxImage{
		Name:      req.Name,
		ProjectID: projectID,
	}

	if req.DockerRef != "" {
		// Custom Docker image → gVisor provider, start with "pulling" status
		ref := strings.TrimSpace(req.DockerRef)
		img.DockerRef = &ref
		img.Type = ImageTypeCustom
		img.Provider = ProviderGVisor
		img.Status = ImageStatusPulling

		// Allow explicit provider override
		if req.Provider != "" {
			img.Provider = ProviderName(req.Provider)
		}

		created, err := s.store.Create(ctx, img)
		if err != nil {
			return nil, fmt.Errorf("failed to create image record: %w", err)
		}

		// Start background Docker pull
		go s.pullFn(created.ID, ref, nil)

		return created, nil
	}

	// No docker_ref → assume built-in Firecracker variant
	img.Type = ImageTypeBuiltIn
	img.Provider = ProviderFirecracker
	if req.Provider != "" {
		img.Provider = ProviderName(req.Provider)
	}

	// Check if rootfs file exists on disk
	if s.rootfsExists(req.Name) {
		img.Status = ImageStatusReady
	} else {
		img.Status = ImageStatusPending
		s.log.Warn("rootfs file not found for built-in image",
			"name", req.Name,
			"expected_path", s.rootfsPath(req.Name),
		)
	}

	created, err := s.store.Create(ctx, img)
	if err != nil {
		return nil, fmt.Errorf("failed to create image record: %w", err)
	}
	return created, nil
}

// List returns all workspace images for a project.
func (s *Service) List(ctx context.Context, projectID string) ([]*SandboxImage, error) {
	return s.store.ListByProject(ctx, projectID)
}

// Get returns a workspace image by ID, scoped to the caller's project. A
// missing or foreign-project image returns (nil, nil) (issue #968).
func (s *Service) Get(ctx context.Context, projectID, id string) (*SandboxImage, error) {
	return s.store.GetByIDForProject(ctx, projectID, id)
}

// Repin rewrites a custom image's docker_ref in place and re-runs the pull
// (issue #1940). It replaces the delete+create window that used to be the only
// way to move an image to a new tag: the row's name never stops resolving.
//
// The row moves to "pulling" while the new ref is validated. On success it is
// "ready" with the new ref. On failure the previous ref is restored and the row
// is marked "error", so the unverified ref is never left live (fail closed).
// Name, type and provider are immutable; only docker_ref is accepted.
func (s *Service) Repin(ctx context.Context, projectID, id string, req *UpdateSandboxImageRequest, actor RepinActor) (*SandboxImage, error) {
	newRef, err := req.Validate()
	if err != nil {
		return nil, err
	}

	img, err := s.store.GetByIDForProject(ctx, projectID, id)
	if err != nil {
		return nil, fmt.Errorf("failed to get image: %w", err)
	}
	if img == nil {
		return nil, ErrNotFound
	}
	if img.Type == ImageTypeBuiltIn {
		return nil, ErrBuiltInImmutable
	}

	var oldRef string
	if img.DockerRef != nil {
		oldRef = *img.DockerRef
	}

	// A ready image already on the requested ref needs no pull. A non-ready
	// image on the same ref is retried: that is how an operator re-runs a
	// failed pull without inventing a different tag.
	if oldRef == newRef && img.Status == ImageStatusReady {
		return img, nil
	}

	if err := s.store.UpdateDockerRefAndStatus(ctx, img.ID, newRef, ImageStatusPulling, nil); err != nil {
		return nil, fmt.Errorf("failed to repin image: %w", err)
	}
	now := time.Now()
	img.DockerRef = &newRef
	img.Status = ImageStatusPulling
	img.ErrorMsg = nil
	img.UpdatedAt = now

	entry := repinAuditEntry{
		Outcome:   "success",
		UserID:    actor.UserID,
		UserEmail: actor.UserEmail,
		ImageID:   img.ID,
		ImageName: img.Name,
		ProjectID: img.ProjectID,
		OldRef:    oldRef,
		NewRef:    newRef,
	}
	s.recordRepinAudit(ctx, entry)

	go s.pullFn(img.ID, newRef, &pullRollback{OldRef: oldRef, Audit: entry})

	return img, nil
}

// Delete removes a custom workspace image by ID, scoped to the caller's
// project. Built-in images cannot be deleted. A missing or foreign-project
// image returns ErrNotFound (issue #968).
func (s *Service) Delete(ctx context.Context, projectID, id string) error {
	img, err := s.store.GetByIDForProject(ctx, projectID, id)
	if err != nil {
		return fmt.Errorf("failed to get image: %w", err)
	}
	if img == nil {
		return ErrNotFound
	}
	if img.Type == ImageTypeBuiltIn {
		return ErrBuiltInImmutable
	}
	return s.store.DeleteByIDForProject(ctx, projectID, id)
}

// SeedBuiltIns scans the Firecracker data directory for rootfs files and
// registers them as built-in images for the given project. This is called
// on server startup.
func (s *Service) SeedBuiltIns(ctx context.Context, projectID string) error {
	s.log.Info("seeding built-in workspace images",
		"project_id", projectID,
		"data_dir", s.config.FirecrackerDataDir,
	)

	seeded := 0
	for variant, filename := range builtInVariants {
		fullPath := filepath.Join(s.config.FirecrackerDataDir, filename)

		status := ImageStatusPending
		if fileExists(fullPath) {
			status = ImageStatusReady
		}

		img := &SandboxImage{
			Name:      variant,
			Type:      ImageTypeBuiltIn,
			Provider:  ProviderFirecracker,
			Status:    status,
			ProjectID: projectID,
		}

		_, err := s.store.UpsertByName(ctx, img)
		if err != nil {
			s.log.Error("failed to seed built-in image",
				"variant", variant,
				"error", err,
			)
			continue
		}

		s.log.Info("seeded built-in image",
			"variant", variant,
			"status", status,
			"path", fullPath,
		)
		seeded++
	}

	s.log.Info("built-in image seeding complete",
		"seeded", seeded,
		"total_variants", len(builtInVariants),
	)
	return nil
}

// pullDockerImage pulls an image via the Docker SDK and updates the catalog
// status. It uses the Docker daemon socket instead of shelling out to the docker
// CLI, so it works inside containers without the docker binary installed.
//
// A non-nil rollback makes this a repin: a failed pull restores the ref that was
// live before the request and records the failure, so the image is never left
// pointing at a ref that was not validated.
func (s *Service) pullDockerImage(imageID, dockerRef string, rollback *pullRollback) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ctx := context.Background()
	s.log.Info("pulling Docker image via SDK", "image_id", imageID, "docker_ref", dockerRef)

	if s.store == nil {
		return
	}

	cli, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		errMsg := fmt.Sprintf("docker client init failed: %s", err.Error())
		s.log.Error("Docker SDK client creation failed",
			"image_id", imageID,
			"docker_ref", dockerRef,
			"error", errMsg,
		)
		s.handlePullFailure(ctx, imageID, dockerRef, errMsg, rollback)
		return
	}
	defer cli.Close()

	reader, err := cli.ImagePull(ctx, dockerRef, image.PullOptions{})
	if err != nil {
		errMsg := fmt.Sprintf("docker pull failed: %s", err.Error())
		s.log.Error("Docker pull failed",
			"image_id", imageID,
			"docker_ref", dockerRef,
			"error", errMsg,
		)
		s.handlePullFailure(ctx, imageID, dockerRef, errMsg, rollback)
		return
	}
	defer reader.Close()

	// Consume pull output (required for pull to complete)
	if _, err := io.Copy(io.Discard, reader); err != nil {
		errMsg := fmt.Sprintf("docker pull stream error: %s", err.Error())
		s.log.Error("Docker pull stream read failed",
			"image_id", imageID,
			"docker_ref", dockerRef,
			"error", errMsg,
		)
		s.handlePullFailure(ctx, imageID, dockerRef, errMsg, rollback)
		return
	}

	s.log.Info("Docker pull succeeded",
		"image_id", imageID,
		"docker_ref", dockerRef,
	)
	s.handlePullSuccess(ctx, imageID, dockerRef)
}

// handlePullSuccess records a successful pull. The write is conditional on the
// row still pointing at the ref this pull was for: a repin that landed while
// the pull was in flight has already moved docker_ref, and publishing this
// pull's result would mark a ref that was never pulled as ready (issue #1940
// review). In that case the row is left on the newer ref for its own pull to
// conclude.
func (s *Service) handlePullSuccess(ctx context.Context, imageID, dockerRef string) {
	updated, err := s.store.UpdateStatusForRef(ctx, imageID, dockerRef, ImageStatusReady, nil)
	if err != nil {
		s.log.Error("failed to record successful Docker pull",
			slog.String("image_id", imageID),
			slog.String("docker_ref", dockerRef),
			slog.String("error", err.Error()),
		)
		return
	}
	if !updated {
		s.log.Warn("Docker pull finished after the image moved to another ref; completion discarded",
			slog.String("image_id", imageID),
			slog.String("pulled_ref", dockerRef),
		)
	}
}

// handlePullFailure records a failed pull. A create has no previous ref, so it
// simply becomes "error"; a repin restores the previous ref first and audits the
// rollback, leaving the row error with the old ref still readable.
//
// Both writes are conditional on the row still pointing at the ref this pull
// was for. A repin issued while the pull was in flight owns the row: rolling it
// back would resurrect a stale ref and overwrite the newer request, so the
// rollback is skipped and the audit record says so.
func (s *Service) handlePullFailure(ctx context.Context, imageID, dockerRef, errMsg string, rollback *pullRollback) {
	if rollback == nil {
		updated, err := s.store.UpdateStatusForRef(ctx, imageID, dockerRef, ImageStatusError, &errMsg)
		if err != nil {
			s.log.Error("failed to record failed Docker pull",
				slog.String("image_id", imageID),
				slog.String("docker_ref", dockerRef),
				slog.String("error", err.Error()),
			)
			return
		}
		if !updated {
			s.log.Warn("Docker pull failed after the image moved to another ref; failure discarded",
				slog.String("image_id", imageID),
				slog.String("pulled_ref", dockerRef),
			)
		}
		return
	}

	restored, err := s.store.RollbackDockerRefIfCurrent(ctx, imageID, dockerRef, rollback.OldRef, &errMsg)
	rollbackOutcome := repinRollbackApplied
	switch {
	case err != nil:
		rollbackOutcome = repinRollbackFailed
		s.log.Error("sandbox image repin rollback failed; image is still on the unvalidated ref",
			slog.String("image_id", imageID),
			slog.String("unvalidated_ref", dockerRef),
			slog.String("restore_ref", rollback.OldRef),
			slog.String("error", err.Error()),
		)
	case !restored:
		rollbackOutcome = repinRollbackSuperseded
		s.log.Warn("sandbox image repin rollback skipped: a newer repin owns the row",
			slog.String("image_id", imageID),
			slog.String("failed_ref", dockerRef),
			slog.String("stale_restore_ref", rollback.OldRef),
		)
	default:
		s.log.Warn("sandbox image repin pull failed; restored previous ref",
			slog.String("image_id", imageID),
			slog.String("failed_ref", dockerRef),
			slog.String("restored_ref", rollback.OldRef),
		)
	}

	entry := rollback.Audit
	entry.Outcome = "error"
	entry.OldRef = rollback.OldRef
	entry.NewRef = dockerRef
	entry.ErrorMessage = errMsg
	entry.RollbackOutcome = rollbackOutcome
	s.recordRepinAudit(ctx, entry)
}

// rootfsPath returns the expected path for a named variant's rootfs file.
func (s *Service) rootfsPath(name string) string {
	filename, ok := builtInVariants[name]
	if !ok {
		filename = fmt.Sprintf("rootfs-%s.ext4", name)
	}
	return filepath.Join(s.config.FirecrackerDataDir, filename)
}

// rootfsExists checks whether the rootfs file for a named variant exists.
func (s *Service) rootfsExists(name string) bool {
	return fileExists(s.rootfsPath(name))
}
