-- +goose Up

-- Band 3 of duplicate discovery (issue #1866) emits `similar_same_type` pairs:
-- near-duplicate names within one type (`Ignis` vs `Ignis Burner`,
-- `Plant 7` vs `Plant 07`, a typo, a legal suffix). kb.consolidation_pairs
-- already accepts the band and carries the `similarity` column; what band 3
-- needs from the schema is a lexical prefilter next to the vector kNN, because
-- the embedding neighbour query alone would propose semantically-similar but
-- genuinely distinct things.
--
-- pg_trgm supplies the `%` trigram-similarity operator (and `similarity()`)
-- used to gate candidates before the (cheap) vector distance check. No GIN
-- index is built: the query walks a bounded set of anchors and takes the
-- `LIMIT k` nearest neighbours through the existing embedding_v2 HNSW index,
-- so the lexical predicate filters those k rows rather than driving a table
-- scan. Creating the extension only keeps a deployment from failing the whole
-- discovery run on a missing operator.
CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;

-- The band-3 anchor walk is bounded per run, so it needs a watermark: without
-- one, a capped pass would re-examine the same first objects every hour and
-- near-duplicates in the tail of a large corpus would never be discovered.
-- similar_anchor_cursor is the last canonical_id examined in the current sweep
-- (NULL = the sweep wrapped and the next run starts from the beginning).
CREATE TABLE IF NOT EXISTS kb.consolidation_discovery_state (
    project_id            uuid        PRIMARY KEY REFERENCES kb.projects (id) ON DELETE CASCADE,
    similar_anchor_cursor uuid,
    updated_at            timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE kb.consolidation_discovery_state IS
    'Per-project watermark for the bounded band-3 (similar_same_type) anchor walk.';

-- +goose Down
DROP TABLE IF EXISTS kb.consolidation_discovery_state;
-- The extension is shared with any future lexical query and is not ours to
-- drop; the rest of the Up migration is additive and safe to leave in place.
