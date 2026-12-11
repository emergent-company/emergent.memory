package extraction

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/embeddings"
	"github.com/emergent-company/emergent.memory/pkg/embeddings/vertex"
)

// These tests pin the image leg of the embedding sweep (issue #2002): stored
// document images are embedded when — and only when — the project's model takes
// image input, one embedding covers every row holding the same bytes, and a
// text-only model is skipped rather than counted as a failure.
//
// They run against a throwaway database (TEST_DATABASE_URL + REQUIRE_DB) and
// skip cleanly when none is available.

// fakeImageStore serves fixed bytes per storage key.
type fakeImageStore struct {
	objects map[string][]byte
}

func (f *fakeImageStore) Download(_ context.Context, key string) (io.ReadCloser, error) {
	data, ok := f.objects[key]
	if !ok {
		return nil, fmt.Errorf("object %s not found", key)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// imageRecordingEmbedder is an EmbeddingService that also implements the image
// leg, recording what it was asked to embed.
type imageRecordingEmbedder struct {
	batchRecordingEmbedder

	mu     sync.Mutex
	images [][]byte
	mimes  []string
	err    error
}

func (e *imageRecordingEmbedder) EmbedImageWithUsage(_ context.Context, data []byte, mimeType string) (*vertex.EmbedResult, error) {
	e.mu.Lock()
	e.images = append(e.images, data)
	e.mimes = append(e.mimes, mimeType)
	e.mu.Unlock()
	if e.err != nil {
		return nil, e.err
	}
	return &vertex.EmbedResult{
		Embedding: make([]float32, 768),
		Model:     "gemini-embedding-2-preview",
		Provider:  "googleai",
	}, nil
}

func (e *imageRecordingEmbedder) calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.images)
}

// seedSweepDocument inserts the document an image row must reference.
func seedSweepDocument(t *testing.T, ctx context.Context, db bun.IDB, projectID string) string {
	t.Helper()
	docID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.documents (id, project_id, filename, created_at, updated_at)
		VALUES (?, ?, 'report.pdf', now(), now())`, docID, projectID).Exec(ctx)
	require.NoError(t, err)
	return docID
}

// seedSweepImage inserts one document image row with a NULL embedding.
func seedSweepImage(t *testing.T, ctx context.Context, db bun.IDB, projectID, docID, sha, storageKey string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.document_images
		(id, project_id, document_id, mime_type, storage_key, byte_size, sha256)
		VALUES (?, ?, ?, 'image/png', ?, 4, ?)`,
		id, projectID, docID, storageKey, sha).Exec(ctx)
	require.NoError(t, err)
	return id
}

// seedSweepProviderEmbedding configures the provider-credential fallback: no
// project_model_config row, one provider credential naming the embedding model.
func seedSweepProviderEmbedding(t *testing.T, ctx context.Context, db bun.IDB, projectID, model string) {
	t.Helper()
	_, err := db.NewRaw(`INSERT INTO kb.project_provider_configs
		(project_id, provider, slug, encrypted_credential, encryption_nonce, embedding_model)
		VALUES (?, 'google', 'google', '\x00'::bytea, '\x00'::bytea, ?)`, projectID, model).Exec(ctx)
	require.NoError(t, err)
}

// imageEmbeddingState reads back one image row's embedding presence.
func imageEmbeddingState(t *testing.T, ctx context.Context, db bun.IDB, imageID string) (hasVector bool, model *string) {
	t.Helper()
	var row struct {
		Embedded bool    `bun:"embedded"`
		Model    *string `bun:"embedding_model"`
	}
	err := db.NewRaw(`SELECT embedding IS NOT NULL AS embedded, embedding_model
		FROM kb.document_images WHERE id = ?`, imageID).Scan(ctx, &row)
	require.NoError(t, err)
	return row.Embedded, row.Model
}

