package extraction

import (
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/emergent-company/emergent.memory/domain/chunking"
	"github.com/emergent-company/emergent.memory/domain/documents"
	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/projects"
	"github.com/emergent-company/emergent.memory/internal/storage"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/emergent-company/emergent.memory/pkg/syshealth"
	"github.com/emergent-company/emergent.memory/pkg/tracing"
	"github.com/emergent-company/emergent.memory/pkg/whisper"
	"github.com/emergent-company/emergent.memory/pkg/xberg"
)

// DocumentParsingWorker processes document parsing jobs.
// It polls for pending jobs, downloads documents from storage,
// routes them to the appropriate extraction service (Whisper for audio,
// Xberg for binary documents), and stores the results.
type DocumentParsingWorker struct {
	log             *slog.Logger
	jobsService     *DocumentParsingJobsService
	documentsRepo   *documents.Repository
	projectsRepo    *projects.Repository
	chunkingService *chunking.Service
	xbergClient     *xberg.Client
	whisperClient   *whisper.Client
	// asr is the opt-in vendor speech-to-text adapter. When nil (the default)
	// the audio branch uses the in-house Whisper client unchanged.
	asr            *vendorASR
	storageService *storage.Service
	scaler         *syshealth.ConcurrencyScaler
	// extractionJobsSvc is optional; when set, triggers object extraction
	// automatically after content is written (honoring the auto_extract flag
	// stored in the parsing job's metadata). This avoids the race condition
	// that occurs when the extraction job is enqueued at upload time, before
	// the parsing worker has finished writing document content.
	extractionJobsSvc *ObjectExtractionJobsService

	// notificationsSvc is optional; when set, a job that reaches dead letter
	// announces itself to the project's members (#document lifecycle). Nil in
	// tests and CLI-built workers, where notifications are simply skipped.
	notificationsSvc projectNotifier

	// imageService is optional; when set, images the parser extracted are
	// persisted to object storage alongside the text. Nil disables image
	// persistence without affecting the text pipeline.
	imageService *documents.ImageService

	// Polling configuration
	interval    time.Duration
	batchSize   int
	concurrency int

	// Shutdown control
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

// DocumentParsingWorkerConfig contains configuration for the worker
type DocumentParsingWorkerConfig struct {
	Interval    time.Duration
	BatchSize   int
	Concurrency int
}

// NewDocumentParsingWorker creates a new document parsing worker
func NewDocumentParsingWorker(
	jobsService *DocumentParsingJobsService,
	documentsRepo *documents.Repository,
	projectsRepo *projects.Repository,
	chunkingService *chunking.Service,
	xbergClient *xberg.Client,
	whisperClient *whisper.Client,
	vendorASRTranscriber *vendorASR,
	storageService *storage.Service,
	cfg *DocumentParsingWorkerConfig,
	log *slog.Logger,
	scaler *syshealth.ConcurrencyScaler,
	extractionJobsSvc *ObjectExtractionJobsService,
) *DocumentParsingWorker {
	interval := 5 * time.Second
	batchSize := 5
	concurrency := 5
	if cfg != nil {
		if cfg.Interval > 0 {
			interval = cfg.Interval
		}
		if cfg.BatchSize > 0 {
			batchSize = cfg.BatchSize
		}
		if cfg.Concurrency > 0 {
			concurrency = cfg.Concurrency
		}
	}

	return &DocumentParsingWorker{
		log:               log.With(logger.Scope("document.parsing.worker")),
		jobsService:       jobsService,
		documentsRepo:     documentsRepo,
		projectsRepo:      projectsRepo,
		chunkingService:   chunkingService,
		xbergClient:       xbergClient,
		whisperClient:     whisperClient,
		asr:               vendorASRTranscriber,
		storageService:    storageService,
		interval:          interval,
		batchSize:         batchSize,
		concurrency:       concurrency,
		scaler:            scaler,
		extractionJobsSvc: extractionJobsSvc,
		stopCh:            make(chan struct{}),
		doneCh:            make(chan struct{}),
	}
}

// WithNotifications installs the notification service used to announce a
// dead-lettered parsing job. A nil service disables the announcement.
func (w *DocumentParsingWorker) WithNotifications(svc *notifications.Service) *DocumentParsingWorker {
	// Assign only a real service: storing a typed nil in the interface field
	// would make the `== nil` guard pass and then panic on use.
	if svc == nil {
		w.notificationsSvc = nil
		return w
	}
	w.notificationsSvc = svc
	return w
}

// WithImageService installs the service that persists images extracted by a
// parser. A nil service disables image persistence.
func (w *DocumentParsingWorker) WithImageService(svc *documents.ImageService) *DocumentParsingWorker {
	w.imageService = svc
	return w
}

// Start begins the worker polling loop
func (w *DocumentParsingWorker) Start() {
	w.log.Info("starting document parsing worker",
		slog.Duration("interval", w.interval),
		slog.Int("batch_size", w.batchSize),
	)

	// Recover any stale jobs on startup
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	recovered, err := w.jobsService.RecoverStaleJobs(ctx, 0)
	cancel()
	if err != nil {
		w.log.Error("failed to recover stale jobs", logger.Error(err))
	} else if recovered > 0 {
		w.log.Info("recovered stale document parsing jobs", slog.Int("count", recovered))
	}

	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	defer close(w.doneCh)

	for {
		select {
		case <-w.stopCh:
			w.log.Info("document parsing worker stopped")
			return
		case <-ticker.C:
			w.poll()
		}
	}
}

// Stop gracefully stops the worker
func (w *DocumentParsingWorker) Stop() {
	w.stopOnce.Do(func() {
		w.log.Info("stopping document parsing worker...")
		close(w.stopCh)

		// Wait for completion with timeout
		select {
		case <-w.doneCh:
			w.log.Info("document parsing worker stopped gracefully")
		case <-time.After(30 * time.Second):
			w.log.Warn("document parsing worker stop timed out")
		}
	})
}

// poll dequeues and processes a batch of jobs
func (w *DocumentParsingWorker) poll() {
	// Determine batch size, concurrency, and poll timeout based on whether large files are pending.
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 10*time.Second)
	hasLarge, err := w.jobsService.HasLargePendingJob(checkCtx, w.whisperClient.LargeFileThresholdBytes())
	checkCancel()
	if err != nil {
		w.log.Warn("failed to check for large pending jobs, using normal batch mode", logger.Error(err))
	}

	effectiveBatchSize := w.batchSize
	effectiveConcurrency := w.concurrency
	pollTimeout := 2 * time.Hour

	if hasLarge {
		effectiveBatchSize = 1
		effectiveConcurrency = 1
		// Timeout = worst-case transcription time + 30 min headroom
		pollTimeout = w.whisperClient.TimeoutForSize(w.whisperClient.MaxFileSizeBytes()) + 30*time.Minute
		w.log.Debug("large file pending: switching to single-job mode",
			slog.Duration("poll_timeout", pollTimeout))
	}

	ctx, cancel := context.WithTimeout(context.Background(), pollTimeout)
	defer cancel()

	jobs, err := w.jobsService.Dequeue(ctx, effectiveBatchSize)
	if err != nil {
		w.log.Error("failed to dequeue jobs", logger.Error(err))
		return
	}

	if len(jobs) == 0 {
		return
	}

	w.log.Debug("processing document parsing jobs", slog.Int("count", len(jobs)))

	concurrency := effectiveConcurrency
	if w.scaler != nil {
		concurrency = w.scaler.GetConcurrency(effectiveConcurrency)
	}
	if concurrency <= 0 {
		concurrency = 1
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup

	for _, job := range jobs {
		sem <- struct{}{}
		wg.Add(1)
		go func(j *DocumentParsingJob) {
			defer wg.Done()
			defer func() { <-sem }()
			select {
			case <-w.stopCh:
				return
			default:
				w.processJob(ctx, j)
			}
		}(job)
	}
	wg.Wait()
}

// processJob handles a single document parsing job
func (w *DocumentParsingWorker) processJob(ctx context.Context, job *DocumentParsingJob) {
	docID := ptrToString(job.DocumentID)
	ctx, span := tracing.Start(ctx, "extraction.document_parsing",
		attribute.String("memory.job.id", job.ID),
		attribute.String("memory.project.id", job.ProjectID),
		attribute.String("memory.document.id", docID),
		attribute.String("memory.document.content_type", ptrToString(job.MimeType)),
	)
	defer span.End()

	startTime := time.Now()
	jobLog := w.log.With(
		slog.String("job_id", job.ID),
		slog.String("source_type", job.SourceType),
		slog.String("filename", ptrToString(job.SourceFilename)),
	)

	jobLog.Info("processing document parsing job")

	// Determine how to process the document
	mimeType := ptrToString(job.MimeType)
	filename := ptrToString(job.SourceFilename)
	storageKey := ptrToString(job.StorageKey)

	// Check if storage key is available
	if storageKey == "" {
		err := fmt.Errorf("no storage key for document parsing job")
		jobLog.Error("job missing storage key", logger.Error(err))
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		w.markFailed(ctx, job, err)
		return
	}

	// Check processing path
	isEmail := xberg.IsEmailFile(mimeType, filename)
	isAudio := !isEmail && xberg.IsAudioFile(mimeType, filename)
	useXberg := !isEmail && !isAudio && xberg.ShouldUseXberg(mimeType, filename)

	var parsedContent string
	var extractionMethod string
	var err error
	var extractedImages []documents.ImageInput
	// sourceDims holds the pixel dimensions when the upload is itself a raster
	// image this server can measure; zero otherwise. It is used only to make an
	// empty-parse failure say what the file actually is.
	var sourceDims image.Point

	var fileSizeBytes int64
	if job.FileSizeBytes != nil {
		fileSizeBytes = *job.FileSizeBytes
	}

	if isEmail {
		// Email files - use native email parser (not yet implemented in Go)
		// For now, mark as failed with clear message
		err = fmt.Errorf("email parsing not yet implemented in Go server")
		jobLog.Warn("email parsing not implemented", slog.String("mime_type", mimeType))
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		w.markFailed(ctx, job, err)
		return
	} else if isAudio {
		// Audio files - use Whisper for transcription.
		// Look up per-project initial_prompt from auto_extract_config.
		var initialPrompt string
		if w.projectsRepo != nil {
			project, pErr := w.projectsRepo.GetByID(ctx, job.ProjectID, false)
			if pErr != nil {
				jobLog.Warn("failed to fetch project for whisper prompt", logger.Error(pErr))
			} else if project != nil {
				if v, ok := project.AutoExtractConfig["whisper_initial_prompt"]; ok {
					if s, ok := v.(string); ok {
						initialPrompt = s
					}
				}
			}
		}
		if w.asr != nil {
			// Vendor speech-to-text (opt-in via ASR_PROVIDER); the in-house
			// Whisper path below remains the default.
			parsedContent, err = w.extractWithVendorASR(ctx, storageKey, filename, mimeType, initialPrompt)
			extractionMethod = "asr:" + w.asr.provider
		} else {
			parsedContent, err = w.extractWithWhisper(ctx, storageKey, filename, mimeType, initialPrompt, fileSizeBytes)
			extractionMethod = "whisper"
		}
	} else if useXberg {
		// Binary document - use Xberg for extraction. The parser also returns
		// the page images it found; they are persisted below, best-effort.
		parsedContent, extractedImages, sourceDims, err = w.extractWithXberg(ctx, storageKey, filename, mimeType)
		extractionMethod = "xberg"
	} else {
		// Plain text - read directly from storage
		parsedContent, err = w.extractPlainText(ctx, storageKey)
		extractionMethod = "plain_text"
	}

	if err != nil {
		jobLog.Error("document extraction failed",
			slog.String("method", extractionMethod),
			logger.Error(err),
		)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		w.markFailed(ctx, job, err)
		return
	}

	// Persist the images the parser extracted before deciding whether the job is
	// complete. Image storage is best-effort: a storage outage logs and skips,
	// it never fails a parse that produced text. The service returns how many of
	// the document's images are available afterwards, so a retried parse that
	// finds every hash already stored still reports them present.
	presentImages := 0
	if len(extractedImages) > 0 && w.imageService != nil && job.DocumentID != nil {
		orgID := ""
		if job.OrganizationID != nil {
			orgID = *job.OrganizationID
		}
		n, imgErr := w.imageService.PersistExtracted(ctx, orgID, job.ProjectID, *job.DocumentID, extractedImages)
		presentImages = n
		if imgErr != nil {
			jobLog.Warn("failed to persist some extracted images",
				slog.Int("available", n),
				logger.Error(imgErr))
		}
	}

	// The document is visual content in its own right (a photo/scan upload), not
	// a text document that merely happens to carry a decorative figure. Only
	// that case may complete without text: a DOCX whose only image is a logo is
	// still an empty parse (#243). Page rasters, when requested later, join this
	// predicate.
	visualSource := xberg.IsImageFile(mimeType, filename)

	// An empty parse is not transient: retrying a parser cannot turn a file
	// with no text into one with text. An image-only document is the exception:
	// when it is itself an image and the bytes were persisted, it completes
	// Ready with zero chunks rather than failing permanently (#2002, #243).
	hasText := strings.TrimSpace(parsedContent) != ""
	if emptyParseIsFatal(parsedContent, presentImages, visualSource) {
		err = emptyParseMessage(filename, mimeType, fileSizeBytes, sourceDims)
		jobLog.Error("document extraction returned empty content",
			slog.String("method", extractionMethod),
			slog.Int("images", presentImages),
		)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		w.markFailedPermanent(ctx, job, err)
		return
	}
	if !hasText {
		jobLog.Info("document has no text but its image was persisted; completing without chunks",
			slog.Int("images", presentImages))
	}

	// Mark job as completed
	result := MarkCompletedResult{
		ParsedContent: parsedContent,
		DocumentID:    job.DocumentID,
		Metadata: map[string]interface{}{
			"extractionMethod": extractionMethod,
			"processingTimeMs": time.Since(startTime).Milliseconds(),
			"imageCount":       presentImages,
		},
	}

	if err := w.jobsService.MarkCompleted(ctx, job.ID, result); err != nil {
		jobLog.Error("failed to mark job completed", logger.Error(err))
		return
	}

	if job.DocumentID != nil {
		if err := w.documentsRepo.UpdateContentAndStatus(ctx, *job.DocumentID, parsedContent, "completed"); err != nil {
			jobLog.Error("failed to update document content", logger.Error(err))
		}

		// If the parsing job was created with auto_extract=true in its metadata,
		// trigger object extraction now that content is guaranteed to be stored.
		// This avoids the race condition where extraction starts before content is written.
		// An image-only document has no text to extract graph objects from, so the
		// trigger and chunking are skipped.
		if !hasText {
			// The previous version may have had chunks. RecreateChunks refuses
			// empty content before deleting anything, so drop them explicitly:
			// they describe text this version no longer has.
			if w.chunkingService != nil {
				if n, chunkErr := w.chunkingService.DeleteForDocument(ctx, job.ProjectID, *job.DocumentID); chunkErr != nil {
					jobLog.Error("failed to delete stale chunks for image-only document", logger.Error(chunkErr))
				} else if n > 0 {
					jobLog.Info("deleted stale chunks for image-only document", slog.Int("chunks", n))
				}
			}
			span.SetStatus(codes.Ok, "")
			jobLog.Info("document parsing completed",
				slog.String("method", extractionMethod),
				slog.Int("images", presentImages),
				slog.Duration("duration", time.Since(startTime)),
			)
			return
		}
		if w.extractionJobsSvc != nil {
			if autoExtract, _ := job.Metadata["auto_extract"].(bool); autoExtract {
				if err := w.extractionJobsSvc.TriggerForDocument(ctx, job.ProjectID, *job.DocumentID); err != nil {
					jobLog.Error("failed to trigger extraction after parsing", logger.Error(err))
				} else {
					jobLog.Info("triggered object extraction after parsing")
				}
			}
		}

		chunkResult, err := w.chunkingService.RecreateChunks(ctx, job.ProjectID, *job.DocumentID, false)
		if err != nil {
			jobLog.Error("failed to create chunks", logger.Error(err))
		} else {
			jobLog.Info("created chunks",
				slog.Int("chunks", chunkResult.Summary.NewChunks),
				slog.String("strategy", chunkResult.Summary.Strategy))
		}
	}

	span.SetStatus(codes.Ok, "")
	jobLog.Info("document parsing completed",
		slog.String("method", extractionMethod),
		slog.Int("content_length", len(parsedContent)),
		slog.Duration("duration", time.Since(startTime)),
	)
}

// extractWithXberg downloads a file and sends it to Xberg for extraction. It
// returns the composed text, the images the parser extracted (decoded from
// base64), which the caller persists best-effort, and the source raster's pixel
// dimensions when the upload is itself a measurable image.
func (w *DocumentParsingWorker) extractWithXberg(ctx context.Context, storageKey, filename, mimeType string) (string, []documents.ImageInput, image.Point, error) {
	content, err := w.downloadFile(ctx, storageKey)
	if err != nil {
		return "", nil, image.Point{}, fmt.Errorf("download file: %w", err)
	}

	// Enable OCR with auto-detection: Xberg will analyze text quality
	// and automatically fallback to OCR if any page has poor/no text.
	// This is optimal for mixed PDFs (some pages scanned, some digital).
	opts := &xberg.ExtractOptions{
		OCRBackend:  "tesseract",
		OCRLanguage: "eng",
		ForceOCR:    false, // Let Xberg auto-detect when OCR is needed
		// Image extraction is off by default in Xberg; without this flag the
		// response carries no images at all, and the request config below asks
		// for base64 so the bytes survive JSON.
		ExtractImages: true,
		// Classification gives each image a closed-vocabulary kind and groups
		// tiles that form one figure. It is a local heuristic pass (no provider
		// call) and is the only source of image facets for search.
		ClassifyImages: true,
	}
	result, err := w.xbergClient.ExtractText(ctx, content, filename, mimeType, opts)
	if err != nil {
		return "", nil, image.Point{}, fmt.Errorf("xberg extraction: %w", err)
	}

	// Merge the plain content with the structured table renders. Xberg returns
	// tables twice: once flattened into Content (cell text, column separators
	// lost) and once as Tables[].Markdown (proper pipe rows). Concatenating
	// both duplicates every row, so the same row appears once run together and
	// once as a pipe row (issue #241).
	composed := composeXbergContent(result.Content, result.Tables)

	images := decodeExtractedImages(result.Images, w.log)
	dims := image.Point{}
	if xberg.IsImageFile(mimeType, filename) {
		// The upload is itself a raster image: persist the original bytes, and
		// drop the parser-derived images, which are renders of that same source.
		// IsImageFile is raster-only, so an SVG upload never reaches here: its
		// bytes are active content and the persist choke point refuses them too.
		images = []documents.ImageInput{{
			Page:     1,
			MIMEType: mimeType,
			Data:     content,
			Kind:     documents.ImageKindUpload,
		}}
		if width, height, ok := documents.MeasureImage(content); ok {
			dims = image.Pt(width, height)
		}
	}
	return composed, images, dims, nil
}

// emptyParseIsFatal decides whether a parse that produced no text fails the
// document permanently. A parse is not fatal when the document is itself visual
// content (an image upload) and its bytes were persisted: it has content, just
// not text (#2002). A text document carrying only a decorative image still
// fails, so a logo-only DOCX keeps the #243 behaviour.
func emptyParseIsFatal(content string, presentImages int, visualSource bool) bool {
	return strings.TrimSpace(content) == "" && (!visualSource || presentImages == 0)
}

// parseFailure is the reason a parse produced nothing. It is stored as the
// document's conversion_error and rendered to the reader, so Error() is a full
// sentence with its closing punctuation — the opposite of the convention
// staticcheck ST1005 enforces for error strings, because an error a person
// reads is the point here and trimming the stop would only reach the UI.
type parseFailure string

func (e parseFailure) Error() string { return string(e) }

// emptyParseMessage explains why a parse produced nothing, in the terms the
// uploader used: the file they named, what it is, and what would work instead.
// The old text ("document has no extractable text content") was the same for a
// 1×1 placeholder and a 200-page scan, so the reader could not tell whether
// their file was wrong or the service was (#2083).
func emptyParseMessage(filename, mimeType string, size int64, dims image.Point) error {
	name := strings.TrimSpace(filename)
	if name == "" {
		name = "the upload"
	}
	if xberg.IsAudioFile(mimeType, filename) {
		return parseFailure(fmt.Sprintf("%s (%s%s) has no speech that could be transcribed. Check that the recording contains audible speech and try again.", name, mimeType, sizeSuffix(size)))
	}
	if xberg.IsImageFile(mimeType, filename) {
		format := documents.ImageFormatLabel(mimeType)
		if format == "image" && strings.TrimSpace(mimeType) != "" {
			// A format with no friendly name (JPEG 2000, Netpbm) is still named
			// by its media type rather than dropped from the message.
			format = mimeType
		}
		if dims.X > 0 && dims.Y > 0 {
			return parseFailure(fmt.Sprintf("%s is a %d×%d px %s image with no readable text. If it is a photo or screenshot, share a larger, sharper copy — text must be legible at full size.", name, dims.X, dims.Y, format))
		}
		return parseFailure(fmt.Sprintf("%s (%s%s) is an image with no readable text. If it is a photo or screenshot, share a larger, sharper copy — text must be legible at full size.", name, format, sizeSuffix(size)))
	}
	return parseFailure(fmt.Sprintf("%s (%s%s) contains no extractable text. If it is a scan or a photo, upload a sharper or higher-quality copy.", name, mimeType, sizeSuffix(size)))
}

// sizeSuffix renders a file size for a message, or "" when unknown.
func sizeSuffix(size int64) string {
	if size <= 0 {
		return ""
	}
	units := []string{"B", "KB", "MB", "GB"}
	value := float64(size)
	i := 0
	for value >= 1024 && i < len(units)-1 {
		value /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf(", %d %s", size, units[i])
	}
	return fmt.Sprintf(", %.1f %s", value, units[i])
}

// maxImagesPerParse bounds how many base64 payloads are decoded for one parse.
// Xberg's per-page cap does not bound the total, and a catalogue PDF can carry
// thousands of raster fragments; decoding all of them buys nothing because the
// persist path stores at most 200.
const maxImagesPerParse = 200

// decodeExtractedImages converts Xberg's base64 image payloads into the bytes
// the persist path stores. A payload that does not decode is skipped and logged,
// never fatal: one malformed figure must not lose the document's text.
func decodeExtractedImages(images []xberg.ExtractedImage, log *slog.Logger) []documents.ImageInput {
	if len(images) == 0 {
		return nil
	}
	out := make([]documents.ImageInput, 0, len(images))
	for i, img := range images {
		if len(out) >= maxImagesPerParse {
			log.Info("image decode limit reached for one parse",
				slog.Int("limit", maxImagesPerParse),
				slog.Int("returned", len(images)))
			break
		}
		if strings.TrimSpace(img.DataBase64) == "" {
			// Xberg returns only an integer-array `data` unless the request asks
			// for base64; that array is deliberately not decoded here.
			continue
		}
		if !xberg.IsStorableImageFormat(img.Format) {
			// SVG and anything unknown: not stored, because a parser-supplied
			// format becomes the object's Content-Type and is served back
			// through a signed URL.
			log.Debug("skipping extracted image with non-raster format",
				slog.Int("index", i),
				slog.String("format", img.Format))
			continue
		}
		data, err := base64.StdEncoding.DecodeString(img.DataBase64)
		if err != nil {
			log.Warn("skipping extracted image with invalid base64 payload",
				slog.Int("index", i),
				logger.Error(err))
			continue
		}
		out = append(out, documents.ImageInput{
			Page:           img.PageNumber,
			MIMEType:       xberg.ImageMIMEForFormat(img.Format),
			Data:           data,
			Caption:        img.Caption,
			ImageKind:      img.ImageKind,
			KindConfidence: img.KindConfidence,
			ClusterID:      img.ClusterID,
		})
	}
	return out
}

// composeXbergContent merges Xberg's plain-text Content with its extracted
// tables. Each table row must appear exactly once, in its pipe form:
//
//   - a table Content already carries as pipe rows is not appended again;
//   - a table Content carries only as flattened, separator-less text has those
//     duplicate lines removed before the pipe rendering is appended;
//   - a table absent from Content (the common case for table-heavy PDFs, where
//     Content contains no table text at all) is appended untouched.
//
// The append must not be dropped outright: without it, table-heavy PDFs (e.g.
// financial reports) lose almost all their content. The dedupe must not keep
// the flattened copy: that is the version whose column separators are lost.
//
// Rows are only considered duplicate when whitespace-normalised text matches a
// two-or-more-column markdown row, and lines inside fenced code are never
// touched, so the removal stays conservative.
//
// Headers are intentionally repeated in every chunk by textsplitter.splitTable
// (each chunk stays self-describing); body rows are not repeated there, and
// this boundary emits each data row once.
func composeXbergContent(content string, tables []xberg.ExtractedTable) string {
	var markdowns []string
	seen := make(map[string]struct{}, len(tables))
	for _, t := range tables {
		md := strings.TrimSpace(t.Markdown)
		if md == "" {
			continue
		}
		key := normalizeTableText(md)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		markdowns = append(markdowns, md)
	}
	if len(markdowns) == 0 {
		return content
	}

	lines := strings.Split(content, "\n")
	var appendable []string
	for _, md := range markdowns {
		rows := markdownDataRows(md)
		if len(rows) > 0 {
			if contentHasAllPipeRows(lines, rows) {
				// Already present with its separators; appending would duplicate it.
				continue
			}
			// Xberg flattened the same rows into Content without the pipes.
			// Remove that copy so only the pipe rendering survives.
			lines = removePlainRows(lines, rows)
		}
		appendable = append(appendable, md)
	}
	if len(appendable) == 0 {
		return content
	}

	joined := strings.TrimRight(strings.Join(lines, "\n"), "\n")
	var sb strings.Builder
	sb.WriteString(joined)
	for _, md := range appendable {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(md)
	}
	return sb.String()
}

// normalizeTableText collapses whitespace and pipe separators so two renderings
// of the same table compare equal.
func normalizeTableText(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "|", " ")), " ")
}

