package sources

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// Source event sentinel errors.
var (
	ErrSourceAppNotFound           = errors.New("sources: source app not found")
	ErrSourceEventInvalidSignature = errors.New("sources: invalid webhook signature")
	ErrSourceEventMalformed        = errors.New("sources: malformed webhook payload")
	ErrSourceEventNoCredentials    = errors.New("sources: source app credentials are not readable")
)

const asyncSourceEventTimeout = 2 * time.Minute

// SourceEventDispatcher verifies provider webhooks and dispatches matching
// source triggers to agent runs.
type SourceEventDispatcher struct {
	repo        *Repository
	agents      *agents.Repository
	key         []byte
	apiBaseURL  string
	minter      *githubapp.TokenMinter
	newClient   func(baseURL, token string) *githubapp.Client
	workObjects SourceWorkObjectStore
	objectTypes ObjectTypeProvisioner
	reviewGates *ReviewGateService
	reworker    WorkItemReworker
	laneRetries ReviewLaneRetryStore
	log         *slog.Logger
}

// ReviewLaneRetryStore clears the per-item failure state a review lane earned
// while pinned to an older head. A durable block and the failure ledger are
// scoped to the head that produced them; a new head is new work and must be
// dispatchable again (issue #1823). The agents repository implements it; the
// dispatcher only needs these two writes.
type ReviewLaneRetryStore interface {
	ClearWorkBlock(ctx context.Context, canonicalID string) (bool, error)
	ClearWorkItemState(ctx context.Context, projectID, canonicalID string) error
}

// SetObjectTypes installs the schema-pack provisioner so an issue event can
// ensure GitHubIssue exists on a source created before the type was added.
func (d *SourceEventDispatcher) SetObjectTypes(p ObjectTypeProvisioner) {
	d.objectTypes = p
}

// SetReviewGateService installs the server-owned review aggregation service.
func (d *SourceEventDispatcher) SetReviewGateService(g *ReviewGateService) {
	d.reviewGates = g
}

// SetWorkItemReworker installs the coding rework dispatcher. A failing PR check
// suite uses the same review→revision transition (and its revision cap and
// foreign-claim guard) as a reviewer requesting changes.
func (d *SourceEventDispatcher) SetWorkItemReworker(r WorkItemReworker) {
	d.reworker = r
}

// SourceWorkObjectStore is the graph upsert surface the workflow dispatcher
// needs. A source without a workflow keeps the direct trigger path.
type SourceWorkObjectStore interface {
	CreateOrUpdateByExternalRef(ctx context.Context, projectID uuid.UUID, req *graph.CreateGraphObjectRequest, actorID *uuid.UUID, ref graph.ExternalRefIdentity) (*graph.GraphObjectResponse, bool, error)
	FindHeadObjectByExternalRef(ctx context.Context, projectID, objType string, ref graph.ExternalRefIdentity) (*graph.GraphObject, error)
}

// githubRef is the keyless identity of a GitHub record: the source registration
// that owns it, the provider coordinate (`owner/repo#123`), and the review lane
// when the record is a lane. It replaces the encoded `github:<source>:...` key.
func githubRef(sourceID uuid.UUID, repo string, number int, lane string) graph.ExternalRefIdentity {
	return graph.NewExternalRef(sourceID, fmt.Sprintf("%s#%d", repo, number), lane)
}

// WireSourceWorkObjectStore injects the graph service into the dispatcher.
func WireSourceWorkObjectStore(d *SourceEventDispatcher, store SourceWorkObjectStore) {
	if d != nil {
		d.workObjects = store
	}
}

// NewSourceEventDispatcher builds the dispatcher from the deployment config.
func NewSourceEventDispatcher(repo *Repository, agentsRepo *agents.Repository, cfg *config.Config, log *slog.Logger) *SourceEventDispatcher {
	keyHex, baseURL := "", ""
	if cfg != nil {
		keyHex = cfg.LLMProvider.EncryptionKey
		baseURL = cfg.GitHubSource.APIBaseURL
	}
	key, err := hex.DecodeString(keyHex)
	if err != nil && log != nil {
		log.Error("sources: invalid LLM_ENCRYPTION_KEY; source app credentials are unreadable", "error", err)
		key = nil
	}
	d := &SourceEventDispatcher{
		repo:       repo,
		agents:     agentsRepo,
		key:        key,
		apiBaseURL: baseURL,
		minter:     githubapp.NewTokenMinter(baseURL, nil),
		newClient: func(baseURL, token string) *githubapp.Client {
			return githubapp.NewClient(baseURL, token, nil)
		},
		log: log.With(logger.Scope("sources.events")),
	}
	// Only install the retry store when the repository is real: a typed nil in
	// the interface would panic on its first method call.
	if agentsRepo != nil {
		d.laneRetries = agentsRepo
	}
	return d
}

// VerifiedSourceEvent is an authenticated, parsed delivery ready to process.
type VerifiedSourceEvent struct {
	Event    string
	Delivery string
	App      *SourceApp
	Payload  *githubapp.WebhookPayload
}

// Verify resolves the App, verifies the signature, and parses the payload. It
// never trusts the body before the App's secret is verified.
func (d *SourceEventDispatcher) Verify(ctx context.Context, webhookKey uuid.UUID, event, delivery, signature string, body []byte) (*VerifiedSourceEvent, error) {
	app, err := d.repo.FindSourceAppByWebhookKey(ctx, webhookKey)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSourceAppNotFound
		}
		return nil, err
	}
	if len(d.key) == 0 {
		return nil, ErrSourceEventNoCredentials
	}
	secret, err := OpenSourceBlob(d.key, app.WebhookSecretEncrypted)
	if err != nil {
		return nil, ErrSourceEventNoCredentials
	}
	if !githubapp.VerifyWebhook(string(secret), body, signature) {
		return nil, ErrSourceEventInvalidSignature
	}
	if strings.TrimSpace(delivery) == "" {
		return nil, fmt.Errorf("%w: missing delivery id", ErrSourceEventMalformed)
	}
	payload, err := githubapp.ParseWebhook(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSourceEventMalformed, err)
	}
	return &VerifiedSourceEvent{Event: event, Delivery: delivery, App: app, Payload: payload}, nil
}

// Process routes a verified delivery. It is safe to run after the inbound
// request has returned 202.
func (d *SourceEventDispatcher) Process(ctx context.Context, v *VerifiedSourceEvent) error {
	switch v.Event {
	case "pull_request":
		return d.handlePullRequest(ctx, v)
	case "push":
		return d.handlePush(ctx, v)
	case "issues":
		return d.handleIssues(ctx, v)
	case "check_suite":
		return d.handleCheckSuite(ctx, v)
	case "check_run":
		return d.handleCheckRun(ctx, v)
	case "installation":
		return d.handleInstallation(ctx, v)
	case "installation_repositories":
		return d.handleInstallationRepositories(ctx, v)
	default:
		return nil
	}
}

// ProcessAsync processes a verified delivery on a detached, bounded context.
func (d *SourceEventDispatcher) ProcessAsync(v *VerifiedSourceEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), asyncSourceEventTimeout)
	defer cancel()
	if err := d.Process(ctx, v); err != nil && d.log != nil {
		d.log.Warn("source event processing failed", "event", v.Event, "delivery", v.Delivery, "error", err)
	}
}

// HandleWebhook is the synchronous verify+process path.
func (d *SourceEventDispatcher) HandleWebhook(ctx context.Context, webhookKey uuid.UUID, event, delivery, signature string, body []byte) error {
	v, err := d.Verify(ctx, webhookKey, event, delivery, signature, body)
	if err != nil || v == nil {
		return err
	}
	return d.Process(ctx, v)
}

func (d *SourceEventDispatcher) handlePullRequest(ctx context.Context, v *VerifiedSourceEvent) error {
	p := v.Payload
	repoName := p.Repository.FullName
	if p.AuthoredBy(v.App.Slug) {
		return nil
	}
	sources, err := d.repo.ListSourcesByAppAndInstallation(ctx, v.App.ID, strconv.FormatInt(p.Installation.ID, 10))
	if err != nil {
		return err
	}
	allowed := make([]*Source, 0, len(sources))
	for _, src := range sources {
		if repoAllowed(src.Config, repoName) {
			allowed = append(allowed, src)
		}
	}
	if len(allowed) == 0 {
		return nil
	}

	subject := fmt.Sprintf("%s#%d", repoName, p.PullNumber())
	if p.Action == "closed" || p.Action == "converted_to_draft" {
		for _, src := range allowed {
			linkState := "closed"
			if p.Action == "converted_to_draft" {
				linkState = "draft"
			}
			link, err := d.ensureIssuePRLink(ctx, src, p, &githubapp.PullRequestState{
				HeadSHA: p.PullRequest.Head.SHA, State: linkState,
			}, subject)
			if err != nil {
				return err
			}
			if link != nil && link.State == "merged" && link.ClosesIssue {
				token, terr := d.mintToken(ctx, v.App, p.Installation.ID, repoName)
				if terr == nil {
					client := d.newClient(d.apiBaseURL, token)
					if cerr := client.CloseIssue(ctx, repoName, link.IssueNumber); cerr != nil {
						// Leave the claim labels alone: an issue the close did not
						// reach is still open, and stripping its claim would let
						// the next reconciler tick re-dispatch a run for a fix
						// that already merged. Retry the close next event.
						if d.log != nil {
							d.log.Warn("failed to close merged issue", "issue", link.IssueNumber, "repo", repoName, "error", cerr)
						}
					} else {
						// The claim labels are a projection of the item's
						// lifecycle: a closed item must not keep advertising
						// "status: in-progress" and a manager, or the board looks
						// active and every other lane treats the issue as claimed
						// for ever.
						for _, label := range []string{issueClaimStatusLabel, issueClaimBlockedLabel, issueClaimManagerLabel} {
							if rerr := client.RemoveIssueLabel(ctx, repoName, link.IssueNumber, label); rerr != nil && d.log != nil {
								d.log.Warn("failed to retire issue claim label", "issue", link.IssueNumber, "repo", repoName, "label", label, "error", rerr)
							}
						}
					}
				}
			}
			if handled, err := d.processWorkflowEvent(ctx, src, nil, &githubapp.PullRequestState{
				HeadSHA: p.PullRequest.Head.SHA, State: "closed",
			}, p, subject); err != nil {
				return err
			} else if handled {
				continue
			}
			runs, err := d.repo.CancelSourceSubjectClaims(ctx, src.ProjectID, src.ID, subject)
			if err != nil {
				return err
			}
			d.cancelRuns(ctx, runs)
		}
		return nil
	}
	// Only a merged/closed pull request is skipped outright. A draft still needs
	// its review-lane bookkeeping: the lane's head_sha is written on this path,
	// and dropping a draft's synchronize pinned every later retry to the stale
	// head the lane was created with (#1822).
	if p.PullRequest.Merged || (p.PullRequest.State != "" && p.PullRequest.State != "open") {
		return nil
	}
	if !p.IsRelevantPullRequestAction() && p.Action != "labeled" && p.Action != "unlabeled" && p.Action != "edited" {
		return nil
	}

	// One installation token scoped to the event repo is enough for every source.
	token, err := d.mintToken(ctx, v.App, p.Installation.ID, repoName)
	if err != nil {
		return err
	}
	state, err := d.newClient(d.apiBaseURL, token).GetPullRequest(ctx, repoName, p.PullNumber())
	if err != nil {
		return err
	}
	if state.Merged || (state.State != "" && state.State != "open") {
		return nil
	}
	if state.Draft {
		// Bookkeeping only for a draft: refresh the review subject and the lane
		// head (retiring the stale reviewer run) but dispatch no review run.
		// The lane is left in a non-pickup status, so the reconciler does not
		// start one either. Without this a draft keeps the head the lane was
		// created with for as long as it stays a draft, and a retry then
		// re-dispatches a run the live head has already invalidated (#1822).
		for _, src := range allowed {
			if err := d.ensureReviewSubject(ctx, v, src, p, state, subject); err != nil {
				return err
			}
		}
		return nil
	}
	if p.Action == "edited" {
		// An edit can retarget the base. The same head is then evaluated against
		// a different tip, so an ancestry-only approval bound to the old base (or
		// any pending review) must be refreshed. Refresh the review subject only;
		// a pure edit does not warrant a new review run.
		for _, src := range allowed {
			if err := d.ensureReviewSubject(ctx, v, src, p, state, subject); err != nil {
				return err
			}
		}
		return nil
	}

	for _, src := range allowed {
		if err := d.dispatchPullRequestSource(ctx, v, src, subject, state); err != nil {
			return err
		}
	}
	return nil
}

