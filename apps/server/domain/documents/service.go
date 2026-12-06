package documents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// Service handles document business logic
type Service struct {
	repo *Repository
	log  *slog.Logger

	// statusCounts caches the O(project) status breakdown so a page render does
	// not repeat it within the TTL (#2262). The rows/total stay uncached.
	statusCounts *statusCountsCache

	// chunking/extractionJobs are the narrow pipeline hooks used by the
	// ingestion seam (ApplySourceItem). They are provided by the extraction
	// module and are nil when the service is constructed outside a fully-wired
	// container (e.g. the standalone test servers), in which case the seam
	// creates/versions the document but skips chunking and extraction.
	chunking       ChunkingService
	extractionJobs ExtractionJobCreator

	// notifier announces document lifecycle events to the project's other
	// members. It is nil unless the fx module (or a test) installs one, in which
	// case producers silently skip announcements.
	notifier DocumentEventNotifier

	// images persists and reaps extracted image bytes. Nil outside a fully
	// wired container; every use is nil-safe.
	images *ImageService
}

// NewService creates a new documents service
func NewService(repo *Repository, log *slog.Logger) *Service {
	return &Service{
		repo:         repo,
		log:          log.With(logger.Scope("documents.svc")),
		statusCounts: newStatusCountsCache(defaultStatusCountsTTL),
	}
}

// AttachPipeline wires the chunking and extraction services used by the ingestion
// seam. Called by the fx module provider (and by tests that need real chunking).
func (s *Service) AttachPipeline(chunking ChunkingService, extractionJobs ExtractionJobCreator) {
	s.chunking = chunking
	s.extractionJobs = extractionJobs
}

// WithImageService wires the image service used to reap extracted image bytes
// when a document is deleted. Nil is a no-op.
func (s *Service) WithImageService(images *ImageService) {
	s.images = images
}

// List retrieves documents with pagination and filtering. The page itself is
// live; the per-status breakdown is memoised for a short TTL because it costs
// O(project) while the page is O(1) (#2262).
func (s *Service) List(ctx context.Context, params ListParams) (*ListResult, error) {
	params.SkipStatusCounts = true
	res, err := s.repo.List(ctx, params)
	if err != nil {
		return nil, err
	}
	key := newStatusCountsKey(params)
	if counts, ok := s.statusCounts.get(key); ok {
		res.StatusCounts = counts
		return res, nil
	}
	counts, err := s.repo.StatusCounts(ctx, params)
	if err != nil {
		return nil, err
	}
	s.statusCounts.put(key, counts)
	res.StatusCounts = counts
	return res, nil
}

// GetByID retrieves a single document by ID
func (s *Service) GetByID(ctx context.Context, projectID, documentID string) (*Document, error) {
	doc, err := s.repo.GetByID(ctx, projectID, documentID)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, apperror.ErrNotFound.WithMessage("Document not found")
	}
	return doc, nil
}

// GetContentByID retrieves just the document content by ID (no computed columns).
// Used by workers that only need document text.
func (s *Service) GetContentByID(ctx context.Context, projectID, documentID string) (*Document, error) {
	doc, err := s.repo.GetContentByID(ctx, projectID, documentID)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, apperror.ErrNotFound.WithMessage("Document not found")
	}
	return doc, nil
}

// GetSourceTypes returns all distinct source types with document counts for a project
func (s *Service) GetSourceTypes(ctx context.Context, projectID string) ([]SourceTypeWithCount, error) {
	return s.repo.GetDistinctSourceTypes(ctx, projectID)
}

// GetSourceCounts returns the project's documents grouped by connected data
// source (empty id for direct uploads) for the documents source filter.
func (s *Service) GetSourceCounts(ctx context.Context, projectID string) ([]SourceCount, error) {
	return s.repo.GetDistinctSourceIDs(ctx, projectID)
}

