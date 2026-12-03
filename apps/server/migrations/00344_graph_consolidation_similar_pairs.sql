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
-- used to gate candidates before the (cheap) vector distance check. The GIN
-- index it backs is deliberately not created: the query walks a bounded set of
-- anchors and takes the `LIMIT k` nearest neighbours through the existing
-- embedding_v2 HNSW index, so the lexical predicate filters those k rows
-- rather than driving a table scan. Creating the extension only keeps a
-- deployment from failing the whole discovery run on a missing operator.
CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;

-- +goose Down
-- The extension is shared with any future lexical query and is not ours to
-- drop; the Up migration is additive and safe to leave in place.
