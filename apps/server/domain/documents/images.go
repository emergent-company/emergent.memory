package documents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/internal/storage"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// DocumentImage is one image extracted from an ingested document. The bytes
// live in object storage under StorageKey; this row is provenance and metadata.
type DocumentImage struct {
	bun.BaseModel `bun:"table:kb.document_images,alias:di"`

	ID             string         `bun:"id,pk,type:uuid,default:gen_random_uuid()" json:"id"`
	OrganizationID *string        `bun:"organization_id,type:uuid" json:"organizationId,omitempty"`
	ProjectID      string         `bun:"project_id,notnull,type:uuid" json:"projectId"`
	DocumentID     string         `bun:"document_id,notnull,type:uuid" json:"documentId"`
	PageNumber     *int           `bun:"page_number" json:"pageNumber,omitempty"`
	Kind           string         `bun:"kind,notnull,default:'figure'" json:"kind"`
	MimeType       string         `bun:"mime_type,notnull" json:"mimeType"`
	StorageKey     string         `bun:"storage_key,notnull" json:"-"`
	ByteSize       int64          `bun:"byte_size,notnull" json:"byteSize"`
	Width          *int           `bun:"width" json:"width,omitempty"`
	Height         *int           `bun:"height" json:"height,omitempty"`
	SHA256         string         `bun:"sha256,notnull" json:"sha256"`
	BBox           map[string]any `bun:"bbox,type:jsonb" json:"bbox,omitempty"`
	Metadata       map[string]any `bun:"metadata,type:jsonb,notnull,default:'{}'" json:"metadata,omitempty"`
	CreatedAt      time.Time      `bun:"created_at,notnull,default:current_timestamp" json:"createdAt"`
}

// Image kinds.
const (
	ImageKindFigure     = "figure"
	ImageKindPageRender = "page_render"
	ImageKindUpload     = "upload"
)

const (
	// maxImageBytes caps a single persisted image. Scanned page renders can be
	// large; refusing an oversized one keeps a single figure from dominating
	// the object store. The original document remains available regardless.
	maxImageBytes = 10 << 20 // 10 MB

	// maxImagesPerDocument bounds one parse. A pathological PDF can report
	// thousands of images; beyond a few hundred there is no retrieval value and
	// only storage cost.
	maxImagesPerDocument = 200

	// imageSignedURLTTL is deliberately short: the bytes are project-scoped and
	// a URL that leaks must not stay usable for long.
	imageSignedURLTTL = time.Hour
)

// ImageInput is one image handed to the persist path. Data is the decoded
// bytes, never base64; Page is 1-based and may be 0 when the extractor did not
// report one. Kind defaults to ImageKindFigure.
type ImageInput struct {
	Page     int
	MIMEType string
	Data     []byte
	Kind     string
}

// ImageStorage is the subset of the object-store service used here. Defined as
// an interface so the persist path can be unit-tested with a fake.
type ImageStorage interface {
	Enabled() bool
	Upload(ctx context.Context, key string, data io.Reader, size int64, opts storage.UploadOptions) (*storage.UploadResult, error)
	GetSignedDownloadURL(ctx context.Context, key string, opts storage.GetSignedDownloadURLOptions) (string, error)
	Delete(ctx context.Context, key string) error
}

// ImageRepository owns kb.document_images reads and writes.
type ImageRepository struct {
	db  bun.IDB
	log *slog.Logger
}

// NewImageRepository creates a new image repository.
func NewImageRepository(db bun.IDB, log *slog.Logger) *ImageRepository {
	return &ImageRepository{db: db, log: log.With(logger.Scope("documents.images.repo"))}
}

// ExistsByHash reports whether the document already has an image with this
// content hash, so a retried parse does not upload the same bytes twice.
func (r *ImageRepository) ExistsByHash(ctx context.Context, documentID, sha string) (bool, error) {
	return r.db.NewSelect().
		TableExpr("kb.document_images").
		Where("document_id = ?", documentID).
		Where("sha256 = ?", sha).
		Exists(ctx)
}

