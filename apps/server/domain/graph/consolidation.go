package graph

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// Duplicate consolidation: the durable queue and verdict log for object pairs
// that the write path cannot collapse on its own.
//
// Write-time identity resolution keys an object on (project_id, type, name) and
// the branch merge probe only ever searches the source object's own type, so a
// real-world thing that different documents typed differently stays two
// entities forever. Discovery (deterministic SQL, no model) materialises those
// pairs into kb.consolidation_pairs; an agent drains the queue by deciding
// `merged` (through MergeObjects) or `distinct`. The table is both the work
// queue and the record of what was already judged, which is what stops the
// same names being re-litigated every night.
const (
	// ConsolidationBandExactSameType is a pair that violates the write key: the
	// same normalised name under one type, i.e. a manual write and an extracted
	// one overlapped. It should be rare; a hit is a real defect.
	ConsolidationBandExactSameType = "exact_same_type"
	// ConsolidationBandExactCrossType is the fragmentation this queue exists for:
	// one name, several types (ignis as ProductBrand and as Burner).
	ConsolidationBandExactCrossType = "exact_cross_type"
	// ConsolidationBandSimilarSameType is the embedding pass: near-duplicate
	// names within one type (`Ignis` vs `Ignis Burner`, `Plant 7` vs `Plant 07`,
	// a typo or a legal suffix). Same-type only — a cross-type near-match is
	// almost always two real things, and exact cross-type is already band 2.
	// Emitted only when explicitly enabled (see ConsolidationSimilarityOptions),
	// because a vector pass is far more expensive than the exact-name bands.
	ConsolidationBandSimilarSameType = "similar_same_type"

	ConsolidationStatusProposed = "proposed"
	ConsolidationStatusMerged   = "merged"
	ConsolidationStatusDistinct = "distinct"
	ConsolidationStatusDeferred = "deferred"
	ConsolidationStatusStale    = "stale"
)

const (
	// DefaultConsolidationDiscoveryMaxPairs bounds one discovery run. The measured
	// cross-type fragmentation of a 1,142-document corpus was ~2,800 pairs, so the
	// cap is slack for that and a tripwire for a corpus whose naming has gone
	// wrong (thousands of pairs from one run would drown the queue).
	DefaultConsolidationDiscoveryMaxPairs = 5000
	// DefaultConsolidationQueueLimit is one queue page.
	DefaultConsolidationQueueLimit = 25
	maxConsolidationQueueLimit     = 100
)

const (
	// DefaultConsolidationSimilarityThreshold is the cosine-similarity floor for
	// a band-3 pair. Name embeddings of `Ignis` / `Ignis Burner` land well above
	// this; unrelated same-type names land well below it.
	DefaultConsolidationSimilarityThreshold = float32(0.86)
	// DefaultConsolidationSimilarityNeighbors is how many nearest neighbours the
	// per-anchor vector query keeps before the lexical prefilter decides.
	DefaultConsolidationSimilarityNeighbors = 5
	// DefaultConsolidationSimilarityMaxAnchors bounds how many embedded heads one
	// run probes, so a large corpus is walked over successive runs instead of
	// paying an O(n) vector pass in one tick. The walk resumes from a per-project
	// canonical_id watermark, which is what makes repeated capped runs reach the
	// tail of the corpus instead of re-reading its head.
	DefaultConsolidationSimilarityMaxAnchors = 2000
)

// ConsolidationPair is one row of kb.consolidation_pairs. Pair identity is the
// two canonical ids, ordered a < b, so a pair has exactly one row however it was
// discovered. Canonical ids (not row ids) are used because they survive
// re-extraction, versioning and branch merge.
type ConsolidationPair struct {
	bun.BaseModel `bun:"table:kb.consolidation_pairs,alias:cp"`

	ID               uuid.UUID      `bun:"id,pk,type:uuid,default:uuid_generate_v4()" json:"id"`
	ProjectID        uuid.UUID      `bun:"project_id,type:uuid,notnull" json:"project_id"`
	ACanonicalID     uuid.UUID      `bun:"a_canonical_id,type:uuid,notnull" json:"a_canonical_id"`
	BCanonicalID     uuid.UUID      `bun:"b_canonical_id,type:uuid,notnull" json:"b_canonical_id"`
	Band             string         `bun:"band,notnull" json:"band"`
	Similarity       *float32       `bun:"similarity" json:"similarity,omitempty"`
	NameKey          string         `bun:"name_key,notnull" json:"name_key"`
	Status           string         `bun:"status,notnull" json:"status"`
	KeepType         *string        `bun:"keep_type" json:"keep_type,omitempty"`
	Strategy         *string        `bun:"strategy" json:"strategy,omitempty"`
	Reason           *string        `bun:"reason" json:"reason,omitempty"`
	Plan             map[string]any `bun:"plan,type:jsonb" json:"plan,omitempty"`
	MergeCanonicalID *uuid.UUID     `bun:"merge_canonical_id,type:uuid" json:"merge_canonical_id,omitempty"`
	DecidedBy        *string        `bun:"decided_by" json:"decided_by,omitempty"`
	DecidedAt        *time.Time     `bun:"decided_at" json:"decided_at,omitempty"`
	AVersion         *int           `bun:"a_version" json:"a_version,omitempty"`
	BVersion         *int           `bun:"b_version" json:"b_version,omitempty"`
	AHeadUpdatedAt   *time.Time     `bun:"a_head_updated_at" json:"a_head_updated_at,omitempty"`
	BHeadUpdatedAt   *time.Time     `bun:"b_head_updated_at" json:"b_head_updated_at,omitempty"`
	CreatedAt        time.Time      `bun:"created_at,notnull" json:"created_at"`
	UpdatedAt        time.Time      `bun:"updated_at,notnull" json:"updated_at"`
}