// normalizeRowCells joins markdown cells into the whitespace-normalised form
// that Xberg's plain-text Content uses for the same row.
func normalizeRowCells(cells []string) string {
	parts := make([]string, 0, len(cells))
	for _, c := range cells {
		parts = append(parts, strings.TrimSpace(c))
	}
	return strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
}

// markdownDataRows returns the normalised, separator-less form of every data
// row (header included) in a markdown table. Separator rows and single-cell
// rows are skipped: single-cell text is indistinguishable from prose.
func markdownDataRows(markdown string) []string {
	var rows []string
	for _, line := range strings.Split(markdown, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) < 2 || isMarkdownSeparatorRow(cells) {
			continue
		}
		if row := normalizeRowCells(cells); row != "" {
			rows = append(rows, row)
		}
	}
	return rows
}

func isMarkdownSeparatorRow(cells []string) bool {
	for _, c := range cells {
		c = strings.TrimSpace(c)
		if c == "" {
			return false
		}
		hasDash := false
		for _, r := range c {
			switch r {
			case '-':
				hasDash = true
			case ':':
			default:
				return false
			}
		}
		if !hasDash {
			return false
		}
	}
	return true
}

func isFenceLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")
}

// contentHasAllPipeRows reports whether every normalised row already exists as
// a pipe row in content, i.e. the table is already present with its separators.
func contentHasAllPipeRows(lines, rows []string) bool {
	found := make(map[string]bool, len(rows))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(trimmed, "|"), "|")
		if len(cells) < 2 {
			continue
		}
		row := normalizeRowCells(cells)
		for _, want := range rows {
			if row == want {
				found[want] = true
			}
		}
	}
	for _, row := range rows {
		if !found[row] {
			return false
		}
	}
	return true
}