// DocumentBelongsToProject reports whether the document exists in the project.
// Every image read filters on both, so the persist path refuses a mismatched
// (document, project) pair rather than writing a row no read could safely use.
func (r *ImageRepository) DocumentBelongsToProject(ctx context.Context, projectID, documentID string) (bool, error) {
	return r.db.NewSelect().
		TableExpr("kb.documents").
		Where("id = ?", documentID).
		Where("project_id = ?", projectID).
		Exists(ctx)
}

// Insert writes a row and reports whether it was inserted (false on a
// unique-key conflict, which is dedupe, not an error).
func (r *ImageRepository) Insert(ctx context.Context, img *DocumentImage) (bool, error) {
	res, err := r.db.NewInsert().Model(img).
		On("CONFLICT (document_id, sha256) DO NOTHING").
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("insert document image: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert document image rows affected: %w", err)
	}
	return n > 0, nil
}

// ListByDocument returns a document's images ordered by page then creation.
func (r *ImageRepository) ListByDocument(ctx context.Context, projectID, documentID string) ([]DocumentImage, error) {
	images := make([]DocumentImage, 0)
	err := r.db.NewSelect().Model(&images).
		Where("project_id = ?", projectID).
		Where("document_id = ?", documentID).
		OrderExpr("page_number NULLS LAST").
		OrderExpr("created_at").
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("list document images: %w", err)
	}
	return images, nil
}

// GetByID returns one image scoped to its project and document.
func (r *ImageRepository) GetByID(ctx context.Context, projectID, documentID, imageID string) (*DocumentImage, error) {
	img := new(DocumentImage)
	err := r.db.NewSelect().Model(img).
		Where("id = ?", imageID).
		Where("project_id = ?", projectID).
		Where("document_id = ?", documentID).
		Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperror.NewNotFound("image", imageID)
	}
	if err != nil {
		return nil, fmt.Errorf("get document image: %w", err)
	}
	return img, nil
}

// ImageService persists extracted images and serves their signed URLs.
type ImageService struct {
	repo    *ImageRepository
	storage ImageStorage
	log     *slog.Logger
}

// NewImageService creates a new image service.
func NewImageService(repo *ImageRepository, storageSvc ImageStorage, log *slog.Logger) *ImageService {
	return &ImageService{repo: repo, storage: storageSvc, log: log.With(logger.Scope("documents.images"))}
}