// ConsolidationSimilarityOptions tunes the band-3 embedding pass. It is off by
// default: band 1/2 discovery is a deterministic name group query and sub-second
// on the prod corpus, whereas this pass is one vector index probe per anchor. A
// deployment enables it per project once it has measured the cost
// (pipeline_policy.consolidation.similar_enabled=true).
type ConsolidationSimilarityOptions struct {
	// Enabled turns the band-3 pass on.
	Enabled bool
	// Threshold is the cosine-similarity floor. Zero means the default.
	Threshold float32
	// Neighbors is the k of the per-anchor vector kNN. Zero means the default.
	Neighbors int
	// MaxAnchors bounds how many embedded heads one run probes. Zero means the
	// default.
	MaxAnchors int
}

func (o ConsolidationSimilarityOptions) threshold() float32 {
	if o.Threshold <= 0 || o.Threshold > 1 {
		return DefaultConsolidationSimilarityThreshold
	}
	return o.Threshold
}

func (o ConsolidationSimilarityOptions) neighbors() int {
	if o.Neighbors <= 0 {
		return DefaultConsolidationSimilarityNeighbors
	}
	return o.Neighbors
}

func (o ConsolidationSimilarityOptions) maxAnchors() int {
	if o.MaxAnchors <= 0 {
		return DefaultConsolidationSimilarityMaxAnchors
	}
	return o.MaxAnchors
}

// ConsolidationDiscoveryOptions tunes one discovery run.
type ConsolidationDiscoveryOptions struct {
	// MaxPairs bounds how many pairs this run may write, across all bands. Zero
	// uses the default. Band 1/2 discovery runs first and band 3 only spends what
	// is left, so enabling similarity can never crowd exact duplicates out of a
	// run.
	MaxPairs int
	// Similarity configures the band-3 embedding pass.
	Similarity ConsolidationSimilarityOptions
}

// ConsolidationDiscoveryResult reports what one discovery run did.
type ConsolidationDiscoveryResult struct {
	// PairsProposed counts rows this run actually wrote or reopened as
	// `proposed` (an existing proposed row whose sides are unchanged is not
	// re-written, so a second run reports zero). It is the sum of the two
	// per-band counters.
	PairsProposed int
	// PairsProposedExact is the band 1/2 share of PairsProposed.
	PairsProposedExact int
	// PairsProposedSimilar is the band 3 share of PairsProposed.
	PairsProposedSimilar int
	// PairsQueued is the project's total `proposed` backlog after the run, so a
	// driver can tell a drained queue from a run that merely added nothing.
	PairsQueued int
	// PairsStaled counts proposed rows retired because an endpoint no longer
	// exists as a live main-graph head (absorbed, deleted or re-keyed).
	PairsStaled int
}

// consolidationStaleSweep retires proposed pairs whose endpoint stopped being a
// live main-graph head. Without it the queue accumulates pairs that can never be
// decided, and the "proposed count trends to zero" signal becomes meaningless.
const consolidationStaleSweep = `
	UPDATE kb.consolidation_pairs cp
	SET status = 'stale', updated_at = now()
	WHERE cp.project_id = ?
	  AND cp.status = 'proposed'
	  AND (
		NOT EXISTS (
			SELECT 1 FROM kb.graph_objects a
			WHERE a.project_id = cp.project_id
			  AND a.canonical_id = cp.a_canonical_id
			  AND a.branch_id IS NULL
			  AND a.supersedes_id IS NULL
			  AND a.deleted_at IS NULL
		)
		OR NOT EXISTS (
			SELECT 1 FROM kb.graph_objects b
			WHERE b.project_id = cp.project_id
			  AND b.canonical_id = cp.b_canonical_id
			  AND b.branch_id IS NULL
			  AND b.supersedes_id IS NULL
			  AND b.deleted_at IS NULL
		)
	  )`

