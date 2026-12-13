// Package xberg provides an HTTP client for the Xberg document extraction service.
//
// Xberg is a document parsing service that extracts text, tables, and images
// from various document formats (PDF, DOCX, images with OCR, etc.).
// See: https://docs.xberg.io
package xberg

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path/filepath"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"go.uber.org/fx"
)

// Module provides the Xberg client as an fx module
var Module = fx.Module("xberg",
	fx.Provide(NewClient),
)

// Client is an HTTP client for the Xberg document extraction service
type Client struct {
	httpClient *http.Client
	baseURL    string
	timeout    time.Duration
	enabled    bool
	log        *slog.Logger
}

// NewClient creates a new Xberg client
func NewClient(cfg *config.Config, log *slog.Logger) *Client {
	return &Client{
		httpClient: &http.Client{
			Timeout: cfg.Xberg.Timeout(),
		},
		baseURL: cfg.Xberg.ServiceURL,
		timeout: cfg.Xberg.Timeout(),
		enabled: cfg.Xberg.Enabled,
		log:     log.With(logger.Scope("xberg")),
	}
}

// IsEnabled returns true if Xberg service is enabled
func (c *Client) IsEnabled() bool {
	return c.enabled
}

// ExtractResult is the response from Xberg document extraction
type ExtractResult struct {
	// Content is the extracted text content from the document
	Content string `json:"content"`

	// Metadata contains document metadata extracted during parsing
	Metadata *ExtractMetadata `json:"metadata,omitempty"`

	// Tables extracted from the document
	Tables []ExtractedTable `json:"tables,omitempty"`

	// Images extracted from the document
	Images []ExtractedImage `json:"images,omitempty"`
}

// ExtractMetadata contains document metadata
type ExtractMetadata struct {
	PageCount        *int   `json:"page_count,omitempty"`
	Title            string `json:"title,omitempty"`
	Author           string `json:"author,omitempty"`
	CreationDate     string `json:"creation_date,omitempty"`
	ModificationDate string `json:"modification_date,omitempty"`
	Producer         string `json:"producer,omitempty"`
}

// ExtractedTable represents a table extracted from a document.
// Xberg 4.x returns tables with cells, markdown rendering, and page number.
type ExtractedTable struct {
	Cells      [][]string `json:"cells"`
	Markdown   string     `json:"markdown"`
	PageNumber int        `json:"page_number"`
}

// ExtractedImage represents one image extracted from a document. The field
// names mirror Xberg 1.3.0's JSON: `data_base64` carries the bytes (present
// only when the request sets images.include_data_base64), `format` is a bare
// format name ("png", "jpeg", ...), and the page is `page_number`. The default
// `data` field is an integer array and is intentionally not decoded.
//
// Classification fields (`image_kind`, `kind_confidence`, `cluster_id`) are
// populated only when the request sets images.classify; they are a closed
// vocabulary plus the grouping key for tiles that form one logical figure.
// `caption` comes from Xberg's VLM captioning post-processor, a deployment-level
// plugin, so it is present only where that is enabled. `description` is
// deliberately not decoded: Xberg 1.3.0's types carry it but nothing populates
// it — captioning writes `caption`.
type ExtractedImage struct {
	DataBase64     string  `json:"data_base64,omitempty"`
	Format         string  `json:"format,omitempty"`
	ImageIndex     int     `json:"image_index,omitempty"`
	PageNumber     int     `json:"page_number,omitempty"`
	Width          int     `json:"width,omitempty"`
	Height         int     `json:"height,omitempty"`
	Caption        string  `json:"caption,omitempty"`
	ImageKind      string  `json:"image_kind,omitempty"`
	KindConfidence float32 `json:"kind_confidence,omitempty"`
	ClusterID      *int    `json:"cluster_id,omitempty"`
}

// OCRConfig contains OCR-specific configuration for Xberg
type OCRConfig struct {
	Backend string `json:"backend,omitempty"` // "tesseract", "paddleocr", "sceptre", "vlm"
	// Language is a single Tesseract language string, e.g. "eng". Multiple
	// languages are joined with "+" (e.g. "eng+deu"), matching Xberg's
	// documented ocr.language contract. It is deliberately a string: sending
	// a JSON array makes Xberg reject the config with "invalid type:
	// sequence, expected a string".
	Language string `json:"language,omitempty"`
}