// handlePush reacts to a push that moves a pull request's base branch. An
// ancestry-only approval is valid only for the exact base tip it was verified
// against; a push to that base branch moves the tip but emits no pull_request
// delivery, so without this path the green `reviewed` check would outlive its
// evidence and approve content nobody reviewed (#1929).
//
// The gate row already carries the verified base SHA, so the decision is a
// lookup: reopen every ancestry-only approval bound to the branch's previous tip
// and republish the required check red for its head. The previous tip is also the
// discriminator for "is this push a PR base": a gate bound to it can only belong
// to a pull request based on the pushed branch.
func (d *SourceEventDispatcher) handlePush(ctx context.Context, v *VerifiedSourceEvent) error {
	p := v.Payload
	if p == nil || v.App == nil || d.repo == nil || d.reviewGates == nil {
		return nil
	}
	branch, ok := p.PushedBranch()
	if !ok {
		return nil
	}
	before := strings.TrimSpace(p.Before)
	after := strings.TrimSpace(p.After)
	if before == "" || after == "" || strings.EqualFold(before, after) {
		// No tip moved (or the delivery does not say where it moved): there is
		// no new base to invalidate an approval against.
		return nil
	}
	if p.AuthoredBySender(v.App.Slug) {
		return nil
	}
	repoName := p.Repository.FullName
	sources, err := d.repo.ListSourcesByAppAndInstallation(ctx, v.App.ID, strconv.FormatInt(p.Installation.ID, 10))
	if err != nil {
		return err
	}
	allowed := make([]*Source, 0, len(sources))
	for _, src := range sources {
		if repoAllowed(src.Config, repoName) && d.sourceOwnsReviewGate(ctx, src) {
			allowed = append(allowed, src)
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	token, err := d.mintToken(ctx, v.App, p.Installation.ID, repoName)
	if err != nil {
		return err
	}
	client := d.newClient(d.apiBaseURL, token)
	// Two sources can mirror the same repository in one project; the gate is
	// project-wide, so reopening it once is enough.
	seen := make(map[uuid.UUID]struct{}, len(allowed))
	for _, src := range allowed {
		if _, ok := seen[src.ProjectID]; ok {
			continue
		}
		seen[src.ProjectID] = struct{}{}
		gates, err := d.reviewGates.ReopenAncestryForBase(ctx, src.ProjectID, repoName, before, after)
		if err != nil {
			return err
		}
		for _, gate := range gates {
			if gate == nil || strings.TrimSpace(gate.HeadSHA) == "" {
				continue
			}
			if err := client.CreateReviewedCheck(ctx, repoName, gate.HeadSHA, "failure", "reviewed: unapprovable", reviewGateAncestryInvalidatedSummary(gate, after)); err != nil && d.log != nil {
				d.log.Warn("sources: failed to republish an invalidated ancestry-only reviewed check",
					"repo", repoName, "subject", gate.SubjectRef, "head_sha", gate.HeadSHA, "error", err)
			}
			d.ensureReopenedAncestryLanes(ctx, src, repoName, branch, after, gate)
		}
	}
	return nil
}

// ensureReopenedAncestryLanes materializes the reviewer lanes for a head whose
// ancestry-only approval a base push invalidated, so the head can actually be
// re-reviewed against the current base. A push delivery carries no pull request
// body, so the pull request number comes from the gate's subject ref and the
// lane title falls back to that ref.
func (d *SourceEventDispatcher) ensureReopenedAncestryLanes(ctx context.Context, src *Source, repoName, branch, baseSHA string, gate *ReviewGate) {
	if d.workObjects == nil || gate == nil || len(gate.RequiredReviewers) == 0 {
		return
	}
	number := reviewSubjectNumber(gate.SubjectRef)
	if number <= 0 {
		return
	}
	p := &githubapp.WebhookPayload{
		Repository: githubapp.WebhookRepo{FullName: repoName},
		PullRequest: githubapp.WebhookPullRequest{
			Number: number, State: "open",
			Base: githubapp.WebhookRef{Ref: branch, SHA: baseSHA},
			Head: githubapp.WebhookRef{SHA: gate.HeadSHA},
		},
	}
	state := &githubapp.PullRequestState{Number: number, State: "open", HeadSHA: gate.HeadSHA, BaseRef: branch, BaseSHA: baseSHA}
	if err := d.ensureReviewLanes(ctx, src, p, state, strings.ToLower(gate.SubjectRef), gate.HeadSHA, gate); err != nil && d.log != nil {
		d.log.Warn("sources: failed to materialize review lanes for an invalidated ancestry-only head",
			"subject", gate.SubjectRef, "head_sha", gate.HeadSHA, "error", err)
	}
}

// reviewSubjectNumber parses the pull request number out of a canonical review
// subject ref ("owner/repo#123"). It returns 0 when the ref has no number.
func reviewSubjectNumber(subjectRef string) int {
	i := strings.LastIndex(subjectRef, "#")
	if i < 0 || i == len(subjectRef)-1 {
		return 0
	}
	n, err := strconv.Atoi(subjectRef[i+1:])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func (d *SourceEventDispatcher) dispatchPullRequestSource(ctx context.Context, v *VerifiedSourceEvent, src *Source, subject string, state *githubapp.PullRequestState) error {
	p := v.Payload
	repoName := p.Repository.FullName
	if _, err := d.ensureIssuePRLink(ctx, src, p, state, subject); err != nil {
		return err
	}
	ev := &SourceEvent{
		ProjectID:   src.ProjectID,
		SourceID:    src.ID,
		DeliveryID:  v.Delivery,
		EventType:   "pull_request",
		Action:      p.Action,
		SubjectType: "pull_request",
		SubjectRef:  subject,
		HeadSHA:     p.PullRequest.Head.SHA,
		Payload: map[string]any{
			"repo":     repoName,
			"number":   p.PullNumber(),
			"title":    p.PullRequest.Title,
			"headSha":  p.PullRequest.Head.SHA,
			"baseSha":  p.PullRequest.Base.SHA,
			"baseRef":  p.PullRequest.Base.Ref,
			"headRef":  p.PullRequest.Head.Ref,
			"action":   p.Action,
			"delivery": v.Delivery,
		},
	}
	inserted, err := d.repo.InsertSourceEvent(ctx, ev)
	if err != nil {
		return err
	}
	if !inserted {
		return nil
	}
	if err := d.processPullRequestSource(ctx, v, src, subject, state, ev); err != nil {
		// Leave no row behind: a redelivery must be able to retry.
		_ = d.repo.DeleteSourceEvent(ctx, src.ProjectID, ev.ID)
		return err
	}
	return nil
}

func reviewSubjectLabels(labels []string) []any {
	out := make([]any, 0, len(labels))
	for _, label := range labels {
		out = append(out, label)
	}
	return out
}

// reviewSubjectLabelNames reads the pull request's labels, preferring a live
// state read over the delivery payload (the payload of a replayed or synthetic
// event can omit them).
func reviewSubjectLabelNames(p *githubapp.WebhookPayload, state *githubapp.PullRequestState) []string {
	if state != nil && len(state.Labels) > 0 {
		return append([]string(nil), state.Labels...)
	}
	if p == nil {
		return nil
	}
	names := make([]string, 0, len(p.PullRequest.Labels))
	for _, label := range p.PullRequest.Labels {
		if name := strings.TrimSpace(label.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// pullRequestIsDraft reports whether the head is a draft, preferring the live
// state read. The review lane carries it so a reviewer's rule conditions can
// name it, and the gate's selection bag carries the same value.
func pullRequestIsDraft(p *githubapp.WebhookPayload, state *githubapp.PullRequestState) bool {
	if state != nil {
		return state.Draft
	}
	return p != nil && p.PullRequest.Draft
}

// reviewSubjectProperties builds the provider-owned review subject's property
// bag. It is the single source for the subject, and the lane for that subject is
// projected from it (reviewLaneProperties), so selection and dispatch see the
// same values.
func reviewSubjectProperties(p *githubapp.WebhookPayload, state *githubapp.PullRequestState, subject string) map[string]any {
	headSHA := p.PullRequest.Head.SHA
	if state != nil && state.HeadSHA != "" {
		headSHA = state.HeadSHA
	}
	title := strings.TrimSpace(p.PullRequest.Title)
	if title == "" {
		title = subject
	}
	// The live base tip comes from the fetched pull request, not the webhook
	// payload: a replayed delivery carries the base as it was at delivery time,
	// and the gate must compare against the current base.
	baseSHA := strings.TrimSpace(p.PullRequest.Base.SHA)
	if state != nil {
		if sha := strings.TrimSpace(state.BaseSHA); sha != "" {
			baseSHA = sha
		}
	}
	// The author identity is part of the review subject: a bot author marks a
	// source-trigger run, and the gate needs a second independent reviewer agent
	// before it may approve (#1005).
	authorLogin, authorType := pullRequestAuthorIdentity(p, state)
	props := map[string]any{
		"repo": p.Repository.FullName, "pr_number": p.PullNumber(), "title": title,
		"head_sha": headSHA, "base_sha": baseSHA,
		"state": p.PullRequest.State, "labels": reviewSubjectLabels(reviewSubjectLabelNames(p, state)),
		"status": "open", "author": authorLogin, "author_type": authorType,
		"draft": pullRequestIsDraft(p, state),
	}
	if changed := pullRequestChangedFiles(p, state); changed > 0 {
		props["changed_files"] = changed
	}
	return props
}

// ensureReviewSubject emits the provider-owned review subject and snapshots the
// reviewer agents that match it. Reviewer selection is agent-driven; this
// function never writes a reviewer list into the source.
func (d *SourceEventDispatcher) ensureReviewSubject(ctx context.Context, v *VerifiedSourceEvent, src *Source, p *githubapp.WebhookPayload, state *githubapp.PullRequestState, subject string) error {
	if d.workObjects == nil || p == nil || src == nil || !d.sourceOwnsReviewGate(ctx, src) {
		return nil
	}
	repoName := p.Repository.FullName
	headSHA := p.PullRequest.Head.SHA
	if state != nil && state.HeadSHA != "" {
		headSHA = state.HeadSHA
	}
	title := strings.TrimSpace(p.PullRequest.Title)
	if title == "" {
		title = subject
	}
	if d.objectTypes != nil {
		if err := d.objectTypes.EnsureObjectTypes(ctx, src.ProjectID.String(), (&githubAppProvider{}).ObjectTypes()); err != nil {
			return fmt.Errorf("sources: ensure review subject schema: %w", err)
		}
	}
	ref := githubRef(src.ID, repoName, p.PullNumber(), "")
	props := reviewSubjectProperties(p, state, subject)
	resp, _, err := d.workObjects.CreateOrUpdateByExternalRef(ctx, src.ProjectID, &graph.CreateGraphObjectRequest{
		Type: "GitHubPullRequest", Name: &title, Properties: props,
	}, nil, ref)
	if err != nil {
		return fmt.Errorf("sources: upsert review subject: %w", err)
	}
	if d.reviewGates != nil && resp != nil {
		gate, err := d.reviewGates.Ensure(ctx, src.ProjectID, "GitHubPullRequest", subject, headSHA, props)
		if err != nil {
			return fmt.Errorf("sources: ensure review gate: %w", err)
		}
		currentBaseSHA := ""
		if state != nil {
			currentBaseSHA = strings.TrimSpace(state.BaseSHA)
		}
		// An ancestry-only approval is bound to the base tip it was verified
		// against. When that tip moves (retarget or force-push), the same head
		// adds content relative to the live base, so a green check computed for
		// the old base must not be reused. Ensure has reopened the gate; publish
		// the required check red for this head so branch protection cannot read
		// the stale green.
		ancestryInvalidated := reviewGateAncestryInvalidated(gate, currentBaseSHA)
		switch {
		case gate == nil:
		case gate.Status == ReviewGateUnapprovable:
			// The head has no reviewable diff. Do not materialize another round
			// of reviewer lanes for a verdict that can never be recorded; make
			// the required check terminal with the recorded reason (#1022).
			if v != nil && v.App != nil {
				if token, terr := d.mintToken(ctx, v.App, p.Installation.ID, repoName); terr == nil {
					_ = d.newClient(d.apiBaseURL, token).CreateReviewedCheck(ctx, repoName, headSHA, "failure", "reviewed: unapprovable", reviewGateUnapprovableSummary(gate))
				}
			}
		case ancestryInvalidated:
			// The approval no longer holds for the live base. Republish the
			// required check as a failure so the head keeps a green check only
			// while the verified base still matches, then let the ordinary lane
			// path collect a real review against the current base (#1910 review).
			if v != nil && v.App != nil {
				if token, terr := d.mintToken(ctx, v.App, p.Installation.ID, repoName); terr == nil {
					_ = d.newClient(d.apiBaseURL, token).CreateReviewedCheck(ctx, repoName, headSHA, "failure", "reviewed: unapprovable", reviewGateAncestryInvalidatedSummary(gate, currentBaseSHA))
				}
			}
			if len(gate.RequiredReviewers) > 0 {
				if err := d.ensureReviewLanes(ctx, src, p, state, subject, headSHA, gate); err != nil {
					return fmt.Errorf("sources: ensure review lanes: %w", err)
				}
			}
		case gate.Status == ReviewGateAncestryOnly:
			// The head is an ancestry-only merge-back: its tree is identical to
			// the base tip, so there is nothing to review and the required check
			// is green. Do not materialize reviewer lanes for it, and republish
			// the recorded reason so a webhook replay keeps the check green
			// (#1910).
			if v != nil && v.App != nil {
				if token, terr := d.mintToken(ctx, v.App, p.Installation.ID, repoName); terr == nil {
					_ = d.newClient(d.apiBaseURL, token).CreateReviewedCheck(ctx, repoName, headSHA, "success", "reviewed: approved", reviewGateAncestryOnlySummary(gate))
				}
			}
		case len(gate.RequiredReviewers) > 0:
			if err := d.ensureReviewLanes(ctx, src, p, state, subject, headSHA, gate); err != nil {
				return fmt.Errorf("sources: ensure review lanes: %w", err)
			}
			if gate.Status == ReviewGatePending && v != nil && v.App != nil {
				if token, terr := d.mintToken(ctx, v.App, p.Installation.ID, repoName); terr == nil {
					_ = d.newClient(d.apiBaseURL, token).CreateCheck(ctx, repoName, headSHA, "reviewed", "in_progress", "", "reviewed: pending", "Waiting for all required reviewers.")
				}
			}
		}
	}
	return nil
}

// ensureReviewLanes materializes one claimable work item per required reviewer.
// The parent GitHubPullRequest is shared state, so reviewer agents cannot use it
// as their work subject: the work claim permits one live run per subject.
func (d *SourceEventDispatcher) ensureReviewLanes(ctx context.Context, src *Source, p *githubapp.WebhookPayload, state *githubapp.PullRequestState, subject, headSHA string, gate *ReviewGate) error {
	repoName := p.Repository.FullName
	title := strings.TrimSpace(p.PullRequest.Title)
	if title == "" {
		title = subject
	}
	// The lane's item properties come from the subject through the one
	// projection; only the mint-time plumbing and the lifecycle status are added
	// below, so what selection evaluated is what dispatch offers.
	subjectProps := reviewSubjectProperties(p, state, subject)
	draft := pullRequestIsDraft(p, state)
	for _, reviewer := range gate.RequiredReviewers {
		if strings.TrimSpace(reviewer.AgentID) == "" || strings.TrimSpace(reviewer.Name) == "" {
			continue
		}
		// One lane per (pull request, reviewer): the head is a mutable property,
		// not part of the identity, so a new commit updates the same lane instead
		// of minting a second one that then has to be cancelled separately.
		laneRef := githubRef(src.ID, repoName, p.PullNumber(), reviewer.Name)
		laneName := title + " · " + reviewer.Name
		status := "ready"
		if draft {
			// A draft head is bookkept but not reviewed. Keep the lane out of
			// the pickup status so the reconciler does not dispatch a run for
			// an unreviewable draft (#1822).
			status = "draft"
		}
		existing, err := d.workObjects.FindHeadObjectByExternalRef(ctx, src.ProjectID.String(), "GitHubReviewLane", laneRef)
		if err != nil {
			return err
		}
		if existing != nil {
			oldHead, _ := existing.Properties["head_sha"].(string)
			switch {
			case oldHead == headSHA:
				// A label/comment replay on the same head must not reset a lane
				// that is already reviewed or running. A draft transition in
				// either direction is the exception: entering a draft must
				// leave the pickup status so the reconciler does not review an
				// unreviewable head, and leaving one must restore it — without a
				// push, `ready_for_review` is the only event that says the head
				// is reviewable now (#1822).
				switch {
				case state != nil && state.Draft:
					status = "draft"
				case existing.Status != nil && *existing.Status != "" && (state == nil || *existing.Status != "draft"):
					// An unknown draft state (state == nil) keeps a lane parked as
					// draft: without a live read we cannot tell whether the head
					// is reviewable.
					status = *existing.Status
				}
			case oldHead != "":
				// New head: retire the stale reviewer run. The same lane object
				// is updated to the new head below, so nothing is re-created.
				d.cancelSubjectRuns(ctx, existing.CanonicalID.String())
				// The old head's block and failure budget must not keep the
				// reconciler from dispatching the live head (issue #1823).
				d.resetSupersededLaneFailure(ctx, src.ProjectID, existing)
			}
		}
		assignee := reviewer.Name
		props := reviewLaneMintProperties(subjectProps, reviewer.Name, src.ID.String())
		// A fresh lane is offered in the projection's pickup status; an existing
		// lane keeps the status its lifecycle reached.
		props["status"] = status
		// reporter is the pull request's author, so a lane carries whose work it
		// reviews without a join back to the parent. withReporter keeps the
		// identity an earlier delivery recorded when this one cannot see it.
		login, typ := pullRequestAuthorIdentity(p, state)
		withReporter(props, objectProperties(existing), login, typ)
		if _, _, err := d.workObjects.CreateOrUpdateByExternalRef(ctx, src.ProjectID, &graph.CreateGraphObjectRequest{
			Type: "GitHubReviewLane", Name: &laneName, Status: &status,
			Assignee: &assignee, Properties: props,
		}, nil, laneRef); err != nil {
			return err
		}
	}
	return nil
}

// pullRequestAuthorIdentity returns the pull request author's login and GitHub
// account type. A live state read wins over the delivery payload: a relayed or
// synthetic payload can omit the user, and the review gate's bot quorum and the
// board's reporter must agree on one identity.
func pullRequestAuthorIdentity(p *githubapp.WebhookPayload, state *githubapp.PullRequestState) (login, typ string) {
	if p != nil {
		login, typ = strings.TrimSpace(p.PullRequest.User.Login), strings.TrimSpace(p.PullRequest.User.Type)
	}
	if state != nil {
		if v := strings.TrimSpace(state.UserLogin); v != "" {
			login = v
		}
		if v := strings.TrimSpace(state.UserType); v != "" {
			typ = v
		}
	}
	return login, typ
}

// withReporter records who filed the object in a freshly built property bag,
// keeping the identity an earlier delivery recorded when this one cannot see it.
// The upsert replaces the property bag, so an absent login — a relayed or
// synthetic payload, or a response GitHub returns without a user — must not
// erase a recorded reporter. Each value is carried independently, so a login
// without an account type does not drop the type already on the object.
func withReporter(props, existing map[string]any, login, typ string) {
	login, typ = strings.TrimSpace(login), strings.TrimSpace(typ)
	switch {
	case login == "":
		// This delivery cannot see the author; a type on its own describes no
		// one, so take the pair the earlier delivery recorded as-is.
		if existing != nil {
			login, _ = existing["reporter"].(string)
			typ, _ = existing["reporter_type"].(string)
		}
	case typ == "" && existing != nil:
		// A login without an account type keeps the type already recorded.
		typ, _ = existing["reporter_type"].(string)
	}
	if login == "" {
		return
	}
	props["reporter"] = login
	if typ != "" {
		props["reporter_type"] = typ
	}
}

// objectProperties returns an object's property bag, or nil for a missing object
// so a caller that has never seen the item can pass the result straight through.
func objectProperties(obj *graph.GraphObject) map[string]any {
	if obj == nil {
		return nil
	}
	return obj.Properties
}

// pullRequestChangedFiles returns the changed-file count that sizes a review
// lane's step budget (#1078). The live pull request read is preferred because a
// delivery payload omits changed_files on some actions; the payload is the
// fallback so a lane still gets a sized budget when GitHub omits it.
func pullRequestChangedFiles(p *githubapp.WebhookPayload, state *githubapp.PullRequestState) int {
	if state != nil && state.ChangedFiles > 0 {
		return state.ChangedFiles
	}
	if p != nil {
		return p.PullRequest.ChangedFiles
	}
	return 0
}

func (d *SourceEventDispatcher) processPullRequestSource(ctx context.Context, v *VerifiedSourceEvent, src *Source, subject string, state *githubapp.PullRequestState, ev *SourceEvent) error {
	p := v.Payload
	if err := d.ensureReviewSubject(ctx, v, src, p, state, subject); err != nil {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return err
	}
	if p.Action == "labeled" || p.Action == "unlabeled" {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventDispatched, nil, nil)
		return nil
	}
	handled, err := d.processWorkflowEvent(ctx, src, ev, state, p, subject)
	if err != nil {
		return err
	}
	if handled {
		return nil
	}
	if _, err := d.ensureIssuePRLink(ctx, src, p, state, subject); err != nil {
		return err
	}
	claim, superseded, err := d.repo.ClaimSourceSubject(ctx, src.ProjectID, src.ID, subject, state.HeadSHA, p.PullRequest.Head.SHA)
	if errors.Is(err, ErrSourceEventStaleHead) {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventSkipped, nil, nil)
		return nil
	}
	if err != nil {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return err
	}
	d.cancelRuns(ctx, superseded)
	if claim.RunID != nil {
		if d.claimRunIsLive(ctx, *claim.RunID) {
			d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventDispatched, claim.RunID, nil)
			return nil
		}
		// The run bound to this claim is gone or terminal, so the claim is a
		// stale duplicate marker. Leaving it active suppressed every later
		// delivery for the subject -- a cancelled review run meant no review
		// was ever dispatched again and the required `reviewed` check stayed
		// in_progress (#1768). Release the claim and re-claim so this delivery
		// can start a run; a concurrent delivery that wins the re-claim still
		// suppresses this one below.
		if _, err := d.repo.SetSourceEventClaimState(ctx, claim.ProjectID, claim.ID, SourceClaimCancelled); err != nil {
			d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
			return err
		}
		claim, superseded, err = d.repo.ClaimSourceSubject(ctx, src.ProjectID, src.ID, subject, state.HeadSHA, p.PullRequest.Head.SHA)
		if errors.Is(err, ErrSourceEventStaleHead) {
			d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventSkipped, nil, nil)
			return nil
		}
		if err != nil {
			d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
			return err
		}
		d.cancelRuns(ctx, superseded)
		if claim.RunID != nil {
			d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventDispatched, claim.RunID, nil)
			return nil
		}
	}

	trigger, err := d.matchingTrigger(ctx, src.ProjectID, src.ID, "pull_request", p.Action)
	if err != nil {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return err
	}
	if trigger == nil {
		// Nothing will bind this claim to a run, so retire it: a pending claim
		// with run_id NULL is a lease nothing honours, and the gap it leaves is
		// invisible on the pull request (issue #1823).
		d.retireUnusedClaim(ctx, claim)
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventSkipped, nil, nil)
		return nil
	}

	repoName := p.Repository.FullName
	message := fmt.Sprintf("Handle github_app pull_request %s (%s) for %s at %s", p.Action, subject, repoName, state.HeadSHA)
	metadata := map[string]any{
		"sourceId":       src.ID.String(),
		"provider":       ProviderTypeGitHubApp,
		"eventType":      "pull_request",
		"subjectType":    "pull_request",
		"subjectRef":     subject,
		"repo":           repoName,
		"prNumber":       p.PullNumber(),
		"headSha":        state.HeadSHA,
		"baseSha":        p.PullRequest.Base.SHA,
		"baseRef":        state.BaseRef,
		"headRef":        state.HeadRef,
		"installationId": p.Installation.ID,
		"deliveryId":     v.Delivery,
	}
	opts := agents.CreateRunQueuedOptions{
		Queue:           defaultSourceQueue(trigger.Queue),
		TriggerMessage:  &message,
		TriggerMetadata: metadata,
		Invocation:      agents.NormalizeInvocation(trigger.Invocation),
		// Source runs are external: PR authors can open/synchronize a PR. The
		// review tools get a narrow verified-source column instead of blanket
		// internal trust.
		TrustedInternal: false,
		SourceSubject: &agents.SourceSubject{
			SourceID: src.ID.String(), Repo: repoName, Kind: "pull_request", PRNumber: p.PullNumber(), HeadSHA: state.HeadSHA,
		},
	}
	triggerID := trigger.ID.String()
	opts.SourceTriggerID = &triggerID
	if opts.Invocation != nil {
		opts.Priority = opts.Invocation.Priority
	}
	run, err := d.agents.CreateRunQueued(ctx, trigger.AgentID.String(), 1, opts)
	if err != nil {
		// A budget block is not a delivery failure: no run exists to attach, so
		// retire the claim and record the event as skipped with the reason. A
		// later push (or the next fetch) is a fresh delivery and can dispatch
		// once the window resets.
		if _, ok := errors.AsType[*agents.BudgetExceededError](err); ok {
			_, _ = d.repo.SetSourceEventClaimState(ctx, claim.ProjectID, claim.ID, SourceClaimCancelled)
			d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventSkipped, nil, err)
			return nil
		}
		_, _ = d.repo.SetSourceEventClaimState(ctx, claim.ProjectID, claim.ID, SourceClaimPending)
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return fmt.Errorf("sources: enqueue source trigger: %w", err)
	}
	runID, err := uuid.Parse(run.ID)
	if err != nil {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return err
	}
	attached, err := d.repo.SetSourceEventClaimRun(ctx, claim.ProjectID, claim.ID, runID, SourceClaimRunning)
	if err != nil {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return err
	}
	if !attached {
		_, _ = d.agents.RequestRunCancellation(ctx, run.ID, agents.CancelledBy(agents.CancelReasonSuperseded, ""))
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventSkipped, nil, nil)
		return nil
	}
	d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventDispatched, &runID, nil)
	return nil
}

