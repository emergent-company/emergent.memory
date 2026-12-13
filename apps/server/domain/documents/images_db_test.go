package documents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/storage"
	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// fakeImageStorage records uploads and deletes so the persist/reap paths can be
// asserted without S3.
type fakeImageStorage struct {
	enabled     bool
	uploads     map[string][]byte
	deletedKeys []string
}

func (f *fakeImageStorage) Enabled() bool { return f.enabled }

func (f *fakeImageStorage) Upload(_ context.Context, key string, data io.Reader, _ int64, _ storage.UploadOptions) (*storage.UploadResult, error) {
	b, err := io.ReadAll(data)
	if err != nil {
		return nil, err
	}
	if f.uploads == nil {
		f.uploads = map[string][]byte{}
	}
	f.uploads[key] = b
	return &storage.UploadResult{Key: key}, nil
}

func (f *fakeImageStorage) GetSignedDownloadURL(_ context.Context, key string, _ storage.GetSignedDownloadURLOptions) (string, error) {
	return "https://signed.example/" + key, nil
}

func (f *fakeImageStorage) Delete(_ context.Context, key string) error {
	f.deletedKeys = append(f.deletedKeys, key)
	return nil
}

// TestImageServicePersistDedupesByContentHash covers the retried-parse case: the
// same figure extracted twice must produce one row and one object upload.
func TestImageServicePersistDedupesByContentHash(t *testing.T) {
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "documents_images_persist_dedupe")
	defer tdb.Close()
	db := tdb.GetDB()

	projectID := seedUploaderProject(t, ctx, db)
	docID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.documents (id, project_id, filename, created_at, updated_at)
		VALUES (?, ?, 'scan.png', now(), now())`, docID, projectID).Exec(ctx)
	require.NoError(t, err)

	fake := &fakeImageStorage{enabled: true}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := NewImageService(NewImageRepository(db, log), fake, log)

	data := []byte("\x89PNG\r\n\x1a\nnot-a-real-image-but-bytes")
	inputs := []ImageInput{
		{Page: 3, MIMEType: "image/png", Data: data},
		{Page: 3, MIMEType: "image/png", Data: data}, // same figure repeated
	}

	n, err := svc.PersistExtracted(ctx, "", projectID, docID, inputs)
	require.NoError(t, err)
	require.Equal(t, 1, n, "repeated bytes in one parse must collapse to one row")

	// A retried parse sees the existing hash and uploads nothing, but must still
	// report the image as present: the worker uses this count to decide that an
	// image-only document is not an empty parse (#2002).
	n, err = svc.PersistExtracted(ctx, "", projectID, docID, inputs)
	require.NoError(t, err)
	require.Equal(t, 1, n, "a retried parse must still report the image as available")
	require.Len(t, fake.uploads, 1, "dedupe must prevent a second object upload")

	images, err := svc.ListByDocument(ctx, projectID, docID)
	require.NoError(t, err)
	require.Len(t, images, 1)

	img := images[0]
	require.Equal(t, ImageKindFigure, img.Kind)
	require.Equal(t, "image/png", img.MimeType)
	require.Equal(t, int64(len(data)), img.ByteSize)
	require.NotNil(t, img.PageNumber)
	require.Equal(t, 3, *img.PageNumber)
	sum := sha256.Sum256(data)
	require.Equal(t, hex.EncodeToString(sum[:]), img.SHA256)
	require.Contains(t, fake.uploads, img.StorageKey)
	require.Equal(t, data, fake.uploads[img.StorageKey])
	require.Contains(t, img.StorageKey, "/images/"+docID+"/")
}

// TestImageServiceSignedURL ensures the URL is minted for the stored key and a
// cross-project read cannot reach another project's image.
func TestImageServiceSignedURL(t *testing.T) {
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "documents_images_signed_url")
	defer tdb.Close()
	db := tdb.GetDB()

	projectID := seedUploaderProject(t, ctx, db)
	otherProjectID := seedUploaderProject(t, ctx, db)
	docID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.documents (id, project_id, filename, created_at, updated_at)
		VALUES (?, ?, 'figure.jpg', now(), now())`, docID, projectID).Exec(ctx)
	require.NoError(t, err)

	fake := &fakeImageStorage{enabled: true}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := NewImageService(NewImageRepository(db, log), fake, log)

	_, err = svc.PersistExtracted(ctx, "", projectID, docID, []ImageInput{{Page: 1, MIMEType: "image/jpeg", Data: []byte("jpeg-bytes")}})
	require.NoError(t, err)
	images, err := svc.ListByDocument(ctx, projectID, docID)
	require.NoError(t, err)
	require.Len(t, images, 1)

	url, err := svc.SignedURL(ctx, projectID, docID, images[0].ID)
	require.NoError(t, err)
	require.Equal(t, "https://signed.example/"+images[0].StorageKey, url)

	_, err = svc.SignedURL(ctx, otherProjectID, docID, images[0].ID)
	require.Error(t, err, "a project must not read another project's image")

	otherImages, err := svc.ListByDocument(ctx, otherProjectID, docID)
	require.NoError(t, err)
	require.Empty(t, otherImages, "listing another project's document must return nothing")

	_, err = svc.PersistExtracted(ctx, "", otherProjectID, docID, []ImageInput{{Data: []byte("other-bytes")}})
	require.Error(t, err, "a mismatched (project, document) pair must be refused")
}