// ImageExtractionConfig is Xberg's `config.images` block. The block must be
// present for any image to be returned: Xberg treats a missing `images` as
// "image extraction disabled", and a per-request config replaces the server's
// default config wholesale (`ExtractionConfig.images: Option<...>` in xberg
// 1.3.0). `include_data_base64` is what makes the bytes usable from JSON —
// `data` is serialised as an integer array.
type ImageExtractionConfig struct {
	ExtractImages     bool `json:"extract_images"`
	IncludeDataBase64 bool `json:"include_data_base64"`
	// MaxImageDimension bounds an image's long edge. Xberg downscales larger
	// images before returning them, which caps the response and the stored bytes.
	MaxImageDimension int `json:"max_image_dimension,omitempty"`
	// MaxImagesPerPage stops a dense page (thousands of raster fragments) from
	// producing an enormous response.
	MaxImagesPerPage int `json:"max_images_per_page,omitempty"`
	// Classify asks Xberg to classify each extracted image by kind and to group
	// images that form one logical figure (cluster_id). It runs a local
	// classifier per image and the default is off in Xberg.
	Classify bool `json:"classify,omitempty"`
}

// ExtractConfig is the JSON configuration sent to Xberg's /extract endpoint
type ExtractConfig struct {
	OCR      *OCRConfig             `json:"ocr,omitempty"`
	ForceOCR bool                   `json:"force_ocr,omitempty"`
	Images   *ImageExtractionConfig `json:"images,omitempty"`
}

// ExtractOptions contains options for extraction requests
type ExtractOptions struct {
	// TimeoutMs overrides the default timeout for this request
	TimeoutMs int
	// ExtractTables enables table extraction
	ExtractTables bool
	// ExtractImages enables image extraction
	ExtractImages bool
	// OCRLanguage is the language hint for OCR (e.g., "eng", "deu"). Multiple
	// languages are joined with "+" (e.g., "eng+deu"), which is Xberg's
	// documented ocr.language form.
	OCRLanguage string
	// OCRBackend specifies the OCR backend to use (e.g., "tesseract", "paddleocr", "sceptre", "vlm")
	OCRBackend string
	// ForceOCR forces OCR on all pages, even if text layer exists
	ForceOCR bool
	// ClassifyImages asks Xberg to classify each extracted image (image_kind,
	// kind_confidence, cluster_id). It costs a local classifier run per image, so
	// only the ingest path sets it.
	ClassifyImages bool
}

// HealthResponse is the health check response from Xberg
type HealthResponse struct {
	Status  string                 `json:"status"` // "healthy" or "unhealthy"
	Version string                 `json:"version,omitempty"`
	Details map[string]interface{} `json:"details,omitempty"`
}

// Error represents a Xberg service error
type Error struct {
	// Message is the human-friendly error message
	Message string
	// Detail is the technical error detail
	Detail string
	// StatusCode is the HTTP status code
	StatusCode int
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("%s: %s", e.Message, e.Detail)
	}
	return e.Message
}

// humanFriendlyMessages maps technical errors to user-friendly messages
var humanFriendlyMessages = map[string]string{
	"No txBody found":         "This PowerPoint file contains shapes without text content that cannot be parsed.",
	"Unsupported file format": "This file format is not supported for text extraction.",
	"Invalid PDF":             "This PDF file appears to be corrupted or invalid.",
	"Invalid file":            "This file appears to be corrupted or in an unrecognized format.",
	"Empty content":           "No text content could be extracted from this file.",
	"File too large":          "This file exceeds the maximum size limit for processing.",
	"Processing timeout":      "The file took too long to process.",
	"LibreOffice":             "This file format requires LibreOffice for conversion, which is not available.",
	"libreoffice":             "This file format requires LibreOffice for conversion, which is not available.",
	"soffice not found":       "LibreOffice is not installed. Legacy Office formats require LibreOffice.",
}

// getHumanFriendlyMessage converts technical errors to user-friendly messages
func getHumanFriendlyMessage(technical string, detail string) string {
	for pattern, friendly := range humanFriendlyMessages {
		if strings.Contains(technical, pattern) || strings.Contains(detail, pattern) {
			return friendly
		}
	}
	if detail != "" {
		return fmt.Sprintf("%s (%s)", technical, detail)
	}
	return technical
}