// consolidationDiscoveryInsert materialises exact-name duplicate pairs. Each
// duplicate name group is anchored on its first row by (type, canonical_id) and
// every other member is paired with that anchor: a group of n entities produces
// n-1 pairs (not n²), and the anchor is stable across runs, so a pair that was
// decided `distinct` is not replaced by a different pairing of the same rows.
//
// The upsert is the reopen rule. A `stale` pair comes back if both objects are
// live heads again, and a `merged` pair comes back for the same reason — the
// absorbed object was resurrected, which is exactly when the duplicate exists
// again. A candidate row can only exist for a pair whose two sides are live
// heads now, so being a candidate is the evidence. A `deferred` pair reopens with
// new evidence like `distinct`; a `distinct` verdict reopens only when one of the
// two heads has advanced past the version recorded at decision time. A
// `proposed` row whose sides are unchanged is left alone so a re-run writes
// nothing, but one whose sides moved is refreshed: the merge refuses a plan built
// from stale heads.
const consolidationDiscoveryInsert = `
	WITH heads AS (
		SELECT go.project_id,
		       lower(btrim(go.name)) AS name_key,
		       go.canonical_id,
		       go.type,
		       go.version,
		       go.updated_at,
		       row_number() OVER (
			   PARTITION BY go.project_id, lower(btrim(go.name))
			   ORDER BY go.type ASC, go.canonical_id ASC
		       ) AS rn
		FROM kb.graph_objects go
		WHERE go.project_id = ?
		  AND go.branch_id IS NULL
		  AND go.deleted_at IS NULL
		  AND go.supersedes_id IS NULL
		  AND go.name IS NOT NULL
		  AND btrim(go.name) <> ''
	),
	duplicated AS (
		SELECT project_id, name_key
		FROM heads
		GROUP BY project_id, name_key
		HAVING count(*) > 1
	),
	anchors AS (
		SELECT h.project_id, h.name_key, h.canonical_id AS anchor_id,
		       h.type AS anchor_type, h.version AS anchor_version,
		       h.updated_at AS anchor_updated_at
		FROM heads h
		JOIN duplicated d ON d.project_id = h.project_id AND d.name_key = h.name_key
		WHERE h.rn = 1
	),
	candidates AS (
		SELECT a.project_id, a.name_key, a.anchor_id, a.anchor_type,
		       a.anchor_version, a.anchor_updated_at,
		       h.canonical_id AS other_id, h.type AS other_type,
		       h.version AS other_version, h.updated_at AS other_updated_at,
		       LEAST(a.anchor_id, h.canonical_id) AS pair_a,
		       GREATEST(a.anchor_id, h.canonical_id) AS pair_b
		FROM anchors a
		JOIN heads h
		  ON h.project_id = a.project_id
		 AND h.name_key = a.name_key
		 AND h.rn > 1
	)
	INSERT INTO kb.consolidation_pairs (
		project_id, a_canonical_id, b_canonical_id, band, name_key,
		a_version, b_version, a_head_updated_at, b_head_updated_at
	)
	SELECT c.project_id,
	       c.pair_a,
	       c.pair_b,
	       CASE WHEN c.anchor_type = c.other_type
	            THEN 'exact_same_type' ELSE 'exact_cross_type' END,
	       c.name_key,
	       CASE WHEN c.anchor_id < c.other_id THEN c.anchor_version ELSE c.other_version END,
	       CASE WHEN c.anchor_id < c.other_id THEN c.other_version ELSE c.anchor_version END,
	       CASE WHEN c.anchor_id < c.other_id THEN c.anchor_updated_at ELSE c.other_updated_at END,
	       CASE WHEN c.anchor_id < c.other_id THEN c.other_updated_at ELSE c.anchor_updated_at END
	FROM candidates c
	LEFT JOIN kb.consolidation_pairs existing
	  ON existing.project_id = c.project_id
	 AND existing.a_canonical_id = c.pair_a
	 AND existing.b_canonical_id = c.pair_b
	-- Pairs the queue has never seen go first, so a backlog larger than
	-- max_pairs cannot starve the tail run after run.
	ORDER BY (existing.id IS NULL) DESC, c.name_key, c.other_id
	LIMIT ?
	ON CONFLICT (project_id, a_canonical_id, b_canonical_id) DO UPDATE
	SET status = 'proposed',
	    band = EXCLUDED.band,
	    name_key = EXCLUDED.name_key,
	    a_version = EXCLUDED.a_version,
	    b_version = EXCLUDED.b_version,
	    a_head_updated_at = EXCLUDED.a_head_updated_at,
	    b_head_updated_at = EXCLUDED.b_head_updated_at,
	    -- A row that is proposed again is not merged: leaving the old survivor
	    -- would make the queue claim a verdict it no longer holds.
	    merge_canonical_id = NULL,
	    updated_at = now()
	WHERE kb.consolidation_pairs.status IN ('stale', 'merged')
	   OR (
		-- proposed rows are refreshed only when a head moved, so an unchanged
		-- queue costs no writes but a pair whose version advanced does not keep
		-- serving a stale plan (the merge refuses a plan built from old heads).
		kb.consolidation_pairs.status IN ('proposed', 'distinct', 'deferred')
		AND (
			kb.consolidation_pairs.a_version IS DISTINCT FROM EXCLUDED.a_version
			OR kb.consolidation_pairs.b_version IS DISTINCT FROM EXCLUDED.b_version
		)
	   )`

// consolidationSimilarAnchorPage is the same anchor predicate as the discovery
// insert, used to compute the sweep watermark: how many anchors this run would
// examine from the current cursor and which canonical_id is the last of them. A
// run that did not fill the anchor budget has reached the end of the corpus, so
// the watermark wraps to NULL for the next sweep.
//
// The page's last id is taken with array_agg rather than max(): Postgres has no
// max(uuid) aggregate, so `max(canonical_id)` fails the whole band-3 pass with
// `function max(uuid) does not exist`. Ordering the aggregate descending and
// taking its first element is the same answer, and the page is already capped at
// the anchor budget so it costs one aggregate over at most that many rows.
const consolidationSimilarAnchorPage = `
	WITH page AS (
		SELECT go.canonical_id
		FROM kb.graph_objects go
		WHERE go.project_id = ?
		  AND go.canonical_id > ?
		  AND go.branch_id IS NULL
		  AND go.deleted_at IS NULL
		  AND go.supersedes_id IS NULL
		  AND go.name IS NOT NULL
		  AND btrim(go.name) <> ''
		  AND go.embedding_v2 IS NOT NULL
		ORDER BY go.canonical_id ASC
		LIMIT ?
	)
	SELECT count(*) AS n,
	       (array_agg(page.canonical_id ORDER BY page.canonical_id DESC))[1] AS max_id
	FROM page`

