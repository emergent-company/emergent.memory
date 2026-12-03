package main

import (
	"fmt"
	"time"

	"github.com/a-h/templ"
)

// Work-item insights (product issue #1811): six metric families recomputed from
// each work object's version history over a 7d/30d/90d window. The gateway adds
// no arithmetic of its own — every figure below is rendered from the server's
// response; the only transformation is formatting (fractions → percentages,
// hours → days) so the page agrees with the API and with any other reader.
//
// The endpoint is GET /api/projects/:projectId/work-items/stats?window=…, added
// by the server half (#1813). A page request is always normalised to one of the
// three supported windows before it reaches Memory, because the API answers 400
// for anything else.
//
// Re-open rule (#1818): cycle time, dwell and rework are scoped to an item's
// first completion, while openness follows its current status. An item
// completed before the window and re-opened inside it is therefore backlogged
// (aged from the re-open) and counted among the open steps, even though it is
// not one of the window's completions. The page renders the server's figures
// as-is; it must not re-derive "open" from the completion metrics.

// WorkItemStatsResponse is the stats endpoint's success payload.
type WorkItemStatsResponse struct {
	ProjectID string `json:"projectId"`
	Window    string `json:"window"`
	WorkItemStats
}

// WorkItemStats is the metric payload shared by the endpoint's data envelope.
type WorkItemStats struct {
	CycleTime WorkItemCycleTime `json:"cycleTime"`
	Dwell     WorkItemDwell     `json:"dwell"`
	Steps     WorkItemSteps     `json:"steps"`
	Activity  WorkItemActivity  `json:"activity"`
	Rework    WorkItemRework    `json:"rework"`
	Backlog   WorkItemBacklog   `json:"backlog"`
}

// WorkItemCycleTime summarises completed items' lead time.
type WorkItemCycleTime struct {
	Completed         int     `json:"completed"`
	MeanHours         float64 `json:"meanHours"`
	P50Hours          float64 `json:"p50Hours"`
	ThroughputPerWeek float64 `json:"throughputPerWeek"`
}

// WorkItemDwell is the per-phase breakdown of the cycle.
type WorkItemDwell struct {
	Phases []WorkItemPhaseDwell `json:"phases"`
}

// WorkItemPhaseDwell is one phase's dwell time.
type WorkItemPhaseDwell struct {
	Phase        string  `json:"phase"`
	MeanHours    float64 `json:"meanHours"`
	P50Hours     float64 `json:"p50Hours"`
	Count        int     `json:"count"`
	ShareOfCycle float64 `json:"shareOfCycle"`
}

// WorkItemSteps counts the transitions an item went through.
type WorkItemSteps struct {
	Completed WorkItemStepSummary `json:"completed"`
	Open      WorkItemStepSummary `json:"open"`
}

// WorkItemStepSummary is the mean/median step count for one population.
type WorkItemStepSummary struct {
	Mean float64 `json:"mean"`
	P50  float64 `json:"p50"`
}

// WorkItemActivity is the dense per-UTC-day series over the window.
type WorkItemActivity struct {
	Days []WorkItemActivityDay `json:"days"`
}

// WorkItemActivityDay is one UTC day's arrivals, departures and movements.
type WorkItemActivityDay struct {
	Date         string `json:"date"`
	Created      int    `json:"created"`
	Completed    int    `json:"completed"`
	Transitioned int    `json:"transitioned"`
}

// WorkItemRework is the re-open rate and its inverse, first-pass yield.
type WorkItemRework struct {
	Completed      int     `json:"completed"`
	Reworked       int     `json:"reworked"`
	FirstPassYield float64 `json:"firstPassYield"`
}

// WorkItemBacklog is the open-item age distribution per phase.
type WorkItemBacklog struct {
	Phases []WorkItemBacklogPhase `json:"phases"`
}

// WorkItemBacklogPhase is one phase's age buckets.
type WorkItemBacklogPhase struct {
	Phase   string                  `json:"phase"`
	Buckets []WorkItemBacklogBucket `json:"buckets"`
}

