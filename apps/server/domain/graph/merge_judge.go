package graph

import (
	"context"

	"github.com/google/uuid"
)

// DefaultMergeJudgeThreshold is the minimum calibrated confidence a
// decision-model verdict needs before the merge acts on it. Anything below it
// is recorded for the audit trail but the pair is left for review exactly as it
// would be without a judge.
const DefaultMergeJudgeThreshold float32 = 0.85

// DefaultMergeJudgeMaxPerRun caps how many judge calls one branch merge may
// make. A judge is optional and cheap, but an unbounded call count on a large
// extraction branch would still be an unbounded spend.
const DefaultMergeJudgeMaxPerRun = 50

// MergeJudge asks a closed question about two objects the cosine similarity
// probe already paired: do they describe the same real-world entity, and if so
// which side's property values are more likely current?
//
// It is deliberately narrower than a chat completion: the caller needs one
// calibrated verdict, not prose. Implementations must be deterministic for the
// same inputs where their provider allows it, and return an error rather than a
// guessed verdict when the model's answer cannot be parsed.
type MergeJudge interface {
	JudgeSameEntity(ctx context.Context, req MergeJudgeRequest) (MergeJudgeVerdict, error)
}

// MergeJudgeCandidate is the object excerpt a judge sees. Internal provenance
// properties (leading underscore) are omitted by the caller: they differ on
// every extraction and would flood the prompt without helping identity.
type MergeJudgeCandidate struct {
	CanonicalID uuid.UUID
	Type        string
	Name        string
	Key         string
	Namespace   string
	Status      string
	Description string
	Labels      []string
	Properties  map[string]any
}

// MergeJudgeRequest is one similarity-probe pair. SimilarityScore is the cosine
// score (0–1) that caused the pair to be probed, useful context for the model
// and for the audit record.
type MergeJudgeRequest struct {
	ProjectID       uuid.UUID
	SimilarityScore float32
	Source          MergeJudgeCandidate
	Target          MergeJudgeCandidate
}

// MergeJudgeVerdict is the judge's answer. PreferredVersion is "source" or
// "target" when the objects are the same entity but their values disagree;
// empty means no preference (the merge then fills only empty target fields).
type MergeJudgeVerdict struct {
	SameEntity       bool
	Confidence       float32
	PreferredVersion string
	Model            string
}

// MergeJudgeRecord is the serializable audit form of a verdict attached to a
// merge summary. Decided is false when Confidence was below the configured
// threshold, so the reviewer can see that a judge ran but did not act.
type MergeJudgeRecord struct {
	SameEntity       bool    `json:"same_entity"`
	Confidence       float32 `json:"confidence"`
	PreferredVersion string  `json:"preferred_version,omitempty"`
	Model            string  `json:"model,omitempty"`
	Decided          bool    `json:"decided"`
}

// applyMergeJudgeVerdict records verdict on a similarity-probe summary and
// applies the one status change a judge may make: a confident "different
// entities" answer turns the parked "similar" candidate back into an ordinary
// addition. A confident "same entity" answer keeps the "similar" status; the
// merge then absorbs it using similarityActionForSummary. An uncertain answer
// changes nothing. It returns true when the object became a distinct addition.
func applyMergeJudgeVerdict(sum *BranchMergeObjectSummary, verdict MergeJudgeVerdict, threshold float32) bool {
	if sum == nil {
		return false
	}
	decided := verdict.Confidence >= threshold
	sum.JudgeVerdict = &MergeJudgeRecord{
		SameEntity:       verdict.SameEntity,
		Confidence:       verdict.Confidence,
		PreferredVersion: verdict.PreferredVersion,
		Model:            verdict.Model,
		Decided:          decided,
	}
	if !decided || verdict.SameEntity {
		return false
	}
	// The judge says this is a different entity that merely embeds close to an
	// existing one (a sibling, not a duplicate). Let the ordinary add path
	// clone it instead of parking it for review; the similarity fields stay on
	// the summary as the reason it was judged.
	sum.Status = "added"
	sum.Resolution = ""
	return true
}