// CreateParams contains parameters for creating a document
type CreateParams struct {
	ProjectID string
	// CreatedByUserID is the uploader, recorded on the created row (#2260).
	CreatedByUserID *string
	Filename        *string
	Content         *string
	StorageKey      *string
	SourceType      *string
	// SourceURL records where a document came from when it has an origin the
	// user can revisit (a shared link). Nil for uploads and synced sources.
	SourceURL     *string
	MimeType      *string
	FileSizeBytes *int64
}

// OptionalUserID is the uploader recorded on a created document (#2260): the
// caller's user id, or nil when the caller has none. Callers pass the
// authenticated user's id, and nil is the honest answer for the two cases where
// there is no person to name — a source-synced document (no single uploader) and
// an ephemeral sandbox token, which auth builds with an empty user id. An
// invented attribution would be worse than the gap the column exists to close.
// Project and account tokens do carry their owner, so those uploads are
// attributed.
//
// Returning nil rather than "" keeps the field out of the JSON response instead
// of reporting an empty name.
func OptionalUserID(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

// Create creates a new document with content deduplication
// If a document with the same content hash exists, returns the existing document
func (s *Service) Create(ctx context.Context, params CreateParams) (*Document, bool, error) {
	filename := "unnamed.txt"
	if params.Filename != nil {
		trimmed := strings.TrimSpace(*params.Filename)
		if trimmed != "" {
			filename = trimmed
		}
	}

	content := ""
	if params.Content != nil {
		content = *params.Content
	}

	contentHash := computeContentHash(content)

	existingDoc, err := s.repo.GetByContentHash(ctx, params.ProjectID, contentHash)
	if err != nil {
		return nil, false, err
	}
	if existingDoc != nil {
		s.log.Info("document deduplicated",
			slog.String("projectId", params.ProjectID),
			slog.String("existingId", existingDoc.ID),
			slog.String("contentHash", contentHash))
		return existingDoc, false, nil
	}

	now := time.Now().UTC()
	doc := &Document{
		ID:              uuid.New().String(),
		ProjectID:       params.ProjectID,
		CreatedByUserID: params.CreatedByUserID,
		Filename:        &filename,
		Content:         &content,
		ContentHash:     &contentHash,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	if params.StorageKey != nil {
		doc.StorageKey = params.StorageKey
	}
	if params.SourceType != nil {
		doc.SourceType = params.SourceType
	}
	if params.SourceURL != nil {
		doc.SourceURL = params.SourceURL
	}
	if params.MimeType != nil {
		doc.MimeType = params.MimeType
	}
	if params.FileSizeBytes != nil {
		doc.FileSizeBytes = params.FileSizeBytes
	}

	err = s.repo.Create(ctx, doc)
	if err != nil {
		if appErr, ok := err.(*apperror.Error); ok && appErr.Code == "duplicate" {
			existingDoc, getErr := s.repo.GetByContentHash(ctx, params.ProjectID, contentHash)
			if getErr == nil && existingDoc != nil {
				return existingDoc, false, nil
			}
		}
		return nil, false, err
	}

	s.log.Info("document created",
		slog.String("id", doc.ID),
		slog.String("projectId", params.ProjectID),
		slog.String("filename", filename))

	return doc, true, nil
}

// Delete deletes a document and all related entities
func (s *Service) Delete(ctx context.Context, projectID, documentID string) (*DeleteResponse, error) {
	// Validate UUID format
	if _, err := uuid.Parse(documentID); err != nil {
		return nil, apperror.ErrBadRequest.WithMessage("Invalid document ID format")
	}

	// Reap image bytes before the rows cascade away: once the rows are gone the
	// storage keys are unrecoverable. Best-effort; a failed object delete is
	// logged and does not fail the document delete.
	imageKeys := s.imageKeys(ctx, projectID, []string{documentID})

	summary, err := s.repo.DeleteWithCascade(ctx, projectID, documentID)
	if err != nil {
		return nil, err
	}

	if s.images != nil {
		s.images.DeleteObjects(ctx, imageKeys)
	}

	s.log.Info("document deleted",
		slog.String("id", documentID),
		slog.String("projectId", projectID),
		slog.Int("chunks", summary.Chunks),
		slog.Int("extractionJobs", summary.ExtractionJobs))

	return &DeleteResponse{
		Status:  "deleted",
		Summary: summary,
	}, nil
}

// BulkDelete deletes multiple documents and all related entities
func (s *Service) BulkDelete(ctx context.Context, projectID string, documentIDs []string) (*DeleteResponse, error) {
	// Validate all UUIDs
	for _, id := range documentIDs {
		if _, err := uuid.Parse(id); err != nil {
			return nil, apperror.ErrBadRequest.WithMessage("Invalid document ID format: " + id)
		}
	}

	imageKeys := s.imageKeys(ctx, projectID, documentIDs)

	summary, notFound, err := s.repo.BulkDeleteWithCascade(ctx, projectID, documentIDs)
	if err != nil {
		return nil, err
	}

	if s.images != nil {
		s.images.DeleteObjects(ctx, imageKeys)
	}

	deleted := len(documentIDs) - len(notFound)
	status := "deleted"
	if len(notFound) > 0 {
		status = "partial"
	}

	s.log.Info("documents bulk deleted",
		slog.String("projectId", projectID),
		slog.Int("requested", len(documentIDs)),
		slog.Int("deleted", deleted),
		slog.Int("notFound", len(notFound)))

	response := &DeleteResponse{
		Status:  status,
		Deleted: deleted,
		Summary: summary,
	}

	if len(notFound) > 0 {
		response.NotFound = notFound
	}

	return response, nil
}

// imageKeys returns the storage keys of a set of documents' images, for object
// reaping on delete. Nil when no image service is wired.
func (s *Service) imageKeys(ctx context.Context, projectID string, documentIDs []string) []string {
	if s.images == nil {
		return nil
	}
	keys, err := s.images.KeysForDocuments(ctx, projectID, documentIDs)
	if err != nil {
		s.log.Warn("failed to list document image keys for delete", logger.Error(err))
		return nil
	}
	return keys
}

// findExistingUploadByHash returns the document an identical upload already
// produced, if any. Only uploads that ask for dedupe reach it (the MCP
// document-upload tool: an agent retrying a call it is unsure landed), so the
// HTTP upload contract keeps creating a row per request, which is what clients
// expect after uploads stopped being deduplicated at insert time (#381).
//
// The response is explicit: IsDuplicate is true and ExistingDocumentID names
// the row the caller already has. Nothing is collapsed silently.
//
// A hit keeps the extraction decision already made for those bytes. The match is
// on content, not on request parameters, so a retry that asks for object
// extraction the first call did not request still gets the earlier (unextracted)
// document: re-deciding it would make the same bytes produce different results
// on a retry. To change the decision, delete the document and upload again (the
// MCP tool says so).
func (s *Service) findExistingUploadByHash(ctx context.Context, projectID, fileHash string) (*UploadDocumentResponse, error) {
	existing, err := s.repo.FindUploadByFileHash(ctx, projectID, fileHash)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, nil
	}
	id := existing.ID
	return &UploadDocumentResponse{
		Document:           toDocumentSummary(existing),
		IsDuplicate:        true,
		ExistingDocumentID: &id,
	}, nil
}

// createFromUpload creates a document record from a file upload. It is
// unexported on purpose: the only public way to create a document from an
// upload is documents.UploadIngestor, which also queues the parsing job. A
// caller that could reach this method directly could repeat #586 (stored but
// never parsed), so the compiler now prevents it.
// Every upload creates a new document — uploads are not deduplicated by file
// hash. Silently collapsing an identical-content upload returned the existing
// document's id, which surfaced to clients as a "stale id" (issue #381).
func (s *Service) createFromUpload(ctx context.Context, params UploadParams) (*UploadDocumentResponse, error) {
	// Apply defaults
	filename := strings.TrimSpace(params.Filename)
	if filename == "" {
		filename = "unnamed"
	}

	// Determine conversion status based on mime type and filename
	conversionStatus := determineConversionStatus(params.MimeType, params.Filename)

	// Create new document
	now := time.Now().UTC()
	doc := &Document{
		ID:               uuid.New().String(),
		ProjectID:        params.ProjectID,
		CreatedByUserID:  params.CreatedByUserID,
		Filename:         &filename,
		MimeType:         &params.MimeType,
		FileHash:         &params.FileHash,
		FileSizeBytes:    &params.FileSize,
		StorageKey:       &params.StorageKey,
		StorageURL:       &params.StorageURL,
		ConversionStatus: &conversionStatus,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	// Set source type to "upload"
	sourceType := "upload"
	doc.SourceType = &sourceType

	if len(params.Metadata) > 0 {
		doc.Metadata = params.Metadata
	}

	if err := s.repo.Create(ctx, doc); err != nil {
		return nil, err
	}

	s.log.Info("document uploaded",
		slog.String("id", doc.ID),
		slog.String("projectId", params.ProjectID),
		slog.String("filename", filename),
		slog.Int64("size", params.FileSize),
		slog.String("mimeType", params.MimeType))

	// Announce to the project's other members. The uploader is the actor and is
	// never notified about their own upload; a solo project therefore writes
	// nothing. Batch uploads suppress this and send one digest instead, so a
	// 40-file batch does not bury the inbox.
	if !params.SkipNotification {
		var actorID string
		if params.CreatedByUserID != nil {
			actorID = *params.CreatedByUserID
		}
		s.notifyDocumentEvent(ctx, params.ProjectID, uploadNotice(doc.ID, filename, actorID, s.actorName(ctx, actorID)))
	}

	return &UploadDocumentResponse{
		Document:    toDocumentSummary(doc),
		IsDuplicate: false,
	}, nil
}

// toDocumentSummary converts a Document to a DocumentSummary
func toDocumentSummary(doc *Document) *DocumentSummary {
	name := ""
	if doc.Filename != nil {
		name = *doc.Filename
	}

	status := "not_required"
	if doc.ConversionStatus != nil {
		status = *doc.ConversionStatus
	}

	return &DocumentSummary{
		ID:               doc.ID,
		Name:             name,
		MimeType:         doc.MimeType,
		FileSizeBytes:    doc.FileSizeBytes,
		ConversionStatus: status,
		ConversionError:  doc.ConversionError,
		StorageKey:       doc.StorageKey,
		CreatedAt:        doc.CreatedAt.Format(time.RFC3339),
	}
}

// determineConversionStatus determines if a file needs conversion based on mime type and filename
func determineConversionStatus(mimeType, filename string) string {
	// Audio files need Whisper transcription
	if strings.HasPrefix(mimeType, "audio/") {
		return "pending"
	}
	ext := strings.ToLower(filepath.Ext(filename))
	audioExts := map[string]bool{
		".mp3": true, ".wav": true, ".m4a": true, ".ogg": true,
		".flac": true, ".aac": true, ".mp4": true, ".webm": true,
		".weba": true, ".opus": true,
	}
	if audioExts[ext] {
		return "pending"
	}

	// Plain text and markdown don't need conversion
	if strings.HasPrefix(mimeType, "text/") {
		return "not_required"
	}

	// Common document types that need conversion
	needsConversion := []string{
		"application/pdf",
		"application/msword",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/vnd.ms-excel",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/vnd.ms-powerpoint",
		"application/vnd.openxmlformats-officedocument.presentationml.presentation",
	}

	for _, ct := range needsConversion {
		if mimeType == ct {
			return "pending"
		}
	}

	// Default to not required for unknown types
	return "not_required"
}

// computeContentHash computes SHA-256 hash of content
func computeContentHash(content string) string {
	hash := sha256.Sum256([]byte(content))
	return hex.EncodeToString(hash[:])
}

// GetContent retrieves just the content of a document
func (s *Service) GetContent(ctx context.Context, projectID, documentID string) (*string, error) {
	content, err := s.repo.GetContent(ctx, projectID, documentID)
	if err != nil {
		return nil, err
	}
	// Note: content being nil (document found but no content) is valid
	// We return a pointer to distinguish from "not found"
	return content, nil
}

// GetStorageInfo retrieves storage-related info for a document (for downloads)
func (s *Service) GetStorageInfo(ctx context.Context, projectID, documentID string) (*StorageInfo, error) {
	info, err := s.repo.GetStorageInfo(ctx, projectID, documentID)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, apperror.ErrNotFound.WithMessage("Document not found")
	}
	return info, nil
}

// GetDeletionImpact returns the impact of deleting a document
func (s *Service) GetDeletionImpact(ctx context.Context, projectID, documentID string) (*DeletionImpact, error) {
	// Validate UUID format
	if _, err := uuid.Parse(documentID); err != nil {
		return nil, apperror.ErrBadRequest.WithMessage("Invalid document ID format")
	}

	impact, err := s.repo.GetDeletionImpact(ctx, projectID, documentID)
	if err != nil {
		return nil, err
	}
	if impact == nil {
		return nil, apperror.ErrNotFound.WithMessage("Document not found")
	}
	return impact, nil
}

// GetBulkDeletionImpact returns the impact of deleting multiple documents
func (s *Service) GetBulkDeletionImpact(ctx context.Context, projectID string, documentIDs []string) (*BulkDeletionImpact, error) {
	// Validate all UUIDs
	for _, id := range documentIDs {
		if _, err := uuid.Parse(id); err != nil {
			return nil, apperror.ErrBadRequest.WithMessage("Invalid document ID format: " + id)
		}
	}

	impact, err := s.repo.GetBulkDeletionImpact(ctx, projectID, documentIDs)
	if err != nil {
		return nil, err
	}
	return impact, nil
}

// ResetConversionStatus resets a document's conversion status to pending (for retry)
func (s *Service) ResetConversionStatus(ctx context.Context, documentID string) error {
	return s.repo.UpdateConversionStatus(ctx, documentID, "pending", nil)
}

// MarkConversionFailed marks a document's conversion as failed
func (s *Service) MarkConversionFailed(ctx context.Context, documentID, errorMsg string) error {
	return s.repo.UpdateConversionStatus(ctx, documentID, "failed", &errorMsg)
}

// MarkConversionNotRequired marks a document as not requiring conversion
func (s *Service) MarkConversionNotRequired(ctx context.Context, documentID string) error {
	return s.repo.UpdateConversionStatus(ctx, documentID, "not_required", nil)
}

// MarkConversionCompleted marks a document's conversion as completed
func (s *Service) MarkConversionCompleted(ctx context.Context, documentID string) error {
	return s.repo.UpdateConversionStatus(ctx, documentID, "completed", nil)
}

// GetExtractionSummary returns the extraction summary for the most recently completed extraction job
func (s *Service) GetExtractionSummary(ctx context.Context, projectID, documentID string) (*ExtractionSummary, error) {
	summary, err := s.repo.GetExtractionSummary(ctx, projectID, documentID)
	if err != nil {
		return nil, err
	}
	if summary == nil {
		return nil, apperror.ErrNotFound.WithMessage("No completed extraction job found for this document")
	}
	return summary, nil
}

// UpdateDomainClassification persists domain classification results to a document.
// Set force=true when the caller is authoritative (finalize-discovery); false for
// background writers (classify-document MCP, extraction worker) that must not
// overwrite an already-finalized domain_name.
func (s *Service) UpdateDomainClassification(
	ctx context.Context,
	documentID string,
	domainName *string,
	confidence *float32,
	signals map[string]any,
	force bool,
) error {
	return s.repo.UpdateDomainClassification(ctx, documentID, domainName, confidence, signals, force)
}

// GetDocumentClassificationSignals returns the stored classification signals map for a document.
// Used by the MCP layer to recover suggestedPackName without a circular import.
func (s *Service) GetDocumentClassificationSignals(ctx context.Context, projectID, documentID string) (map[string]any, error) {
	doc, err := s.GetByID(ctx, projectID, documentID)
	if err != nil {
		return nil, err
	}
	return doc.ClassificationSignals, nil
}

// ---------------------------------------------------------------------------
// Provider-agnostic ingestion seam.
//
// These methods back the source-sync worker (Lane D): they upsert a document by
// (source_id, source_external_id), detect changes by parsed-text hash, and
// version/re-chunk only when the parsed text actually changed. They deliberately
// bypass the content-hash dedup in Create/GetByContentHash — a new version may
// share bytes with a prior version (or with another document) and must not
// collapse.
// ---------------------------------------------------------------------------

// ApplySourceItem upserts a source item into the document store.
//
//   - No HEAD exists → create the first version (repo.InsertDocument, not
//     Service.Create, to bypass content-hash dedup), then chunk + extract.
//   - HEAD exists with identical parsed-text hash → update the revision pointer
//     and sync time only (Skipped); reactivate if it was deleted_from_source.
//   - HEAD exists with changed text → append a new version (NewVersion), then
//     chunk + extract.
func (s *Service) ApplySourceItem(ctx context.Context, p ApplySourceItemParams) (*ApplySourceItemResult, error) {
	textHash := computeContentHash(p.Content)
	now := time.Now().UTC()

	var sourceType *string
	if strings.TrimSpace(p.SourceType) != "" {
		st := p.SourceType
		sourceType = &st
	}

	head, err := s.repo.GetHeadBySource(ctx, p.ProjectID, p.SourceID, p.ExternalID)
	if err != nil {
		return nil, err
	}

	if head == nil {
		doc := &Document{
			ID:               uuid.New().String(),
			ProjectID:        p.ProjectID,
			Filename:         &p.Filename,
			MimeType:         &p.MimeType,
			Content:          &p.Content,
			SourceType:       sourceType,
			CanonicalID:      uuid.New().String(),
			Version:          1,
			SupersedesID:     nil,
			SourceID:         &p.SourceID,
			SourceExternalID: &p.ExternalID,
			SourceRevisionID: &p.RevisionID,
			SourceTextHash:   &textHash,
			SourceSyncedAt:   &now,
			SourceStatus:     SourceStatusActive,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := s.repo.InsertDocument(ctx, doc); err != nil {
			return nil, err
		}
		s.processSourceDocument(ctx, p.ProjectID, doc.ID, p.Extract)
		// A first ingest is not announced: the member who connected the source
		// already knows, and a newly connected source would otherwise dump one
		// row per item into the inbox. Only subsequent versions announce.
		return &ApplySourceItemResult{DocumentID: doc.ID, Version: doc.Version, Created: true}, nil
	}

	if head.SourceTextHash != nil && *head.SourceTextHash == textHash {
		if err := s.repo.UpdateSourceState(ctx, head.ID, &p.RevisionID, &textHash, now); err != nil {
			return nil, err
		}
		if head.SourceStatus == SourceStatusDeletedFromSource {
			if err := s.repo.MarkSourceActive(ctx, head.ID); err != nil {
				return nil, err
			}
		}
		return &ApplySourceItemResult{DocumentID: head.ID, Version: head.Version, Skipped: true}, nil
	}

	newVersion := &Document{
		ID:               uuid.New().String(),
		ProjectID:        p.ProjectID,
		Filename:         &p.Filename,
		MimeType:         &p.MimeType,
		Content:          &p.Content,
		SourceType:       sourceType,
		CanonicalID:      head.CanonicalID,
		Version:          head.Version + 1,
		SupersedesID:     nil,
		SourceID:         &p.SourceID,
		SourceExternalID: &p.ExternalID,
		SourceRevisionID: &p.RevisionID,
		SourceTextHash:   &textHash,
		SourceSyncedAt:   &now,
		SourceStatus:     SourceStatusActive,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := s.repo.CreateVersion(ctx, newVersion); err != nil {
		return nil, err
	}
	s.processSourceDocument(ctx, p.ProjectID, newVersion.ID, p.Extract)
	// Scheduled source syncs have no actor: nothing is excluded.
	s.notifyDocumentEvent(ctx, p.ProjectID, versionSyncedNotice(newVersion.ID, p.Filename, newVersion.Version, p.SourceID))
	return &ApplySourceItemResult{DocumentID: newVersion.ID, Version: newVersion.Version, NewVersion: true}, nil
}

// MarkSourceItemDeleted marks the HEAD of a source item as removed at the
// source, retaining the row, versions, chunks, and graph attribution. A no-op
// when no HEAD exists or it is already marked deleted.
func (s *Service) MarkSourceItemDeleted(ctx context.Context, projectID, sourceID, externalID string) error {
	head, err := s.repo.GetHeadBySource(ctx, projectID, sourceID, externalID)
	if err != nil {
		return err
	}
	if head == nil || head.SourceStatus == SourceStatusDeletedFromSource {
		return nil
	}
	return s.repo.MarkSourceDeleted(ctx, head.ID, time.Now().UTC())
}

// GetVersionHistory returns every version of a document ordered by version.
// The document itself may be any version (or deleted_from_source); its canonical
// id is used to load the full chain.
func (s *Service) GetVersionHistory(ctx context.Context, projectID, documentID string) ([]DocumentVersion, error) {
	doc, err := s.repo.GetByID(ctx, projectID, documentID)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, apperror.ErrNotFound
	}

	versions, err := s.repo.ListVersionsByCanonical(ctx, projectID, doc.CanonicalID)
	if err != nil {
		return nil, err
	}

	// Batch-load per-version extraction metadata in one query.
	versionIDs := make([]string, 0, len(versions))
	for _, v := range versions {
		versionIDs = append(versionIDs, v.ID)
	}
	summaries, err := s.repo.ListVersionExtractionSummaries(ctx, projectID, versionIDs)
	if err != nil {
		return nil, err
	}

	result := make([]DocumentVersion, 0, len(versions))
	for _, v := range versions {
		dv := DocumentVersion{
			ID:               v.ID,
			CanonicalID:      v.CanonicalID,
			Version:          v.Version,
			SupersedesID:     v.SupersedesID,
			SourceStatus:     v.SourceStatus,
			SourceRevisionID: v.SourceRevisionID,
			SourceDeletedAt:  v.SourceDeletedAt,
			CreatedAt:        v.CreatedAt,
		}
		if sum, ok := summaries[v.ID]; ok {
			dv.ExtractionJobs = sum.ExtractionJobs
			dv.ObjectsCreated = sum.ObjectsCreated
			dv.LastExtractionAt = sum.LastExtractionAt
		}
		result = append(result, dv)
	}
	return result, nil
}

// processSourceDocument runs the post-write pipeline for a source document:
// mark conversion completed → recreate chunks → optionally trigger extraction.
// errors are logged but not returned — the document/version write already
// succeeded, mirroring the raw-content create path. extract is the project's
// auto_extract_source_syncs setting, resolved once by the sync worker; false
// still chunks and embeds so search works without spending extraction tokens.
func (s *Service) processSourceDocument(ctx context.Context, projectID, documentID string, extract bool) {
	if err := s.MarkConversionCompleted(ctx, documentID); err != nil {
		s.log.Warn("failed to mark conversion completed for source document",
			slog.String("document_id", documentID),
			logger.Error(err))
		return
	}

	if s.chunking == nil {
		return
	}
	if err := s.chunking.RecreateChunks(ctx, projectID, documentID); err != nil {
		s.log.Warn("failed to chunk source document",
			slog.String("document_id", documentID),
			logger.Error(err))
	}

	if !extract || s.extractionJobs == nil {
		s.log.Info("source document extraction skipped: auto-extract for source syncs is disabled",
			slog.String("document_id", documentID),
			slog.String("project_id", projectID))
		return
	}
	if err := s.extractionJobs.TriggerForDocument(ctx, projectID, documentID); err != nil {
		s.log.Warn("failed to trigger extraction for source document",
			slog.String("document_id", documentID),
			logger.Error(err))
	}
}