// WorkItemBacklogBucket is one age bucket's count.
type WorkItemBacklogBucket struct {
	Bucket string `json:"bucket"`
	Count  int    `json:"count"`
}

// Supported stats windows. The server's own set, in display order; the default
// is 30d because a week is noise and a quarter hides the change (#1811).
const (
	workInsightsWindow7d  = "7d"
	workInsightsWindow30d = "30d"
	workInsightsWindow90d = "90d"

	// workInsightsFeedPageSize is how many days of activity one feed page shows.
	// The series is dense (one row per UTC day), so 30d and 90d always page.
	workInsightsFeedPageSize = 10

	// workInsightsRegionID is both the swap region's element id and the
	// HX-Target its requests answer to (see targetsResultsRegion).
	workInsightsRegionID = "work-insights"
	// workInsightsLoadingID is the spinner the switcher and pager show while a
	// region request is in flight.
	workInsightsLoadingID = "work-insights-loading"
)

// insightsRegionAttrs is the htmx wiring shared by the window switcher, the feed
// pager and the error retry: ask the page URL, replace the insights region only,
// push the URL so a reload/bookmark keeps the window and page, and show the one
// spinner. The page owns these attributes (ui-rule-htmx-ownership) — components
// carry none.
//
// It is regionFilterAttrs with the section's region id: the generic helper
// derives the spinner id as "#<region>-loading", which is exactly
// workInsightsLoadingID, so the two must not drift apart.
func insightsRegionAttrs(href string) templ.Attributes {
	return regionFilterAttrs(href, workInsightsRegionID)
}

// insightsWindowAttrs is a switcher button's attributes: the region wiring plus
// its test anchor and aria-current when it is the active window.
func insightsWindowAttrs(window, active string) templ.Attributes {
	attrs := insightsRegionAttrs(insightsWindowHref(window, 1))
	attrs["data-testid"] = "insights-window-" + window
	if window == active {
		attrs["aria-current"] = "page"
	}
	return attrs
}

// insightsPagerAttrs is a feed pager button's attributes: region wiring plus a
// stable test anchor.
func insightsPagerAttrs(href, testID string) templ.Attributes {
	attrs := insightsRegionAttrs(href)
	attrs["data-testid"] = testID
	return attrs
}

var workInsightsWindows = []string{workInsightsWindow7d, workInsightsWindow30d, workInsightsWindow90d}

// normalizeWorkInsightsWindow maps any request value to a supported window.
// The API rejects anything outside the three with a 400, so the page resolves
// an unrecognised ?window= to the default rather than forwarding it.
func normalizeWorkInsightsWindow(raw string) string {
	for _, w := range workInsightsWindows {
		if raw == w {
			return w
		}
	}
	return workInsightsWindow30d
}

// workInsightsWindowLabel is the human window name used in prose and headers.
func workInsightsWindowLabel(window string) string {
	switch window {
	case workInsightsWindow7d:
		return "7 days"
	case workInsightsWindow90d:
		return "90 days"
	default:
		return "30 days"
	}
}

// workInsightsIsEmpty reports the genuine empty state: no recorded movement in
// the window *and* no backlog. Backlog is not window-scoped — the server returns
// every open item regardless of `since` — so a quiet window over a real backlog
// is not empty: the ageing section is the answer the page exists to give.
func workInsightsIsEmpty(stats *WorkItemStatsResponse) bool {
	if stats == nil {
		return true
	}
	return workInsightsWindowQuiet(stats) && insightsTotalOpen(stats.Backlog.Phases) == 0
}

// workInsightsWindowQuiet reports a window with no recorded movement: nothing
// completed and no created/transitioned day. The window-scoped sections still
// render in this state with their true zeros and an unmeasured cycle; only the
// whole-page empty state requires the backlog to be empty too.
func workInsightsWindowQuiet(stats *WorkItemStatsResponse) bool {
	if stats == nil {
		return true
	}
	if stats.CycleTime.Completed != 0 || stats.Rework.Completed != 0 {
		return false
	}
	for _, d := range stats.Activity.Days {
		if d.Created != 0 || d.Completed != 0 || d.Transitioned != 0 {
			return false
		}
	}
	return true
}

