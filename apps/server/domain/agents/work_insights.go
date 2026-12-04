package agents

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// Work-item insights (issue #1811) — the server half.
//
// computeWorkItemStats is a pure function over a project's board-enabled work
// object version history. It takes every version, the project's phase map, and a
// reference time + window, and derives the six metric families without any
// stored aggregate: it re-derives everything from version history on each read.
// The handler loads the versions and resolves the phase map; everything else
// lives here so it is unit-testable without a database.

// workItemWindowDurations maps the accepted `window` query values to their
// duration. The default (empty) is 30d.
var workItemWindowDurations = map[string]time.Duration{
	"7d":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
	"90d": 90 * 24 * time.Hour,
}

// parseWorkItemWindow resolves a `window` query value to a duration, defaulting
// to 30d when empty and rejecting anything else.
func parseWorkItemWindow(s string) (time.Duration, error) {
	if s == "" {
		return workItemWindowDurations["30d"], nil
	}
	if d, ok := workItemWindowDurations[s]; ok {
		return d, nil
	}
	return 0, fmt.Errorf("window must be one of 7d, 30d, 90d")
}

// formatWorkItemWindow is the inverse of parseWorkItemWindow: the resolved
// window value carried in the response.
func formatWorkItemWindow(d time.Duration) string {
	switch d {
	case workItemWindowDurations["7d"]:
		return "7d"
	case workItemWindowDurations["30d"]:
		return "30d"
	case workItemWindowDurations["90d"]:
		return "90d"
	default:
		return "30d"
	}
}

// resolveWorkPhases derives the project's work-path phase map from its agent
// definitions' workConfig.status blocks, mirroring the board's
// boardStatusMapFromDefinitions. Each phase is overridden only when every
// declaring agent agrees on one non-empty value (exactly one distinct value), so
// a stray agent cannot silently hijack the board's transitions; a phase no agent
// declares keeps its built-in default.
func resolveWorkPhases(defs []*AgentDefinition) AgentWorkStatusConfig {
	ready := map[string]struct{}{}
	inProgress := map[string]struct{}{}
	review := map[string]struct{}{}
	revision := map[string]struct{}{}
	blocked := map[string]struct{}{}
	cancelled := map[string]struct{}{}
	done := map[string]struct{}{}
	add := func(set map[string]struct{}, v string) {
		if v != "" {
			set[v] = struct{}{}
		}
	}
	for _, d := range defs {
		if d == nil {
			continue
		}
		s := d.WorkConfig.Status
		add(ready, s.Ready)
		add(inProgress, s.InProgress)
		add(review, s.Review)
		add(revision, s.Revision)
		add(blocked, s.Blocked)
		add(cancelled, s.Cancelled)
		add(done, s.Done)
	}
	m := AgentWorkStatusConfig{}
	if v, ok := soleStatusValue(ready); ok {
		m.Ready = v
	}
	if v, ok := soleStatusValue(inProgress); ok {
		m.InProgress = v
	}
	if v, ok := soleStatusValue(review); ok {
		m.Review = v
	}
	if v, ok := soleStatusValue(revision); ok {
		m.Revision = v
	}
	if v, ok := soleStatusValue(blocked); ok {
		m.Blocked = v
	}
	if v, ok := soleStatusValue(cancelled); ok {
		m.Cancelled = v
	}
	if v, ok := soleStatusValue(done); ok {
		m.Done = v
	}
	return m.withDefaults()
}

// soleStatusValue returns the one value in set, or ("", false) when the set is
// empty or carries more than one distinct value (an ambiguous declaration).
func soleStatusValue(set map[string]struct{}) (string, bool) {
	if len(set) != 1 {
		return "", false
	}
	for v := range set {
		return v, true
	}
	return "", false
}

// WorkItemStats is the computed six-family result. It is returned by
// computeWorkItemStats and wrapped by the handler with projectId and window.
type WorkItemStats struct {
	CycleTime WorkItemCycleTime `json:"cycleTime"`
	Dwell     WorkItemDwell     `json:"dwell"`
	Steps     WorkItemSteps     `json:"steps"`
	Activity  WorkItemActivity  `json:"activity"`
	Rework    WorkItemRework    `json:"rework"`
	Backlog   WorkItemBacklog   `json:"backlog"`
}