// removePlainRows drops the separator-less copy of each table row that Xberg
// flattened into Content. Pipe rows and fenced code are left untouched, and a
// normalised row is removed at most as many times as the table contains it.
func removePlainRows(lines, rows []string) []string {
	remaining := make(map[string]int, len(rows))
	for _, r := range rows {
		remaining[r]++
	}
	kept := make([]string, 0, len(lines))
	inFence := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if isFenceLine(trimmed) {
			inFence = !inFence
			kept = append(kept, line)
			continue
		}
		if inFence || strings.Contains(line, "|") {
			kept = append(kept, line)
			continue
		}
		normalized := strings.Join(strings.Fields(line), " ")
		if remaining[normalized] > 0 {
			remaining[normalized]--
			continue
		}
		kept = append(kept, line)
	}
	return kept
}

// extractWithWhisper downloads an audio file and sends it to Whisper for transcription.
// fileSizeBytes is the known file size (from the job record); if 0, the actual downloaded
// size is used as a fallback for computing the per-request timeout.
func (w *DocumentParsingWorker) extractWithWhisper(ctx context.Context, storageKey, filename, mimeType, initialPrompt string, fileSizeBytes int64) (string, error) {
	if !w.whisperClient.IsEnabled() {
		return "", fmt.Errorf("whisper transcription service is disabled")
	}

	content, err := w.downloadFile(ctx, storageKey)
	if err != nil {
		return "", fmt.Errorf("download file: %w", err)
	}

	// Check file size against configured limit
	maxBytes := w.whisperClient.MaxFileSizeBytes()
	if maxBytes > 0 && int64(len(content)) > maxBytes {
		return "", fmt.Errorf("audio file exceeds maximum size of %d MB", maxBytes/(1024*1024))
	}

	// Use actual downloaded size when job record has no size
	sizeForTimeout := fileSizeBytes
	if sizeForTimeout == 0 {
		sizeForTimeout = int64(len(content))
	}
	timeout := w.whisperClient.TimeoutForSize(sizeForTimeout)

	transcript, err := w.whisperClient.Transcribe(ctx, content, filename, mimeType, initialPrompt, timeout)
	if err != nil {
		return "", fmt.Errorf("whisper transcription: %w", err)
	}

	return transcript, nil
}