// ExtractText extracts text and content from a document
func (c *Client) ExtractText(ctx context.Context, content []byte, filename, mimeType string, opts *ExtractOptions) (*ExtractResult, error) {
	if !c.enabled {
		return nil, &Error{
			Message:    "Xberg document parsing is not enabled",
			StatusCode: http.StatusServiceUnavailable,
		}
	}

	startTime := time.Now()
	c.log.Debug("extracting text from document",
		slog.String("filename", filename),
		slog.String("mime_type", mimeType),
		slog.Int("size_bytes", len(content)),
	)

	// Determine timeout
	timeout := c.timeout
	if opts != nil && opts.TimeoutMs > 0 {
		timeout = time.Duration(opts.TimeoutMs) * time.Millisecond
	}

	// Create context with timeout
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Create multipart form data
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	// Xberg v4+ expects the field name to be 'files' (plural) and
	// requires the correct Content-Type for each file part (not octet-stream).
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files"; filename="%s"`, filename))
	ct := mimeType
	if ct == "" {
		ct = "application/octet-stream"
	}
	h.Set("Content-Type", ct)
	part, err := writer.CreatePart(h)
	if err != nil {
		return nil, fmt.Errorf("create form file: %w", err)
	}
	if _, err := part.Write(content); err != nil {
		return nil, fmt.Errorf("write file content: %w", err)
	}

	if opts != nil && (opts.OCRLanguage != "" || opts.OCRBackend != "" || opts.ForceOCR || opts.ExtractImages) {
		config := ExtractConfig{
			ForceOCR: opts.ForceOCR,
		}
		if opts.OCRLanguage != "" || opts.OCRBackend != "" {
			backend := opts.OCRBackend
			if backend == "" {
				backend = "tesseract"
			}
			config.OCR = &OCRConfig{Backend: backend}
			if opts.OCRLanguage != "" {
				// Xberg documents ocr.language as a single string, with
				// multiple codes joined by "+" (e.g. "eng+deu").
				config.OCR.Language = opts.OCRLanguage
			}
		}
		if opts.ExtractImages {
			// Xberg enables image extraction only when this block is present,
			// and a per-request config replaces the server default entirely.
			config.Images = &ImageExtractionConfig{
				ExtractImages:     true,
				IncludeDataBase64: true,
				MaxImageDimension: 1600,
				MaxImagesPerPage:  20,
				Classify:          opts.ClassifyImages,
			}
		}
		configJSON, err := json.Marshal(config)
		if err != nil {
			return nil, fmt.Errorf("marshal extraction config: %w", err)
		}
		if err := writer.WriteField("config", string(configJSON)); err != nil {
			return nil, fmt.Errorf("write config field: %w", err)
		}
		c.log.Debug("extraction config added to request",
			slog.String("config", string(configJSON)),
		)
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close multipart writer: %w", err)
	}

	// Create request
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/extract", &buf)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Accept", "application/json")

	// Send request
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, &Error{
				Message:    fmt.Sprintf("Xberg request timed out for %s", filename),
				StatusCode: http.StatusRequestTimeout,
			}
		}
		return nil, &Error{
			Message:    fmt.Sprintf("Xberg service unavailable at %s", c.baseURL),
			Detail:     err.Error(),
			StatusCode: http.StatusServiceUnavailable,
		}
	}
	defer resp.Body.Close()

	// Read response body
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	// Handle error responses
	if resp.StatusCode >= 400 {
		return nil, c.handleErrorResponse(resp.StatusCode, body, filename)
	}

	// Xberg returns an envelope: {"results":[...],"errors":[...],"summary":{...}}.
	var envelope struct {
		Results []ExtractResult `json:"results"`
		Errors  []struct {
			Message string `json:"message"`
			Error   string `json:"error"`
			File    string `json:"file"`
		} `json:"errors"`
		Summary json.RawMessage `json:"summary"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if len(envelope.Results) == 0 {
		if len(envelope.Errors) > 0 {
			technical := envelope.Errors[0].Error
			if technical == "" {
				technical = envelope.Errors[0].Message
			}
			msgs := make([]string, 0, len(envelope.Errors))
			for _, e := range envelope.Errors {
				m := e.Message
				if m == "" {
					m = e.Error
				}
				if e.File != "" {
					m = fmt.Sprintf("%s: %s", e.File, m)
				}
				msgs = append(msgs, m)
			}
			detail := strings.Join(msgs, "; ")
			return nil, &Error{
				Message:    getHumanFriendlyMessage(technical, detail),
				Detail:     detail,
				StatusCode: resp.StatusCode,
			}
		}
		return nil, fmt.Errorf("xberg returned empty results for %s", filename)
	}
	result := envelope.Results[0]

	duration := time.Since(startTime)

	c.log.Info("extraction completed",
		slog.String("filename", filename),
		slog.Int("content_length", len(result.Content)),
		slog.Duration("duration", duration),
	)

	return &result, nil
}

// handleErrorResponse converts HTTP error responses to Error
func (c *Client) handleErrorResponse(statusCode int, body []byte, filename string) *Error {
	// Try to parse error response
	var errResp struct {
		Error   string                 `json:"error"`
		Detail  string                 `json:"detail"`
		Message string                 `json:"message"`
		Type    string                 `json:"type"`
		Context map[string]interface{} `json:"context"`
	}

	var message, detail string

	if err := json.Unmarshal(body, &errResp); err == nil {
		message = errResp.Error
		if message == "" {
			message = errResp.Message
		}
		detail = errResp.Detail
		if errResp.Type != "" && detail == "" {
			detail = fmt.Sprintf("Error type: %s", errResp.Type)
		}
	} else {
		// Plain text error
		message = string(body)
	}

	if message == "" {
		message = fmt.Sprintf("Xberg error for %s", filename)
	}

	c.log.Warn("xberg error",
		slog.String("filename", filename),
		slog.Int("status_code", statusCode),
		slog.String("message", message),
		slog.String("detail", detail),
	)

	return &Error{
		Message:    getHumanFriendlyMessage(message, detail),
		Detail:     detail,
		StatusCode: statusCode,
	}
}

// HealthCheck checks the health status of the Xberg service
func (c *Client) HealthCheck(ctx context.Context) (*HealthResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/health", nil)
	if err != nil {
		return nil, fmt.Errorf("create health request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.log.Warn("xberg health check failed", slog.Any("error", err))
		return &HealthResponse{
			Status: "unhealthy",
			Details: map[string]interface{}{
				"error": err.Error(),
			},
		}, nil
	}
	defer resp.Body.Close()

	var health HealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		return &HealthResponse{
			Status: "unhealthy",
			Details: map[string]interface{}{
				"error": "failed to decode health response",
			},
		}, nil
	}

	return &health, nil
}

// MIME types supported by Xberg for extraction
var XbergSupportedMIMETypes = map[string]bool{
	// Documents
	"application/pdf":    true,
	"application/msword": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": true,
	"application/vnd.oasis.opendocument.text":                                 true,

	// Spreadsheets
	"application/vnd.ms-excel": true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": true,
	"application/vnd.ms-excel.sheet.macroEnabled.12":                    true,
	"application/vnd.ms-excel.sheet.binary.macroEnabled.12":             true,
	"application/vnd.oasis.opendocument.spreadsheet":                    true,

	// Presentations
	"application/vnd.ms-powerpoint":                                             true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,

	// Images (for OCR)
	"image/png":                true,
	"image/jpeg":               true,
	"image/gif":                true,
	"image/bmp":                true,
	"image/tiff":               true,
	"image/webp":               true,
	"image/jp2":                true,
	"image/jpx":                true,
	"image/x-portable-anymap":  true,
	"image/x-portable-bitmap":  true,
	"image/x-portable-graymap": true,
	"image/x-portable-pixmap":  true,

	// Email
	"message/rfc822":             true,
	"application/vnd.ms-outlook": true,

	// Web & Markup
	"text/html":     true,
	"image/svg+xml": true,

	// Rich Text
	"application/rtf": true,

	// Archives
	"application/zip":             true,
	"application/x-tar":           true,
	"application/gzip":            true,
	"application/x-gzip":          true,
	"application/x-7z-compressed": true,
}

// MIME types for plain text that bypass Xberg
var PlainTextMIMETypes = map[string]bool{
	"text/plain":                true,
	"text/markdown":             true,
	"text/csv":                  true,
	"text/tab-separated-values": true,
	"text/xml":                  true,
	"application/json":          true,
	"application/xml":           true,
	"application/x-yaml":        true,
	"text/yaml":                 true,
	"application/toml":          true,
}

// Plain text file extensions that bypass Xberg
var PlainTextExtensions = map[string]bool{
	".txt":      true,
	".md":       true,
	".markdown": true,
	".csv":      true,
	".tsv":      true,
	".json":     true,
	".xml":      true,
	".yaml":     true,
	".yml":      true,
	".toml":     true,
}

// Email MIME types that should use native parser
var EmailMIMETypes = map[string]bool{
	"message/rfc822":             true,
	"application/vnd.ms-outlook": true,
}

// Email file extensions
var EmailExtensions = map[string]bool{
	".eml": true,
	".msg": true,
}

// XbergSupportedExtensions are the file extensions the extraction service can
// read. Content sniffing cannot name legacy Office files (Go reports
// application/octet-stream for OLE containers), so the extension is the only
// evidence that such an upload is a document rather than an unknown blob.
var XbergSupportedExtensions = map[string]bool{
	// Documents
	".pdf": true, ".doc": true, ".docx": true, ".odt": true,
	// Spreadsheets
	".xls": true, ".xlsx": true, ".xlsm": true, ".xlsb": true, ".ods": true,
	// Presentations
	".ppt": true, ".pptx": true,
	// Images (OCR)
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".bmp": true,
	".tif": true, ".tiff": true, ".webp": true, ".jp2": true, ".jpx": true,
	".pnm": true, ".pbm": true, ".pgm": true, ".ppm": true, ".svg": true,
	// Web & markup
	".html": true, ".htm": true, ".rtf": true,
	// Archives
	".zip": true, ".tar": true, ".gz": true, ".tgz": true, ".7z": true,
}

// audioExtensions are the extensions the speech-to-text path can transcribe.
// A browser or curl sends a generic Content-Type for some of them (.flac and
// .opus sniff as application/octet-stream, .m4a and .webm as video/*), so the
// extension is the only reliable evidence.
var audioExtensions = map[string]bool{
	".mp3":  true,
	".wav":  true,
	".m4a":  true,
	".ogg":  true,
	".flac": true,
	".aac":  true,
	".opus": true,
	".webm": true,
}

// IsAudioFile reports whether the speech-to-text path should read the upload.
// This is the same predicate the parsing worker dispatches on, so an upload the
// worker would transcribe is never rejected by the upload guard.
func IsAudioFile(mimeType, filename string) bool {
	if strings.HasPrefix(normalizeMIMEType(mimeType), "audio/") {
		return true
	}
	if filename == "" {
		return false
	}
	return audioExtensions[strings.ToLower(filepath.Ext(filename))]
}

// imageExtensions are the extensions whose upload is itself a storable image. A
// client sometimes sends application/octet-stream for a photo, so the extension
// is the fallback, mirroring audio. SVG is absent deliberately: the bytes are
// served back through a signed URL, and SVG is active content (see
// IsStorableImageMIME).
var imageExtensions = map[string]bool{
	".png":  true,
	".jpg":  true,
	".jpeg": true,
	".gif":  true,
	".bmp":  true,
	".tif":  true,
	".tiff": true,
	".webp": true,
	".jp2":  true,
	".jpx":  true,
}

// storableImageMIMETypes is the raster allow-list for images this server may
// store and serve back. The stored MIME type becomes the object's Content-Type
// and the object is served from the storage origin through a signed URL, so the
// set is deliberately exhaustive rather than an image/* prefix: image/svg+xml is
// active content and must never be persisted or served this way.
var storableImageMIMETypes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/jpg":  true,
	"image/gif":  true,
	"image/bmp":  true,
	"image/tiff": true,
	"image/webp": true,
	"image/jp2":  true,
	"image/jpx":  true,
	"image/heic": true,
	"image/avif": true,
}

// StorableImageMIME returns the canonical media type when mimeType names a raster
// image this server may store, and "" otherwise. Parameters are stripped, so
// "image/png; charset=binary" returns "image/png".
func StorableImageMIME(mimeType string) string {
	normalized := normalizeMIMEType(mimeType)
	if storableImageMIMETypes[normalized] {
		return normalized
	}
	return ""
}

// IsStorableImageMIME reports whether mimeType names a raster image that may be
// stored and served back. SVG is deliberately excluded: it is active content
// served through a signed URL, and visual retrieval only wants rasters.
func IsStorableImageMIME(mimeType string) bool {
	return StorableImageMIME(mimeType) != ""
}

// IsImageFile reports whether an upload is itself a storable image. The parsing
// worker uses it to persist the original bytes as a document image, so a photo or
// scan is retrievable visually even when its OCR text is thin or absent. It is
// raster-only for the same reason IsStorableImageMIME is: an upload it accepts
// becomes an object served through a signed URL. An SVG is still a document the
// text pipeline may read, but it is not an image upload.
func IsImageFile(mimeType, filename string) bool {
	if IsStorableImageMIME(mimeType) {
		return true
	}
	if filename == "" {
		return false
	}
	return imageExtensions[strings.ToLower(filepath.Ext(filename))]
}

// imageFormats maps Xberg's bare `format` names to MIME types. Xberg reports
// "jpeg"/"png"/... without a media type, so the persist path needs this to set
// the object's Content-Type. An unknown format returns "" and the caller falls
// back to sniffing the bytes.
var imageFormats = map[string]string{
	"png":  "image/png",
	"jpeg": "image/jpeg",
	"jpg":  "image/jpeg",
	"gif":  "image/gif",
	"bmp":  "image/bmp",
	"tiff": "image/tiff",
	"tif":  "image/tiff",
	"webp": "image/webp",
	"jp2":  "image/jp2",
	"jpx":  "image/jpx",
	"heic": "image/heic",
	"avif": "image/avif",
}

// IsStorableImageFormat reports whether a parser-reported format may be stored
// and served back. SVG is deliberately excluded: it is active content served
// through a signed URL, and visual retrieval only wants rasters.
func IsStorableImageFormat(format string) bool {
	_, ok := imageFormats[strings.ToLower(strings.TrimSpace(format))]
	return ok
}

// ImageMIMEForFormat converts an Xberg image `format` name to a MIME type.
func ImageMIMEForFormat(format string) string {
	return imageFormats[strings.ToLower(strings.TrimSpace(format))]
}

// normalizeMIMEType strips media-type parameters and lowercases the result.
// Sniffing and browsers attach parameters routinely ("text/plain; charset=utf-8"),
// and every MIME set in this package keys on the bare type.
func normalizeMIMEType(mimeType string) string {
	if mimeType == "" {
		return ""
	}
	if mediaType, _, err := mime.ParseMediaType(mimeType); err == nil {
		return strings.ToLower(mediaType)
	}
	if i := strings.IndexByte(mimeType, ';'); i >= 0 {
		mimeType = mimeType[:i]
	}
	return strings.ToLower(strings.TrimSpace(mimeType))
}

// CanExtract reports whether the text pipeline has a reader for an upload:
// plain text (by MIME type or extension), an email, or a binary format Xberg
// supports by MIME type or extension. An unrecognised binary — random bytes,
// or a renamed blob — returns false, because storing it only produces a
// document that is Ready with zero chunks and fails extraction later.
func CanExtract(mimeType, filename string) bool {
	if !ShouldUseXberg(mimeType, filename) {
		return true // plain text, read directly
	}
	if IsEmailFile(mimeType, filename) {
		return true
	}
	// Any text/* type is readable even when it is not in the plain-text set
	// (text/x-python, text/x-shellscript from a client that names the type).
	if strings.HasPrefix(normalizeMIMEType(mimeType), "text/") {
		return true
	}
	if IsXbergSupported(mimeType) {
		return true
	}
	if filename != "" && XbergSupportedExtensions[strings.ToLower(filepath.Ext(filename))] {
		return true
	}
	return false
}

// ShouldUseXberg determines if a file should be processed by Xberg
func ShouldUseXberg(mimeType, filename string) bool {
	// Check MIME type first
	if m := normalizeMIMEType(mimeType); m != "" && PlainTextMIMETypes[m] {
		return false
	}

	// Check file extension as fallback
	if filename != "" {
		ext := strings.ToLower(filepath.Ext(filename))
		if PlainTextExtensions[ext] {
			return false
		}
	}

	// Default to using Xberg for unknown types
	return true
}

// IsEmailFile checks if a file is an email file that should use native parser
func IsEmailFile(mimeType, filename string) bool {
	// Check MIME type first
	if m := normalizeMIMEType(mimeType); m != "" && EmailMIMETypes[m] {
		return true
	}

	// Check file extension as fallback
	if filename != "" {
		ext := strings.ToLower(filepath.Ext(filename))
		if EmailExtensions[ext] {
			return true
		}
	}

	return false
}

// IsXbergSupported checks if a MIME type is supported by Xberg
func IsXbergSupported(mimeType string) bool {
	return XbergSupportedMIMETypes[normalizeMIMEType(mimeType)]
}
