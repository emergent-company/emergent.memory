package sources

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
)

// Check state values mirrored onto a GitHubIssue board item. The suite
// conclusion is authoritative; check runs only contribute failed names.
const (
	checksStateSuccess   = "success"
	checksStateFailure   = "failure"
	checksStatePending   = "pending"
	checksStateCancelled = "cancelled"

	checksStateProperty      = "checks_state"
	checksConclusionProperty = "checks_conclusion"
	checksHeadSHAProperty    = "checks_head_sha"
	checksFailedProperty     = "checks_failed"
	checksUpdatedAtProperty  = "checks_updated_at"

	// maxFailedCheckNames bounds the names copied into a board item so a large
	// matrix cannot bloat the graph property or the rework feedback.
	maxFailedCheckNames = 20
)

// checkObservation is the delivery-independent view of a check_suite or
// check_run completion. Keeping it separate from the GitHub payload makes the
// state machine below unit-testable without a database or HTTP server.
type checkObservation struct {
	kind       string // "check_suite" or "check_run"
	headSHA    string
	conclusion string
	runName    string
	appSlug    string
	suiteID    int64
	prNumbers  []int
	// failedNames is filled from the suite's check-runs listing when the API is
	// reachable. GitHub does not include job names in a check_suite delivery.
	failedNames []string
}

// checksUpdate is the board state derived from one completed check event.
type checksUpdate struct {
	state       string
	conclusion  string
	failedNames []string
	// dispatch is true only for an authoritative suite failure/timed_out on an
	// item that is still allowed to rework.
	dispatch bool
}

func observationFromCheckSuite(p *githubapp.WebhookPayload) (checkObservation, bool) {
	if p == nil || p.CheckSuite == nil || p.Action != "completed" {
		return checkObservation{}, false
	}
	cs := p.CheckSuite
	obs := checkObservation{
		kind:       "check_suite",
		headSHA:    strings.TrimSpace(cs.HeadSHA),
		conclusion: strings.ToLower(strings.TrimSpace(cs.Conclusion)),
		appSlug:    cs.App.Slug,
		suiteID:    cs.ID,
		prNumbers:  checkPullRequestNumbers(cs.PullRequests),
	}
	if obs.headSHA == "" {
		obs.headSHA = firstCheckPullRequestHead(cs.PullRequests)
	}
	if obs.headSHA == "" {
		return checkObservation{}, false
	}
	return obs, true
}

func observationFromCheckRun(p *githubapp.WebhookPayload) (checkObservation, bool) {
	if p == nil || p.CheckRun == nil || p.Action != "completed" {
		return checkObservation{}, false
	}
	cr := p.CheckRun
	obs := checkObservation{
		kind:       "check_run",
		headSHA:    strings.TrimSpace(cr.HeadSHA),
		conclusion: strings.ToLower(strings.TrimSpace(cr.Conclusion)),
		runName:    strings.TrimSpace(cr.Name),
		appSlug:    cr.App.Slug,
		prNumbers:  checkPullRequestNumbers(cr.PullRequests),
	}
	if obs.headSHA == "" {
		obs.headSHA = firstCheckPullRequestHead(cr.PullRequests)
	}
	if obs.headSHA == "" {
		return checkObservation{}, false
	}
	return obs, true
}

func checkPullRequestNumbers(refs []githubapp.WebhookCheckPullRequest) []int {
	out := make([]int, 0, len(refs))
	seen := make(map[int]struct{}, len(refs))
	for _, ref := range refs {
		if ref.Number <= 0 {
			continue
		}
		if _, ok := seen[ref.Number]; ok {
			continue
		}
		seen[ref.Number] = struct{}{}
		out = append(out, ref.Number)
	}
	return out
}

func firstCheckPullRequestHead(refs []githubapp.WebhookCheckPullRequest) string {
	for _, ref := range refs {
		if sha := strings.TrimSpace(ref.Head.SHA); sha != "" {
			return sha
		}
	}
	return ""
}

// normalizeChecksState folds a GitHub conclusion into the board vocabulary.
// A completed suite with no conclusion is still pending from the board's point
// of view; the raw conclusion is kept separately for display.
func normalizeChecksState(conclusion string) string {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "":
		return checksStatePending
	case "success", "neutral", "skipped":
		return checksStateSuccess
	case "failure", "timed_out", "startup_failure", "action_required", "stale":
		return checksStateFailure
	case "cancelled", "canceled":
		return checksStateCancelled
	default:
		return checksStatePending
	}
}