// workInsightsPage slices the dense day series into one newest-first feed page.
// It returns the page's rows and the clamped 1-based page and page count, so the
// pager can render "page N of M" and boundary links without the template
// re-deriving totals.
func workInsightsPage(days []WorkItemActivityDay, page int) ([]WorkItemActivityDay, int, int) {
	if len(days) == 0 {
		return nil, 1, 1
	}
	total := (len(days) + workInsightsFeedPageSize - 1) / workInsightsFeedPageSize
	if page < 1 {
		page = 1
	}
	if page > total {
		page = total
	}
	// Newest first: the feed reads backwards from today.
	reversed := make([]WorkItemActivityDay, len(days))
	for i, d := range days {
		reversed[len(days)-1-i] = d
	}
	start := (page - 1) * workInsightsFeedPageSize
	end := start + workInsightsFeedPageSize
	if end > len(reversed) {
		end = len(reversed)
	}
	return reversed[start:end], page, total
}

// workInsightsActivityTotals sums the window's three daily series.
func workInsightsActivityTotals(days []WorkItemActivityDay) (created, completed, transitioned int) {
	for _, d := range days {
		created += d.Created
		completed += d.Completed
		transitioned += d.Transitioned
	}
	return created, completed, transitioned
}

// workInsightsActivityMax is the largest single-day value across all three
// series. The strip scales every bar against it so the three series share one
// y-axis (the mockup's "transitions on its own scale" is deliberately not
// reproduced: two scales on one strip invites a false comparison).
func workInsightsActivityMax(days []WorkItemActivityDay) int {
	max := 0
	for _, d := range days {
		if d.Created > max {
			max = d.Created
		}
		if d.Completed > max {
			max = d.Completed
		}
		if d.Transitioned > max {
			max = d.Transitioned
		}
	}
	return max
}

// insightsBarHeights is the discrete climb a flow-strip bar can take inside its
// h-28 slot. The classes are literals (not concatenated) so Tailwind's @source
// scan emits every one of them.
var insightsBarHeights = []string{
	"h-px", "h-1", "h-2", "h-3", "h-4", "h-5", "h-6", "h-7", "h-8", "h-9",
	"h-10", "h-11", "h-12", "h-14", "h-16", "h-20", "h-24", "h-28",
}

// workInsightsBarHeight is the height class for a bar scaled against max. A
// non-zero value always shows at least one step so a single transition is
// visible; a zero day keeps a hairline so its slot stays countable.
func workInsightsBarHeight(value, max int) string {
	if value <= 0 || max <= 0 {
		return insightsBarHeights[0]
	}
	last := len(insightsBarHeights) - 1
	idx := (value*last + max - 1) / max // ceil, so any value reaches a step
	if idx < 1 {
		idx = 1
	}
	if idx > last {
		idx = last
	}
	return insightsBarHeights[idx]
}

// insightsShareWidths is the discrete track widths a share-of-cycle bar can
// take inside its w-16 track (again literals, for the @source scan).
var insightsShareWidths = []string{
	"w-0", "w-0.5", "w-1", "w-1.5", "w-2", "w-3", "w-4", "w-5",
	"w-6", "w-7", "w-8", "w-9", "w-10", "w-11", "w-12", "w-14", "w-16",
}

// workInsightsShareWidth maps a 0..1 share to a track width class. The server
// guarantees shares sum to ≤ 1, so no clamping is needed beyond the range.
func workInsightsShareWidth(share float64) string {
	if share <= 0 {
		return insightsShareWidths[0]
	}
	last := len(insightsShareWidths) - 1
	idx := int(share*float64(last) + 0.5)
	if idx < 1 {
		idx = 1
	}
	if idx > last {
		idx = last
	}
	return insightsShareWidths[idx]
}

