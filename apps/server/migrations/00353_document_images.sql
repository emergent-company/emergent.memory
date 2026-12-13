-- +goose Up
-- +goose StatementBegin
-- Images extracted from ingested documents (figures, diagrams, scans, photos).
-- The object store holds the bytes; this table holds provenance and the storage
-- key. Embeddings are deliberately a separate table (added later) so pixel
-- storage does not depend on an image-embedding model being configured.
--
-- organization_id is nullable: a parsing job carries it when the upload path
-- knew it, but source-synced documents and older jobs may not. Project scoping
-- is enforced on project_id, which is always present.
CREATE TABLE IF NOT EXISTS kb.document_images (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid REFERENCES kb.orgs(id) ON DELETE CASCADE,
    project_id      uuid NOT NULL REFERENCES kb.projects(id) ON DELETE CASCADE,
    document_id     uuid NOT NULL REFERENCES kb.documents(id) ON DELETE CASCADE,
    page_number     integer,
    kind            text NOT NULL DEFAULT 'figure'
                    CHECK (kind IN ('figure', 'page_render', 'upload')),
    mime_type       text NOT NULL,
    storage_key     text NOT NULL,
    byte_size       bigint NOT NULL CHECK (byte_size > 0),
    width           integer,
    height          integer,
    sha256          text NOT NULL,
    bbox            jsonb,
    metadata        jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at      timestamptz NOT NULL DEFAULT current_timestamp,
    -- The same figure can be extracted twice from one document (e.g. a retried
    -- parse); the content hash collapses those rows. Across documents the same
    -- bytes are legitimately separate rows.
    CONSTRAINT document_images_document_sha_key UNIQUE (document_id, sha256)
);

-- Document image listings are "all images of this document, ordered by page".
CREATE INDEX IF NOT EXISTS idx_document_images_document_page
    ON kb.document_images (document_id, page_number);
-- Project-scoped reads and deletes.
CREATE INDEX IF NOT EXISTS idx_document_images_project
    ON kb.document_images (project_id);

COMMENT ON TABLE kb.document_images IS
    'Images extracted from an ingested document; bytes live in object storage under storage_key';
COMMENT ON COLUMN kb.document_images.sha256 IS
    'sha256 of the image bytes, used to dedupe repeated extraction of the same document';
COMMENT ON COLUMN kb.document_images.page_number IS
    '1-based page the image came from, when the extractor reports one';
COMMENT ON COLUMN kb.document_images.kind IS
    'figure = embedded image/figure, page_render = rasterised page, upload = client-supplied image';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS kb.document_images;
-- +goose StatementEnd
