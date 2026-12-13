package storage

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/pkg/logger"
)

var Module = fx.Module("storage",
	fx.Provide(NewConfig),
	fx.Provide(NewService),
)

// supportedStorageProviders lists the accepted STORAGE_PROVIDER backend ids.
// The service talks generic S3; the id documents the intended backend and lets
// an unknown/typo'd value fail fast instead of silently degrading. "minio" is
// retained for existing installs that still point STORAGE_ENDPOINT at MinIO;
// "seaweedfs" is the stock self-hosted backend.
var supportedStorageProviders = []string{"s3", "seaweedfs", "minio"}

// SupportedStorageProviders returns a comma-separated list of accepted
// STORAGE_PROVIDER values, for use in actionable error messages.
func SupportedStorageProviders() string {
	return strings.Join(supportedStorageProviders, ", ")
}

func isSupportedStorageProvider(provider string) bool {
	if provider == "" {
		// Unset defaults to generic S3 semantics.
		return true
	}
	for _, p := range supportedStorageProviders {
		if p == provider {
			return true
		}
	}
	return false
}

// Config holds storage configuration
type Config struct {
	Endpoint        string
	Provider        string
	AccessKey       string
	SecretKey       string
	Region          string
	BucketDocuments string
	BucketTemp      string
}

// Enabled returns true if storage is properly configured
func (c *Config) Enabled() bool {
	return c.Endpoint != "" && c.AccessKey != "" && c.SecretKey != ""
}

// Validate fails fast on an unknown STORAGE_PROVIDER with an actionable error.
func (c *Config) Validate() error {
	if !isSupportedStorageProvider(c.Provider) {
		return fmt.Errorf("unsupported STORAGE_PROVIDER %q: accepted values are %s",
			c.Provider, SupportedStorageProviders())
	}
	return nil
}

// NewConfig creates storage config from environment variables
func NewConfig() *Config {
	region := os.Getenv("STORAGE_REGION")
	if region == "" {
		region = "us-east-1"
	}

	bucketDocs := os.Getenv("STORAGE_BUCKET_DOCUMENTS")
	if bucketDocs == "" {
		bucketDocs = "documents"
	}

	bucketTemp := os.Getenv("STORAGE_BUCKET_TEMP")
	if bucketTemp == "" {
		bucketTemp = "document-temp"
	}

	return &Config{
		Endpoint:        os.Getenv("STORAGE_ENDPOINT"),
		Provider:        os.Getenv("STORAGE_PROVIDER"),
		AccessKey:       os.Getenv("STORAGE_ACCESS_KEY"),
		SecretKey:       os.Getenv("STORAGE_SECRET_KEY"),
		Region:          region,
		BucketDocuments: bucketDocs,
		BucketTemp:      bucketTemp,
	}
}

// Service provides S3-compatible storage operations
type Service struct {
	client          *s3.Client
	presignClient   *s3.PresignClient
	cfg             *Config
	log             *slog.Logger
	bucketDocuments string
}

// UploadOptions configures an upload operation
type UploadOptions struct {
	ContentType        string
	ContentDisposition string
	Metadata           map[string]string
}

// UploadResult contains information about an uploaded object
type UploadResult struct {
	Key         string
	Bucket      string
	ETag        string
	Size        int64
	ContentType string
	StorageURL  string
}

// DocumentUploadOptions extends UploadOptions with document-specific fields
type DocumentUploadOptions struct {
	OrgID     string
	ProjectID string
	Filename  string
	UploadOptions
}