// TestEmbeddingSweepWorker_EmbedsImagesForMultimodalProjects proves the sweep
// embeds images only for projects whose model takes image input, deduplicates
// identical bytes within a project, and stops as soon as the backlog is empty.
func TestEmbeddingSweepWorker_EmbedsImagesForMultimodalProjects(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)

	// Multimodal project via project_model_config (the precedence path).
	multiProject := seedEmbeddingProject(t, ctx, db)
	_, err := db.NewRaw(`INSERT INTO kb.project_model_config (project_id, embedding_model)
		VALUES (?, 'gemini-embedding-2-preview')`, multiProject).Exec(ctx)
	require.NoError(t, err)
	multiDoc := seedSweepDocument(t, ctx, db, multiProject)
	multiDoc2 := seedSweepDocument(t, ctx, db, multiProject)

	// Multimodal project via the provider-credential fallback (no model config).
	fallbackProject := seedEmbeddingProject(t, ctx, db)
	seedSweepProviderEmbedding(t, ctx, db, fallbackProject, "gemini-embedding-2")
	fallbackDoc := seedSweepDocument(t, ctx, db, fallbackProject)

	// Text-only project: valid configuration, no image leg.
	textProject := seedEmbeddingProject(t, ctx, db)
	seedSweepModelConfig(t, ctx, db, textProject)
	textDoc := seedSweepDocument(t, ctx, db, textProject)

	// Two rows in one project share bytes (same figure in two documents); one
	// of them must be embedded and the vector fanned out to its sibling.
	sharedA := seedSweepImage(t, ctx, db, multiProject, multiDoc, "sha-shared", "key-shared-a")
	sharedB := seedSweepImage(t, ctx, db, multiProject, multiDoc2, "sha-shared", "key-shared-b")
	solo := seedSweepImage(t, ctx, db, multiProject, multiDoc, "sha-solo", "key-solo")
	fallback := seedSweepImage(t, ctx, db, fallbackProject, fallbackDoc, "sha-fallback", "key-fallback")
	textOnly := seedSweepImage(t, ctx, db, textProject, textDoc, "sha-text", "key-text")

	store := &fakeImageStore{objects: map[string][]byte{
		"key-shared-a": []byte("png-a"),
		"key-shared-b": []byte("png-a"),
		"key-solo":     []byte("png-b"),
		"key-fallback": []byte("png-c"),
		"key-text":     []byte("png-d"),
	}}
	emb := &imageRecordingEmbedder{}
	worker := newSweepWorker(db, emb, DefaultEmbeddingSweepConfig()).WithImageSource(store)

	embedded, failures := worker.sweepImages(ctx)
	require.Zero(t, failures)
	assert.Equal(t, 3, embedded, "two distinct images in the multimodal project plus one in the fallback project")
	assert.Equal(t, 3, emb.calls(), "identical bytes in one project must cost one embedding")

	// Both rows sharing the hash carry the vector, and so does the distinct image.
	for _, id := range []string{sharedA, sharedB, solo, fallback} {
		hasVector, model := imageEmbeddingState(t, ctx, db, id)
		assert.True(t, hasVector, "image %s must be embedded", id)
		require.NotNil(t, model)
		assert.Equal(t, "gemini-embedding-2-preview", *model, "the producing model is recorded so a model change can be detected")
	}
	hasVector, _ := imageEmbeddingState(t, ctx, db, textOnly)
	assert.False(t, hasVector, "a text-only project's images must never be sent to the image endpoint")

	// The backfill is complete: a second sweep finds no work and spends nothing.
	embedded, failures = worker.sweepImages(ctx)
	assert.Zero(t, embedded)
	assert.Zero(t, failures)
	assert.Equal(t, 3, emb.calls(), "a completed backfill must not re-embed anything")
}