// TestImageServiceRequiresStorage pins the failure mode when object storage is
// not configured: no row is written and the caller gets an error it can log.
func TestImageServiceRequiresStorage(t *testing.T) {
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "documents_images_storage_disabled")
	defer tdb.Close()
	db := tdb.GetDB()

	projectID := seedUploaderProject(t, ctx, db)
	docID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.documents (id, project_id, filename, created_at, updated_at)
		VALUES (?, ?, 'figure.png', now(), now())`, docID, projectID).Exec(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := NewImageService(NewImageRepository(db, log), &fakeImageStorage{enabled: false}, log)

	n, err := svc.PersistExtracted(ctx, "", projectID, docID, []ImageInput{{Data: []byte("bytes")}})
	require.Error(t, err)
	require.Zero(t, n)

	images, err := svc.ListByDocument(ctx, projectID, docID)
	require.NoError(t, err)
	require.Empty(t, images)
}

// TestImageServicePersistsUploadKind covers an image upload: when the document
// is itself an image, the original bytes are stored with kind 'upload' so a
// photo with thin OCR text is still retrievable visually.
func TestImageServicePersistsUploadKind(t *testing.T) {
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "documents_images_upload_kind")
	defer tdb.Close()
	db := tdb.GetDB()

	projectID := seedUploaderProject(t, ctx, db)
	docID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.documents (id, project_id, filename, created_at, updated_at)
		VALUES (?, ?, 'photo.jpg', now(), now())`, docID, projectID).Exec(ctx)
	require.NoError(t, err)

	fake := &fakeImageStorage{enabled: true}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := NewImageService(NewImageRepository(db, log), fake, log)

	_, err = svc.PersistExtracted(ctx, "", projectID, docID, []ImageInput{{
		Page:     1,
		MIMEType: "image/jpeg",
		Data:     []byte("original-photo-bytes"),
		Kind:     ImageKindUpload,
	}})
	require.NoError(t, err)

	images, err := svc.ListByDocument(ctx, projectID, docID)
	require.NoError(t, err)
	require.Len(t, images, 1)
	require.Equal(t, ImageKindUpload, images[0].Kind)
}