// consolidationSimilarDiscoveryInsert materialises band-3 (similar_same_type)
// pairs: same project, same type, different normalised name, close in embedding
// space and close lexically.
//
// It is deliberately not an all-pairs comparison. The anchor set is one project's
// embedded live heads in canonical_id order, starting above the project's
// watermark and capped at max_anchors: consecutive runs walk the corpus instead
// of re-reading its head, which is what keeps the cost of a capped pass honest
// for every object rather than for a favoured newest subset. Each anchor takes
// its k nearest same-type neighbours through the embedding_v2 HNSW index, gated
// by a lexical prefilter (pg_trgm `%` or substring containment) and a
// cosine-similarity floor. Neighbours are restricted to canonical_id > anchor_id
// so a pair is generated exactly once and always satisfies the a < b pair-key
// constraint.
//
// Exact bands win: a candidate whose pair already exists as
// exact_same_type/exact_cross_type is skipped, so band 3 can neither downgrade an
// exact row nor re-propose one that a decision settled. On conflict the reopen
// rule is the exact-band rule — `stale`/`merged` come back, `distinct`/`deferred`
// come back only when a recorded head version advances — with the score refreshed
// alongside.
const consolidationSimilarDiscoveryInsert = `
	WITH anchors AS (
		SELECT go.project_id,
		       go.canonical_id,
		       go.type,
		       go.name,
		       lower(btrim(go.name)) AS name_key,
		       go.version,
		       go.updated_at,
		       go.embedding_v2
		FROM kb.graph_objects go
		WHERE go.project_id = ?
		  AND go.canonical_id > ?
		  AND go.branch_id IS NULL
		  AND go.deleted_at IS NULL
		  AND go.supersedes_id IS NULL
		  AND go.name IS NOT NULL
		  AND btrim(go.name) <> ''
		  AND go.embedding_v2 IS NOT NULL
		ORDER BY go.canonical_id ASC
		LIMIT ?
	),
	candidates AS (
		SELECT a.project_id,
		       a.canonical_id AS anchor_id,
		       nb.canonical_id AS other_id,
		       a.name_key,
		       a.version AS anchor_version,
		       nb.version AS other_version,
		       a.updated_at AS anchor_updated_at,
		       nb.updated_at AS other_updated_at,
		       nb.similarity
		FROM anchors a
		JOIN LATERAL (
			SELECT n.canonical_id, n.version, n.updated_at,
			       1 - (n.embedding_v2 <=> a.embedding_v2) AS similarity
			FROM kb.graph_objects n
			WHERE n.project_id = a.project_id
			  AND n.type = a.type
			  AND n.canonical_id > a.canonical_id
			  AND n.branch_id IS NULL
			  AND n.deleted_at IS NULL
			  AND n.supersedes_id IS NULL
			  AND n.name IS NOT NULL
			  AND btrim(n.name) <> ''
			  AND n.embedding_v2 IS NOT NULL
			  AND lower(btrim(n.name)) <> a.name_key
			  -- Lexical prefilter: a shared trigram or one name containing the
			  -- other. Precision comes from the vector floor below; this keeps a
			  -- semantically-similar but lexically unrelated name out of the
			  -- queue (two genuinely different products embed alike).
			  AND (
				lower(n.name) % a.name_key
				OR lower(n.name) LIKE '%' || a.name_key || '%'
				OR a.name_key LIKE '%' || lower(btrim(n.name)) || '%'
			  )
			  AND (n.embedding_v2 <=> a.embedding_v2) <= ?
			ORDER BY n.embedding_v2 <=> a.embedding_v2 ASC
			LIMIT ?
		) nb ON true
		WHERE NOT EXISTS (
			SELECT 1 FROM kb.consolidation_pairs exact
			WHERE exact.project_id = a.project_id
			  AND exact.a_canonical_id = a.canonical_id
			  AND exact.b_canonical_id = nb.canonical_id
			  AND exact.band <> 'similar_same_type'
		)
	)
	INSERT INTO kb.consolidation_pairs (
		project_id, a_canonical_id, b_canonical_id, band, similarity, name_key,
		a_version, b_version, a_head_updated_at, b_head_updated_at
	)
	SELECT c.project_id,
	       c.anchor_id,
	       c.other_id,
	       'similar_same_type',
	       round(c.similarity::numeric, 4)::real,
	       c.name_key,
	       c.anchor_version,
	       c.other_version,
	       c.anchor_updated_at,
	       c.other_updated_at
	FROM candidates c
	LEFT JOIN kb.consolidation_pairs existing
	  ON existing.project_id = c.project_id
	 AND existing.a_canonical_id = c.anchor_id
	 AND existing.b_canonical_id = c.other_id
	-- Unseen pairs first and, within a run, the strongest evidence first: a capped
	-- run makes progress and shows the decider the best candidates.
	ORDER BY (existing.id IS NULL) DESC, c.similarity DESC, c.other_id
	LIMIT ?
	ON CONFLICT (project_id, a_canonical_id, b_canonical_id) DO UPDATE
	SET status = 'proposed',
	    band = EXCLUDED.band,
	    similarity = EXCLUDED.similarity,
	    name_key = EXCLUDED.name_key,
	    a_version = EXCLUDED.a_version,
	    b_version = EXCLUDED.b_version,
	    a_head_updated_at = EXCLUDED.a_head_updated_at,
	    b_head_updated_at = EXCLUDED.b_head_updated_at,
	    merge_canonical_id = NULL,
	    updated_at = now()
	WHERE kb.consolidation_pairs.status IN ('stale', 'merged')
	   OR (
		kb.consolidation_pairs.status IN ('proposed', 'distinct', 'deferred')
		AND (
			kb.consolidation_pairs.a_version IS DISTINCT FROM EXCLUDED.a_version
			OR kb.consolidation_pairs.b_version IS DISTINCT FROM EXCLUDED.b_version
		)
	   )`