// WorkItemStatsResponse is the HTTP envelope: the resolved window and project
// id alongside the per-family payloads.
type WorkItemStatsResponse struct {
	ProjectID string `json:"projectId"`
	Window    string `json:"window"`
	WorkItemStats
}

// WorkItemCycleTime is family 1: cycle time (created→done) and throughput
// (completions per week) over items completed inside the window.
type WorkItemCycleTime struct {
	Completed         int     `json:"completed"`
	MeanHours         float64 `json:"meanHours"`
	P50Hours          float64 `json:"p50Hours"`
	ThroughputPerWeek float64 `json:"throughputPerWeek"`
}

// WorkItemDwell is family 2: time spent per phase, for items completed inside
// the window.
type WorkItemDwell struct {
	Phases []WorkItemPhaseDwell `json:"phases"`
}

// WorkItemPhaseDwell is one phase's dwell aggregate.
type WorkItemPhaseDwell struct {
	Phase        string  `json:"phase"`
	MeanHours    float64 `json:"meanHours"`
	P50Hours     float64 `json:"p50Hours"`
	Count        int     `json:"count"`
	ShareOfCycle float64 `json:"shareOfCycle"`
}

// WorkItemSteps is family 3: status-transition counts for completed vs open
// items.
type WorkItemSteps struct {
	Completed WorkItemStepSummary `json:"completed"`
	Open      WorkItemStepSummary `json:"open"`
}

// WorkItemStepSummary is a mean/p50 over a set of step counts.
type WorkItemStepSummary struct {
	Mean float64 `json:"mean"`
	P50  float64 `json:"p50"`
}

// WorkItemActivity is family 4: created/completed/transitioned counts per day
// across the window.
type WorkItemActivity struct {
	Days []WorkItemActivityDay `json:"days"`
}

// WorkItemActivityDay is one UTC day's activity.
type WorkItemActivityDay struct {
	Date         string `json:"date"`
	Created      int    `json:"created"`
	Completed    int    `json:"completed"`
	Transitioned int    `json:"transitioned"`
}

// WorkItemRework is family 5: rework and first-pass yield over items completed
// inside the window.
type WorkItemRework struct {
	Completed      int     `json:"completed"`
	Reworked       int     `json:"reworked"`
	FirstPassYield float64 `json:"firstPassYield"`
}

// WorkItemBacklog is family 6: age of currently-open items per phase, bucketed.
type WorkItemBacklog struct {
	Phases []WorkItemBacklogPhase `json:"phases"`
}

// WorkItemBacklogPhase is one phase's backlog-age buckets.
type WorkItemBacklogPhase struct {
	Phase   string                  `json:"phase"`
	Buckets []WorkItemBacklogBucket `json:"buckets"`
}

// WorkItemBacklogBucket is one age bucket's open-item count.
type WorkItemBacklogBucket struct {
	Bucket string `json:"bucket"`
	Count  int    `json:"count"`
}

// workItemBacklogBucketNames are the four age buckets, in order.
var workItemBacklogBucketNames = []string{"0-7", "8-30", "31-90", "90+"}

// workPhaseOrder is the canonical order phases are reported in. Statuses a
// project configures beyond these are appended after it, sorted, so the output
// is stable.
var workPhaseOrder = []string{"ready", "in_progress", "review", "revision", "blocked", "cancelled"}

// workPhaseOf maps a raw status value to its canonical phase name. Values that
// match no configured phase are kept as their own phase so custom statuses still
// surface; "" stays "" (unknown). The phase names are the fixed workflow names,
// never the configured status strings, so callers can key on them regardless of
// how a project spells its statuses.
func workPhaseOf(phases AgentWorkStatusConfig, status string) string {
	switch status {
	case phases.Done:
		return "done"
	case phases.Ready:
		return "ready"
	case phases.InProgress:
		return "in_progress"
	case phases.Review:
		return "review"
	case phases.Revision:
		return "revision"
	case phases.Blocked:
		return "blocked"
	case phases.Cancelled:
		return "cancelled"
	default:
		return status
	}
}