// workInsightsBottleneck returns the index of the phase with the widest share,
// or -1 when there is nothing to compare (no completed items / no dwell).
func workInsightsBottleneck(stats *WorkItemStatsResponse) int {
	if stats == nil || len(stats.Dwell.Phases) == 0 {
		return -1
	}
	best, bestShare := -1, 0.0
	for i, p := range stats.Dwell.Phases {
		if p.ShareOfCycle > bestShare {
			best, bestShare = i, p.ShareOfCycle
		}
	}
	return best
}

// statsUnmeasured is what a mean, share or rate renders as when its denominator
// is zero. A mean over no items is not zero — it is unmeasured — and printing
// "0" would claim a measurement the server never made. Counts stay real: "0
// completed" is a true count, "0d mean cycle" is not.
const statsUnmeasured = "—"

// formatStatsDays renders an hour count as days, one decimal.
func formatStatsDays(hours float64) string {
	if hours <= 0 {
		return "0d"
	}
	return fmt.Sprintf("%.1fd", hours/24)
}

// formatStatsShare renders a 0..1 fraction as a whole percentage.
func formatStatsShare(fraction float64) string {
	if fraction <= 0 {
		return "0%"
	}
	pct := fraction * 100
	if pct > 100 {
		pct = 100
	}
	return fmt.Sprintf("%.0f%%", pct)
}

// formatStatsMeasuredDays renders an hour mean as days, but only when it was
// measured over at least one item. n is the count the mean was taken over.
func formatStatsMeasuredDays(hours float64, n int) string {
	if n <= 0 {
		return statsUnmeasured
	}
	return formatStatsDays(hours)
}

// formatStatsMeasuredShare renders a fraction, but only when it was measured
// over at least one item.
func formatStatsMeasuredShare(fraction float64, n int) string {
	if n <= 0 {
		return statsUnmeasured
	}
	return formatStatsShare(fraction)
}

// insightsDayLabel formats a "2006-01-02" activity date for the feed. An
// unparseable date is shown raw rather than blanked.
func insightsDayLabel(date string) string {
	t, err := time.Parse("2006-01-02", date)
	if err != nil {
		return date
	}
	return t.Format("Jan 2")
}

// insightsBucketLabel names a backlog age bucket ("0-7" → "0–7d").
func insightsBucketLabel(bucket string) string {
	switch bucket {
	case "0-7":
		return "0–7d"
	case "8-30":
		return "8–30d"
	case "31-90":
		return "31–90d"
	case "90+":
		return "90d+"
	default:
		return bucket
	}
}

// insightsPhaseLabel humanises a workflow phase key. It reuses the board's
// status naming so "in_progress" reads the same on both surfaces.
func insightsPhaseLabel(phase string) string {
	if phase == "" {
		return "Unknown"
	}
	return boardStatusLabel(phase)
}

// insightsDwellTotal is the sum of the phase counts behind the dwell table's
// caption ("5 phases · N item-visits").
func insightsDwellTotal(phases []WorkItemPhaseDwell) int {
	total := 0
	for _, p := range phases {
		total += p.Count
	}
	return total
}

// insightsPhaseSummary is one phase's mean/median/count/share. It exists only so
// the template can render a plain string list; nothing here is computed that the
// server did not send.
type insightsPhaseSummary struct {
	Label string
	Mean  string
	P50   string
	Count int
	Share string
	Width string
	// Measured is false when the phase has no item-visits, so its mean, median
	// and share are unmeasured rather than zero.
	Measured bool
}

// insightsPhaseSummaries formats the dwell phases once for the desktop table and
// the narrow-screen list, so the two cannot disagree.
func insightsPhaseSummaries(phases []WorkItemPhaseDwell) []insightsPhaseSummary {
	out := make([]insightsPhaseSummary, 0, len(phases))
	for _, p := range phases {
		out = append(out, insightsPhaseSummary{
			Label:    insightsPhaseLabel(p.Phase),
			Mean:     formatStatsMeasuredDays(p.MeanHours, p.Count),
			P50:      formatStatsMeasuredDays(p.P50Hours, p.Count),
			Count:    p.Count,
			Share:    formatStatsMeasuredShare(p.ShareOfCycle, p.Count),
			Width:    workInsightsShareWidth(p.ShareOfCycle),
			Measured: p.Count > 0,
		})
	}
	return out
}