var prClosingIssueRe = regexp.MustCompile(`(?i)(?:closes|fixes|resolves)\s+#(\d+)`)
var prAnyIssueRefRe = regexp.MustCompile(`(?i)(?:refs|references)\s+#(\d+)`)
var prBranchIssueRe = regexp.MustCompile(`(?:^|/)(\d+)[-_]`)
var prTitleIssueRe = regexp.MustCompile(`\(#(\d+)\)`)

// prIssueReference is the issue a pull request names, and how strongly it names
// it.
//
// Binding references name the issue the pull request actually implements: a
// closing keyword in the body, or the `fix/<n>-…` branch and `… (#n)` title the
// author chose for the work. Only a binding reference claims that issue's board
// item and moves it into review.
//
// A plain body mention (`Refs #n`) only relates two records. It must never bind
// the pull request to the referenced item: doing so moved an unrelated, already
// settled issue back into review and pointed its pr_number at a pull request it
// had nothing to do with (#1382).
type prIssueReference struct {
	Number  int
	Closing bool // a closing keyword (Closes/Fixes/Resolves) in the body
	Binding bool // the reference identifies the issue this pull request implements
}

// resolvePRIssueReference resolves the issue a pull request names. The ordering
// is deliberate: an explicit closing keyword wins, then the branch and title the
// author chose for the work, and only then an incidental `Refs` sentence in the
// body — which is reported as non-binding.
func resolvePRIssueReference(p *githubapp.WebhookPayload) prIssueReference {
	if p == nil {
		return prIssueReference{}
	}
	if n := issueRefMatch(prClosingIssueRe, p.PullRequest.Body); n > 0 {
		return prIssueReference{Number: n, Closing: true, Binding: true}
	}
	if n := issueRefMatch(prBranchIssueRe, p.PullRequest.Head.Ref); n > 0 {
		return prIssueReference{Number: n, Binding: true}
	}
	if n := issueRefMatch(prTitleIssueRe, p.PullRequest.Title); n > 0 {
		return prIssueReference{Number: n, Binding: true}
	}
	if n := issueRefMatch(prAnyIssueRefRe, p.PullRequest.Body); n > 0 {
		return prIssueReference{Number: n}
	}
	return prIssueReference{}
}