// extractPlainText downloads a plain text file directly
func (w *DocumentParsingWorker) extractPlainText(ctx context.Context, storageKey string) (string, error) {
	content, err := w.downloadFile(ctx, storageKey)
	if err != nil {
		return "", fmt.Errorf("download file: %w", err)
	}

	return string(content), nil
}

// downloadFile downloads a file from storage into memory.
// Reading is capped at maxDownloadBytes+1 to detect oversized files without
// buffering the entire stream first.
const maxDownloadBytes = 500 * 1024 * 1024 // 500 MB — matches MaxUploadSize

func (w *DocumentParsingWorker) downloadFile(ctx context.Context, storageKey string) ([]byte, error) {
	if !w.storageService.Enabled() {
		return nil, fmt.Errorf("storage service not enabled")
	}

	reader, err := w.storageService.Download(ctx, storageKey)
	if err != nil {
		return nil, fmt.Errorf("download from storage: %w", err)
	}
	defer reader.Close()

	limited := &io.LimitedReader{R: reader, N: maxDownloadBytes + 1}
	content, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read file content: %w", err)
	}
	if limited.N == 0 {
		return nil, fmt.Errorf("file exceeds maximum download size of %d MB", maxDownloadBytes/(1024*1024))
	}

	return content, nil
}