// PersistExtracted stores the images a parser extracted for one document and
// returns how many of that document's images are available afterwards — newly
// stored or already present. The count is what the caller uses to decide
// whether an image-only document has content, so a retried parse, where every
// hash already exists, must still report them. It is best-effort: one bad image
// is skipped, not fatal, and the text pipeline is never failed by image storage.
func (s *ImageService) PersistExtracted(ctx context.Context, orgID, projectID, documentID string, inputs []ImageInput) (int, error) {
	if s == nil || s.repo == nil || s.storage == nil {
		return 0, nil
	}
	if !s.storage.Enabled() {
		return 0, fmt.Errorf("storage service is not enabled")
	}

	owned, err := s.repo.DocumentBelongsToProject(ctx, projectID, documentID)
	if err != nil {
		return 0, err
	}
	if !owned {
		return 0, fmt.Errorf("document %s does not belong to project %s", documentID, projectID)
	}

	var orgPtr *string
	if orgID != "" {
		orgPtr = &orgID
	}

	present := 0
	seen := make(map[string]bool, len(inputs))
	var errs []error
	for i, in := range inputs {
		if i >= maxImagesPerDocument {
			s.log.Warn("image limit reached for document",
				slog.String("document_id", documentID),
				slog.Int("limit", maxImagesPerDocument))
			break
		}
		if len(in.Data) == 0 {
			continue
		}
		if len(in.Data) > maxImageBytes {
			s.log.Warn("skipping oversized extracted image",
				slog.String("document_id", documentID),
				slog.Int("bytes", len(in.Data)),
				slog.Int("limit", maxImageBytes))
			continue
		}

		mimeType := strings.TrimSpace(in.MIMEType)
		if mimeType == "" {
			mimeType = http.DetectContentType(in.Data)
		}
		sum := sha256.Sum256(in.Data)
		sha := hex.EncodeToString(sum[:])
		if seen[sha] {
			// The same bytes appear twice in one parse; count the image once.
			continue
		}
		seen[sha] = true

		exists, err := s.repo.ExistsByHash(ctx, documentID, sha)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if exists {
			present++
			continue
		}

		key := storage.GenerateDocumentImageKey(projectID, orgID, documentID, sha, extensionForMIME(mimeType))
		if _, err := s.storage.Upload(ctx, key, bytes.NewReader(in.Data), int64(len(in.Data)), storage.UploadOptions{ContentType: mimeType}); err != nil {
			errs = append(errs, fmt.Errorf("upload image %s: %w", sha, err))
			continue
		}

		var page *int
		if in.Page > 0 {
			p := in.Page
			page = &p
		}
		kind := in.Kind
		switch kind {
		case ImageKindFigure, ImageKindPageRender, ImageKindUpload:
		default:
			kind = ImageKindFigure
		}
		img := &DocumentImage{
			ID:             uuid.NewString(),
			OrganizationID: orgPtr,
			ProjectID:      projectID,
			DocumentID:     documentID,
			PageNumber:     page,
			Kind:           kind,
			MimeType:       mimeType,
			StorageKey:     key,
			ByteSize:       int64(len(in.Data)),
			SHA256:         sha,
			Metadata:       map[string]any{},
		}
		inserted, err := s.repo.Insert(ctx, img)
		if err != nil {
			// If a concurrent parse inserted the same hash between our check and
			// our insert, the object is now referenced by that row: keep it and
			// count the image rather than deleting a live object.
			if again, checkErr := s.repo.ExistsByHash(ctx, documentID, sha); checkErr == nil && again {
				present++
				continue
			}
			// Otherwise the row could not be recorded; drop the object rather
			// than leave an orphan the database will never reference.
			_ = s.storage.Delete(ctx, key)
			errs = append(errs, err)
			continue
		}
		if !inserted {
			// Lost a race with a concurrent parse; the object key is stable, so
			// the existing row points at the same bytes. Do not delete it.
			present++
			continue
		}
		present++
	}

	if len(errs) > 0 {
		return present, errors.Join(errs...)
	}
	return present, nil
}

// ListByDocument returns a document's images.
func (s *ImageService) ListByDocument(ctx context.Context, projectID, documentID string) ([]DocumentImage, error) {
	return s.repo.ListByDocument(ctx, projectID, documentID)
}

// SignedURL returns a short-lived download URL for one image.
func (s *ImageService) SignedURL(ctx context.Context, projectID, documentID, imageID string) (string, error) {
	img, err := s.repo.GetByID(ctx, projectID, documentID, imageID)
	if err != nil {
		return "", err
	}
	if s.storage == nil || !s.storage.Enabled() {
		return "", apperror.NewServiceUnavailable("Storage service is not configured", nil)
	}
	url, err := s.storage.GetSignedDownloadURL(ctx, img.StorageKey, storage.GetSignedDownloadURLOptions{ExpiresIn: imageSignedURLTTL})
	if err != nil {
		return "", apperror.NewInternal("failed to generate image URL", err)
	}
	return url, nil
}

// DeleteObjects removes image bytes from the object store. Rows are removed by
// the document cascade; this only reaps the bytes. Best-effort and logged.
func (s *ImageService) DeleteObjects(ctx context.Context, keys []string) {
	if s == nil || s.storage == nil {
		return
	}
	for _, key := range keys {
		if err := s.storage.Delete(ctx, key); err != nil {
			s.log.Warn("failed to delete document image object",
				slog.String("key", key), logger.Error(err))
		}
	}
}

// extensionForMIME maps the common image types to a storage suffix. The suffix
// is cosmetic (Content-Type is stored on the object); a stable one keeps keys
// readable and lets a browser preview by extension.
func extensionForMIME(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/tiff":
		return ".tiff"
	case "image/bmp":
		return ".bmp"
	case "image/svg+xml":
		return ".svg"
	}
	if exts, err := mime.ExtensionsByType(mimeType); err == nil && len(exts) > 0 {
		return exts[0]
	}
	return ".bin"
}