// TestImageServiceRejectsActiveContent covers the upload path's choke point: an
// SVG upload (or any bytes that are markup) must be neither stored nor served,
// whatever MIME type the client claims. Before this guard an upload-kind image
// kept the client's Content-Type verbatim and the signed URL served active
// content from the storage origin.
func TestImageServiceRejectsActiveContent(t *testing.T) {
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "documents_images_active_content")
	defer tdb.Close()
	db := tdb.GetDB()

	projectID := seedUploaderProject(t, ctx, db)
	docID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.documents (id, project_id, filename, created_at, updated_at)
		VALUES (?, ?, 'diagram.svg', now(), now())`, docID, projectID).Exec(ctx)
	require.NoError(t, err)

	fake := &fakeImageStorage{enabled: true}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := NewImageService(NewImageRepository(db, log), fake, log)

	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	raster := []byte("\x89PNG\r\n\x1a\nsafe-raster-bytes")
	n, err := svc.PersistExtracted(ctx, "", projectID, docID, []ImageInput{
		{Page: 1, MIMEType: "image/svg+xml", Data: svg, Kind: ImageKindUpload},
		{Page: 1, MIMEType: "image/svg+xml; charset=utf-8", Data: svg, Kind: ImageKindUpload},
		{Page: 1, MIMEType: "image/png", Data: svg, Kind: ImageKindUpload}, // markup behind a raster type
		{Page: 1, MIMEType: "image/png", Data: raster, Kind: ImageKindUpload},
	})
	require.NoError(t, err)
	require.Equal(t, 1, n, "only the raster image may be stored")
	require.Len(t, fake.uploads, 1)

	images, err := svc.ListByDocument(ctx, projectID, docID)
	require.NoError(t, err)
	require.Len(t, images, 1)
	require.Equal(t, "image/png", images[0].MimeType)
	require.Equal(t, ImageKindUpload, images[0].Kind)
	for key := range fake.uploads {
		require.NotContains(t, key, ".svg")
	}
}

// TestDocumentDeleteReapsImageObjects covers the object-store half of delete:
// the rows cascade with the document, but the bytes need an explicit delete and
// the keys are unrecoverable once the rows are gone.
func TestDocumentDeleteReapsImageObjects(t *testing.T) {
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "documents_images_delete_reap")
	defer tdb.Close()
	db := tdb.GetDB()

	projectID := seedUploaderProject(t, ctx, db)
	docID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.documents (id, project_id, filename, created_at, updated_at)
		VALUES (?, ?, 'diagram.png', now(), now())`, docID, projectID).Exec(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	fake := &fakeImageStorage{enabled: true}
	imagesSvc := NewImageService(NewImageRepository(db, log), fake, log)
	docsSvc := NewService(NewRepository(db, log), log)
	docsSvc.WithImageService(imagesSvc)

	_, err = imagesSvc.PersistExtracted(ctx, "", projectID, docID, []ImageInput{{Page: 2, MIMEType: "image/png", Data: []byte("diagram-bytes")}})
	require.NoError(t, err)
	stored, err := imagesSvc.ListByDocument(ctx, projectID, docID)
	require.NoError(t, err)
	require.Len(t, stored, 1)

	_, err = docsSvc.Delete(ctx, projectID, docID)
	require.NoError(t, err)

	require.Equal(t, []string{stored[0].StorageKey}, fake.deletedKeys, "the image object must be deleted with its document")

	var remaining int
	require.NoError(t, db.NewSelect().
		TableExpr("kb.document_images").
		ColumnExpr("count(*)").
		Where("document_id = ?", docID).
		Scan(ctx, &remaining))
	require.Zero(t, remaining, "image rows must cascade with the document")
}

// TestImageServicePersistStoresClassification covers the parser's image facets
// (migration 00355): a classified image keeps its kind, confidence, figure
// cluster and caption, and a kind outside the closed vocabulary is dropped
// rather than allowed to fail the insert and cost the document its image.
func TestImageServicePersistStoresClassification(t *testing.T) {
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "documents_images_classification")
	defer tdb.Close()
	db := tdb.GetDB()

	projectID := seedUploaderProject(t, ctx, db)
	docID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.documents (id, project_id, filename, created_at, updated_at)
		VALUES (?, ?, 'diagrams.pdf', now(), now())`, docID, projectID).Exec(ctx)
	require.NoError(t, err)

	fake := &fakeImageStorage{enabled: true}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := NewImageService(NewImageRepository(db, log), fake, log)

	cluster := 7
	n, err := svc.PersistExtracted(ctx, "", projectID, docID, []ImageInput{{
		Page:           4,
		MIMEType:       "image/png",
		Data:           []byte("classified-bytes"),
		ImageKind:      "diagram",
		KindConfidence: 0.87,
		ClusterID:      &cluster,
		Caption:        "A billing service calling a payment gateway",
	}})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	images, err := svc.ListByDocument(ctx, projectID, docID)
	require.NoError(t, err)
	require.Len(t, images, 1)
	img := images[0]
	require.Equal(t, "diagram", img.ImageKind)
	require.NotNil(t, img.KindConfidence)
	require.InDelta(t, 0.87, float64(*img.KindConfidence), 1e-6)
	require.NotNil(t, img.ClusterID)
	require.Equal(t, cluster, *img.ClusterID)
	require.Equal(t, "A billing service calling a payment gateway", img.Caption)
	require.Nil(t, img.EmbeddedAt, "the parser stores the image; the embedding sweep fills the vector later")

	// A parser that reports a kind this build does not know must not lose the
	// image to the CHECK constraint.
	n, err = svc.PersistExtracted(ctx, "", projectID, docID, []ImageInput{{
		Page:      5,
		MIMEType:  "image/png",
		Data:      []byte("unknown-kind-bytes"),
		ImageKind: "hologram",
	}})
	require.NoError(t, err)
	require.Equal(t, 1, n, "the call reports the images in this parse, not the document total")

	images, err = svc.ListByDocument(ctx, projectID, docID)
	require.NoError(t, err)
	require.Len(t, images, 2)
	stored := images[1]
	require.Empty(t, stored.ImageKind, "an unrecognised kind is dropped, not stored")
	require.Nil(t, stored.KindConfidence, "confidence without a kind is meaningless")
	require.Nil(t, stored.ClusterID)
}
