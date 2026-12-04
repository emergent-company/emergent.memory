package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// executeEntityMerge is the consolidation tool: the queue of duplicate-object
// pairs, the preview that judges one, and the merge that absorbs a loser into a
// survivor.
//
// It is deliberately not folded into entity-write: a merge is not a property
// update. It repoints relationships, collapses duplicates, tombstones an object
// and records a verdict the nightly pass reads back, so it needs its own tool
// with its own guardrails — and its own strategies, which entity-write has no
// business advertising.
func (s *Service) executeEntityMerge(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if s.graphService == nil {
		return nil, fmt.Errorf("graph service unavailable")
	}
	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}

	action, _ := args["action"].(string)
	switch action {
	case "discover":
		maxPairs, _, aerr := intArg(args, "max_pairs")
		if aerr != nil {
			return nil, aerr
		}
		// Band 3 (near-duplicate names within a type) is opt-in per call as well
		// as per project: it costs a vector index probe per anchor, so an agent
		// asks for it deliberately rather than paying it on every drain.
		similar, _ := args["similar"].(bool)
		res, derr := s.graphService.DiscoverConsolidationPairs(ctx, projectUUID,
			graph.ConsolidationDiscoveryOptions{
				MaxPairs:   maxPairs,
				Similarity: graph.ConsolidationSimilarityOptions{Enabled: similar},
			})
		if derr != nil {
			return nil, derr
		}
		return envelopeResult(true, map[string]any{
			"pairs_proposed":         res.PairsProposed,
			"pairs_proposed_exact":   res.PairsProposedExact,
			"pairs_proposed_similar": res.PairsProposedSimilar,
			"pairs_queued":           res.PairsQueued,
			"pairs_staled":           res.PairsStaled,
		}, nil, "")

	case "queue":
		band, _ := args["band"].(string)
		cursor, _ := args["cursor"].(string)
		limit, _, aerr := intArg(args, "limit")
		if aerr != nil {
			return nil, aerr
		}
		page, lerr := s.graphService.ListConsolidationPairs(ctx, projectUUID, cursor, limit, band)
		if lerr != nil {
			return nil, lerr
		}
		return envelopeResult(true, map[string]any{
			"pairs":       page.Pairs,
			"next_cursor": page.NextCursor,
		}, map[string]any{"count": len(page.Pairs)}, "")

	case "preview":
		req, keepSide, rerr := s.mergeRequestFromArgs(ctx, projectUUID, args)
		if rerr != nil {
			return nil, rerr
		}
		plan, perr := s.graphService.PreviewObjectMerge(ctx, req)
		if perr != nil {
			return nil, perr
		}
		out := map[string]any{"plan": plan}
		if keepSide != "" {
			out["keep"] = keepSide
		}
		return envelopeResult(true, out, nil, "")

	case "merge":
		confirmed, _ := args["confirm"].(bool)
		if !confirmed {
			return nil, toolArgErrorf("merge requires confirm=true: it tombstones the absorbed object and repoints every relationship that touched it")
		}
		req, keepSide, rerr := s.mergeRequestFromArgs(ctx, projectUUID, args)
		if rerr != nil {
			return nil, rerr
		}
		res, merr := s.graphService.MergeObjects(ctx, req)
		if merr != nil {
			return nil, merr
		}
		out := map[string]any{
			"merged_version_id": res.MergedVersionID.String(),
			"pairs_settled":     res.PairsSettled,
			"plan":              res.Plan,
		}
		if keepSide != "" {
			out["keep"] = keepSide
		}
		return envelopeResult(true, out, nil, "")

	case "distinct", "defer":
		pairID, perr := uuidArg(args, "pair_id")
		if perr != nil {
			return nil, perr
		}
		reason, _ := args["reason"].(string)
		decidedBy, _ := args["decided_by"].(string)
		status := graph.ConsolidationStatusDistinct
		if action == "defer" {
			status = graph.ConsolidationStatusDeferred
		}
		pair, derr := s.graphService.DecideConsolidationPair(ctx, projectUUID, pairID,
			status, reason, decidedBy)
		if derr != nil {
			return nil, derr
		}
		return envelopeResult(true, map[string]any{
			"pair_id": pair.ID.String(),
			"status":  pair.Status,
		}, nil, "")
	}

	return nil, toolArgErrorf("unknown action %q (one of: discover, queue, preview, merge, distinct, defer)", action)
}