// DiscoverConsolidationPairs materialises duplicate pairs for one project into
// the consolidation queue. It is deterministic and model-free: exact duplicate
// names over live main-graph heads, one anchor per name group. It is idempotent
// — running it twice changes nothing — and it is safe to run concurrently with
// itself because the pair key is unique and the stale sweep is idempotent.
//
// When opts.Similarity.Enabled is set it additionally emits band-3 near-duplicate
// pairs from the embedding index. That pass runs second and only spends the pair
// budget the exact bands left, so exact duplicates always win a tight run. Its
// anchor walk is bounded per run and resumes from a per-project watermark, so a
// large corpus is covered over successive runs instead of re-reading its newest
// objects forever.
func (s *Service) DiscoverConsolidationPairs(ctx context.Context, projectID uuid.UUID, opts ConsolidationDiscoveryOptions) (*ConsolidationDiscoveryResult, error) {
	maxPairs := opts.MaxPairs
	if maxPairs <= 0 {
		maxPairs = DefaultConsolidationDiscoveryMaxPairs
	}

	db := s.repo.DB()

	staled, err := db.NewRaw(consolidationStaleSweep, projectID).Exec(ctx)
	if err != nil {
		return nil, fmt.Errorf("retire stale consolidation pairs: %w", err)
	}

	out := &ConsolidationDiscoveryResult{}

	exact, err := db.NewRaw(consolidationDiscoveryInsert, projectID, maxPairs).Exec(ctx)
	if err != nil {
		return nil, fmt.Errorf("propose consolidation pairs: %w", err)
	}
	if n, aerr := exact.RowsAffected(); aerr == nil {
		out.PairsProposedExact = int(n)
	}
	out.PairsProposed = out.PairsProposedExact

	if remaining := maxPairs - out.PairsProposed; opts.Similarity.Enabled && remaining > 0 {
		n, serr := s.discoverSimilarPairs(ctx, projectID, opts.Similarity, remaining)
		if serr != nil {
			return nil, serr
		}
		out.PairsProposedSimilar = n
		out.PairsProposed += n
	}

	if n, aerr := staled.RowsAffected(); aerr == nil {
		out.PairsStaled = int(n)
	}
	if err := db.NewRaw(`
		SELECT count(*) FROM kb.consolidation_pairs
		WHERE project_id = ? AND status = 'proposed'`, projectID).Scan(ctx, &out.PairsQueued); err != nil {
		return nil, fmt.Errorf("count consolidation queue: %w", err)
	}
	return out, nil
}

// discoverSimilarPairs runs the band-3 anchor walk for one project and advances
// the project's sweep watermark. Splitting it out keeps the budget arithmetic of
// DiscoverConsolidationPairs readable: the exact bands run first, this pass only
// sees what they left.
func (s *Service) discoverSimilarPairs(ctx context.Context, projectID uuid.UUID, opts ConsolidationSimilarityOptions, budget int) (int, error) {
	db := s.repo.DB()
	anchors := opts.maxAnchors()

	var storedCursor *uuid.UUID
	err := db.NewRaw(`
		SELECT similar_anchor_cursor FROM kb.consolidation_discovery_state
		WHERE project_id = ?`, projectID).Scan(ctx, &storedCursor)
	if err != nil && err != sql.ErrNoRows {
		return 0, fmt.Errorf("read consolidation anchor watermark: %w", err)
	}
	cursor := uuid.Nil
	if storedCursor != nil {
		cursor = *storedCursor
	}

	// Cosine distance from the similarity floor; the query compares the raw
	// `<=>` distance so the HNSW index can serve the ordering.
	maxDistance := float64(1 - opts.threshold())
	res, err := db.NewRaw(consolidationSimilarDiscoveryInsert,
		projectID,
		cursor,
		anchors,
		maxDistance,
		opts.neighbors(),
		budget,
	).Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("propose similar consolidation pairs: %w", err)
	}
	proposed := 0
	if n, aerr := res.RowsAffected(); aerr == nil {
		proposed = int(n)
	}

	// Advance the watermark by exactly the anchors this run examined. A run that
	// did not fill its anchor budget reached the end of the corpus, so the next
	// sweep starts over from the beginning. A run whose pair budget ran out keeps
	// the watermark where it was: the chunk was not drained (the insert orders
	// unseen pairs first), so the next run takes the rest of it instead of
	// abandoning the candidates it could not write.
	inspected := 0
	var maxID *uuid.UUID
	if err := db.NewRaw(consolidationSimilarAnchorPage, projectID, cursor, anchors).
		Scan(ctx, &inspected, &maxID); err != nil {
		return 0, fmt.Errorf("read consolidation anchor watermark page: %w", err)
	}
	var next *uuid.UUID
	if inspected >= anchors && proposed < budget && maxID != nil && *maxID != uuid.Nil {
		next = maxID
	}
	if _, err := db.NewRaw(`
		INSERT INTO kb.consolidation_discovery_state (project_id, similar_anchor_cursor, updated_at)
		VALUES (?, ?, now())
		ON CONFLICT (project_id) DO UPDATE
		SET similar_anchor_cursor = EXCLUDED.similar_anchor_cursor,
		    updated_at = now()`, projectID, next).Exec(ctx); err != nil {
		return 0, fmt.Errorf("advance consolidation anchor watermark: %w", err)
	}

	return proposed, nil
}