// isTerminalWorkPhase reports whether a phase closes the item: "done" (shipped)
// or "cancelled" (discarded). Neither is open work, so neither belongs in the
// backlog or the open-step mean (issue #1816).
func isTerminalWorkPhase(phase string) bool {
	return phase == "done" || phase == "cancelled"
}

// isWorkPhase reports whether a phase participates in dwell/backlog: a real
// workflow phase, not a terminal one and not "" (unknown).
func isWorkPhase(phase string) bool {
	return phase != "" && !isTerminalWorkPhase(phase)
}

// computeWorkItemStats derives the six metric families from a project's
// board-enabled work object version history. versions may be in any order and
// may contain multiple items; each is grouped by canonical id and ordered by
// version. `now` is the reference time and `window` the lookback, resolved to
// the last N UTC calendar days ending on now's date (see workItemWindowStart).
// It is pure: it only reads its inputs.
//
// Re-open rule: cycle time, dwell and rework are scoped to an item's *first*
// completion — the first transition into the project's done status — and that
// instant is latched, so a later transition out of done never rewrites the
// cycle or the dwell it breaks down. Openness is scoped to the item's current
// status instead: a transition out of done re-opens it, so it is backlogged
// again (aged from the re-open) and counted among the open steps, even though
// its first completion may predate the window and its cycle time stays
// creation→first completion. Post-re-open dwell is not accrued (dwell stops at
// the first completion); transitions after it count toward steps, activity,
// rework and first-pass yield. An item first completed inside the window and
// re-opened inside it therefore contributes to both the completed and the open
// populations, which is literally true: it was completed in the window and it
// is open now.
func computeWorkItemStats(versions []*graph.WorkItemVersion, phases AgentWorkStatusConfig, now time.Time, window time.Duration) WorkItemStats {
	phases = phases.withDefaults()
	windowDays := workItemWindowDays(window)
	windowStart := workItemWindowStart(now, window)
	// The count covers the aligned window, so the throughput denominator is that
	// window's real length, not the nominal selector value.
	windowDuration := now.Sub(windowStart)

	byCanonical := map[uuid.UUID][]*graph.WorkItemVersion{}
	for _, v := range versions {
		if v == nil {
			continue
		}
		byCanonical[v.CanonicalID] = append(byCanonical[v.CanonicalID], v)
	}

	var (
		completedCycleHours []float64
		completedStepCounts []float64
		openStepCounts      []float64
		dwellHours          = map[string][]float64{}
		reworkedCount       int
		reworkCompleted     int
		backlogAges         = map[string][]time.Duration{}
		activity            = map[string]*workItemActivityAcc{}
	)

	for _, itemVersions := range byCanonical {
		sort.Slice(itemVersions, func(i, j int) bool {
			return itemVersions[i].Version < itemVersions[j].Version
		})
		m := scanWorkItem(itemVersions, phases, now)
		m.completedInWindow = m.firstCompleted && !m.firstCompletedAt.Before(windowStart) && m.firstCompletedAt.Before(now)

		if m.completedInWindow {
			completedCycleHours = append(completedCycleHours, m.cycleHours)
			completedStepCounts = append(completedStepCounts, float64(m.steps))
			for phase, durs := range m.dwell {
				dwellHours[phase] = append(dwellHours[phase], durs...)
			}
			reworkCompleted++
			if m.reworked {
				reworkedCount++
			}
		}
		if m.openAtEnd {
			openStepCounts = append(openStepCounts, float64(m.steps))
			if isWorkPhase(m.openPhase) {
				backlogAges[m.openPhase] = append(backlogAges[m.openPhase], now.Sub(m.openEnteredAt))
			}
		}

		recordActivity(activity, m.createdAt, m.firstCompleted, m.firstCompletedAt, m.transitionTimes, windowStart, now)
	}

	return WorkItemStats{
		CycleTime: buildCycleTime(completedCycleHours, windowDuration),
		Dwell:     buildDwell(dwellHours, completedCycleHours),
		Steps:     buildSteps(completedStepCounts, openStepCounts),
		Activity:  buildActivity(activity, windowStart, windowDays),
		Rework:    buildRework(reworkCompleted, reworkedCount),
		Backlog:   buildBacklog(backlogAges),
	}
}