// mergeRequestFromArgs builds a merge request from either a pair id or explicit
// target/source references.
//
// With a pair id, `keep` names the surviving side: "a" (the default) or "b".
// The default is a side and not a heuristic on purpose — a decider that has
// previewed the pair should say which object should live, and a silent
// degree-based choice would merge the other way than the preview showed.
func (s *Service) mergeRequestFromArgs(ctx context.Context, projectID uuid.UUID, args map[string]any) (*graph.ObjectMergeRequest, string, error) {
	req := &graph.ObjectMergeRequest{ProjectID: projectID}
	if v, ok := args["strategy"].(string); ok {
		req.Strategy = v
	}
	if v, ok := args["keep_type"].(string); ok {
		req.KeepType = v
	}
	if v, ok := args["reason"].(string); ok {
		req.Reason = v
	}
	if v, ok := args["decided_by"].(string); ok {
		req.DecidedBy = v
	}
	// Optional drop budget: absent means "no budget" (the pre-budget behaviour),
	// so only a caller that reasons about edge loss is constrained. Preview
	// accepts it too so one argument set can be replayed from preview to merge.
	//
	// Presence is checked before intArg: intArg reports a wrong-typed value as
	// "absent", and for a safety guard that is the unsafe direction — a caller
	// that asked for max_relationships_dropped:"0" would silently get no budget
	// at all rather than zero. Refuse anything we cannot read as an integer.
	if raw, present := args["max_relationships_dropped"]; present && raw != nil {
		v, ok, err := intArg(args, "max_relationships_dropped")
		if err != nil {
			return nil, "", err
		}
		if !ok {
			return nil, "", toolArgErrorf(
				"max_relationships_dropped must be an integer, got %T", raw)
		}
		if v < 0 {
			return nil, "", toolArgErrorf("max_relationships_dropped must be >= 0, got %d", v)
		}
		req.MaxRelationshipsDropped = &v
	}

	pairIDStr, _ := args["pair_id"].(string)
	if strings.TrimSpace(pairIDStr) == "" {
		target, _ := args["target"].(string)
		source, _ := args["source"].(string)
		if strings.TrimSpace(target) == "" || strings.TrimSpace(source) == "" {
			return nil, "", toolArgErrorf("pass pair_id, or both target and source (canonical id, entity id or key)")
		}
		targetID, err := s.graphService.ResolveCanonicalRef(ctx, projectID, target)
		if err != nil {
			return nil, "", err
		}
		sourceID, err := s.graphService.ResolveCanonicalRef(ctx, projectID, source)
		if err != nil {
			return nil, "", err
		}
		req.TargetCanonicalID = targetID
		req.SourceCanonicalID = sourceID
		return req, "", nil
	}

	pairID, err := uuid.Parse(strings.TrimSpace(pairIDStr))
	if err != nil {
		return nil, "", toolArgErrorf("invalid pair_id: %w", err)
	}
	pair, err := s.graphService.GetConsolidationPair(ctx, projectID, pairID)
	if err != nil {
		return nil, "", err
	}

	keep, _ := args["keep"].(string)
	keep = strings.ToLower(strings.TrimSpace(keep))
	switch keep {
	case "", "a":
		req.TargetCanonicalID, req.SourceCanonicalID = pair.ACanonicalID, pair.BCanonicalID
		keep = "a"
	case "b":
		req.TargetCanonicalID, req.SourceCanonicalID = pair.BCanonicalID, pair.ACanonicalID
		keep = "b"
	default:
		return nil, "", toolArgErrorf("keep must be \"a\" or \"b\"")

	}
	return req, keep, nil
}

// uuidArg parses a required UUID argument.
func uuidArg(args map[string]any, key string) (uuid.UUID, error) {
	raw, _ := args[key].(string)
	if strings.TrimSpace(raw) == "" {
		return uuid.Nil, toolArgErrorf("missing required parameter: %s", key)
	}
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil {
		return uuid.Nil, toolArgErrorf("invalid %s: %w", key, err)
	}
	return id, nil
}