// checksReworkConclusion is deliberately narrower than normalizeChecksState:
// a cancelled or action_required conclusion must never enqueue a rework run.
func checksReworkConclusion(conclusion string) bool {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "failure", "timed_out":
		return true
	default:
		return false
	}
}

// checkStatusAllowsRework refuses terminal board states. An unknown/custom
// non-terminal status is allowed through: the reworker itself asserts the
// agent definition's configured review status, so a custom name is not lost and
// a mid-flight item is refused there rather than here.
func checkStatusAllowsRework(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "done", "cancelled", "canceled", "blocked", "revision":
		return false
	default:
		return true
	}
}

// buildChecksUpdate collapses one completed check event into the props a board
// item should carry. Only the suite conclusion can dispatch rework: one PR
// produces many check runs, and a ten-job matrix must not enqueue ten reworks.
func buildChecksUpdate(obs checkObservation, issueStatus string, existing map[string]any) checksUpdate {
	upd := checksUpdate{conclusion: obs.conclusion}
	prevHead, _ := existing[checksHeadSHAProperty].(string)
	prevState, _ := existing[checksStateProperty].(string)
	prevFailed := checkNameList(existing[checksFailedProperty])
	if prevHead != obs.headSHA {
		prevState = ""
		prevFailed = nil
	}

	switch obs.kind {
	case "check_suite":
		upd.state = normalizeChecksState(obs.conclusion)
		if upd.state == checksStateFailure {
			failed := prevFailed
			for _, name := range obs.failedNames {
				failed = appendCheckName(failed, name)
			}
			upd.failedNames = capCheckNames(failed)
		}
		upd.dispatch = checksReworkConclusion(obs.conclusion) && checkStatusAllowsRework(issueStatus)
	case "check_run":
		names := prevFailed
		switch {
		case checksReworkConclusion(obs.conclusion):
			names = appendCheckName(names, obs.runName)
		case normalizeChecksState(obs.conclusion) == checksStateSuccess:
			names = removeCheckName(names, obs.runName)
		}
		upd.failedNames = capCheckNames(names)
		switch {
		case len(upd.failedNames) > 0:
			upd.state = checksStateFailure
		case prevState == "" || prevState == checksStatePending:
			upd.state = checksStatePending
		default:
			// A late successful check run must not downgrade an authoritative
			// suite success/failure for the same head.
			upd.state = prevState
		}
	default:
		return checksUpdate{}
	}
	return upd
}