// NewService creates a new storage service
func NewService(cfg *Config, log *slog.Logger) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	if !cfg.Enabled() {
		log.Warn("storage service disabled - no configuration provided")
		return &Service{
			cfg: cfg,
			log: log.With(logger.Scope("storage")),
		}, nil
	}

	// Create a custom endpoint resolver so the S3 SDK talks to the configured
	// S3-compatible backend (SeaweedFS, MinIO, or any other S3 API).
	customResolver := aws.EndpointResolverWithOptionsFunc(
		func(service, region string, options ...interface{}) (aws.Endpoint, error) {
			return aws.Endpoint{
				URL:               cfg.Endpoint,
				HostnameImmutable: true,
				SigningRegion:     cfg.Region,
				// Disable HTTPS so http:// endpoints work correctly
				Source: aws.EndpointSourceCustom,
			}, nil
		},
	)

	// Load AWS config with custom credentials and endpoint
	awsCfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(cfg.Region),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			cfg.AccessKey,
			cfg.SecretKey,
			"",
		)),
		config.WithEndpointResolverWithOptions(customResolver),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Create S3 client with path-style addressing (required by S3-compatible
	// backends such as SeaweedFS and MinIO). Use a custom HTTP client with a
	// long timeout for large file uploads.
	// DisableHTTPS: endpoint scheme (http:// vs https://) controls this
	httpClient := &http.Client{
		Timeout: 2 * time.Hour,
		Transport: &http.Transport{
			ResponseHeaderTimeout: 60 * time.Second,
		},
	}
	useHTTPS := strings.HasPrefix(cfg.Endpoint, "https://")
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = true
		o.HTTPClient = httpClient
		o.EndpointOptions.DisableHTTPS = !useHTTPS
		// Plain HTTP: the SDK defaults to computing a trailing checksum for
		// unseekable streams (unknown content length), which requires TLS.
		// Disable auto checksum so pipe-streamed uploads (backup ZIP, pg_dump)
		// work without TLS. Integrity is covered at the application layer
		// (backup manifests carry SHA-256 checksums).
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})

	// Create presign client for signed URLs
	presignClient := s3.NewPresignClient(client)

	log.Info("storage service initialized",
		slog.String("endpoint", cfg.Endpoint),
		slog.String("provider", cfg.Provider),
		slog.String("bucket", cfg.BucketDocuments),
	)

	return &Service{
		client:          client,
		presignClient:   presignClient,
		cfg:             cfg,
		log:             log.With(logger.Scope("storage")),
		bucketDocuments: cfg.BucketDocuments,
	}, nil
}

// Enabled returns true if the storage service is properly configured
func (s *Service) Enabled() bool {
	return s.client != nil
}

// Ping checks connectivity to the storage backend by verifying the documents bucket exists.
// Returns nil if storage is disabled (not an error — just unconfigured).
func (s *Service) Ping(ctx context.Context) error {
	if !s.Enabled() {
		return nil
	}

	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(s.bucketDocuments),
	})
	if err != nil {
		return fmt.Errorf("storage ping failed (bucket %q): %w", s.bucketDocuments, err)
	}
	return nil
}

// spoolToTemp copies r to a temp file and rewinds it, returning the seekable
// file and byte count. The S3 client cannot sign an unseekable/unknown-size
// stream (io.Pipe with size -1) — it needs a seekable body to compute the
// payload hash. Callers with unknown size (backup ZIP, pg_dump) rely on this.
func (s *Service) spoolToTemp(r io.Reader) (f *os.File, n int64, err error) {
	f, err = os.CreateTemp("", "storage-upload-*")
	if err != nil {
		return nil, 0, err
	}
	n, err = io.Copy(f, r)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, 0, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, 0, err
	}
	return f, n, nil
}

// Upload uploads data to the specified key in the documents bucket
func (s *Service) Upload(ctx context.Context, key string, data io.Reader, size int64, opts UploadOptions) (*UploadResult, error) {
	if !s.Enabled() {
		return nil, fmt.Errorf("storage service not enabled")
	}

	if size < 0 {
		f, n, err := s.spoolToTemp(data)
		if err != nil {
			return nil, fmt.Errorf("spool upload to temp: %w", err)
		}
		defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
		data, size = f, n
	}

	input := &s3.PutObjectInput{
		Bucket:        aws.String(s.bucketDocuments),
		Key:           aws.String(key),
		Body:          data,
		ContentLength: aws.Int64(size),
	}

	if opts.ContentType != "" {
		input.ContentType = aws.String(opts.ContentType)
	}
	if opts.ContentDisposition != "" {
		input.ContentDisposition = aws.String(opts.ContentDisposition)
	}
	if len(opts.Metadata) > 0 {
		input.Metadata = opts.Metadata
	}

	result, err := s.client.PutObject(ctx, input)
	if err != nil {
		s.log.Error("failed to upload object",
			slog.String("key", key),
			logger.Error(err),
		)
		return nil, fmt.Errorf("upload failed: %w", err)
	}

	etag := ""
	if result.ETag != nil {
		etag = strings.Trim(*result.ETag, "\"")
	}

	s.log.Debug("object uploaded",
		slog.String("key", key),
		slog.String("bucket", s.bucketDocuments),
		slog.Int64("size", size),
	)

	return &UploadResult{
		Key:         key,
		Bucket:      s.bucketDocuments,
		ETag:        etag,
		Size:        size,
		ContentType: opts.ContentType,
		StorageURL:  fmt.Sprintf("%s/%s", s.bucketDocuments, key),
	}, nil
}

// UploadDocument uploads a document with project/org namespacing
func (s *Service) UploadDocument(ctx context.Context, data io.Reader, size int64, opts DocumentUploadOptions) (*UploadResult, error) {
	// Generate storage key: {projectId}/{orgId}/{uuid}-{sanitized_filename}
	key := GenerateDocumentKey(opts.ProjectID, opts.OrgID, opts.Filename)

	// Set content disposition for download
	uploadOpts := opts.UploadOptions
	if uploadOpts.ContentDisposition == "" && opts.Filename != "" {
		uploadOpts.ContentDisposition = fmt.Sprintf(`attachment; filename="%s"`, opts.Filename)
	}

	return s.Upload(ctx, key, data, size, uploadOpts)
}