// ConsolidationPairView is one queue row enriched with both sides of the pair,
// enough for a decider to judge it without a second read per side.
type ConsolidationPairView struct {
	ID         uuid.UUID `bun:"id" json:"id"`
	Band       string    `bun:"band" json:"band"`
	Similarity *float32  `bun:"similarity" json:"similarity,omitempty"`
	NameKey    string    `bun:"name_key" json:"name_key"`
	CreatedAt  time.Time `bun:"created_at" json:"created_at"`

	ACanonicalID uuid.UUID `bun:"a_canonical_id" json:"a_canonical_id"`
	AType        string    `bun:"a_type" json:"a_type"`
	AName        string    `bun:"a_name" json:"a_name"`
	ADescription *string   `bun:"a_description" json:"a_description,omitempty"`
	AVersion     int       `bun:"a_version" json:"a_version"`
	ADegree      int       `bun:"a_degree" json:"a_degree"`

	BCanonicalID uuid.UUID `bun:"b_canonical_id" json:"b_canonical_id"`
	BType        string    `bun:"b_type" json:"b_type"`
	BName        string    `bun:"b_name" json:"b_name"`
	BDescription *string   `bun:"b_description" json:"b_description,omitempty"`
	BVersion     int       `bun:"b_version" json:"b_version"`
	BDegree      int       `bun:"b_degree" json:"b_degree"`
}

// ConsolidationQueuePage is one page of the queue, ordered oldest first (or by
// descending similarity when the caller filters band 3).
type ConsolidationQueuePage struct {
	Pairs      []ConsolidationPairView `json:"pairs"`
	NextCursor string                  `json:"next_cursor,omitempty"`
}

// consolidationQueueFrom is the row source shared by the queue read and the
// pending-work count. Both sides of a pair must still have a live head: a pair
// whose side was deleted is not servable work, and counting it would open a
// trigger for ever on a pair that can never be decided.
const consolidationQueueFrom = `
	FROM kb.consolidation_pairs cp
	JOIN kb.graph_objects a
	  ON a.project_id = cp.project_id AND a.canonical_id = cp.a_canonical_id
	 AND a.branch_id IS NULL AND a.supersedes_id IS NULL AND a.deleted_at IS NULL
	JOIN kb.graph_objects b
	  ON b.project_id = cp.project_id AND b.canonical_id = cp.b_canonical_id
	 AND b.branch_id IS NULL AND b.supersedes_id IS NULL AND b.deleted_at IS NULL`

// consolidationQueueServablePredicate is the single definition of "this pair is
// work the queue would serve". The queue read and SuggestedPairCount both use
// it: two copies that can drift is how a work-gate silently becomes a no-op.
const consolidationQueueServablePredicate = `cp.project_id = ? AND cp.status = 'proposed'`

const consolidationQueueQuery = `
	SELECT cp.id, cp.band, cp.similarity, cp.name_key, cp.created_at,
	       cp.a_canonical_id, a.type AS a_type, a.name AS a_name,
	       a.properties->>'description' AS a_description, a.version AS a_version,
	       (SELECT count(*) FROM kb.graph_relationships r
	         WHERE r.project_id = cp.project_id AND r.branch_id IS NULL
	           AND r.supersedes_id IS NULL AND r.deleted_at IS NULL
	           AND (r.src_id = cp.a_canonical_id OR r.dst_id = cp.a_canonical_id)) AS a_degree,
	       cp.b_canonical_id, b.type AS b_type, b.name AS b_name,
	       b.properties->>'description' AS b_description, b.version AS b_version,
	       (SELECT count(*) FROM kb.graph_relationships r
	         WHERE r.project_id = cp.project_id AND r.branch_id IS NULL
	           AND r.supersedes_id IS NULL AND r.deleted_at IS NULL
	           AND (r.src_id = cp.b_canonical_id OR r.dst_id = cp.b_canonical_id)) AS b_degree
	` + consolidationQueueFrom + `
	WHERE ` + consolidationQueueServablePredicate

// SuggestedPairCount counts the pairs the queue read would serve for the
// project. It is the work source behind a scheduled decider's
// triggerCondition.pending_work_min, so it must agree with
// ListConsolidationPairs rather than restate its filter.
func (s *Service) SuggestedPairCount(ctx context.Context, projectID uuid.UUID) (int, error) {
	query := `SELECT count(*) ` + consolidationQueueFrom + ` WHERE ` + consolidationQueueServablePredicate
	var count int
	if err := s.repo.DB().NewRaw(query, projectID).Scan(ctx, &count); err != nil {
		return 0, fmt.Errorf("count consolidation queue: %w", err)
	}
	return count, nil
}

// consolidationSimilarityCursor is the keyset for a similarity-ordered queue
// page. It cannot reuse Cursor: that is (created_at, id), and band 3 is ordered
// by descending similarity first, so the cursor has to carry the score or a
// page boundary would replay or skip rows.
type consolidationSimilarityCursor struct {
	Order      string    `json:"order"`
	Similarity float32   `json:"similarity"`
	CreatedAt  time.Time `json:"created_at"`
	ID         uuid.UUID `json:"id"`
}

