package sandboximages

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/uptrace/bun"
)

// Store handles database operations for workspace images.
type Store struct {
	db bun.IDB
}

// NewStore creates a new workspace images store.
func NewStore(db bun.IDB) *Store {
	return &Store{db: db}
}

// Create inserts a new workspace image record.
func (s *Store) Create(ctx context.Context, img *SandboxImage) (*SandboxImage, error) {
	_, err := s.db.NewInsert().
		Model(img).
		Returning("*").
		Exec(ctx)
	if err != nil {
		return nil, err
	}
	return img, nil
}

// GetByIDForProject returns a workspace image by ID, scoped to a project. A
// mismatched or missing image returns (nil, nil) so a caller can never observe
// another project's image (issue #968: the resource is project-scoped and the
// admin routes must not read by bare ID).
func (s *Store) GetByIDForProject(ctx context.Context, projectID, id string) (*SandboxImage, error) {
	img := new(SandboxImage)
	err := s.db.NewSelect().
		Model(img).
		Where("id = ?", id).
		Where("project_id = ?", projectID).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return img, nil
}

// GetByName returns a workspace image by name within a project.
func (s *Store) GetByName(ctx context.Context, projectID, name string) (*SandboxImage, error) {
	img := new(SandboxImage)
	err := s.db.NewSelect().
		Model(img).
		Where("project_id = ?", projectID).
		Where("name = ?", name).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return img, nil
}

// ListByProject returns all workspace images for a project.
func (s *Store) ListByProject(ctx context.Context, projectID string) ([]*SandboxImage, error) {
	var images []*SandboxImage
	err := s.db.NewSelect().
		Model(&images).
		Where("project_id = ?", projectID).
		Order("type ASC", "name ASC"). // built_in first, then by name
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return images, nil
}

// Update saves changes to an existing workspace image.
func (s *Store) Update(ctx context.Context, img *SandboxImage) (*SandboxImage, error) {
	img.UpdatedAt = time.Now()
	_, err := s.db.NewUpdate().
		Model(img).
		WherePK().
		Returning("*").
		Exec(ctx)
	if err != nil {
		return nil, err
	}
	return img, nil
}

// UpdateStatusForRef updates just the status and error fields of an image, and
// only while the row still points at dockerRef. The predicate is what makes a
// background pull's completion safe: a repin that landed while the pull was in
// flight has already written a different docker_ref, so this update matches no
// row and the unvalidated ref is never published as ready (issue #1940 review).
//
// The bool reports whether a row was updated. false therefore means the write
// was superseded by a newer request, not that the image is gone.
func (s *Store) UpdateStatusForRef(ctx context.Context, id, dockerRef string, status ImageStatus, errMsg *string) (bool, error) {
	q := s.db.NewUpdate().
		Model((*SandboxImage)(nil)).
		Set("status = ?", status).
		Set("updated_at = ?", time.Now()).
		Where("id = ?", id).
		Where("docker_ref = ?", dockerRef)

	if errMsg != nil {
		q = q.Set("error_msg = ?", *errMsg)
	} else {
		q = q.Set("error_msg = NULL")
	}

	res, err := q.Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// UpdateDockerRefAndStatus atomically rewrites the mutable execution fields of
// an image: docker_ref, status and error_msg. Identity fields (name, type,
// provider, project_id) are never touched, so a repin cannot rename or retype
// the row (issue #1940).
func (s *Store) UpdateDockerRefAndStatus(ctx context.Context, id, dockerRef string, status ImageStatus, errMsg *string) error {
	q := s.db.NewUpdate().
		Model((*SandboxImage)(nil)).
		Set("docker_ref = ?", dockerRef).
		Set("status = ?", status).
		Set("updated_at = ?", time.Now()).
		Where("id = ?", id)

	if errMsg != nil {
		q = q.Set("error_msg = ?", *errMsg)
	} else {
		q = q.Set("error_msg = NULL")
	}

	_, err := q.Exec(ctx)
	return err
}

// RollbackDockerRefIfCurrent restores docker_ref to restoreRef and marks the row
// error, but only while the row still points at currentRef (the ref whose pull
// failed). A repin issued after currentRef took ownership of the row: rolling it
// back then would resurrect a stale ref over the newer request (issue #1940
// review), so this update matches no row and the bool reports false.
func (s *Store) RollbackDockerRefIfCurrent(ctx context.Context, id, currentRef, restoreRef string, errMsg *string) (bool, error) {
	q := s.db.NewUpdate().
		Model((*SandboxImage)(nil)).
		Set("docker_ref = ?", restoreRef).
		Set("status = ?", ImageStatusError).
		Set("updated_at = ?", time.Now()).
		Where("id = ?", id).
		Where("docker_ref = ?", currentRef)

	if errMsg != nil {
		q = q.Set("error_msg = ?", *errMsg)
	} else {
		q = q.Set("error_msg = NULL")
	}

	res, err := q.Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// DeleteByIDForProject removes a workspace image by ID, scoped to a project.
// A mismatched image is a no-op, so a caller cannot delete another project's
// image by ID (issue #968).
func (s *Store) DeleteByIDForProject(ctx context.Context, projectID, id string) error {
	_, err := s.db.NewDelete().
		Model((*SandboxImage)(nil)).
		Where("id = ?", id).
		Where("project_id = ?", projectID).
		Exec(ctx)
	return err
}

// UpsertByName inserts or updates (on conflict with project_id + name).
// Used by auto-seed to idempotently register built-in images.
func (s *Store) UpsertByName(ctx context.Context, img *SandboxImage) (*SandboxImage, error) {
	_, err := s.db.NewInsert().
		Model(img).
		On("CONFLICT (project_id, name) DO UPDATE").
		Set("type = EXCLUDED.type").
		Set("provider = EXCLUDED.provider").
		Set("status = EXCLUDED.status").
		Set("docker_ref = EXCLUDED.docker_ref").
		Set("updated_at = CURRENT_TIMESTAMP").
		Returning("*").
		Exec(ctx)
	if err != nil {
		return nil, err
	}
	return img, nil
}
