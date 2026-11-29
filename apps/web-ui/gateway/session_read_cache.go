package main

import (
	"context"
	"time"
)

// --- short-TTL caches for the transcript resolver's derived reads -----------
//
// GET /api/sessions/:id/history resolves the session kind, origin, agent and
// start instant at read time. Two of those facts cost backend reads that the
// transcript itself does not need on every refresh:
//
//   - A run's origin is classified from the rail's three run listings
//     (scheduled-agent runs, board runs, extraction jobs). Opening a rail row
//     therefore repeated the listing reads the rail had just made, and every
//     push-driven refresh repeated them again (#1282).
//   - A conversation's header (agent name, start instant) came from
//     GetConversation plus GetAgentDefinition, even though the workspace page
//     and the conversation detail route had already read the same record.
//
// Origin and a conversation's header change far less often than a transcript,
// so both are cached per project for a short TTL. The steady-state transcript
// path is then the history fetch alone; the TTL keeps the cache self-healing
// after a new run, a renamed agent or a deleted conversation without wiring
// invalidation into every mutation.
//
// Both caches are keyed by the request's active project and only populated for
// a project-scoped request. The values are project-wide records (the rail's own
// rows and a conversation's identity), so a cache entry can never carry one
// project's data into another.

// sessionOriginCacheTTL bounds how long the rail's run-backed listing rows are
// reused before a run transcript re-classifies its origin from them.
const sessionOriginCacheTTL = 10 * time.Second

// conversationMetaCacheTTL bounds how long a conversation's header metadata
// (start instant, agent id/name) is reused before it is re-read.
const conversationMetaCacheTTL = 10 * time.Second

// convMetaCacheMaxEntries bounds the per-conversation header cache so a
// long-lived gateway does not retain an entry for every conversation ever
// opened. The origin cache needs no such cap: it is keyed by project.
const convMetaCacheMaxEntries = 4096

type sessionOriginEntry struct {
	rows []sessionSummary
	at   time.Time
}

type conversationMetaEntry struct {
	createdAt string
	agentID   string
	agentName string
	// nameResolved is true once agentName is trustworthy: either the agent name
	// was resolved, or there is no agent definition to resolve. A cache entry
	// seeded from an already-fetched conversation detail leaves it false, so the
	// first transcript resolve fills the name without re-reading the detail.
	nameResolved bool
	at           time.Time
}

// sessionCacheNow returns the clock the session read caches stamp and compare
// against. The clock is injectable (nil = time.Now) so a test can step past a
// TTL instead of sleeping ten seconds: the expiry comparison is the whole
// staleness argument, so dropping it has to fail a test.
func (s *Server) sessionCacheNow() time.Time {
	if s.sessionCacheClock != nil {
		return s.sessionCacheClock()
	}
	return time.Now()
}

// sessionOriginRows merges the run-backed listings the session rail reads —
// scheduled-agent runs, board (object work) runs and extraction jobs that
// recorded a transcript — in rail order, each row carrying its origin.
// listSessions merges exactly these rows and the transcript resolver classifies
// a run through them, so a run's header cannot label it differently from its
// row in the rail.
//
// The rows are reused for a short TTL per project. A miss loads all three
// listings and caches only a complete read: a partial read (one listing failed)
// still returns the rows it has but is not cached, so a transient backend blip
// cannot pin a run's origin to "run" for the whole TTL.
func (s *Server) sessionOriginRows(ctx context.Context) []sessionSummary {
	projectID := s.currentProjectID(ctx)
	if projectID == "" {
		// No project scope: the listings are project-scoped and there is
		// nothing to key the cache by. Fetch as before.
		rows, _ := s.loadSessionOriginRows(ctx)
		return rows
	}

	s.sessionOriginMu.Lock()
	if e, ok := s.sessionOriginCache[projectID]; ok && s.sessionCacheNow().Sub(e.at) < sessionOriginCacheTTL {
		rows := copySessionSummaries(e.rows)
		s.sessionOriginMu.Unlock()
		return rows
	}
	s.sessionOriginMu.Unlock()

	// Coalesce concurrent cold/expired misses per project so a burst of
	// transcript opens (a rail click plus a push refresh) runs the listings once.
	v, _, _ := s.sessionOriginGroup.Do(projectID, func() (any, error) {
		// Another request may have populated the entry while this one waited.
		s.sessionOriginMu.Lock()
		if e, ok := s.sessionOriginCache[projectID]; ok && s.sessionCacheNow().Sub(e.at) < sessionOriginCacheTTL {
			rows := copySessionSummaries(e.rows)
			s.sessionOriginMu.Unlock()
			return rows, nil
		}
		s.sessionOriginMu.Unlock()

		rows, complete := s.loadSessionOriginRows(ctx)
		if complete {
			s.sessionOriginMu.Lock()
			if s.sessionOriginCache == nil {
				s.sessionOriginCache = make(map[string]sessionOriginEntry)
			}
			s.sessionOriginCache[projectID] = sessionOriginEntry{rows: copySessionSummaries(rows), at: s.sessionCacheNow()}
			s.sessionOriginMu.Unlock()
		}
		return copySessionSummaries(rows), nil
	})
	rows, _ := v.([]sessionSummary)
	return copySessionSummaries(rows)
}