const consolidationSimilarityCursorOrder = "similarity"

// consolidationSimilarityFloor mirrors the COALESCE(cp.similarity, -1) used by
// the band-3 ORDER BY and keyset predicate. A cursor must carry the same value
// the ordering uses: a NULL score sorts at the floor, and a page whose last row
// had a NULL score used to end without a cursor, so the caller read a truncated
// queue as drained.
const consolidationSimilarityFloor = float32(-1)

// consolidationSimilarityOrFloor returns the score a row is ordered by, so a
// NULL similarity is encoded as the floor rather than dropped from the cursor.
func consolidationSimilarityOrFloor(similarity *float32) float32 {
	if similarity == nil {
		return consolidationSimilarityFloor
	}
	return *similarity
}

func encodeConsolidationSimilarityCursor(similarity float32, createdAt time.Time, id uuid.UUID) string {
	data, _ := json.Marshal(consolidationSimilarityCursor{
		Order:      consolidationSimilarityCursorOrder,
		Similarity: similarity,
		CreatedAt:  createdAt,
		ID:         id,
	})
	return string(data)
}

func decodeConsolidationSimilarityCursor(encoded string) (*consolidationSimilarityCursor, error) {
	var c consolidationSimilarityCursor
	if err := json.Unmarshal([]byte(encoded), &c); err != nil {
		return nil, err
	}
	if c.Order != consolidationSimilarityCursorOrder {
		return nil, fmt.Errorf("cursor is not a similarity queue cursor")
	}
	return &c, nil
}

// ListConsolidationPairs returns the proposed queue, oldest first, with a
// cursor. A cursor (not an offset) is what makes the queue drainable: a decider
// that stops halfway resumes where it stopped instead of re-reading the same
// first page, and a decided pair never comes back to the front.
//
// Filtering by band=similar_same_type orders by descending similarity instead:
// band 3 exists to surface the strongest near-duplicate evidence first.
func (s *Service) ListConsolidationPairs(ctx context.Context, projectID uuid.UUID, cursor string, limit int, band string) (*ConsolidationQueuePage, error) {
	if limit <= 0 {
		limit = DefaultConsolidationQueueLimit
	}
	if limit > maxConsolidationQueueLimit {
		limit = maxConsolidationQueueLimit
	}

	similarOrder := band == ConsolidationBandSimilarSameType

	query := consolidationQueueQuery
	var args []any
	args = append(args, projectID)
	if band != "" {
		switch band {
		case ConsolidationBandExactSameType, ConsolidationBandExactCrossType, ConsolidationBandSimilarSameType:
			query += ` AND cp.band = ?`
			args = append(args, band)
		default:
			return nil, apperror.New(400, "invalid_band",
				fmt.Sprintf("band must be one of %q, %q, %q", ConsolidationBandExactSameType,
					ConsolidationBandExactCrossType, ConsolidationBandSimilarSameType))
		}
	}
	if similarOrder {
		if cursor != "" {
			c, err := decodeConsolidationSimilarityCursor(cursor)
			if err != nil {
				return nil, apperror.New(400, "invalid_cursor", "cursor is not a valid queue cursor")
			}
			// The score is cast to real on both sides of the comparison: the
			// column is `real` (float4) and the bound cursor value arrives as a
			// wider float, so `real = 0.95` against a float8 parameter is
			// silently false (0.95::real is 0.949999988, which compares *less
			// than* the float8 0.95). Without the cast, the row at a page
			// boundary falls into the `<` branch and the next page replays it.
			query += ` AND (COALESCE(cp.similarity, -1) < ?::real
			          OR (COALESCE(cp.similarity, -1) = ?::real AND (cp.created_at, cp.id) > (?, ?)))`
			args = append(args, c.Similarity, c.Similarity, c.CreatedAt, c.ID)
		}
		query += ` ORDER BY COALESCE(cp.similarity, -1) DESC, cp.created_at ASC, cp.id ASC LIMIT ?`
	} else {
		if cursor != "" {
			c, err := decodeCursor(cursor)
			if err != nil {
				return nil, apperror.New(400, "invalid_cursor", "cursor is not a valid queue cursor")
			}
			query += ` AND (cp.created_at, cp.id) > (?, ?)`
			args = append(args, c.CreatedAt, c.ID)
		}
		query += ` ORDER BY cp.created_at ASC, cp.id ASC LIMIT ?`
	}
	args = append(args, limit+1)

	var rows []ConsolidationPairView
	if err := s.repo.DB().NewRaw(query, args...).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("list consolidation queue: %w", err)
	}

	page := &ConsolidationQueuePage{Pairs: rows}
	if len(rows) > limit {
		page.Pairs = rows[:limit]
		last := page.Pairs[len(page.Pairs)-1]
		if similarOrder {
			page.NextCursor = encodeConsolidationSimilarityCursor(
				consolidationSimilarityOrFloor(last.Similarity), last.CreatedAt, last.ID)
		} else {
			page.NextCursor = encodeCursor(last.CreatedAt, last.ID)
		}
	}
	if page.Pairs == nil {
		page.Pairs = []ConsolidationPairView{}
	}
	return page, nil
}