// workItemScan is the per-item result of scanWorkItem.
type workItemScan struct {
	createdAt time.Time
	// firstCompleted latches at the first transition into done and scopes cycle
	// time, dwell and rework for the rest of the item's life.
	firstCompleted   bool
	firstCompletedAt time.Time
	// openAtEnd reports whether the item's last recorded phase is not done. A
	// re-open clears completion for the open/backlog families, so an item
	// completed before the window and re-opened inside it is still visible.
	openAtEnd         bool
	completedInWindow bool
	cycleHours        float64
	steps             int
	reworked          bool
	dwell             map[string][]float64 // phase -> hours (pre-first-completion only)
	openPhase         string
	openEnteredAt     time.Time
	transitionTimes   []time.Time
}

// scanWorkItem reconstructs one item's lifecycle from its ordered versions.
func scanWorkItem(versions []*graph.WorkItemVersion, phases AgentWorkStatusConfig, now time.Time) workItemScan {
	m := workItemScan{
		dwell:           map[string][]float64{},
		transitionTimes: []time.Time{},
	}
	if len(versions) == 0 {
		return m
	}
	m.createdAt = versions[0].CreatedAt

	visited := map[string]bool{}
	var (
		currentPhase string
		enteredAt    time.Time
		inPhase      bool
	)
	for _, v := range versions {
		raw := ""
		if v.Status != nil {
			raw = *v.Status
		}
		phase := workPhaseOf(phases, raw)
		if !inPhase || phase != currentPhase {
			// Leave the previous phase. Dwell accrues only up to the first
			// completion: once m.firstCompleted is set, later transitions (a re-open
			// and any second completion) count toward steps/activity/rework but
			// contribute no dwell, so a re-opened item cannot inflate
			// shareOfCycle past 1.
			if inPhase && isWorkPhase(currentPhase) && !m.firstCompleted {
				m.dwell[currentPhase] = append(m.dwell[currentPhase], v.CreatedAt.Sub(enteredAt).Hours())
			}
			// Enter the new phase.
			if isWorkPhase(phase) {
				if visited[phase] {
					m.reworked = true
				}
				visited[phase] = true
			}
			currentPhase = phase
			enteredAt = v.CreatedAt
			inPhase = true
			m.steps++
			m.transitionTimes = append(m.transitionTimes, v.CreatedAt)
			if phase == "done" && !m.firstCompleted {
				m.firstCompleted = true
				m.firstCompletedAt = v.CreatedAt
			}
		}
	}

	if m.firstCompleted {
		m.cycleHours = m.firstCompletedAt.Sub(m.createdAt).Hours()
	}
	// Openness follows the last recorded phase, not the first completion: a
	// re-opened item is open again and belongs to the backlog. A terminal
	// cancelled item is closed like done, so it is not open work (issue #1816).
	// Its current phase is recorded so the backlog can age it from the re-open;
	// its dwell is not extended past the first completion.
	m.openAtEnd = inPhase && !isTerminalWorkPhase(currentPhase)
	if inPhase && isWorkPhase(currentPhase) {
		m.openPhase = currentPhase
		m.openEnteredAt = enteredAt
		if !m.firstCompleted {
			m.dwell[currentPhase] = append(m.dwell[currentPhase], now.Sub(enteredAt).Hours())
		}
	}
	return m
}

// workItemActivityAcc accumulates one UTC day's activity.
type workItemActivityAcc struct {
	created      int
	completed    int
	transitioned int
}

// dayKey formats a timestamp as a UTC calendar date (the activity bucket key).
func dayKey(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}