// Download retrieves an object from storage
func (s *Service) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	if !s.Enabled() {
		return nil, fmt.Errorf("storage service not enabled")
	}

	result, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucketDocuments),
		Key:    aws.String(key),
	})
	if err != nil {
		s.log.Error("failed to download object",
			slog.String("key", key),
			logger.Error(err),
		)
		return nil, fmt.Errorf("download failed: %w", err)
	}

	return result.Body, nil
}

// Delete removes an object from storage
func (s *Service) Delete(ctx context.Context, key string) error {
	if !s.Enabled() {
		return fmt.Errorf("storage service not enabled")
	}

	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucketDocuments),
		Key:    aws.String(key),
	})
	if err != nil {
		s.log.Error("failed to delete object",
			slog.String("key", key),
			logger.Error(err),
		)
		return fmt.Errorf("delete failed: %w", err)
	}

	s.log.Debug("object deleted", slog.String("key", key))
	return nil
}

// Exists checks if an object exists in storage
func (s *Service) Exists(ctx context.Context, key string) (bool, error) {
	if !s.Enabled() {
		return false, fmt.Errorf("storage service not enabled")
	}

	_, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucketDocuments),
		Key:    aws.String(key),
	})
	if err != nil {
		// Check if it's a "not found" error
		errStr := err.Error()
		if strings.Contains(errStr, "NotFound") || strings.Contains(errStr, "404") || strings.Contains(errStr, "NoSuchKey") {
			return false, nil
		}
		return false, fmt.Errorf("head object failed: %w", err)
	}

	return true, nil
}

// GenerateDocumentKey creates a storage key for a document
// Format: {projectId}/{orgId}/{uuid}-{sanitized_filename}
// If orgID is empty, format: {projectId}/{uuid}-{sanitized_filename}
func GenerateDocumentKey(projectID, orgID, filename string) string {
	sanitized := SanitizeFilename(filename)
	id := uuid.New().String()
	if orgID == "" {
		return fmt.Sprintf("%s/%s-%s", projectID, id, sanitized)
	}
	return fmt.Sprintf("%s/%s/%s-%s", projectID, orgID, id, sanitized)
}

// GenerateDocumentImageKey names an extracted image under a stable,
// project-namespaced prefix. The content hash makes the key deterministic, so a
// retried parse overwrites the same object instead of orphaning a second copy.
func GenerateDocumentImageKey(projectID, orgID, documentID, sha256, ext string) string {
	if ext == "" {
		ext = ".bin"
	}
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	name := sha256 + ext
	if orgID == "" {
		return fmt.Sprintf("%s/images/%s/%s", projectID, documentID, name)
	}
	return fmt.Sprintf("%s/%s/images/%s/%s", projectID, orgID, documentID, name)
}

// SanitizeFilename cleans a filename for storage. Non-ASCII and special characters
// are replaced with underscores. The file extension is always preserved so that
// unicode-only basenames (e.g. "документ.pdf") produce a valid name ("unnamed.pdf")
// rather than losing all identity.
func SanitizeFilename(filename string) string {
	if filename == "" {
		return "unnamed"
	}

	ext := strings.ToLower(filepath.Ext(filename))
	base := strings.TrimSuffix(filename, filepath.Ext(filename))

	// Replace special characters with underscores
	re := regexp.MustCompile(`[^a-zA-Z0-9._-]`)
	sanitized := re.ReplaceAllString(base, "_")

	// Collapse multiple underscores
	re = regexp.MustCompile(`_{2,}`)
	sanitized = re.ReplaceAllString(sanitized, "_")

	// Trim leading/trailing underscores
	sanitized = strings.Trim(sanitized, "_")

	// Lowercase
	sanitized = strings.ToLower(sanitized)

	// Limit length (reserve room for extension)
	maxBase := 200 - len(ext)
	if maxBase < 1 {
		maxBase = 1
	}
	if len(sanitized) > maxBase {
		sanitized = sanitized[:maxBase]
	}

	if sanitized == "" {
		sanitized = "unnamed"
	}

	return sanitized + ext
}

// GetSignedDownloadURLOptions configures a signed download URL
type GetSignedDownloadURLOptions struct {
	ExpiresIn                  time.Duration
	ResponseContentDisposition string
}