// GetConsolidationPair reads one pair row, whatever its status, so a decider
// holding a pair id can act on it without re-reading the queue page.
func (s *Service) GetConsolidationPair(ctx context.Context, projectID, pairID uuid.UUID) (*ConsolidationPair, error) {
	pair := new(ConsolidationPair)
	err := s.repo.DB().NewSelect().Model(pair).
		Where("id = ?", pairID).
		Where("project_id = ?", projectID).
		Scan(ctx)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, apperror.ErrNotFound
		}
		return nil, fmt.Errorf("read consolidation pair: %w", err)
	}
	return pair, nil
}

// ResolveCanonicalRef resolves a caller-supplied object reference to the
// canonical id of its live main-graph head. It accepts a canonical id, a single
// version's row id, or an object key, because a decider reads an entity through
// whichever handle the read tool gave it and should not have to translate.
func (s *Service) ResolveCanonicalRef(ctx context.Context, projectID uuid.UUID, ref string) (uuid.UUID, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return uuid.Nil, apperror.New(400, "invalid_ref", "object reference is required")
	}

	if id, err := uuid.Parse(ref); err == nil {
		var canonical uuid.UUID
		err := s.repo.DB().NewRaw(`
			SELECT canonical_id FROM kb.graph_objects
			WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL
			  AND deleted_at IS NULL
			  AND (canonical_id = ? OR id = ?)
			LIMIT 1
		`, projectID, id, id).Scan(ctx, &canonical)
		if err == nil {
			return canonical, nil
		}
		if err != sql.ErrNoRows {
			return uuid.Nil, fmt.Errorf("resolve object reference: %w", err)
		}
		return uuid.Nil, apperror.New(404, "object_not_found",
			fmt.Sprintf("no live main-graph object with id %s", id))
	}

	var canonical uuid.UUID
	err := s.repo.DB().NewRaw(`
		SELECT canonical_id FROM kb.graph_objects
		WHERE project_id = ? AND key = ? AND branch_id IS NULL
		  AND supersedes_id IS NULL AND deleted_at IS NULL
		ORDER BY version DESC
		LIMIT 1
	`, projectID, ref).Scan(ctx, &canonical)
	if err == nil {
		return canonical, nil
	}
	if err != sql.ErrNoRows {
		return uuid.Nil, fmt.Errorf("resolve object key: %w", err)
	}
	return uuid.Nil, apperror.New(404, "object_not_found",
		fmt.Sprintf("no live main-graph object with key %q", ref))
}

// DecideConsolidationPair records a terminal-but-reopenable verdict on a pair
// without merging it: `distinct` (these are different things) or `deferred`
// (needs evidence the decider does not have). Both store the head versions at
// decision time so discovery reopens the pair only when one side changes.
// `merged` is written by MergeObjects, not here.
func (s *Service) DecideConsolidationPair(ctx context.Context, projectID, pairID uuid.UUID, status, reason, decidedBy string) (*ConsolidationPair, error) {
	if status != ConsolidationStatusDistinct && status != ConsolidationStatusDeferred {
		return nil, apperror.New(400, "invalid_status",
			"status must be distinct or deferred; a merge is recorded by merging the pair")
	}

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer s.rollbackTx(tx)

	pair := new(ConsolidationPair)
	if err := tx.NewSelect().Model(pair).
		Where("id = ?", pairID).
		Where("project_id = ?", projectID).
		For("UPDATE").
		Scan(ctx); err != nil {
		if err == sql.ErrNoRows {
			return nil, apperror.ErrNotFound
		}
		return nil, fmt.Errorf("read consolidation pair: %w", err)
	}
	if pair.Status != ConsolidationStatusProposed {
		return nil, apperror.New(409, "pair_not_proposed",
			fmt.Sprintf("pair is %s, not proposed", pair.Status))
	}

	aHead, err := s.repo.GetHeadByCanonicalID(ctx, tx, projectID, pair.ACanonicalID, nil)
	if err != nil {
		return nil, fmt.Errorf("read pair side a: %w", err)
	}
	bHead, err := s.repo.GetHeadByCanonicalID(ctx, tx, projectID, pair.BCanonicalID, nil)
	if err != nil {
		return nil, fmt.Errorf("read pair side b: %w", err)
	}

	headVersions := func(o *GraphObject) (int, time.Time) {
		return o.Version, o.UpdatedAt
	}
	aVersion, aUpdated := headVersions(aHead)
	bVersion, bUpdated := headVersions(bHead)

	decidedBy = strings.TrimSpace(decidedBy)
	var decidedByVal *string
	if decidedBy != "" {
		decidedByVal = &decidedBy
	}
	var reasonVal *string
	if r := strings.TrimSpace(reason); r != "" {
		reasonVal = &r
	}

	if _, err := tx.NewUpdate().
		Model((*ConsolidationPair)(nil)).
		Set("status = ?", status).
		Set("reason = ?", reasonVal).
		Set("decided_by = ?", decidedByVal).
		Set("decided_at = now()").
		Set("a_version = ?", aVersion).
		Set("b_version = ?", bVersion).
		Set("a_head_updated_at = ?", aUpdated).
		Set("b_head_updated_at = ?", bUpdated).
		Set("updated_at = now()").
		Where("id = ?", pairID).
		Exec(ctx); err != nil {
		return nil, fmt.Errorf("decide consolidation pair: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit consolidation decision: %w", err)
	}

	pair.Status = status
	pair.Reason = reasonVal
	pair.DecidedBy = decidedByVal
	pair.AVersion = &aVersion
	pair.BVersion = &bVersion
	pair.AHeadUpdatedAt = &aUpdated
	pair.BHeadUpdatedAt = &bUpdated
	return pair, nil
}