// markFailed marks a job as failed, scheduling a retry while budget remains.
func (w *DocumentParsingWorker) markFailed(ctx context.Context, job *DocumentParsingJob, err error) {
	deadLettered, markErr := w.jobsService.MarkFailed(ctx, job.ID, err)
	w.afterMarkFailed(ctx, job, err, deadLettered, markErr)
}

// markFailedPermanent marks a job as failed and dead-letters it without a
// retry: the cause cannot be fixed by trying again (#243).
func (w *DocumentParsingWorker) markFailedPermanent(ctx context.Context, job *DocumentParsingJob, err error) {
	deadLettered, markErr := w.jobsService.MarkFailedPermanent(ctx, job.ID, err)
	if markErr != nil {
		// The update failed, so the job's state is unknown; the document must
		// still reflect the permanent failure we already know about.
		deadLettered = true
	}
	w.afterMarkFailed(ctx, job, err, deadLettered, markErr)
}

// afterMarkFailed updates the document status and notifies members once the job
// is terminal. A scheduled retry touches neither.
func (w *DocumentParsingWorker) afterMarkFailed(ctx context.Context, job *DocumentParsingJob, err error, deadLettered bool, markErr error) {
	if markErr != nil {
		w.log.Error("failed to mark job as failed",
			slog.String("job_id", job.ID),
			logger.Error(markErr),
		)
		// The job's new state is unknown; fall back to the in-memory retry count
		// so a document cannot stay stuck in 'pending' because the update failed.
		deadLettered = deadLettered || job.RetryCount >= job.MaxRetries
	}

	if !deadLettered {
		// A retry is scheduled. Neither the document status nor the inbox is
		// touched: announcing each attempt would notify members once per try.
		return
	}

	// Retries are exhausted — update the document's conversion_status to
	// 'failed' so it does not remain stuck in 'pending' indefinitely, and tell
	// the project's members that the upload will not finish.
	filename := ""
	if job.SourceFilename != nil {
		filename = *job.SourceFilename
	}
	if filename == "" {
		filename = "Document " + shortID(job.ID)
	}
	documentID := ""
	if job.DocumentID != nil {
		documentID = *job.DocumentID
		errMsg := err.Error()
		if updateErr := w.documentsRepo.UpdateConversionStatus(ctx, documentID, "failed", &errMsg); updateErr != nil {
			w.log.Error("failed to update document conversion status to failed",
				slog.String("job_id", job.ID),
				slog.String("document_id", documentID),
				logger.Error(updateErr),
			)
		}
	}
	notifyProcessingFailed(ctx, w.notificationsSvc, w.log,
		job.ProjectID, documentID, job.ID, "document_parsing_job", stageParsing, filename, err.Error())
}

// JobsService returns the underlying jobs service for testing/management
func (w *DocumentParsingWorker) JobsService() *DocumentParsingJobsService {
	return w.jobsService
}
