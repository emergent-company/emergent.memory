package main

import (
	"context"
	"time"
)

// --- registered trigger metadata cache --------------------------------------
//
// The schedules form's pending-work picker is rendered from memory's
// GET /api/projects/:id/agent-trigger-metadata, which enumerates the
// process-wide trigger registries (RegisteredTriggerCheckNames /
// RegisteredWorkSourceNames). The registries only change when a new server
// binary starts, but a form render must not pay an extra round trip on the
// critical path, so the answer is cached per project for a short TTL.
//
// The read is best-effort: a missing or failing endpoint (an older server, a
// transient blip) yields nil and the caller falls back to the v1 list, exactly
// as the form did before the endpoint existed. A failure is never cached, so the
// next render retries instead of pinning the fallback for a whole TTL.

// triggerMetadataTTL bounds how long one project's registry snapshot is reused.
const triggerMetadataTTL = 5 * time.Minute

type triggerMetadataEntry struct {
	meta *AgentTriggerMetadata
	at   time.Time
}

// triggerMetadataNow is the clock the cache stamps and compares against. The
// clock is injectable (nil = time.Now) so a test can step past the TTL instead
// of sleeping five minutes: the expiry comparison is the whole staleness
// argument, so dropping it has to fail a test.
func (s *Server) triggerMetadataNow() time.Time {
	if s.triggerMetadataClock != nil {
		return s.triggerMetadataClock()
	}
	return time.Now()
}

// triggerMetadata returns the request project's registered trigger metadata, or
// nil when it cannot be read. The caller substitutes the fallback list.
func (s *Server) triggerMetadata(ctx context.Context) *AgentTriggerMetadata {
	projectID := s.currentProjectID(ctx)
	if projectID == "" {
		// No project scope: nothing to key the cache by. Read through.
		meta, err := s.memory.GetAgentTriggerMetadata(ctx)
		if err != nil {
			return nil
		}
		return meta
	}

	s.triggerMetadataMu.Lock()
	if e, ok := s.triggerMetadataCache[projectID]; ok && s.triggerMetadataNow().Sub(e.at) < triggerMetadataTTL {
		meta := e.meta
		s.triggerMetadataMu.Unlock()
		return meta
	}
	s.triggerMetadataMu.Unlock()

	// Coalesce concurrent cold/expired misses per project so a burst of page
	// renders runs the read once.
	v, _, _ := s.triggerMetadataGroup.Do(projectID, func() (any, error) {
		// Another request may have populated the entry while this one waited.
		s.triggerMetadataMu.Lock()
		if e, ok := s.triggerMetadataCache[projectID]; ok && s.triggerMetadataNow().Sub(e.at) < triggerMetadataTTL {
			meta := e.meta
			s.triggerMetadataMu.Unlock()
			return meta, nil
		}
		s.triggerMetadataMu.Unlock()

		meta, err := s.memory.GetAgentTriggerMetadata(ctx)
		if err != nil || meta == nil {
			// Not cached: a transient failure must not pin the fallback list.
			return (*AgentTriggerMetadata)(nil), nil
		}
		s.triggerMetadataMu.Lock()
		if s.triggerMetadataCache == nil {
			s.triggerMetadataCache = make(map[string]triggerMetadataEntry)
		}
		s.triggerMetadataCache[projectID] = triggerMetadataEntry{meta: meta, at: s.triggerMetadataNow()}
		s.triggerMetadataMu.Unlock()
		return meta, nil
	})
	meta, _ := v.(*AgentTriggerMetadata)
	return meta
}

// scheduleWorkSourcesForPage resolves the pending-work picker for one page
// render: the registered sources when the metadata read succeeds, the v1
// fallback list otherwise.
func (s *Server) scheduleWorkSourcesForPage(ctx context.Context) []scheduleWorkSourceOption {
	return scheduleWorkSourceOptionsFromMetadata(s.triggerMetadata(ctx))
}