func checkNameList(value any) []string {
	switch names := value.(type) {
	case []string:
		return append([]string(nil), names...)
	case []any:
		out := make([]string, 0, len(names))
		for _, name := range names {
			if s := strings.TrimSpace(fmt.Sprint(name)); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func appendCheckName(names []string, name string) []string {
	name = strings.TrimSpace(name)
	if name == "" {
		return names
	}
	for _, existing := range names {
		if existing == name {
			return names
		}
	}
	return append(names, name)
}

func removeCheckName(names []string, name string) []string {
	name = strings.TrimSpace(name)
	if name == "" {
		return names
	}
	out := names[:0]
	for _, existing := range names {
		if existing == name {
			continue
		}
		out = append(out, existing)
	}
	return out
}

func capCheckNames(names []string) []string {
	out := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
		if len(out) == maxFailedCheckNames {
			break
		}
	}
	return out
}

func checkNamesAny(names []string) []any {
	out := make([]any, 0, len(names))
	for _, name := range names {
		out = append(out, name)
	}
	return out
}

// checkLinkApplies gates a check event on our own server-owned link: the head
// must be the PR's current head and the PR must still be open. A suite that
// completes after a newer push or a merge must not touch the board.
func checkLinkApplies(link *SourceIssuePRLink, headSHA string) bool {
	if link == nil || headSHA == "" {
		return false
	}
	return link.State == "open" && link.HeadSHA == headSHA
}

func (d *SourceEventDispatcher) handleCheckSuite(ctx context.Context, v *VerifiedSourceEvent) error {
	obs, ok := observationFromCheckSuite(v.Payload)
	if !ok {
		return nil
	}
	return d.applyCheckObservation(ctx, v, obs)
}

func (d *SourceEventDispatcher) handleCheckRun(ctx context.Context, v *VerifiedSourceEvent) error {
	obs, ok := observationFromCheckRun(v.Payload)
	if !ok {
		return nil
	}
	return d.applyCheckObservation(ctx, v, obs)
}

func (d *SourceEventDispatcher) applyCheckObservation(ctx context.Context, v *VerifiedSourceEvent, obs checkObservation) error {
	if d == nil || v == nil || v.App == nil || d.workObjects == nil || d.repo == nil {
		return nil
	}
	// Never treat Memory's own `reviewed` gate check as CI. Its failure is a
	// review verdict, already handled by the review tool; dispatching a rework
	// from it would double the review→revision edge.
	if obs.appSlug != "" && strings.EqualFold(obs.appSlug, v.App.Slug) {
		return nil
	}
	p := v.Payload
	repoName := p.Repository.FullName
	if repoName == "" {
		return nil
	}
	sources, err := d.repo.ListSourcesByAppAndInstallation(ctx, v.App.ID, fmt.Sprint(p.Installation.ID))
	if err != nil {
		return err
	}
	allowed := make([]*Source, 0, len(sources))
	for _, src := range sources {
		if src != nil && repoAllowed(src.Config, repoName) {
			allowed = append(allowed, src)
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	d.hydrateSuiteFailedNames(ctx, v, repoName, &obs)
	for _, src := range allowed {
		link, err := d.resolveCheckLink(ctx, src, repoName, obs)
		if err != nil {
			return err
		}
		if !checkLinkApplies(link, obs.headSHA) {
			continue
		}
		// Only the source that owns the linked issue writes the board item. A
		// review source listening to the same repo must not mirror a second copy.
		if link.IssueSourceID != src.ID {
			continue
		}
		if err := d.mirrorCheckState(ctx, src, link, obs); err != nil {
			return err
		}
	}
	return nil
}

// hydrateSuiteFailedNames reads the suite's check-runs so a suite-only delivery
// still carries the failing job names. It is strictly best-effort: a missing
// Checks: read permission or a transient API error leaves the accumulated
// check_run names in place and never blocks the board mirror.
func (d *SourceEventDispatcher) hydrateSuiteFailedNames(ctx context.Context, v *VerifiedSourceEvent, repoName string, obs *checkObservation) {
	if obs == nil || obs.kind != "check_suite" || obs.suiteID <= 0 || !checksReworkConclusion(obs.conclusion) {
		return
	}
	if d.newClient == nil || d.minter == nil {
		return
	}
	token, err := d.mintToken(ctx, v.App, v.Payload.Installation.ID, repoName)
	if err != nil {
		return
	}
	runs, err := d.newClient(d.apiBaseURL, token).ListCheckSuiteRuns(ctx, repoName, obs.suiteID)
	if err != nil {
		return
	}
	for _, run := range runs {
		if checksReworkConclusion(run.Conclusion) {
			obs.failedNames = appendCheckName(obs.failedNames, run.Name)
		}
	}
}

func (d *SourceEventDispatcher) resolveCheckLink(ctx context.Context, src *Source, repoName string, obs checkObservation) (*SourceIssuePRLink, error) {
	for _, prNumber := range obs.prNumbers {
		link, err := d.repo.FindSourceIssuePRLink(ctx, src.ProjectID, repoName, prNumber)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		if link == nil {
			continue
		}
		// The PR number resolved to a link whose head has moved: this check
		// completion belongs to a superseded commit and must be ignored.
		if link.HeadSHA != obs.headSHA {
			continue
		}
		return link, nil
	}
	return d.repo.FindSourceIssuePRLinkByHeadSHA(ctx, src.ProjectID, repoName, obs.headSHA)
}

func (d *SourceEventDispatcher) mirrorCheckState(ctx context.Context, src *Source, link *SourceIssuePRLink, obs checkObservation) error {
	issueKey := fmt.Sprintf("github:%s:%s#%d", link.IssueSourceID, link.Repo, link.IssueNumber)
	issue, err := d.workObjects.FindHeadObjectByTypeAndKey(ctx, src.ProjectID.String(), "GitHubIssue", issueKey)
	if err != nil {
		return err
	}
	if issue == nil {
		return nil
	}
	issueStatus := ""
	if issue.Status != nil {
		issueStatus = *issue.Status
	}
	upd := buildChecksUpdate(obs, issueStatus, issue.Properties)
	if upd.dispatch && !strings.EqualFold(issueStatus, d.issueReviewStatus(ctx, src, issue)) {
		// Only an item actually sitting in this agent's review lane may be sent
		// back for rework. A mid-flight run or a custom terminal status is left
		// alone; the reworker would refuse it anyway, but the same decision
		// belongs before the dispatch.
		upd.dispatch = false
	}
	props := make(map[string]any, len(issue.Properties)+6)
	for k, value := range issue.Properties {
		props[k] = value
	}
	props[checksStateProperty] = upd.state
	props[checksConclusionProperty] = upd.conclusion
	props[checksHeadSHAProperty] = obs.headSHA
	props[checksFailedProperty] = checkNamesAny(upd.failedNames)
	props[checksUpdatedAtProperty] = time.Now().UTC().Format(time.RFC3339)
	if issueStatus != "" {
		// properties["status"] is authoritative for the single-work-status writer,
		// so mirror the column value back to keep the two from diverging.
		props["status"] = issueStatus
	}

	// Preserve the item's current status: mirroring CI must never move an item
	// on its own. The rework transition below is the only status write.
	if _, _, err := d.workObjects.CreateOrUpdate(ctx, src.ProjectID, &graph.CreateGraphObjectRequest{
		Type: "GitHubIssue", Key: &issueKey, Name: issue.Name, Status: issue.Status, Properties: props,
	}, nil); err != nil {
		return fmt.Errorf("sources: mirror pull request check state: %w", err)
	}

	if !upd.dispatch || d.reworker == nil {
		return nil
	}
	feedback := checkReworkFeedback(link, obs, upd)
	if err := d.reworker.RequestWorkItemChanges(ctx, src.ProjectID.String(), issue.CanonicalID.String(), "ci", feedback); err != nil {
		// A conflict is expected when the item already moved out of review, a
		// peer lane owns the issue, or a duplicate suite delivery lost the race.
		// The mirror above is still useful, so never fail the delivery for it.
		if d.log != nil {
			d.log.Warn("sources: could not dispatch rework for failing checks",
				"issue", link.IssueNumber, "repo", link.Repo, "head", obs.headSHA, "error", err)
		}
	}
	return nil
}

// issueReviewStatus resolves the review status the issue's agent definition uses.
// Status names are configurable, so a hard-coded "review" would miss a custom
// lane; when the agent cannot be resolved the built-in default is the safe
// fallback (a false negative only postpones a rework to the next review verdict).
func (d *SourceEventDispatcher) issueReviewStatus(ctx context.Context, src *Source, issue *graph.GraphObject) string {
	const fallback = "review"
	if d == nil || d.agents == nil || d.repo == nil || src == nil || issue == nil {
		return fallback
	}
	projectID := src.ProjectID.String()
	var agent *agents.Agent
	if triggerID, _ := issue.Properties["source_trigger_id"].(string); triggerID != "" {
		if id, err := uuid.Parse(triggerID); err == nil {
			if trigger, terr := d.repo.FindSourceTriggerByID(ctx, src.ProjectID, id); terr == nil && trigger != nil {
				agent, _ = d.agents.FindByID(ctx, trigger.AgentID.String(), &projectID)
			}
		}
	}
	if agent == nil && issue.Assignee != nil && strings.TrimSpace(*issue.Assignee) != "" {
		agent, _ = d.agents.FindByName(ctx, projectID, strings.TrimSpace(*issue.Assignee))
	}
	if agent == nil {
		return fallback
	}
	def, err := d.agents.ResolveDefinitionForAgent(ctx, agent)
	if err != nil || def == nil {
		return fallback
	}
	if status := strings.TrimSpace(def.EffectiveWorkStatus(issue.Type).Review); status != "" {
		return status
	}
	return fallback
}

func checkReworkFeedback(link *SourceIssuePRLink, obs checkObservation, upd checksUpdate) string {
	head := obs.headSHA
	if len(head) > 12 {
		head = head[:12]
	}
	body := fmt.Sprintf("CI checks failed for pull request #%d at %s", link.PRNumber, head)
	if len(upd.failedNames) > 0 {
		body += ": " + strings.Join(upd.failedNames, ", ")
	}
	body += fmt.Sprintf(" (%s). Fix the failing checks and update the pull request.", obs.conclusion)
	return truncateUTF8(body, 4000)
}