// GetSignedDownloadURL generates a presigned URL for downloading an object
func (s *Service) GetSignedDownloadURL(ctx context.Context, key string, opts GetSignedDownloadURLOptions) (string, error) {
	if !s.Enabled() {
		return "", fmt.Errorf("storage service not enabled")
	}

	if opts.ExpiresIn == 0 {
		opts.ExpiresIn = time.Hour // Default 1 hour expiration
	}

	input := &s3.GetObjectInput{
		Bucket: aws.String(s.bucketDocuments),
		Key:    aws.String(key),
	}

	if opts.ResponseContentDisposition != "" {
		input.ResponseContentDisposition = aws.String(opts.ResponseContentDisposition)
	}

	presignedReq, err := s.presignClient.PresignGetObject(ctx, input, func(po *s3.PresignOptions) {
		po.Expires = opts.ExpiresIn
	})
	if err != nil {
		s.log.Error("failed to generate presigned URL",
			slog.String("key", key),
			logger.Error(err),
		)
		return "", fmt.Errorf("presign failed: %w", err)
	}

	s.log.Debug("presigned URL generated",
		slog.String("key", key),
		slog.Duration("expires", opts.ExpiresIn),
	)

	return presignedReq.URL, nil
}

func (s *Service) EnsureBucket(ctx context.Context, bucket string) error {
	if !s.Enabled() {
		return fmt.Errorf("storage service not enabled")
	}
	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(bucket),
	})
	if err == nil {
		return nil
	}
	errStr := err.Error()
	if strings.Contains(errStr, "NoSuchBucket") || strings.Contains(errStr, "404") || strings.Contains(errStr, "NotFound") {
		_, createErr := s.client.CreateBucket(ctx, &s3.CreateBucketInput{
			Bucket: aws.String(bucket),
		})
		if createErr != nil {
			return fmt.Errorf("create bucket %q: %w", bucket, createErr)
		}
		s.log.Info("created bucket", slog.String("bucket", bucket))
		return nil
	}
	return fmt.Errorf("head bucket %q: %w", bucket, err)
}

func (s *Service) UploadToBucket(ctx context.Context, bucket, key string, data io.Reader, size int64, opts UploadOptions) (*UploadResult, error) {
	if !s.Enabled() {
		return nil, fmt.Errorf("storage service not enabled")
	}
	if size < 0 {
		f, n, err := s.spoolToTemp(data)
		if err != nil {
			return nil, fmt.Errorf("spool upload to temp: %w", err)
		}
		defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
		data, size = f, n
	}
	input := &s3.PutObjectInput{
		Bucket:        aws.String(bucket),
		Key:           aws.String(key),
		Body:          data,
		ContentLength: aws.Int64(size),
	}
	if opts.ContentType != "" {
		input.ContentType = aws.String(opts.ContentType)
	}
	if opts.ContentDisposition != "" {
		input.ContentDisposition = aws.String(opts.ContentDisposition)
	}
	result, err := s.client.PutObject(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("upload to bucket %q key %q: %w", bucket, key, err)
	}
	etag := ""
	if result.ETag != nil {
		etag = strings.Trim(*result.ETag, "\"")
	}
	return &UploadResult{
		Key:    key,
		Bucket: bucket,
		ETag:   etag,
		Size:   size,
	}, nil
}

func (s *Service) DeleteFromBucket(ctx context.Context, bucket, key string) error {
	if !s.Enabled() {
		return fmt.Errorf("storage service not enabled")
	}
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("delete from bucket %q key %q: %w", bucket, key, err)
	}
	return nil
}

func (s *Service) ListBucket(ctx context.Context, bucket, prefix string) ([]string, error) {
	if !s.Enabled() {
		return nil, fmt.Errorf("storage service not enabled")
	}
	var keys []string
	paginator := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list bucket %q: %w", bucket, err)
		}
		for _, obj := range page.Contents {
			if obj.Key != nil {
				keys = append(keys, *obj.Key)
			}
		}
	}
	return keys, nil
}

func (s *Service) GetSignedDownloadURLFromBucket(ctx context.Context, bucket, key string, opts GetSignedDownloadURLOptions) (string, error) {
	if !s.Enabled() {
		return "", fmt.Errorf("storage service not enabled")
	}
	if opts.ExpiresIn == 0 {
		opts.ExpiresIn = time.Hour
	}
	input := &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	}
	if opts.ResponseContentDisposition != "" {
		input.ResponseContentDisposition = aws.String(opts.ResponseContentDisposition)
	}
	presignedReq, err := s.presignClient.PresignGetObject(ctx, input, func(po *s3.PresignOptions) {
		po.Expires = opts.ExpiresIn
	})
	if err != nil {
		return "", fmt.Errorf("presign bucket %q key %q: %w", bucket, key, err)
	}
	return presignedReq.URL, nil
}