// workItemWindowDays is how many UTC calendar days a lookback window covers: the
// 7d/30d/90d selector values map to 7/30/90 slots. A sub-day window rounds to the
// nearest whole day, floored at one.
func workItemWindowDays(window time.Duration) int {
	days := int((window + 12*time.Hour) / (24 * time.Hour))
	if days < 1 {
		return 1
	}
	return days
}

// workItemWindowStart is the UTC midnight that begins the window: the first of
// the N calendar days it covers, ending on now's UTC date. It is a calendar
// boundary rather than now-window, and is the one range shared by the emitted
// activity slots, recordActivity's filter and the completedInWindow test: a
// recorded bucket therefore always has its slot, and an emitted slot always lies
// inside the window. The window covers N calendar days including today's partial
// one, so it spans between N-1 and N * 24h of history — not an exact now-window.
func workItemWindowStart(now time.Time, window time.Duration) time.Time {
	u := now.UTC()
	today := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	return today.AddDate(0, 0, -(workItemWindowDays(window) - 1))
}

func recordActivity(activity map[string]*workItemActivityAcc, createdAt time.Time, firstCompleted bool, firstCompletedAt time.Time, transitions []time.Time, windowStart, now time.Time) {
	inWindow := func(t time.Time) bool {
		return !t.Before(windowStart) && t.Before(now)
	}
	acc := func(key string) *workItemActivityAcc {
		a, ok := activity[key]
		if !ok {
			a = &workItemActivityAcc{}
			activity[key] = a
		}
		return a
	}
	if inWindow(createdAt) {
		acc(dayKey(createdAt)).created++
	}
	if firstCompleted && inWindow(firstCompletedAt) {
		acc(dayKey(firstCompletedAt)).completed++
	}
	for _, t := range transitions {
		if inWindow(t) {
			acc(dayKey(t)).transitioned++
		}
	}
}

// buildCycleTime summarises the cycle times of items completed in the window.
// windowDuration is that window's actual elapsed length — the aligned calendar
// window (see workItemWindowStart), which is at most a day shorter than the
// nominal selector value — so the throughput rate and the completion count
// describe the same period. Dividing by the nominal window instead would
// understate the rate: 29-30 days of history scored as if it were 30.
func buildCycleTime(cycleHours []float64, windowDuration time.Duration) WorkItemCycleTime {
	out := WorkItemCycleTime{Completed: len(cycleHours)}
	out.MeanHours = meanFloats(cycleHours)
	out.P50Hours = medianFloats(cycleHours)
	weeks := windowDuration.Hours() / 168
	if weeks > 0 {
		out.ThroughputPerWeek = float64(len(cycleHours)) / weeks
	}
	return out
}

func buildDwell(dwellHours map[string][]float64, cycleHours []float64) WorkItemDwell {
	var totalCycle float64
	for _, h := range cycleHours {
		totalCycle += h
	}
	phases := orderPhases(dwellHours)
	out := WorkItemDwell{Phases: make([]WorkItemPhaseDwell, 0, len(phases))}
	for _, phase := range phases {
		durs := dwellHours[phase]
		var sum float64
		for _, d := range durs {
			sum += d
		}
		d := WorkItemPhaseDwell{
			Phase:     phase,
			MeanHours: meanFloats(durs),
			P50Hours:  medianFloats(durs),
			Count:     len(durs),
		}
		if totalCycle > 0 {
			d.ShareOfCycle = sum / totalCycle
		}
		out.Phases = append(out.Phases, d)
	}
	return out
}

func buildSteps(completed, open []float64) WorkItemSteps {
	return WorkItemSteps{
		Completed: WorkItemStepSummary{Mean: meanFloats(completed), P50: medianFloats(completed)},
		Open:      WorkItemStepSummary{Mean: meanFloats(open), P50: medianFloats(open)},
	}
}