func issueRefMatch(re *regexp.Regexp, s string) int {
	m := re.FindStringSubmatch(s)
	if len(m) != 2 {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	if n <= 0 {
		return 0
	}
	return n
}

// issueReferenceForPullRequest returns the issue a pull request binds to and
// whether it closes that issue. A non-binding `Refs` mention yields no number:
// it must not be mistaken for the pull request's own issue.
func issueReferenceForPullRequest(p *githubapp.WebhookPayload) (int, bool) {
	ref := resolvePRIssueReference(p)
	if !ref.Binding {
		return 0, false
	}
	return ref.Number, ref.Closing
}

func issueNumberForPullRequest(p *githubapp.WebhookPayload) int {
	n, _ := issueReferenceForPullRequest(p)
	return n
}

// ensureIssuePRLink resolves the coding issue referenced by a PR and records a
// server-owned link. The link is source-independent, so the review source can
// resolve the issue even though the coding source owns the item.
func (d *SourceEventDispatcher) ensureIssuePRLink(ctx context.Context, src *Source, p *githubapp.WebhookPayload, state *githubapp.PullRequestState, _ string) (*SourceIssuePRLink, error) {
	if d.workObjects == nil || p == nil || src == nil {
		return nil, nil
	}
	if d.objectTypes != nil {
		if err := d.objectTypes.EnsureObjectTypes(ctx, src.ProjectID.String(), (&githubAppProvider{}).ObjectTypes()); err != nil {
			return nil, fmt.Errorf("sources: ensure GitHub issue/pr object types: %w", err)
		}
	}
	repoName := p.Repository.FullName
	// Only a binding reference claims the issue's board item. A body-only
	// `Refs #n` relates the pull request to another issue; it must not write
	// that item's pr_number or move it into review (#1382).
	issueNumber, closesIssue := issueReferenceForPullRequest(p)
	if issueNumber <= 0 {
		return nil, nil
	}
	candidates, err := d.repo.FindGitHubAppSourcesForRepo(ctx, src.ProjectID, repoName)
	if err != nil {
		return nil, err
	}
	var issue *graph.GraphObject
	var issueSourceID uuid.UUID
	for i := range candidates {
		ref := githubRef(candidates[i].ID, repoName, issueNumber, "")
		found, ferr := d.workObjects.FindHeadObjectByExternalRef(ctx, src.ProjectID.String(), "GitHubIssue", ref)
		if ferr != nil {
			return nil, ferr
		}
		if found != nil {
			issue = found
			issueSourceID = candidates[i].ID
			break
		}
	}
	if issue == nil {
		return nil, nil
	}
	prNumber := p.PullNumber()
	merged := p.PullRequest.Merged || (state != nil && state.State == "closed" && p.PullRequest.Merged)
	draft := p.Action == "converted_to_draft"
	closed := p.Action == "closed" || (state != nil && state.State == "closed" && !merged)
	linkState := p.PullRequest.State
	if linkState == "" {
		linkState = "open"
	}
	issueStatus := "review"
	// A merged closing PR is the authoritative signal the issue is closed:
	// GitHub closes the issue on merge, and the dispatcher's own CloseIssue
	// (bot-sender) then emits an `issues` closed webhook that AuthoredBySender
	// filters out, so the `state` mirror is never updated through the issue
	// path. Mirror it here so the board item never advertises a closed issue
	// as open.
	issueState := ""
	if merged && closesIssue {
		linkState = "merged"
		issueStatus = "done"
		issueState = "closed"
	} else if closed {
		linkState = "closed"
		issueStatus = "cancelled"
	} else if draft {
		linkState = "draft"
	}
	branch := p.PullRequest.Head.Ref
	headSHA := p.PullRequest.Head.SHA
	if state != nil && state.HeadSHA != "" {
		headSHA = state.HeadSHA
	}
	prURL := p.PullRequest.HTMLURL
	if prURL == "" {
		prURL = fmt.Sprintf("https://github.com/%s/pull/%d", repoName, prNumber)
	}
	link := &SourceIssuePRLink{
		ProjectID: src.ProjectID, Repo: repoName, PRNumber: prNumber,
		IssueCanonicalID: issue.CanonicalID, IssueNumber: issueNumber, IssueSourceID: issueSourceID,
		PRURL: prURL, Branch: branch, HeadSHA: headSHA, State: linkState, ClosesIssue: closesIssue,
	}
	if err := d.repo.UpsertSourceIssuePRLink(ctx, link); err != nil {
		return nil, err
	}
	issueProps := make(map[string]any, len(issue.Properties)+4)
	for k, v := range issue.Properties {
		issueProps[k] = v
	}
	issueProps["pr_number"] = prNumber
	issueProps["pr_url"] = prURL
	issueProps["pr_branch"] = branch
	issueProps["pr_head_sha"] = headSHA
	if issue.Status != nil && (*issue.Status == "done" || *issue.Status == "cancelled") && issueStatus == "review" {
		issueStatus = *issue.Status
	}
	if issueState != "" {
		issueProps["state"] = issueState
	}
	issueProps["status"] = issueStatus
	issueRef := githubRef(issueSourceID, repoName, issueNumber, "")
	if _, _, err := d.workObjects.CreateOrUpdateByExternalRef(ctx, src.ProjectID, &graph.CreateGraphObjectRequest{
		Type: "GitHubIssue", Name: issue.Name, Status: &issueStatus, Properties: issueProps,
	}, nil, issueRef); err != nil {
		return nil, err
	}
	return link, nil

}

func (d *SourceEventDispatcher) handleIssues(ctx context.Context, v *VerifiedSourceEvent) error {
	p := v.Payload
	if p == nil || !p.IsIssue() || p.AuthoredByIssue(v.App.Slug) || p.AuthoredBySender(v.App.Slug) {
		return nil
	}
	repoName := p.Repository.FullName
	sources, err := d.repo.ListSourcesByAppAndInstallation(ctx, v.App.ID, strconv.FormatInt(p.Installation.ID, 10))
	if err != nil {
		return err
	}
	for _, src := range sources {
		if !repoAllowed(src.Config, repoName) {
			continue
		}
		if d.objectTypes != nil {
			if err := d.objectTypes.EnsureObjectTypes(ctx, src.ProjectID.String(), (&githubAppProvider{}).ObjectTypes()); err != nil {
				return fmt.Errorf("sources: ensure GitHub issue object types: %w", err)
			}
		}
		if err := d.processIssueSource(ctx, v, src); err != nil {
			return err
		}
	}
	return nil
}

const (
	issueClaimStatusLabel  = "status: in-progress"
	issueClaimBlockedLabel = "status: blocked"
	issueClaimManagerLabel = "manager: memory-coding"
)

func issueClaimLabelStyle(name string) (color, description string) {
	if name == issueClaimManagerLabel {
		return "5319e7", "Memory coding issue claim manager"
	}
	return "fbca04", "Issue claimed by an agent"
}

// issueClaimResult describes the live GitHub claim state and the labels the
// board item should mirror. configured=false means the source has no
// assignee_login, so the legacy no-claim path is preserved.
type issueClaimResult struct {
	configured bool
	ours       bool
	foreign    bool
	labels     []string
	// degraded is the claim write's error when GitHub refused or dropped it.
	// The claim is a write to the mirror; a degraded claim still lets the
	// board item (and the run) exist, carrying this reason in its properties
	// so the item is visibly degraded rather than silently healthy
	// (issue #1438).
	degraded string
}

// issueClaimRetryDelay bounds the single re-read/re-add retry of a claim-label
// write. The observed production failure is label-propagation lag, so a short
// wait is enough to distinguish "GitHub has not reflected it yet" from "GitHub
// dropped it".
const issueClaimRetryDelay = 250 * time.Millisecond

func sourceAssigneeLogin(src *Source) string {
	if src == nil || src.Config == nil {
		return ""
	}
	login, _ := src.Config["assignee_login"].(string)
	return strings.TrimSpace(login)
}

func issueLabelNames(issue *githubapp.IssueState) []string {
	if issue == nil {
		return nil
	}
	out := make([]string, 0, len(issue.Labels))
	for _, label := range issue.Labels {
		if name := strings.TrimSpace(label.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func hasIssueLabel(labels []string, want string) bool {
	for _, label := range labels {
		if strings.EqualFold(strings.TrimSpace(label), want) {
			return true
		}
	}
	return false
}

func mergeIssueLabels(labels []string, extra ...string) []string {
	out := append([]string(nil), labels...)
	for _, label := range extra {
		if !hasIssueLabel(out, label) {
			out = append(out, label)
		}
	}
	return out
}

func hasIssueAssignee(issue *githubapp.IssueState, login string) bool {
	for _, assignee := range issue.Assignees {
		if strings.EqualFold(assignee.Login, login) {
			return true
		}
	}
	return false
}

// issueClaimSourceLabelPrefix records which source claimed a GitHub issue. The
// `manager:` marker alone is global: two sources can mirror the same repository,
// and without this marker each would adopt any other source's
// `status: in-progress` + `manager: memory-coding` pair as its own (issue #1378).
const issueClaimSourceLabelPrefix = "claimed-by: "

func issueClaimSourceLabel(sourceID uuid.UUID) string {
	return issueClaimSourceLabelPrefix + sourceID.String()
}

// issueClaimConflict separates our own live claim from a peer claim. A peer
// claim is any manager label other than memory-coding, a lifecycle claim with
// no manager (legacy), a blocked status, an assignee other than the configured
// responsible user, or a claim recorded by a different source.
func issueClaimConflict(issue *githubapp.IssueState, responsible, sourceID string) (ours, foreign bool) {
	labels := issueLabelNames(issue)
	manager := ""
	claimedBy := ""
	for _, label := range labels {
		lower := strings.ToLower(strings.TrimSpace(label))
		switch {
		case manager == "" && strings.HasPrefix(lower, "manager: "):
			manager = strings.TrimSpace(label[len("manager: "):])
		case claimedBy == "" && strings.HasPrefix(lower, issueClaimSourceLabelPrefix):
			claimedBy = strings.TrimSpace(label[len(issueClaimSourceLabelPrefix):])
		}
	}
	inProgress := hasIssueLabel(labels, issueClaimStatusLabel)
	blocked := hasIssueLabel(labels, issueClaimBlockedLabel)

	if blocked {
		return false, true
	}
	if manager != "" && !strings.EqualFold(manager, "memory-coding") {
		return false, true
	}
	if inProgress && !strings.EqualFold(manager, "memory-coding") {
		return false, true
	}
	ours = inProgress && strings.EqualFold(manager, "memory-coding")
	// Ownership is per source. A claim written before this marker existed has no
	// source label and stays ours (legacy compatibility); a claim that names
	// another source is that source's, even though the lane label matches.
	if ours && claimedBy != "" && sourceID != "" && !strings.EqualFold(claimedBy, sourceID) {
		return false, true
	}
	if responsible == "" {
		if len(issue.Assignees) > 0 {
			return false, true
		}
	} else {
		for _, assignee := range issue.Assignees {
			if assignee.Login != "" && !strings.EqualFold(assignee.Login, responsible) {
				return false, true
			}
		}
	}
	return ours, false
}

// boardIssueDispatchMarker returns the durable dispatch claim a source trigger
// wrote to the board item: the source that owns it and the lane it was sent to.
// ok is false when the item carries no dispatch marker, so an observation-only
// mirror is never mistaken for a claim.
func boardIssueDispatchMarker(obj *graph.GraphObject) (sourceID, lane string, ok bool) {
	if obj == nil || obj.Properties == nil {
		return "", "", false
	}
	triggerID, _ := obj.Properties["source_trigger_id"].(string)
	lane, _ = obj.Properties[agents.SourceDispatchedByProperty].(string)
	if strings.TrimSpace(triggerID) == "" && strings.TrimSpace(lane) == "" {
		return "", "", false
	}
	sourceID, _ = obj.Properties["source_id"].(string)
	return strings.TrimSpace(sourceID), strings.TrimSpace(lane), true
}

// boardIssueClaimConflict classifies a board item's durable dispatch marker
// against this delivery. It is the cross-process one-owner guard that survives
// a degraded claim-label write: an item dispatched for another source, or (with
// no source recorded) to another lane, is foreign; one dispatched for this
// source is ours and must not start a second run (issue #1438).
func boardIssueClaimConflict(obj *graph.GraphObject, sourceID uuid.UUID, agentName string) (ours, foreign bool) {
	owner, lane, ok := boardIssueDispatchMarker(obj)
	if !ok {
		return false, false
	}
	if owner != "" {
		if sourceID == uuid.Nil || strings.EqualFold(owner, sourceID.String()) {
			return true, false
		}
		return false, true
	}
	if lane != "" {
		if strings.EqualFold(lane, agentName) {
			return true, false
		}
		return false, true
	}
	// A trigger marker with neither owner nor lane attributes the item to
	// nobody: do not start a second run on a claim we cannot prove is ours.
	return false, true
}

// claimIssue reads the live GitHub claim state and, when write is true, performs
// the claim. write is false for a delivery that cannot start work (anything but
// opened/reopened): such a delivery may observe a claim to mirror labels and
// refuse a peer's, but must never add labels, assign, or post a receipt.
func (d *SourceEventDispatcher) claimIssue(ctx context.Context, v *VerifiedSourceEvent, src *Source, repoName, agentName string, write bool, existing *graph.GraphObject) (issueClaimResult, error) {
	return d.claimIssueFor(ctx, src, v.App, v.Payload.Installation.ID, repoName, v.Payload.Issue.Number, agentName, write, existing)
}

// claimIssueFor is the claim's transport-independent core: it reads the live
// issue with a token minted for (app, installation, repo) and, when write is
// true, performs the claim. Ingest calls it through claimIssue; the run-start
// claim (ClaimWorkIssue) calls it with the source's own App when a board item a
// source trigger minted starts its run (issue #1729).
func (d *SourceEventDispatcher) claimIssueFor(ctx context.Context, src *Source, app *SourceApp, installationID int64, repoName string, number int, agentName string, write bool, existing *graph.GraphObject) (issueClaimResult, error) {
	login := sourceAssigneeLogin(src)
	if login == "" {
		return issueClaimResult{}, nil
	}
	token, err := d.mintToken(ctx, app, installationID, repoName)
	if err != nil {
		return issueClaimResult{}, fmt.Errorf("sources: mint issue-claim token: %w", err)
	}
	client := d.newClient(d.apiBaseURL, token)
	issue, err := client.GetIssue(ctx, repoName, number)
	if err != nil {
		return issueClaimResult{}, fmt.Errorf("sources: read issue claim state: %w", err)
	}
	result := issueClaimResult{configured: true, labels: issueLabelNames(issue)}
	ours, foreign := issueClaimConflict(issue, login, src.ID.String())
	if foreign {
		result.foreign = true
		return result, nil
	}
	// A degraded claim rolls the mirror back so the issue stays honest, but that
	// rollback also removes the only cross-process one-owner guard. The board
	// marker is written by this dispatch and survives the rollback, so honour
	// it: an item already dispatched for another source (or, with no source
	// recorded, to another lane) is a peer's claim even though GitHub shows
	// none, and one already dispatched for this source is ours — it must not
	// post a second receipt or start a second run (issue #1438).
	if boardOurs, boardForeign := boardIssueClaimConflict(existing, src.ID, agentName); boardForeign {
		result.ours = ours
		result.foreign = true
		return result, nil
	} else if boardOurs {
		ours = true
	}
	result.ours = ours
	if !write {
		return result, nil
	}

	missing := make([]string, 0, 3)
	if !hasIssueLabel(result.labels, issueClaimStatusLabel) {
		missing = append(missing, issueClaimStatusLabel)
	}
	if !hasIssueLabel(result.labels, issueClaimManagerLabel) {
		missing = append(missing, issueClaimManagerLabel)
	}
	if sourceLabel := issueClaimSourceLabel(src.ID); src.ID != uuid.Nil && !hasIssueLabel(result.labels, sourceLabel) {
		missing = append(missing, sourceLabel)
	}
	needAssignee := !hasIssueAssignee(issue, login)
	changed := len(missing) > 0 || needAssignee

	// GitHub silently ignores unknown labels on an issue write. Create the
	// claim labels first, then assign, then verify the add response.
	for _, label := range missing {
		color, description := issueClaimLabelStyle(label)
		if err := client.EnsureIssueLabel(ctx, repoName, label, color, description); err != nil {
			return result, fmt.Errorf("sources: ensure issue claim label %q: %w", label, err)
		}
	}
	if needAssignee {
		if err := client.AddIssueAssignees(ctx, repoName, number, []string{login}); err != nil {
			return result, fmt.Errorf("sources: assign responsible issue owner %q: %w", login, err)
		}
	}
	if len(missing) > 0 {
		if err := applyClaimLabels(ctx, client, repoName, number, missing); err != nil {
			// A claim-label write is a write to the mirror and the mirror may never
			// cancel the dispatch (issue #1438). Retry once after a short wait: the
			// observed failure is label-propagation lag, and the add response is the
			// only thing that disagreed. When the retry also fails, roll the mirror
			// back so it stays honest, but degrade instead of aborting: the board
			// item is still created and the run still starts, carrying the reason.
			select {
			case <-ctx.Done():
				return result, fmt.Errorf("sources: wait before retrying issue claim labels: %w", ctx.Err())
			case <-time.After(issueClaimRetryDelay):
			}
			retryErr := retryClaimLabels(ctx, client, repoName, number, missing)
			if retryErr != nil {
				for _, label := range missing {
					_ = client.RemoveIssueLabel(ctx, repoName, number, label)
				}
				if needAssignee {
					_ = client.RemoveIssueAssignees(ctx, repoName, number, []string{login})
				}
				// The board renders this property, so it names only the claim
				// labels we tried to write. The GitHub error can echo an upstream
				// response body, so it stays in the server log.
				result.degraded = fmt.Sprintf("sources: add issue claim labels: %s", strings.Join(missing, ", "))
				if d.log != nil {
					d.log.Warn("issue claim degraded; dispatching anyway",
						"repo", repoName, "issue", number,
						"labels", strings.Join(missing, ", "), "error", retryErr)
				}
				return result, nil
			}
		}
		result.labels = mergeIssueLabels(result.labels, missing...)
	}
	// The receipt narrates a claim this call performed, not one it merely
	// observed. Without this a delivery that raced an already-claimed read could
	// post a second receipt for a claim someone else made (issue #1378 B).
	if !ours && changed {
		body := fmt.Sprintf("Claimed by Memory coding agent `%s` for responsible owner @%s. The agent will open a PR that references this issue.", agentName, login)
		if err := client.CreateIssueComment(ctx, repoName, number, body); err != nil && d.log != nil {
			d.log.Warn("failed to post issue claim receipt", "repo", repoName, "issue", number, "error", err)
		}
	}
	return result, nil
}

// issueClaimGate decides what an issue delivery may do to the live GitHub
// claim. A delivery whose action can start work writes the claim; one that
// cannot (a label change, an edit) only observes it, to mirror labels and
// refuse a peer's claim (issue #1378 C). A disabled agent gets neither: writing
// a claim for a run the executor refuses marks the issue "taken" while nobody
// owns it, and even observing it would mint a token and touch GitHub for work
// nothing will ever run (issue #1478).
func issueClaimGate(wantStart, observable, agentEnabled bool) (writeClaim, checkClaim bool) {
	if !agentEnabled {
		return false, false
	}
	return wantStart, observable
}

// applyClaimLabels adds the missing claim labels and verifies the add response.
// GitHub silently ignores an unknown label, and an add response can lag the
// write, so a label the caller asked for and did not get back is the signal to
// retry.
func applyClaimLabels(ctx context.Context, client *githubapp.Client, repoName string, number int, missing []string) error {
	added, err := client.AddIssueLabels(ctx, repoName, number, missing)
	if err != nil {
		return err
	}
	for _, label := range missing {
		if !hasIssueLabel(added, label) {
			return fmt.Errorf("label %q was not applied", label)
		}
	}
	return nil
}

// retryClaimLabels re-ensures every claim label and re-adds them once, then
// falls back to a re-read: a write that landed but is not reflected in the add
// response yet is a success, not a failure (issue #1438).
func retryClaimLabels(ctx context.Context, client *githubapp.Client, repoName string, number int, missing []string) error {
	for _, label := range missing {
		color, description := issueClaimLabelStyle(label)
		if err := client.EnsureIssueLabel(ctx, repoName, label, color, description); err != nil {
			return fmt.Errorf("sources: ensure issue claim label %q: %w", label, err)
		}
	}
	addErr := applyClaimLabels(ctx, client, repoName, number, missing)
	if addErr == nil {
		return nil
	}
	issue, err := client.GetIssue(ctx, repoName, number)
	if err != nil {
		return addErr
	}
	applied := issueLabelNames(issue)
	for _, label := range missing {
		if !hasIssueLabel(applied, label) {
			return fmt.Errorf("%w (re-read: label %q still absent)", addErr, label)
		}
	}
	return nil
}

// issueSubjectLockKey is the per-subject identity sibling issue deliveries
// serialize on: one issue of one source, across every process.
func issueSubjectLockKey(sourceID uuid.UUID, subject string) string {
	return "source-issue|" + sourceID.String() + "|" + subject
}

func (d *SourceEventDispatcher) processIssueSource(ctx context.Context, v *VerifiedSourceEvent, src *Source) error {
	p := v.Payload
	issue := p.Issue
	repoName := p.Repository.FullName
	subject := fmt.Sprintf("%s#%d", repoName, issue.Number)
	labels := issuePayloadLabelNames(issue.Labels)
	payload := map[string]any{
		"repo": repoName, "number": issue.Number, "title": issue.Title,
		"state": issue.State, "url": issue.HTMLURL, "updatedAt": issue.UpdatedAt,
		"labels": labels, "action": p.Action, "delivery": v.Delivery,
	}
	ev := &SourceEvent{
		ProjectID: src.ProjectID, SourceID: src.ID, DeliveryID: v.Delivery,
		EventType: "issues", Action: p.Action, SubjectType: "issue", SubjectRef: subject,
		Payload: payload,
	}
	inserted, err := d.repo.InsertSourceEvent(ctx, ev)
	if err != nil {
		return err
	}
	if !inserted {
		return nil
	}

	trigger, err := d.matchingTrigger(ctx, src.ProjectID, src.ID, "issues", p.Action)
	if err != nil {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return err
	}
	agentName := ""
	agentEnabled := false
	var agent *agents.Agent
	if trigger != nil {
		// The enabled flag is the executor's own gate (agent_run_once.go), read
		// here so a delivery never claims an issue for work that cannot start
		// (issue #1478). The runtime agent is carried into the locked body so the
		// lane gate can read the work rule of deliveries that could start work —
		// and only those: resolving the definition is not free.
		agentName, agentEnabled, agent = d.triggerAgent(ctx, src.ProjectID, trigger.AgentID)
	}
	// Serialize every delivery for one issue. Issue creation arrives as a burst
	// of distinct deliveries (opened/labeled/status_changed) within a second;
	// unbounded, they all read the issue before the first claim write lands, so
	// each one "claims" it and posts a receipt, and a run can be enqueued from a
	// board version that predates the claim's source_trigger_id (issue #1378).
	return d.repo.WithSubjectLock(ctx, issueSubjectLockKey(src.ID, subject), func(ctx context.Context) error {
		return d.applyIssueSource(ctx, v, src, ev, trigger, agentName, agentEnabled, agent)
	})
}

func issuePayloadLabelNames(labels []githubapp.WebhookLabel) []any {
	out := make([]any, 0, len(labels))
	for _, label := range labels {
		if name := strings.TrimSpace(label.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// applyIssueSource is the serialized body of processIssueSource: it runs while
// the per-subject lock is held, so the claim read, the claim write, and the
// board upsert that enqueues the run cannot interleave with a sibling delivery.
func (d *SourceEventDispatcher) applyIssueSource(ctx context.Context, v *VerifiedSourceEvent, src *Source, ev *SourceEvent, trigger *SourceTrigger, agentName string, agentEnabled bool, agent *agents.Agent) error {
	p := v.Payload
	issue := p.Issue
	repoName := p.Repository.FullName
	subject := fmt.Sprintf("%s#%d", repoName, issue.Number)
	labels := issuePayloadLabelNames(issue.Labels)
	if d.workObjects == nil {
		err := fmt.Errorf("sources: issue source has no work-object store")
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return err
	}

	closed := p.Action == "closed" || p.Action == "deleted" || strings.EqualFold(issue.State, "closed")
	ref := githubRef(src.ID, repoName, issue.Number, "")
	title := issue.Title
	if title == "" {
		title = subject
	}
	existing, err := d.workObjects.FindHeadObjectByExternalRef(ctx, src.ProjectID.String(), "GitHubIssue", ref)
	if err != nil {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return err
	}
	status := GitHubIssueInitialStatus
	assignee := ""
	if existing != nil {
		if existing.Status != nil {
			status = *existing.Status
		}
		if existing.Assignee != nil {
			assignee = *existing.Assignee
		}
	}
	// The deliveries that (re)enter the board: the first sight of an issue, an
	// item stored without a status, or a reopen of one a human closed. All of
	// them land in the initial lane, unassigned: the board item's agent column is
	// a human's start signal, so an item that reopens after a run must not carry
	// the old agent into Backlog — it takes a fresh move. An issue already on the
	// board keeps the lane a human put it in; a delivery never moves it backwards.
	// The two closed lanes are the pack's own (`done`, `cancelled`); a close this
	// dispatcher writes always uses them. An item whose done phase an agent maps
	// to a custom lane relies on the `closed` delivery to put it back in one.
	entering := existing == nil || existing.Status == nil ||
		(p.Action == "reopened" && (status == "cancelled" || status == "done"))
	if entering {
		status = GitHubIssueInitialStatus
		assignee = ""
	}
	// A trigger whose agent cannot be resolved routes nothing: not a run, and not
	// the provenance a human board move would need (the board resolves the lane
	// from the trigger row's agent). Record the misconfiguration on the delivery
	// instead of landing the issue in the backlog as a cause-less skip, where the
	// only symptom would be an issue that never starts. A closed issue still
	// mirrors, because closing cancels runs and must not depend on the agent row.
	if trigger != nil && !closed && agentName == "" {
		err := fmt.Errorf("sources: issue trigger %s references an agent that cannot be resolved", trigger.ID)
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return err
	}
	// Only a lane the bound agent's work rule picks up may start work. A new
	// issue lands in `backlog` and the shipped `coding` rule triggers on
	// `ready`, so ingest is idle until a human moves the item — the board move
	// is the start signal. A rule that names `backlog` restores the old
	// auto-start-on-ingest behaviour for a project that wants it. The definition
	// is read here rather than for every delivery: resolving it is not free, and
	// a label change, an edit or a close can never start work.
	wantStart := false
	if trigger != nil && !closed && p.IsRelevantIssueAction() && entering {
		wantStart = githubIssueStartAllowed(d.agentDefinition(ctx, agent), status,
			githubIssueConditionProperties(src, repoName, issue, title, labels, status))
	}
	// A disabled agent cannot run: the executor refuses every run it starts with
	// "agent is disabled" (agent_run_once.go). It must never claim the issue
	// first — the claim writes `status: in-progress` and an assignee to the live
	// GitHub issue, which reads as "taken" to a human and to
	// `claim-issue.sh --scan`, while the run that would own it is refused before
	// it starts. The A2A path checks its kill switch before claiming anything;
	// this is the same guard for the issue dispatch path (issue #1478).
	//
	// Only an action that can start work may write a claim. A labelled or
	// status_changed delivery may still observe the live claim (to mirror labels
	// and refuse a peer's), but must never re-claim or narrate one (issue #1378 C).
	// A backlog item is deliberately not observed: its mirrored labels come free
	// with every delivery payload, so a peer claim still reaches the board — and
	// the agents-side foreign-claim guard — without a GitHub read on an issue
	// nobody has started.
	observable := trigger != nil && !closed &&
		(wantStart || (existing != nil && (status == GitHubIssueReadyStatus || status == "in_progress")))
	writeClaim, checkClaim := issueClaimGate(wantStart, observable, agentEnabled)
	claim := issueClaimResult{}
	if checkClaim {
		claim, err = d.claimIssue(ctx, v, src, repoName, agentName, writeClaim, existing)
		if err != nil {
			d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
			return err
		}
		if claim.foreign {
			if existing == nil {
				d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventSkipped, nil, nil)
				return nil
			}
			status = "blocked"
			assignee = ""
		}
	}
	if closed {
		if status != "done" {
			status = "cancelled"
		}
		assignee = ""
	} else if claim.foreign {
		status = "blocked"
		assignee = ""
	} else if wantStart && agentEnabled {
		// The lane is already the one the rule picks up (the item landed in it),
		// so starting work only routes the item to the agent that will work it.
		assignee = agentName
	}
	boardLabels := labels
	if claim.configured {
		boardLabels = make([]any, 0, len(claim.labels))
		for _, label := range claim.labels {
			boardLabels = append(boardLabels, label)
		}
	}
	props := githubIssueConditionProperties(src, repoName, issue, title, boardLabels, status)
	// reporter is who opened the issue on GitHub, distinct from the agent
	// assignee the board carries.
	withReporter(props, objectProperties(existing), issue.User.Login, issue.User.Type)
	if claim.foreign {
		props["claim_conflict"] = true
	}
	if claim.degraded != "" {
		props["claim_degraded"] = claim.degraded
	}
	// Dispatch markers belong to the delivery that mints or starts the item: a
	// start, or the (re)entry that lands it in a non-pickup lane. The second
	// case is what makes the later human board move possible at all — the
	// reconciler's unassigned-backfill guard skips an issue with neither an
	// assignee nor a provable `source_trigger_id`, and routing needs the lane
	// (`dispatched_by`) or the trigger row behind it. A delivery that only
	// observes an item someone else put on the board stamps nothing: that is
	// the bulk-backfill guard (issue #1438).
	stampDispatch := (wantStart || entering) && trigger != nil && !closed && !claim.foreign
	if stampDispatch {
		// Only the server-owned trigger id is stored. The invocation (including
		// the credential request) is re-resolved from kb.source_triggers by the
		// board, so a writable graph property can never mint a write token. The
		// board treats the property as a pointer only: a source dispatch is
		// eligible exactly when the pointed-at kb.source_triggers row exists
		// (agents.WorkInvocationResolver.ResolveSourceTriggerRow), so a writer
		// who sets the property without a row gets nothing (issue #1438).
		//
		// The id is written independently of the mirrored GitHub assignee: an
		// item a source trigger minted is ours by construction, and a failed or
		// lagging claim-label/assignee write must not erase the only marker that
		// says so (issue #1438).
		props["source_trigger_id"] = trigger.ID.String()
		if agentName != "" {
			props[agents.SourceDispatchedByProperty] = agentName
		}
	} else if !closed && !claim.foreign {
		// The upsert replaces the property bag, so a delivery that must not
		// start work would otherwise erase the markers an earlier start wrote.
		// A later edit or label change on the claimed item must leave the durable
		// claim marker intact: the sources re-claim guard and the board's
		// dispatch proof both read it, and erasing it would turn a source item
		// whose mirrored assignee was lost into an unassigned backfill
		// (issue #1438). Nothing is minted here — an item that was never stamped
		// stays unstamped.
		preserveIssueDispatchMarkers(existing, props)
	}
	var assigneePtr *string
	if assignee != "" {
		assigneePtr = &assignee
	}
	resp, _, err := d.workObjects.CreateOrUpdateByExternalRef(ctx, src.ProjectID, &graph.CreateGraphObjectRequest{
		Type: "GitHubIssue", Name: &title, Status: &status,
		Assignee: assigneePtr, Properties: props,
	}, nil, ref)
	if err != nil {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		return err
	}
	if (closed || claim.foreign) && resp != nil {
		d.cancelSubjectRuns(ctx, resp.CanonicalID.String())
	}
	started := wantStart && agentEnabled && !claim.foreign
	if started {
		// Post-condition: "dispatched" must mean a board item a run can actually
		// pick up. An item a source trigger started with no assignee or no
		// trigger id is skipped by the reconciler forever while every delivery
		// reports success (issue #1438). Assert the write we just made is
		// dispatchable and record a failure instead of a healthy-looking
		// `dispatched`.
		if err := d.assertIssueDispatchable(ctx, src, ref, resp, assignee, props); err != nil {
			d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
			return err
		}
	}
	state := SourceEventSkipped
	var skipCause error
	if started {
		state = SourceEventDispatched
	} else if wantStart && !agentEnabled {
		// Not a delivery failure — a retry cannot enable the agent — but an
		// operator needs to see why a new issue produced no run. Nothing was
		// written to GitHub and no run was started; the issue still lands on the
		// board in the initial lane carrying its dispatch provenance, so a human
		// board move can still start it (issue #1478). This branch is reachable
		// only when the rule picks up the landing lane, so once the agent is
		// enabled again the reconciler dispatches the item from that lane; the
		// redelivery itself cannot, because a delivery to an item already on the
		// board is not an entry.
		skipCause = fmt.Errorf("sources: issue trigger %s is bound to disabled agent %q; nothing was claimed and no run was started", trigger.ID, agentName)
		if d.log != nil {
			d.log.Info("issue dispatch skipped: agent disabled",
				"repo", repoName, "issue", issue.Number, "agent", agentName)
		}
	}
	d.markEvent(ctx, src.ProjectID, ev.ID, state, nil, skipCause)
	return nil
}

// preserveIssueDispatchMarkers carries the durable dispatch markers an earlier
// start delivery wrote onto a non-start upsert. It only copies properties the
// existing item already carries: a backfilled item has none, so a
// labelled/edited delivery can never stamp one (issue #1438).
func preserveIssueDispatchMarkers(existing *graph.GraphObject, props map[string]any) {
	if existing == nil || existing.Properties == nil {
		return
	}
	for _, key := range []string{"source_trigger_id", agents.SourceDispatchedByProperty} {
		if value, ok := existing.Properties[key]; ok {
			props[key] = value
		}
	}
}

// assertIssueDispatchable checks the board item a start delivery just wrote. The
// persisted HEAD is authoritative when the store can read it back; otherwise the
// upsert response and the request are the only evidence there is. A store that
// echoes neither (a test double) cannot prove a loss, so it does not fail.
func (d *SourceEventDispatcher) assertIssueDispatchable(ctx context.Context, src *Source, ref graph.ExternalRefIdentity, resp *graph.GraphObjectResponse, assignee string, props map[string]any) error {
	reasons := make([]string, 0, 3)
	if resp == nil || resp.CanonicalID == uuid.Nil {
		reasons = append(reasons, "board item was not written")
	}
	if id, _ := props["source_trigger_id"].(string); strings.TrimSpace(id) == "" {
		reasons = append(reasons, "source_trigger_id is missing")
	}
	if strings.TrimSpace(assignee) == "" {
		reasons = append(reasons, "assignee is missing")
	}
	if head, err := d.workObjects.FindHeadObjectByExternalRef(ctx, src.ProjectID.String(), "GitHubIssue", ref); err == nil && head != nil {
		if head.Assignee == nil || strings.TrimSpace(*head.Assignee) == "" {
			reasons = append(reasons, "persisted assignee is missing")
		}
		if id, _ := head.Properties["source_trigger_id"].(string); strings.TrimSpace(id) == "" {
			reasons = append(reasons, "persisted source_trigger_id is missing")
		}
	} else if resp != nil {
		if resp.Assignee != nil && strings.TrimSpace(*resp.Assignee) == "" {
			reasons = append(reasons, "upsert reported an empty assignee")
		}
	}
	if len(reasons) > 0 {
		return fmt.Errorf("sources: issue dispatch left an item that cannot dispatch: %s", strings.Join(reasons, "; "))
	}
	return nil
}

// triggerAgent resolves the runtime agent a source trigger dispatches to: its
// display name for a board item assignee, whether it may run at all, and the
// agent itself, so the caller can read its work rule only for a delivery that
// could start work. The enabled flag is the same check the executor makes before
// a run (agent_run_once.go), read here so the dispatch path can refuse to claim
// work for a disabled agent instead of writing a claim the run will never honour
// (issue #1478). An agent that cannot be resolved reports an empty name; the
// caller records that as a failed delivery, as before.
func (d *SourceEventDispatcher) triggerAgent(ctx context.Context, projectID uuid.UUID, agentID uuid.UUID) (string, bool, *agents.Agent) {
	if d.agents == nil || agentID == uuid.Nil {
		return "", false, nil
	}
	pid := projectID.String()
	agent, err := d.agents.FindByID(ctx, agentID.String(), &pid)
	if err != nil || agent == nil {
		return "", false, nil
	}
	return agent.Name, agent.Enabled, agent
}

// agentDefinition resolves the work-rule definition of a dispatch's agent. The
// caller reads it only when the delivery could start work: resolving it walks
// the definition-name lookups, and most deliveries (a label change, an edit, a
// close) cannot start anything. A definition that cannot be read returns nil,
// which the lane gate treats as "start nothing" rather than a licence to guess.
func (d *SourceEventDispatcher) agentDefinition(ctx context.Context, agent *agents.Agent) *agents.AgentDefinition {
	if d.agents == nil || agent == nil {
		return nil
	}
	def, err := d.agents.ResolveDefinitionForAgent(ctx, agent)
	if err != nil {
		return nil
	}
	return def
}

// githubIssueStartAllowed reports whether an issue delivery may start work on an
// item that lands in the given lane: only a lane the bound agent's work rule
// picks up. A missing definition starts nothing — the board move into a declared
// pickup lane is the start signal, and ingest must not manufacture one. A legacy
// definition (no per-type rules) uses the agent-level `triggerStatuses`, which
// default to the ready lane; that is the same predicate the agents-side
// created-event pickup applies (matchWorkPickup), so the two cannot disagree
// about whether a new issue starts work.
func githubIssueStartAllowed(def *agents.AgentDefinition, status string, properties map[string]any) bool {
	if def == nil {
		return false
	}
	// The lane decides whether the rule picks the item up at all; the rule's own
	// conditions then decide whether it is *this* item. Applying them here keeps
	// the ingest claim/assignee/marker decision in step with the reconciler and
	// the created-event path, which both skip an item a condition rejects — an
	// item claimed at ingest but never dispatched reads as a stuck board card and
	// writes a live GitHub claim for a run that cannot start.
	return def.TriggerAllowsStatus("GitHubIssue", status) &&
		def.RuleMatchesObject("GitHubIssue", properties)
}

// githubIssueConditionProperties is the property bag a GitHubIssue rule's
// conditions are evaluated against: the fields the board item is written with.
// At the start decision `labels` are the delivery's own, before the claim may add
// a lane label — the claim is what a failing condition must avoid.
//
// It is the *delivery's* bag, not the stored object's: fields written only by
// the board upsert that follows (reporter, preserved dispatch markers) are absent
// here, so a condition on one of those fails closed at ingest even though the
// reconciler would accept the item once the write has happened. That is the safe
// direction — no claim, no run — but it is why such a condition belongs on the
// fields every delivery carries.
func githubIssueConditionProperties(src *Source, repoName string, issue githubapp.WebhookIssue, title string, labels []any, status string) map[string]any {
	return map[string]any{
		"repo": repoName, "issue_number": issue.Number, "title": title,
		"body": truncateUTF8(issue.Body, 16000), "state": issue.State,
		"labels": labels, "url": issue.HTMLURL, "source_id": src.ID.String(), "status": status,
	}
}

func (d *SourceEventDispatcher) handleInstallation(ctx context.Context, v *VerifiedSourceEvent) error {
	p := v.Payload
	instKey := strconv.FormatInt(p.Installation.ID, 10)
	sources, err := d.repo.ListSourcesByAppAndInstallation(ctx, v.App.ID, instKey)
	if err != nil {
		return err
	}
	switch p.Action {
	case "deleted", "suspend":
		for _, src := range sources {
			runs, err := d.repo.CancelAllSourceClaims(ctx, src.ProjectID, src.ID)
			if err != nil {
				return err
			}
			d.cancelRuns(ctx, runs)
		}
		return d.repo.DisableSourcesByInstallation(ctx, v.App.ID, instKey)
	case "created", "new_permissions_accepted", "unsuspend":
		if len(p.Repositories) == 0 {
			return nil
		}
		for _, src := range sources {
			if err := d.repo.UpdateSourceRepos(ctx, src.ID, webhookRepoNames(p.Repositories)); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
}

func (d *SourceEventDispatcher) handleInstallationRepositories(ctx context.Context, v *VerifiedSourceEvent) error {
	p := v.Payload
	sources, err := d.repo.ListSourcesByAppAndInstallation(ctx, v.App.ID, strconv.FormatInt(p.Installation.ID, 10))
	if err != nil {
		return err
	}
	for _, src := range sources {
		repos := applySourceRepoDelta(sourceRepoList(src.Config), p.RepositoriesAdded, p.RepositoriesRemoved)
		if err := d.repo.UpdateSourceRepos(ctx, src.ID, repos); err != nil {
			return err
		}
		for _, removed := range p.RepositoriesRemoved {
			if removed.FullName == "" {
				continue
			}
			runs, err := d.repo.CancelSourceClaimsForRepo(ctx, src.ProjectID, src.ID, removed.FullName)
			if err != nil {
				return err
			}
			d.cancelRuns(ctx, runs)
		}
	}
	return nil
}

func (d *SourceEventDispatcher) matchingTrigger(ctx context.Context, projectID, sourceID uuid.UUID, eventType, action string) (*SourceTrigger, error) {
	triggers, err := d.repo.ListEnabledTriggersForSource(ctx, projectID, sourceID)
	if err != nil {
		return nil, err
	}
	for _, trigger := range triggers {
		if trigger.EventType != eventType {
			continue
		}
		if triggerAllowsAction(trigger.EventFilter, action) {
			return trigger, nil
		}
	}
	return nil, nil
}

func (d *SourceEventDispatcher) mintToken(ctx context.Context, app *SourceApp, installationID int64, repoName string) (string, error) {
	if len(d.key) == 0 {
		return "", ErrSourceEventNoCredentials
	}
	privateKey, err := OpenSourceBlob(d.key, app.PrivateKeyEncrypted)
	if err != nil {
		return "", ErrSourceEventNoCredentials
	}
	return d.minter.MintInstallationToken(ctx, app.AppID, privateKey, installationID, []string{repoName},
		map[string]string{
			"contents":      "read",
			"pull_requests": "write",
			"issues":        "write",
			"checks":        "write",
		})
}

// retireUnusedClaim cancels a claim the delivery could not bind to a run, so a
// skipped delivery does not leave a pending lease that nothing will ever honour.
// ClaimSourceSubject only reuses a claim in a terminal state, so retiring it also
// lets the next delivery for the same head start a run instead of reusing a dead
// marker (issue #1823).
func (d *SourceEventDispatcher) retireUnusedClaim(ctx context.Context, claim *SourceEventClaim) {
	if d == nil || d.repo == nil || claim == nil || claim.ID == uuid.Nil {
		return
	}
	if _, err := d.repo.SetSourceEventClaimState(ctx, claim.ProjectID, claim.ID, SourceClaimCancelled); err != nil {
		d.logWarn("could not retire the claim of a delivery that dispatched no run",
			"claim_id", claim.ID.String(), "error", err)
	}
}

func (d *SourceEventDispatcher) markEvent(ctx context.Context, projectID, id uuid.UUID, state string, runID *uuid.UUID, cause error) {
	var msg *string
	if cause != nil {
		s := cause.Error()
		msg = &s
	}
	if err := d.repo.SetSourceEventState(ctx, projectID, id, state, runID, msg); err != nil && d.log != nil {
		d.log.Warn("failed to record source event state", "event", id, "error", err)
	}
}

// claimRunIsLive reports whether the run a claim points at can still honour it.
// A claim whose run is gone or terminal is a stale duplicate marker, and the
// next delivery must be allowed to dispatch instead of being swallowed as a
// duplicate of a run that already ended (issue #1768).
//
// An unreadable run is treated as live: failing closed keeps the duplicate
// suppression, and the next delivery retries the read. A cancelling run is
// treated as gone: it will not do work, so a fresh delivery may start one.
func (d *SourceEventDispatcher) claimRunIsLive(ctx context.Context, runID uuid.UUID) bool {
	if d.agents == nil {
		return true
	}
	run, err := d.agents.FindRunByID(ctx, runID.String())
	if err != nil {
		d.logWarn("could not read the run bound to a source claim", "run_id", runID, "error", err)
		return true
	}
	if run == nil {
		return false
	}
	return runStatusHonoursClaim(run.Status)
}

// runStatusHonoursClaim reports whether a run in this status still owns the
// subject claim it was bound to. Only a queued, running or paused run can; a
// terminal run (and a cancelling one, which is already on its way out) cannot.
func runStatusHonoursClaim(status agents.AgentRunStatus) bool {
	switch status {
	case agents.RunStatusQueued, agents.RunStatusRunning, agents.RunStatusPaused:
		return true
	default:
		return false
	}
}

func (d *SourceEventDispatcher) cancelRuns(ctx context.Context, runIDs []uuid.UUID) {
	for _, id := range runIDs {
		if _, err := d.agents.RequestRunCancellation(ctx, id.String(), agents.CancelledBy(agents.CancelReasonSuperseded, "")); err != nil && d.log != nil {
			d.log.Warn("failed to cancel superseded source run", "runId", id, "error", err)
		}
	}
}

func triggerAllowsAction(filter map[string]any, action string) bool {
	if len(filter) == 0 {
		return true
	}
	raw, ok := filter["actions"]
	if !ok {
		return true
	}
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			if fmt.Sprint(item) == action {
				return true
			}
		}
	case []string:
		for _, item := range v {
			if item == action {
				return true
			}
		}
	}
	return false
}

func repoAllowed(cfg map[string]any, repoName string) bool {
	for _, repo := range sourceRepoList(cfg) {
		if strings.EqualFold(repo, repoName) {
			return true
		}
	}
	return false
}

func sourceRepoList(cfg map[string]any) []string {
	if cfg == nil {
		return nil
	}
	switch v := cfg["repos"].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func webhookRepoNames(repos []githubapp.WebhookRepo) []string {
	out := make([]string, 0, len(repos))
	for _, repo := range repos {
		if repo.FullName != "" {
			out = append(out, repo.FullName)
		}
	}
	return normalizeSourceRepos(out)
}

func applySourceRepoDelta(current []string, added, removed []githubapp.WebhookRepo) []string {
	set := map[string]string{}
	for _, repo := range current {
		set[strings.ToLower(repo)] = repo
	}
	for _, repo := range added {
		if repo.FullName != "" {
			set[strings.ToLower(repo.FullName)] = repo.FullName
		}
	}
	for _, repo := range removed {
		delete(set, strings.ToLower(repo.FullName))
	}
	out := make([]string, 0, len(set))
	for _, repo := range set {
		out = append(out, repo)
	}
	return normalizeSourceRepos(out)
}

func normalizeSourceRepos(repos []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(repos))
	for _, repo := range repos {
		repo = strings.TrimSpace(repo)
		if repo == "" {
			continue
		}
		key := strings.ToLower(repo)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, repo)
	}
	return out
}

func defaultSourceQueue(queue string) string {
	if strings.TrimSpace(queue) == "" {
		return "default"
	}
	return strings.TrimSpace(queue)
}

// processWorkflowEvent emits parent/lane work items for a source that has a
// workflow configured. The board reconciler, not this dispatcher, starts runs.
func (d *SourceEventDispatcher) processWorkflowEvent(ctx context.Context, src *Source, ev *SourceEvent, state *githubapp.PullRequestState, p *githubapp.WebhookPayload, subject string) (bool, error) {
	wf, err := d.repo.GetSourceWorkflow(ctx, src.ProjectID, src.ID)
	if err != nil || wf == nil || !wf.Enabled {
		return false, err
	}
	if d.workObjects == nil {
		return false, fmt.Errorf("sources: workflow source has no work-object store")
	}
	if d.objectTypes != nil {
		if err := d.objectTypes.EnsureObjectTypes(ctx, src.ProjectID.String(), (&githubAppProvider{}).ObjectTypes()); err != nil {
			return true, fmt.Errorf("sources: ensure workflow schema: %w", err)
		}
	}
	var cfg SourceWorkflowConfig
	raw, _ := json.Marshal(wf.Config)
	if err := json.Unmarshal(raw, &cfg); err != nil || len(cfg.Reviewers) == 0 {
		return false, fmt.Errorf("sources: workflow config is invalid: %w", err)
	}
	repoName := p.Repository.FullName
	parentRef := githubRef(src.ID, repoName, p.PullNumber(), "")
	title := p.PullRequest.Title
	if title == "" {
		title = subject
	}
	parentStatus := "open"
	laneStatus := "ready"
	closing := p.Action == "closed" || p.Action == "converted_to_draft" || p.PullRequest.State == "closed"
	reopening := p.Action == "reopened" || p.Action == "ready_for_review"
	if closing {
		parentStatus = "closed"
		laneStatus = "cancelled"
	}
	labels := make([]string, 0)
	if state != nil && len(state.Labels) > 0 {
		labels = append(labels, state.Labels...)
	} else {
		for _, label := range p.PullRequest.Labels {
			if name := strings.TrimSpace(label.Name); name != "" {
				labels = append(labels, name)
			}
		}
	}
	parentProps := map[string]any{
		"repo": repoName, "pr_number": p.PullNumber(), "head_sha": state.HeadSHA,
		"base_sha": p.PullRequest.Base.SHA, "title": title, "state": p.PullRequest.State,
		"labels": reviewSubjectLabels(labels), "status": parentStatus,
	}
	if _, _, err := d.workObjects.CreateOrUpdateByExternalRef(ctx, src.ProjectID, &graph.CreateGraphObjectRequest{
		Type: "GitHubPullRequest", Name: &title, Status: &parentStatus, Properties: parentProps,
	}, nil, parentRef); err != nil {
		if ev != nil {
			d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
		}
		return true, err
	}
	for _, reviewer := range cfg.Reviewers {
		laneRef := githubRef(src.ID, repoName, p.PullNumber(), reviewer.Lane)
		laneName := title + " · " + reviewer.Lane
		status := laneStatus
		existing, ferr := d.workObjects.FindHeadObjectByExternalRef(ctx, src.ProjectID.String(), "GitHubReviewLane", laneRef)
		if ferr != nil {
			if ev != nil {
				d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, ferr)
			}
			return true, ferr
		}
		if existing != nil && existing.Properties != nil {
			oldHead, _ := existing.Properties["head_sha"].(string)
			if oldHead == state.HeadSHA {
				if closing {
					// Close/draft always ends the live lane, even on the same head.
					d.cancelSubjectRuns(ctx, existing.CanonicalID.String())
					status = "cancelled"
				} else if reopening && existing.Status != nil && *existing.Status == "cancelled" {
					status = "ready"
				} else {
					// Same head replay: never reset a lane that is running,
					// blocked, reviewed or done.
					if existing.Status != nil {
						status = *existing.Status
					}
				}
			} else if oldHead != "" {
				d.cancelSubjectRuns(ctx, existing.CanonicalID.String())
				// A new head supersedes the failure state the previous head's
				// review run left on the lane (issue #1823).
				d.resetSupersededLaneFailure(ctx, src.ProjectID, existing)
			}
		}
		laneProps := map[string]any{
			"lane": reviewer.Lane, "agent": reviewer.Agent, "source_id": src.ID.String(), "repo": repoName, "pr_number": p.PullNumber(),
			"head_sha": state.HeadSHA, "base_sha": p.PullRequest.Base.SHA, "title": title,
			"state": p.PullRequest.State, "status": status,
		}
		// reporter is the pull request's author.
		login, typ := pullRequestAuthorIdentity(p, state)
		withReporter(laneProps, objectProperties(existing), login, typ)
		assignee := reviewer.Agent
		if _, _, err := d.workObjects.CreateOrUpdateByExternalRef(ctx, src.ProjectID, &graph.CreateGraphObjectRequest{
			Type: "GitHubReviewLane", Name: &laneName, Status: &status,
			Assignee: &assignee, Properties: laneProps,
		}, nil, laneRef); err != nil {
			if ev != nil {
				d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventFailed, nil, err)
			}
			return true, err
		}
	}
	if ev != nil {
		d.markEvent(ctx, src.ProjectID, ev.ID, SourceEventDispatched, nil, nil)
	}
	return true, nil
}

// sourceOwnsReviewGate keeps a repo with both a coding source and a review
// source from creating two gates and two reviewer lanes for the same PR. The
// ownership signal is server-side: a source that has any pull_request trigger
// owns review subjects. A source with only issue triggers does not. No source
// config can disable the gate. A source with no triggers keeps the historical
// fail-open behavior.
func (d *SourceEventDispatcher) sourceOwnsReviewGate(ctx context.Context, src *Source) bool {
	if d.repo == nil || src == nil {
		return true
	}
	triggers, err := d.repo.ListSourceTriggers(ctx, src.ProjectID, src.ID)
	if err != nil || len(triggers) == 0 {
		return true
	}
	return triggersOwnReviewGate(triggers)
}

func triggersOwnReviewGate(triggers []*SourceTrigger) bool {
	return triggersServePullRequests(triggers)
}

// triggersServePullRequests reports whether a source explicitly configures
// pull-request tooling (a pull_request trigger, enabled or not). Unlike
// triggersOwnReviewGate, no triggers means false: this is the "does this App
// review pull requests at all" question a manual review run asks when it has no
// source provenance (#1029).
func triggersServePullRequests(triggers []*SourceTrigger) bool {
	for _, trigger := range triggers {
		if trigger != nil && strings.EqualFold(trigger.EventType, "pull_request") {
			return true
		}
	}
	return false
}

// resetSupersededLaneFailure clears the durable block and failure ledger a
// review lane earned while pinned to an older head. Without this, a run that
// failed closed at the old head (no_artifact because the pull request had moved)
// aged the lane into its failure budget or a durable block; the reconciler then
// refused to dispatch the lane even though the head it had to review was new.
// The lane was re-pinned, but still stranded, and the required `reviewed` check
// stayed in_progress (issue #1823).
//
// Best effort: a failure to clear is logged and the webhook still succeeds, so a
// transient error cannot fail a delivery or lose the re-pin above.
func (d *SourceEventDispatcher) resetSupersededLaneFailure(ctx context.Context, projectID uuid.UUID, lane *graph.GraphObject) {
	if d == nil || d.laneRetries == nil || lane == nil || lane.CanonicalID == uuid.Nil {
		return
	}
	canonicalID := lane.CanonicalID.String()
	if _, err := d.laneRetries.ClearWorkBlock(ctx, canonicalID); err != nil {
		d.logWarn("could not clear a superseded review lane's block",
			"canonical_id", canonicalID, "error", err)
	}
	if err := d.laneRetries.ClearWorkItemState(ctx, projectID.String(), canonicalID); err != nil {
		d.logWarn("could not clear a superseded review lane's failure ledger",
			"canonical_id", canonicalID, "error", err)
	}
}

func (d *SourceEventDispatcher) cancelSubjectRuns(ctx context.Context, canonicalID string) {
	if d.agents == nil || canonicalID == "" {
		return
	}
	runs, err := d.agents.FindLiveRunsForSubject(ctx, canonicalID)
	if err != nil {
		return
	}
	for _, run := range runs {
		if run != nil {
			_, _ = d.agents.RequestRunCancellation(ctx, run.ID, agents.CancelledBy(agents.CancelReasonSuperseded, ""))
		}
	}
}
