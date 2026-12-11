-- +goose Up
-- +goose StatementBegin
-- Image embeddings and the parser's own image classification (issue #2002,
-- phase 2 "index").
--
-- 00353 said embeddings would be a separate table "added later". They are a
-- column on this table instead, because the model the project already defaults
-- to (gemini-embedding-2*, see domain/provider/service.go) embeds text and
-- images into the *same* space and dimension: one 768-dim column keeps
-- text->image and image->image comparable with kb.chunks.embedding, with no
-- second dimension, index family or cross-space fusion. A project whose model
-- is text-only simply leaves the column NULL, which is why it is nullable.
--
-- caption is populated by Xberg's VLM captioning post-processor, which is an
-- Xberg-deployment setting, not a per-request one; it stays NULL when that
-- plugin is off. image_kind/kind_confidence/cluster_id come from classification,
-- which this server does request per parse (images.classify).
ALTER TABLE kb.document_images
    ADD COLUMN IF NOT EXISTS caption         text,
    ADD COLUMN IF NOT EXISTS image_kind      text,
    ADD COLUMN IF NOT EXISTS kind_confidence real,
    ADD COLUMN IF NOT EXISTS cluster_id      integer,
    ADD COLUMN IF NOT EXISTS embedding       vector(768),
    ADD COLUMN IF NOT EXISTS embedding_model text,
    ADD COLUMN IF NOT EXISTS embedded_at     timestamptz;

-- image_kind is Xberg's closed vocabulary. The CHECK keeps a future parser or
-- facet UI from relying on free-form values that classification never emits.
ALTER TABLE kb.document_images
    DROP CONSTRAINT IF EXISTS document_images_image_kind_check;
ALTER TABLE kb.document_images
    ADD CONSTRAINT document_images_image_kind_check
    CHECK (image_kind IS NULL OR image_kind IN (
        'photograph', 'diagram', 'chart', 'drawing', 'text_block',
        'decoration', 'logo', 'icon', 'tile_fragment', 'mask',
        'page_raster', 'unknown'
    ));

-- Nearest-neighbour reads for the image search leg (phase 3). A plain CREATE
-- INDEX is sufficient: the table is new (00353) and small, and this migration
-- runs before any image vector exists, so the build is instant. Parameters match
-- the other embedding indexes (migrations/00170, 00164).
-- index-concurrently-allowed: kb.document_images was created by 00353 in this same release, so an upgrade reaches this migration with at most one release of rows and the build holds no meaningful lock (a fresh install reaches it with an empty table).
CREATE INDEX IF NOT EXISTS idx_document_images_embedding_hnsw
    ON kb.document_images USING hnsw (embedding vector_cosine_ops)
    WITH (m = 16, ef_construction = 64);

-- Backfill queue: "distinct images of this project that still have no vector".
-- The sweep worker reads this shape every tick.
-- index-concurrently-allowed: same new-table argument as the HNSW index above; a partial btree on (project_id, sha256) over the same rows.
CREATE INDEX IF NOT EXISTS idx_document_images_pending_embedding
    ON kb.document_images (project_id, sha256)
    WHERE embedding IS NULL;

COMMENT ON COLUMN kb.document_images.embedding IS
    'Image embedding in the same 768-dim space as kb.chunks.embedding; NULL when the project model is text-only or the image has not been embedded yet';
COMMENT ON COLUMN kb.document_images.embedding_model IS
    'Model id that produced embedding, kept so vectors can be re-derived when the project model changes';
COMMENT ON COLUMN kb.document_images.image_kind IS
    'Xberg classification (closed vocabulary) for facets and filters';
COMMENT ON COLUMN kb.document_images.cluster_id IS
    'Xberg figure cluster: images sharing a value are tiles of one logical figure';
COMMENT ON COLUMN kb.document_images.caption IS
    'VLM caption from Xberg captioning, when that plugin is enabled on the Xberg deployment';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS kb.idx_document_images_pending_embedding;
DROP INDEX IF EXISTS kb.idx_document_images_embedding_hnsw;
ALTER TABLE kb.document_images DROP CONSTRAINT IF EXISTS document_images_image_kind_check;
ALTER TABLE kb.document_images
    DROP COLUMN IF EXISTS embedded_at,
    DROP COLUMN IF EXISTS embedding_model,
    DROP COLUMN IF EXISTS embedding,
    DROP COLUMN IF EXISTS cluster_id,
    DROP COLUMN IF EXISTS kind_confidence,
    DROP COLUMN IF EXISTS image_kind,
    DROP COLUMN IF EXISTS caption;
-- +goose StatementEnd