// buildActivity emits exactly days slots, one per UTC calendar day from
// windowStart (a UTC midnight) to today inclusive. The slot count comes from the
// window, not from now's clock time, so the axis is never one or more days short
// — an event is only ever recorded into a slot that is emitted. dayKey is the
// same function recordActivity buckets with.
func buildActivity(activity map[string]*workItemActivityAcc, windowStart time.Time, days int) WorkItemActivity {
	out := make([]WorkItemActivityDay, 0, days)
	for i := 0; i < days; i++ {
		key := dayKey(windowStart.AddDate(0, 0, i))
		day := WorkItemActivityDay{Date: key}
		if a, ok := activity[key]; ok {
			day.Created = a.created
			day.Completed = a.completed
			day.Transitioned = a.transitioned
		}
		out = append(out, day)
	}
	return WorkItemActivity{Days: out}
}

func buildRework(completed, reworked int) WorkItemRework {
	out := WorkItemRework{Completed: completed, Reworked: reworked}
	if completed > 0 {
		out.FirstPassYield = float64(completed-reworked) / float64(completed)
	}
	return out
}

func buildBacklog(ages map[string][]time.Duration) WorkItemBacklog {
	phases := orderDurations(ages)
	out := WorkItemBacklog{Phases: make([]WorkItemBacklogPhase, 0, len(phases))}
	for _, phase := range phases {
		buckets := make([]WorkItemBacklogBucket, 0, len(workItemBacklogBucketNames))
		counts := map[string]int{}
		for _, age := range ages[phase] {
			counts[backlogBucket(age)]++
		}
		for _, name := range workItemBacklogBucketNames {
			buckets = append(buckets, WorkItemBacklogBucket{Bucket: name, Count: counts[name]})
		}
		out.Phases = append(out.Phases, WorkItemBacklogPhase{Phase: phase, Buckets: buckets})
	}
	return out
}

// backlogBucket buckets an age duration into 0-7 / 8-30 / 31-90 / 90+ days.
func backlogBucket(age time.Duration) string {
	days := int(age.Hours() / 24)
	switch {
	case days <= 7:
		return "0-7"
	case days <= 30:
		return "8-30"
	case days <= 90:
		return "31-90"
	default:
		return "90+"
	}
}

// orderPhases returns the map's phase keys in workPhaseOrder first (those
// present), then any custom phases sorted alphabetically.
func orderPhases(m map[string][]float64) []string {
	return orderPhaseKeys(m)
}

func orderDurations(m map[string][]time.Duration) []string {
	return orderPhaseKeys(m)
}

// orderPhaseKeys orders a phase-keyed map deterministically.
func orderPhaseKeys[V any](m map[string][]V) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(m))
	for _, p := range workPhaseOrder {
		if _, ok := m[p]; ok && !seen[p] {
			out = append(out, p)
			seen[p] = true
		}
	}
	var custom []string
	for p := range m {
		if !seen[p] {
			custom = append(custom, p)
		}
	}
	sort.Strings(custom)
	return append(out, custom...)
}

func meanFloats(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	var sum float64
	for _, v := range vals {
		sum += v
	}
	return sum / float64(len(vals))
}

func medianFloats(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	s := make([]float64, len(vals))
	copy(s, vals)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// ComputeWorkItemStats loads the project's board work-object version history,
// resolves the phase map, and derives the six metric families. It is the
// orchestration half of the stats endpoint: load + map here, pure compute in
// computeWorkItemStats.
func (s *WorkActionService) ComputeWorkItemStats(ctx context.Context, projectID string, now time.Time, window time.Duration) (WorkItemStats, error) {
	if s.workObjects == nil {
		return WorkItemStats{}, fmt.Errorf("work object store not wired")
	}
	defs, err := s.repo.FindAllDefinitions(ctx, projectID, false)
	if err != nil {
		return WorkItemStats{}, fmt.Errorf("list agent definitions: %w", err)
	}
	phases := resolveWorkPhases(defs)
	versions, err := s.workObjects.ListWorkItemVersions(ctx, projectID, phases.Done, now.Add(-window))
	if err != nil {
		return WorkItemStats{}, fmt.Errorf("list work item versions: %w", err)
	}
	return computeWorkItemStats(versions, phases, now, window), nil
}