// similarityActionForSummary returns the property policy for a "similar"
// summary. A confident same-entity verdict overrides the preset's action: the
// judge-selected side wins conflicting values, while an uncertain verdict
// falls back to the preset (usually "suggest", i.e. leave for review).
func similarityActionForSummary(sum *BranchMergeObjectSummary, fallback string) string {
	if sum == nil || sum.JudgeVerdict == nil || !sum.JudgeVerdict.Decided || !sum.JudgeVerdict.SameEntity {
		return fallback
	}
	if sum.JudgeVerdict.PreferredVersion == "source" {
		return "mine"
	}
	return "enrich"
}

// judgeSimilarObjects runs the optional decision-model judge over the objects
// the similarity probe classified as "similar". It is best-effort: an error or
// an unparseable answer leaves that pair for review. It returns the number of
// calls made, the number of confident same-entity verdicts, and the number of
// confident distinct-entity verdicts (objects reclassified as "added").
func (s *Service) judgeSimilarObjects(
	ctx context.Context,
	projectID uuid.UUID,
	threshold float32,
	maxPerRun int,
	objectSummaries []*BranchMergeObjectSummary,
	sourceObjects map[uuid.UUID]*BranchObjectHead,
	targetObjects map[uuid.UUID]*BranchObjectHead,
) (calls, same, distinct int) {
	if s.mergeJudge == nil {
		return 0, 0, 0
	}
	if threshold <= 0 || threshold > 1 {
		threshold = DefaultMergeJudgeThreshold
	}
	if maxPerRun <= 0 {
		maxPerRun = DefaultMergeJudgeMaxPerRun
	}

	for _, sum := range objectSummaries {
		if calls >= maxPerRun {
			break
		}
		if sum.Status != "similar" || sum.SimilarTargetID == nil {
			continue
		}
		src := sourceObjects[sum.CanonicalID]
		tgt := targetObjects[*sum.SimilarTargetID]
		if src == nil || tgt == nil {
			continue
		}

		calls++
		verdict, err := s.mergeJudge.JudgeSameEntity(ctx, MergeJudgeRequest{
			ProjectID:       projectID,
			SimilarityScore: sum.SimilarityScore,
			Source:          mergeJudgeCandidate(src),
			Target:          mergeJudgeCandidate(tgt),
		})
		if err != nil {
			// A judge is an optional aid: a provider outage must never fail or
			// stall the merge, so the pair stays on the branch for review.
			if s.log != nil {
				s.log.Warn("merge judge failed; leaving similarity pair for review",
					"canonical_id", sum.CanonicalID.String(),
					"error", err)
			}
			continue
		}

		if applyMergeJudgeVerdict(sum, verdict, threshold) {
			distinct++
			continue
		}
		if sum.JudgeVerdict != nil && sum.JudgeVerdict.Decided && sum.JudgeVerdict.SameEntity {
			same++
		}
	}
	return calls, same, distinct
}

// mergeJudgeCandidate flattens a branch head for the judge prompt. Provenance
// keys are internal bookkeeping and are skipped; everything else is passed
// through so the judge sees the same facts a reviewer would.
func mergeJudgeCandidate(head *BranchObjectHead) MergeJudgeCandidate {
	if head == nil {
		return MergeJudgeCandidate{}
	}
	props := make(map[string]any, len(head.Properties))
	for k, v := range head.Properties {
		if len(k) > 0 && k[0] == '_' {
			continue
		}
		props[k] = v
	}
	name := ""
	if head.Name != nil {
		name = *head.Name
	}
	key := ""
	if head.Key != nil {
		key = *head.Key
	}
	namespace := ""
	if head.Namespace != nil {
		namespace = *head.Namespace
	}
	status := ""
	if head.Status != nil {
		status = *head.Status
	}
	description, _ := props["description"].(string)
	return MergeJudgeCandidate{
		CanonicalID: head.CanonicalID,
		Type:        head.Type,
		Name:        name,
		Key:         key,
		Namespace:   namespace,
		Status:      status,
		Description: description,
		Labels:      head.Labels,
		Properties:  props,
	}
}