// insightsDayRow is one feed row's formatted fields.
type insightsDayRow struct {
	Label        string
	Date         string
	Created      int
	Completed    int
	Transitioned int
}

// insightsDayRows formats a feed page for rendering.
func insightsDayRows(days []WorkItemActivityDay) []insightsDayRow {
	out := make([]insightsDayRow, 0, len(days))
	for _, d := range days {
		out = append(out, insightsDayRow{
			Label:        insightsDayLabel(d.Date),
			Date:         d.Date,
			Created:      d.Created,
			Completed:    d.Completed,
			Transitioned: d.Transitioned,
		})
	}
	return out
}

// insightsTotalOpen is the backlog's open-item count: the sum of every bucket.
func insightsTotalOpen(phases []WorkItemBacklogPhase) int {
	total := 0
	for _, p := range phases {
		for _, b := range p.Buckets {
			total += b.Count
		}
	}
	return total
}

// insightsWindowHref builds the region's URL for a window (and optional page).
// Absolute so the scope rewriter can prefix it; page 1 is omitted to keep the
// canonical URL short.
func insightsWindowHref(window string, page int) string {
	href := "/work/" + workInsightsSection + "?window=" + window
	if page > 1 {
		href += "&page=" + fmt.Sprint(page)
	}
	return href
}

// formatStatsRate renders one decimal place (throughput, mean steps).
func formatStatsRate(v float64) string {
	return fmt.Sprintf("%.1f", v)
}

// formatStatsSteps renders the two per-item step figures as "done / open". Each
// mean is unmeasured when its own population is empty: no completed items means
// no mean completed steps, even while open items still have a mean.
func formatStatsSteps(completed, open WorkItemStepSummary, completedCount, openCount int) string {
	return formatStatsMeasuredRate(completed.Mean, completedCount) + " / " +
		formatStatsMeasuredRate(open.Mean, openCount)
}

// formatStatsMeasuredRate renders a one-decimal rate only when it was measured
// over at least one item.
func formatStatsMeasuredRate(v float64, n int) string {
	if n <= 0 {
		return statsUnmeasured
	}
	return formatStatsRate(v)
}

// insightsCycleHelper is the avg-cycle-time card's sub-line: the median and the
// completed count, or the reason the mean is unmeasured.
func insightsCycleHelper(cycle WorkItemCycleTime) string {
	if cycle.Completed <= 0 {
		return "no items completed in this window"
	}
	return fmt.Sprintf("p50 %s · %d completed", formatStatsDays(cycle.P50Hours), cycle.Completed)
}

// insightsFirstPassHelper is the first-pass-yield card's sub-line. A yield over
// no completions is unmeasured, not 0 of 0.
func insightsFirstPassHelper(rework WorkItemRework) string {
	if rework.Completed <= 0 {
		return "no items completed in this window"
	}
	return fmt.Sprintf("%d of %d shipped without rework", rework.Completed-rework.Reworked, rework.Completed)
}

// insightsDwellCaption explains what the dwell table's shares are shares of. A
// window with no completions has no cycle to break down, so it says that rather
// than inventing a "0d mean cycle".
func insightsDwellCaption(stats *WorkItemStatsResponse) string {
	if stats == nil || stats.CycleTime.Completed <= 0 {
		return "No completed items in this window, so there is no cycle to break down"
	}
	return fmt.Sprintf("%d phases · shares of the %s mean cycle · %d item-visits",
		len(stats.Dwell.Phases), formatStatsDays(stats.CycleTime.MeanHours), insightsDwellTotal(stats.Dwell.Phases))
}

// insightsDayTitle is a day column's hover title in the activity strip.
func insightsDayTitle(d WorkItemActivityDay) string {
	return fmt.Sprintf("%s · %d created · %d completed · %d transitions",
		insightsDayLabel(d.Date), d.Created, d.Completed, d.Transitioned)
}