// loadSessionOriginRows fetches the three run-backed listings the rail reads.
// complete is false when any listing failed: the rows that did load are still
// returned (a failed listing contributes none), but a partial result must not
// be cached.
func (s *Server) loadSessionOriginRows(ctx context.Context) (rows []sessionSummary, complete bool) {
	complete = true
	scheduled, err := s.scheduledSessionSummaries(ctx)
	if err != nil {
		complete = false
	}
	board, err := s.boardSessionSummaries(ctx)
	if err != nil {
		complete = false
	}
	extraction, err := s.extractionSessionSummaries(ctx)
	if err != nil {
		complete = false
	}
	rows = append(rows, scheduled...)
	rows = append(rows, board...)
	return append(rows, extraction...), complete
}

// copySessionSummaries returns a copy so a caller can never mutate a cached
// slice (or the single slice shared by concurrent singleflight callers).
func copySessionSummaries(rows []sessionSummary) []sessionSummary {
	if rows == nil {
		return nil
	}
	return append([]sessionSummary(nil), rows...)
}

// conversationMeta returns a conversation's start instant and agent (id/name),
// reusing a recent read for the request's project. ok is false when the detail
// cannot be read: the caller leaves its header fields unset, exactly as the
// uncached best-effort lookup did.
func (s *Server) conversationMeta(ctx context.Context, id string) (conversationMetaEntry, bool) {
	projectID := s.currentProjectID(ctx)
	key := ""
	if projectID != "" {
		key = projectID + "\x00" + id
		s.convMetaMu.Lock()
		if e, ok := s.convMetaCache[key]; ok && s.sessionCacheNow().Sub(e.at) < conversationMetaCacheTTL {
			s.convMetaMu.Unlock()
			return s.resolveAgentName(ctx, key, e), true
		}
		s.convMetaMu.Unlock()
	}

	detail, err := s.memory.GetConversation(ctx, id)
	if err != nil || detail == nil {
		return conversationMetaEntry{}, false
	}
	e := conversationMetaEntry{
		createdAt:    detail.CreatedAt,
		agentID:      detail.AgentDefinitionID,
		nameResolved: detail.AgentDefinitionID == "",
		at:           s.sessionCacheNow(),
	}
	e = s.resolveAgentName(ctx, key, e)
	s.storeConversationMeta(key, e)
	return e, true
}

// resolveAgentName fills a cached entry's agent name from its definition. A
// lookup made for a cache hit updates the entry, so the one read serves every
// later transcript within the TTL. A missing definition is treated as resolved
// (deleted or unshared id): it must not be re-fetched on every transcript read.
func (s *Server) resolveAgentName(ctx context.Context, key string, e conversationMetaEntry) conversationMetaEntry {
	if e.agentID == "" || e.nameResolved {
		return e
	}
	if def, err := s.memory.GetAgentDefinition(ctx, e.agentID); err == nil && def != nil {
		e.agentName = def.Name
	}
	e.nameResolved = true
	s.storeConversationMeta(key, e)
	return e
}

// rememberConversationMeta seeds the cache from a conversation detail another
// handler already read in the same project (the workspace page's
// chatSessionTarget, the conversation detail route), so the transcript resolve
// that follows does not read the record again. The agent name is left
// unresolved for that resolve to fill once; the seed still saves the detail
// read, which is the bulk of the cost.
func (s *Server) rememberConversationMeta(ctx context.Context, id string, detail *ConversationDetail) {
	if detail == nil || id == "" {
		return
	}
	projectID := s.currentProjectID(ctx)
	if projectID == "" {
		return
	}
	key := projectID + "\x00" + id
	e := conversationMetaEntry{
		createdAt:    detail.CreatedAt,
		agentID:      detail.AgentDefinitionID,
		nameResolved: detail.AgentDefinitionID == "",
		at:           s.sessionCacheNow(),
	}

	s.convMetaMu.Lock()
	// Never downgrade a fresh, fully resolved entry with a partial seed.
	if old, ok := s.convMetaCache[key]; ok && old.nameResolved && s.sessionCacheNow().Sub(old.at) < conversationMetaCacheTTL {
		s.convMetaMu.Unlock()
		return
	}
	s.putConversationMetaLocked(key, e)
	s.convMetaMu.Unlock()
}

// storeConversationMeta writes one entry for a project-scoped conversation. An
// empty key means the request has no project scope and nothing is cached.
func (s *Server) storeConversationMeta(key string, e conversationMetaEntry) {
	if key == "" {
		return
	}
	s.convMetaMu.Lock()
	s.putConversationMetaLocked(key, e)
	s.convMetaMu.Unlock()
}

// putConversationMetaLocked stores one entry, sweeping expired entries (and, if
// that is not enough, resetting) when the cache reaches its cap. The caller
// holds convMetaMu.
func (s *Server) putConversationMetaLocked(key string, e conversationMetaEntry) {
	if s.convMetaCache == nil {
		s.convMetaCache = make(map[string]conversationMetaEntry)
	}
	s.convMetaCache[key] = e
	if len(s.convMetaCache) < convMetaCacheMaxEntries {
		return
	}
	now := s.sessionCacheNow()
	for k, old := range s.convMetaCache {
		if now.Sub(old.at) >= conversationMetaCacheTTL {
			delete(s.convMetaCache, k)
		}
	}
	if len(s.convMetaCache) >= convMetaCacheMaxEntries {
		s.convMetaCache = make(map[string]conversationMetaEntry)
	}
}