// TestEmbeddingSweepWorker_ImageUnsupportedModelIsNotAFailure pins that a model
// which passed the SQL filter but rejects image input (configuration race, or a
// future text-only point release) leaves the row NULL and is not counted as a
// sweep failure, so the sweep does not report an error every 30 seconds.
func TestEmbeddingSweepWorker_ImageUnsupportedModelIsNotAFailure(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)
	projectID := seedEmbeddingProject(t, ctx, db)
	_, err := db.NewRaw(`INSERT INTO kb.project_model_config (project_id, embedding_model)
		VALUES (?, 'gemini-embedding-2-preview')`, projectID).Exec(ctx)
	require.NoError(t, err)
	docID := seedSweepDocument(t, ctx, db, projectID)
	imageID := seedSweepImage(t, ctx, db, projectID, docID, "sha-x", "key-x")

	emb := &imageRecordingEmbedder{err: fmt.Errorf("%w: text-only", embeddings.ErrImageEmbeddingsUnsupported)}
	store := &fakeImageStore{objects: map[string][]byte{"key-x": []byte("png-x")}}
	worker := newSweepWorker(db, emb, DefaultEmbeddingSweepConfig()).WithImageSource(store)

	embedded, failures := worker.sweepImages(ctx)
	assert.Zero(t, embedded)
	assert.Zero(t, failures, "an unsupported model is a configuration choice, not a sweep error")
	assert.Equal(t, 1, emb.calls())

	hasVector, _ := imageEmbeddingState(t, ctx, db, imageID)
	assert.False(t, hasVector, "no vector may be stored when the model cannot embed images")
}

// TestEmbeddingSweepWorker_ImageReadFailureIsIsolated proves one unreadable
// object does not stop the rest of the batch and leaves its row for a later
// sweep.
func TestEmbeddingSweepWorker_ImageReadFailureIsIsolated(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)
	projectID := seedEmbeddingProject(t, ctx, db)
	_, err := db.NewRaw(`INSERT INTO kb.project_model_config (project_id, embedding_model)
		VALUES (?, 'gemini-embedding-2-preview')`, projectID).Exec(ctx)
	require.NoError(t, err)
	docID := seedSweepDocument(t, ctx, db, projectID)
	missing := seedSweepImage(t, ctx, db, projectID, docID, "sha-missing", "key-missing")
	present := seedSweepImage(t, ctx, db, projectID, docID, "sha-present", "key-present")

	emb := &imageRecordingEmbedder{}
	store := &fakeImageStore{objects: map[string][]byte{"key-present": []byte("png-present")}}
	worker := newSweepWorker(db, emb, DefaultEmbeddingSweepConfig()).WithImageSource(store)

	embedded, failures := worker.sweepImages(ctx)
	assert.Equal(t, 1, embedded)
	assert.Equal(t, 1, failures, "the unreadable object is reported as a failure")

	hasVector, _ := imageEmbeddingState(t, ctx, db, present)
	assert.True(t, hasVector, "the readable image must still be embedded")
	hasVector, _ = imageEmbeddingState(t, ctx, db, missing)
	assert.False(t, hasVector, "the unreadable image stays NULL for a later sweep")
}

// TestEmbeddingSweepWorker_ImageLegInertWithoutStorage pins that a worker built
// without an object store does not attempt the image leg at all.
func TestEmbeddingSweepWorker_ImageLegInertWithoutStorage(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)
	projectID := seedEmbeddingProject(t, ctx, db)
	_, err := db.NewRaw(`INSERT INTO kb.project_model_config (project_id, embedding_model)
		VALUES (?, 'gemini-embedding-2-preview')`, projectID).Exec(ctx)
	require.NoError(t, err)
	docID := seedSweepDocument(t, ctx, db, projectID)
	seedSweepImage(t, ctx, db, projectID, docID, "sha-none", "key-none")

	emb := &imageRecordingEmbedder{}
	worker := newSweepWorker(db, emb, DefaultEmbeddingSweepConfig())

	embedded, failures := worker.sweepImages(ctx)
	assert.Zero(t, embedded)
	assert.Zero(t, failures)
	assert.Zero(t, emb.calls())
}

// TestEmbeddingSweepWorker_ImageQueryToleratesEmptyTable guards the raw SQL
// against a schema drift that only a query can reveal: the sweep must find no
// work (not error) when no image exists.
func TestEmbeddingSweepWorker_ImageQueryToleratesEmptyTable(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)
	worker := newSweepWorker(db, &imageRecordingEmbedder{}, DefaultEmbeddingSweepConfig()).
		WithImageSource(&fakeImageStore{objects: map[string][]byte{}})

	embedded, failures := worker.sweepImages(ctx)
	assert.Zero(t, embedded)
	assert.Zero(t, failures)
}
