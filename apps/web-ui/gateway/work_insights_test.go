package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
)

// newWorkInsightsEcho wires only the Work section route: Insights is a section
// of the same handler as Board and Settings.
func newWorkInsightsEcho(f MemoryBackend) (*Server, *echo.Echo) {
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/work/:section", s.uiWorkSection)
	return s, e
}

// workInsightsFixture builds a populated stats payload whose values are easy to
// recognise in rendered markup: 5.0-day mean cycle, 9.6 items/week, 5.8 / 1.5
// steps, 71% first-pass yield, one clear bottleneck (in_progress, 34%).
func workInsightsFixture(days int) *WorkItemStatsResponse {
	activity := make([]WorkItemActivityDay, 0, days)
	for i := 0; i < days; i++ {
		activity = append(activity, WorkItemActivityDay{
			Date:         time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02"),
			Created:      3,
			Completed:    1,
			Transitioned: 5,
		})
	}
	return &WorkItemStatsResponse{
		ProjectID: "p1",
		Window:    "30d",
		WorkItemStats: WorkItemStats{
			CycleTime: WorkItemCycleTime{
				Completed:         41,
				MeanHours:         120,
				P50Hours:          96,
				ThroughputPerWeek: 9.6,
			},
			Dwell: WorkItemDwell{Phases: []WorkItemPhaseDwell{
				{Phase: "ready", MeanHours: 12, P50Hours: 7.2, Count: 52, ShareOfCycle: 0.10},
				{Phase: "in_progress", MeanHours: 40.8, P50Hours: 26.4, Count: 49, ShareOfCycle: 0.34},
				{Phase: "review", MeanHours: 33.6, P50Hours: 24, Count: 44, ShareOfCycle: 0.28},
				{Phase: "revision", MeanHours: 19.2, P50Hours: 12, Count: 21, ShareOfCycle: 0.16},
				{Phase: "blocked", MeanHours: 14.4, P50Hours: 9.6, Count: 12, ShareOfCycle: 0.12},
			}},
			Steps: WorkItemSteps{
				Completed: WorkItemStepSummary{Mean: 5.8, P50: 5},
				Open:      WorkItemStepSummary{Mean: 1.5, P50: 1},
			},
			Activity: WorkItemActivity{Days: activity},
			Rework:   WorkItemRework{Completed: 41, Reworked: 12, FirstPassYield: 0.71},
			Backlog: WorkItemBacklog{Phases: []WorkItemBacklogPhase{
				{Phase: "ready", Buckets: []WorkItemBacklogBucket{
					{Bucket: "0-7", Count: 4}, {Bucket: "8-30", Count: 3},
					{Bucket: "31-90", Count: 2}, {Bucket: "90+", Count: 1},
				}},
				{Phase: "in_progress", Buckets: []WorkItemBacklogBucket{
					{Bucket: "0-7", Count: 2}, {Bucket: "8-30", Count: 1},
					{Bucket: "31-90", Count: 0}, {Bucket: "90+", Count: 0},
				}},
			}},
		},
	}
}

// workInsightsGet renders one Insights request and returns the recorder.
func workInsightsGet(t *testing.T, f *fakeMemory, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	_, e := newWorkInsightsEcho(f)
	req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(t.Context())
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

// tagWith returns the first `<a …>` tag that contains marker, so an assertion
// can be about one element rather than the whole document. Empty when absent.
func tagWith(body, marker string) string {
	i := strings.Index(body, marker)
	if i < 0 {
		return ""
	}
	start := strings.LastIndex(body[:i], "<")
	end := strings.Index(body[i:], ">")
	if start < 0 || end < 0 {
		return ""
	}
	return body[start : i+end+1]
}

// TestWorkInsightsRendersPerWindow pins the route for each supported window,
// the default, and the forgiving handling of an unknown ?window=: the API
// rejects anything outside the three (400), so the page normalises instead of
// forwarding a value Memory would refuse.
func TestWorkInsightsRendersPerWindow(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		days       int
		wantWindow string
		wantLabel  string
	}{
		{name: "default", path: "/work/insights", days: 30, wantWindow: "30d", wantLabel: "30 days"},
		{name: "7d", path: "/work/insights?window=7d", days: 7, wantWindow: "7d", wantLabel: "7 days"},
		{name: "30d", path: "/work/insights?window=30d", days: 30, wantWindow: "30d", wantLabel: "30 days"},
		{name: "90d", path: "/work/insights?window=90d", days: 90, wantWindow: "90d", wantLabel: "90 days"},
		{name: "unknown falls back to the default", path: "/work/insights?window=bogus", days: 30, wantWindow: "30d", wantLabel: "30 days"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeMemory{workItemStats: workInsightsFixture(tc.days)}
			rec := workInsightsGet(t, f, tc.path, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if f.lastWorkItemStatsWindow != tc.wantWindow {
				t.Errorf("window sent to Memory = %q, want %q", f.lastWorkItemStatsWindow, tc.wantWindow)
			}
			for _, want := range []string{
				`id="work-insights"`,
				`data-testid="work-insights"`,
				tc.wantLabel,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q:\n%s", want, body)
				}
			}
			// The active window is the only one marked current, and every
			// day of the window has a slot in the flow strip.
			if tag := tagWith(body, `data-testid="insights-window-`+tc.wantWindow+`"`); !strings.Contains(tag, `aria-current="page"`) {
				t.Errorf("active window %q is not aria-current: %s", tc.wantWindow, tag)
			}
			if got := strings.Count(body, `data-testid="insights-activity-day"`); got != tc.days {
				t.Errorf("activity slots = %d, want %d", got, tc.days)
			}
		})
	}
}

// TestWorkInsightsDefaultState pins the six-section page shape and that every
// figure comes from the response: the four headline stats, the dwell table
// (with the bottleneck marked), the three-series flow strip, the age buckets and
// the paged feed. It also pins the htmx contract the switcher and pager rely on.
func TestWorkInsightsDefaultState(t *testing.T) {
	f := &fakeMemory{workItemStats: workInsightsFixture(30)}
	rec := workInsightsGet(t, f, "/work/insights", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// Headline figures, all derived from the response.
	stats := map[string]string{
		"cycle-time":       "5.0d",
		"throughput":       "9.6",
		"steps":            "5.8 / 1.5",
		"first-pass-yield": "71%",
	}
	for stat, value := range stats {
		if !strings.Contains(body, `data-stat="`+stat+`"`) {
			t.Errorf("missing %s stat card", stat)
		}
		if !strings.Contains(body, value) {
			t.Errorf("%s stat missing value %q", stat, value)
		}
	}
	if !strings.Contains(body, "41 completed") {
		t.Errorf("cycle-time helper missing the completed count")
	}

	for _, want := range []string{
		"Where the time goes",
		`data-testid="work-insights-dwell"`,
		`data-testid="work-insights-dwell-mobile"`,
		"34%", // in_progress share
		"bottleneck",
		"Flow",
		`data-testid="work-insights-activity"`,
		"transitions/day",
		"Backlog age",
		`data-testid="work-insights-backlog"`,
		"0–7d · 4",
		`data-testid="work-insights-feed"`,
		"Page 1 of 3 · 30 days",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}

	// The narrow layout renders the same per-phase figures as a labelled list,
	// so a 390px viewport needs no sideways-scrolling table.
	mobile := body[strings.Index(body, `data-testid="work-insights-dwell-mobile"`):]
	for _, phase := range []string{"Ready", "In progress", "Review", "Revision", "Blocked"} {
		if !strings.Contains(mobile, phase) {
			t.Errorf("narrow dwell list missing phase %q", phase)
		}
	}

	// Loading state: one spinner, named by every trigger, with none of the
	// request attributes inside a component.
	if !strings.Contains(body, `id="work-insights-loading"`) {
		t.Errorf("missing loading indicator")
	}
	if !strings.Contains(body, `hx-indicator="#work-insights-loading"`) {
		t.Errorf("triggers do not name the loading indicator")
	}

	// The switcher and pager request the page URL, swap only this region and
	// keep the address bar truthful.
	if tag := tagWith(body, `data-testid="insights-window-7d"`); tag == "" {
		t.Errorf("missing 7d switcher")
	} else {
		for _, want := range []string{
			`hx-get="/work/insights?window=7d"`,
			`hx-target="#work-insights"`,
			`hx-swap="outerHTML"`,
			`hx-push-url="true"`,
			`hx-indicator="#work-insights-loading"`,
		} {
			if !strings.Contains(tag, want) {
				t.Errorf("switcher missing %q: %s", want, tag)
			}
		}
	}
	next := tagWith(body, `data-testid="work-insights-feed-next"`)
	if !strings.Contains(next, `hx-get="/work/insights?window=30d&amp;page=2"`) {
		t.Errorf("next page link does not carry window and page: %s", next)
	}
	prev := tagWith(body, `data-testid="work-insights-feed-prev"`)
	if !strings.Contains(prev, "disabled") {
		t.Errorf("first page's previous link is not disabled: %s", prev)
	}
}

// TestWorkInsightsDwellShareColumnAligned pins the dwell table's share column
// (#1931): every row carries the same fixed-length bar track and a fixed-width,
// right-aligned percentage label. Without the fixed label the text width ("0%"
// vs "100%") shifts the right-aligned row, so the bar tracks never line up.
func TestWorkInsightsDwellShareColumnAligned(t *testing.T) {
	f := &fakeMemory{workItemStats: workInsightsFixture(30)}
	rec := workInsightsGet(t, f, "/work/insights", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	start := strings.Index(body, `data-testid="work-insights-dwell"`)
	if start < 0 {
		t.Fatal("no dwell table")
	}
	table := body[start:]
	if end := strings.Index(table, "</table>"); end >= 0 {
		table = table[:end]
	}

	const track = `class="h-1.5 w-16 overflow-hidden rounded-full bg-base-content/10"`
	const label = `class="w-10 text-right tabular-nums"`
	if got, want := strings.Count(table, track), 5; got != want {
		t.Errorf("fixed-length share tracks = %d, want %d (one per phase)", got, want)
	}
	if got, want := strings.Count(table, label), 5; got != want {
		t.Errorf("fixed-width share labels = %d, want %d (one per phase)", got, want)
	}
	if !strings.Contains(table, `w-10 text-right tabular-nums">34%<`) {
		t.Errorf("in_progress share label is not a fixed-width right-aligned percentage")
	}
}

// insightsFeedRowDates returns the data-date of each feed row whose markup
// carries marker, in document order. It exists so a layout assertion can compare
// the two renderings of the same page rather than just counting them.
func insightsFeedRowDates(body, marker string) []string {
	var dates []string
	for off := 0; ; {
		i := strings.Index(body[off:], marker)
		if i < 0 {
			return dates
		}
		i += off
		tag := body[i:]
		if end := strings.Index(tag, ">"); end >= 0 {
			tag = tag[:end]
		}
		if j := strings.Index(tag, `data-date="`); j >= 0 {
			rest := tag[j+len(`data-date="`):]
			if k := strings.Index(rest, `"`); k >= 0 {
				dates = append(dates, rest[:k])
			}
		}
		off = i + len(marker)
	}
}

// TestWorkInsightsNarrowFeedMirrorsTable pins the feed's 390px reflow (#1829).
// The desktop feed is a four-column table; the stacked list was rendered but
// never asserted, so dropping it — or un-hiding the table at phone width — passed
// every gate. The dwell section had the same defect class and had to be fixed
// twice, so both halves of this contract are checked: the table is hidden below
// md, the list is narrow-only, and the list carries the same days and the same
// three labelled figures.
func TestWorkInsightsNarrowFeedMirrorsTable(t *testing.T) {
	f := &fakeMemory{workItemStats: workInsightsFixture(30)}
	rec := workInsightsGet(t, f, "/work/insights", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	table := tagWith(body, `data-testid="work-insights-feed"`)
	if !strings.Contains(table, "hidden md:block") {
		t.Errorf("desktop feed table is not hidden below md (a 4-column table would overflow at 390px): %s", table)
	}
	mobileTag := tagWith(body, `data-testid="work-insights-feed-mobile"`)
	if mobileTag == "" {
		t.Fatal("feed has no stacked list for narrow viewports")
	}
	if !strings.Contains(mobileTag, "md:hidden") {
		t.Errorf("stacked feed list is not narrow-only: %s", mobileTag)
	}
	// The rows themselves, not just the opening tag: the labels below live in
	// the list's children.
	mobile := body[strings.Index(body, `data-testid="work-insights-feed-mobile"`):]
	if end := strings.Index(mobile, "</ul>"); end >= 0 {
		mobile = mobile[:end]
	}

	desktopDates := insightsFeedRowDates(body, `data-testid="insights-feed-day"`)
	mobileDates := insightsFeedRowDates(body, `data-testid="insights-feed-day-mobile"`)
	if len(mobileDates) == 0 {
		t.Fatal("stacked feed list rendered no days")
	}
	if len(mobileDates) != len(desktopDates) {
		t.Fatalf("narrow feed rows = %d, table rows = %d (both layouts must show the same page)", len(mobileDates), len(desktopDates))
	}
	if got, want := strings.Join(mobileDates, ","), strings.Join(desktopDates, ","); got != want {
		t.Errorf("narrow feed days = %s, want the table's %s", got, want)
	}

	// The four-column table names its figures in headers; the stacked list must
	// keep that meaning as labels rather than leaving three bare numbers.
	for _, want := range []string{"Created", "Completed", "Transitions"} {
		if !strings.Contains(mobile, want) {
			t.Errorf("narrow feed row missing %q label", want)
		}
	}
}

// TestWorkInsightsEmptyState pins the empty state: a completed==0 window with no
// activity renders an explanation and the switcher, and none of the default
// figures (there is nothing to average).
func TestWorkInsightsEmptyState(t *testing.T) {
	empty := &WorkItemStatsResponse{
		Window: "30d",
		WorkItemStats: WorkItemStats{
			Activity: WorkItemActivity{Days: []WorkItemActivityDay{
				{Date: "2026-12-01"},
				{Date: "2026-12-02"},
			}},
		},
	}
	f := &fakeMemory{workItemStats: empty}
	rec := workInsightsGet(t, f, "/work/insights", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`data-testid="work-insights-empty"`,
		"Nothing has moved in this window",
		`data-testid="insights-window-90d"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("empty state missing %q", want)
		}
	}
	for _, unwanted := range []string{
		`data-testid="work-insights-stats"`,
		`data-testid="work-insights-dwell"`,
		`data-testid="work-insights-feed"`,
		"5.0d",
		"71%",
	} {
		if strings.Contains(body, unwanted) {
			t.Errorf("empty state leaked default content %q", unwanted)
		}
	}
}

// workInsightsArrivalsOnlyFixture is a window with arrivals and movements but no
// completions: the shape that must render means as unmeasured, never as zero.
func workInsightsArrivalsOnlyFixture() *WorkItemStatsResponse {
	days := make([]WorkItemActivityDay, 0, 7)
	for i := 0; i < 7; i++ {
		days = append(days, WorkItemActivityDay{
			Date:         time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02"),
			Created:      4,
			Completed:    0,
			Transitioned: 6,
		})
	}
	return &WorkItemStatsResponse{
		ProjectID: "p1",
		Window:    "7d",
		WorkItemStats: WorkItemStats{
			CycleTime: WorkItemCycleTime{Completed: 0, ThroughputPerWeek: 0},
			Steps: WorkItemSteps{
				Completed: WorkItemStepSummary{},
				Open:      WorkItemStepSummary{Mean: 1.5, P50: 1},
			},
			Activity: WorkItemActivity{Days: days},
			Rework:   WorkItemRework{Completed: 0, Reworked: 0, FirstPassYield: 0},
			// A 0–7 bucket keeps open steps measured without introducing a
			// "90d+" label that would collide with the "0d" absence assertion.
			Backlog: WorkItemBacklog{Phases: []WorkItemBacklogPhase{
				{Phase: "ready", Buckets: []WorkItemBacklogBucket{{Bucket: "0-7", Count: 3}}},
			}},
		},
	}
}

// TestWorkInsightsUnmeasuredWithoutCompletions pins the count-vs-derived rule: a
// mean, share or rate over zero items is unmeasured ("—"), never a measured zero.
// Counts stay real, so "0 completed" is fine while "0d cycle time" and "0%
// first-pass yield" are not.
func TestWorkInsightsUnmeasuredWithoutCompletions(t *testing.T) {
	f := &fakeMemory{workItemStats: workInsightsArrivalsOnlyFixture()}
	rec := workInsightsGet(t, f, "/work/insights?window=7d", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// Scope the figure assertions to the headline cards: the document carries
	// the compiled stylesheet and the 30d/90d window links, where "0%" and "0d"
	// are legitimate.
	start := strings.Index(body, `data-testid="work-insights-stats"`)
	if start < 0 {
		t.Fatalf("arrivals-only window lost its stats section:\n%s", body)
	}
	headline := body[start:]
	if end := strings.Index(headline, "Where the time goes"); end >= 0 {
		headline = headline[:end]
	}

	if !strings.Contains(headline, statsUnmeasured) {
		t.Errorf("no unmeasured marker in the headline figures:\n%s", headline)
	}
	// The absence half matters: a page showing "—" and "0d" still claims a zero.
	for _, unwanted := range []string{"0d", "0%"} {
		if strings.Contains(headline, unwanted) {
			t.Errorf("unmeasured headline figure rendered %q as if measured:\n%s", unwanted, headline)
		}
	}
	// The completed mean is unmeasured; the open mean is still real.
	if !strings.Contains(headline, statsUnmeasured+" / 1.5") {
		t.Errorf("steps did not mark the completed mean unmeasured:\n%s", headline)
	}
	if !strings.Contains(body, "No completed items in this window") {
		t.Errorf("dwell caption did not explain the missing cycle:\n%s", body)
	}
}

// workInsightsQuietBacklogFixture is a quiet window — no created, completed or
// transitioned day — over a non-empty backlog. Backlog is not window-scoped, so
// this is not the empty state.
func workInsightsQuietBacklogFixture() *WorkItemStatsResponse {
	days := make([]WorkItemActivityDay, 0, 30)
	for i := 0; i < 30; i++ {
		days = append(days, WorkItemActivityDay{
			Date: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02"),
		})
	}
	return &WorkItemStatsResponse{
		ProjectID: "p1",
		Window:    "30d",
		WorkItemStats: WorkItemStats{
			Steps: WorkItemSteps{
				Completed: WorkItemStepSummary{},
				Open:      WorkItemStepSummary{Mean: 2.5, P50: 2},
			},
			Activity: WorkItemActivity{Days: days},
			Backlog: WorkItemBacklog{Phases: []WorkItemBacklogPhase{
				{Phase: "in_progress", Buckets: []WorkItemBacklogBucket{
					{Bucket: "0-7", Count: 2}, {Bucket: "90+", Count: 5},
				}},
				{Phase: "ready", Buckets: []WorkItemBacklogBucket{
					{Bucket: "0-7", Count: 0}, {Bucket: "90+", Count: 0},
				}},
			}},
		},
	}
}

// TestWorkInsightsQuietWindowKeepsBacklog pins that a quiet window with a real
// backlog renders the ageing section with its true numbers instead of the
// whole-page empty state, and that the "nothing moved" message is scoped to the
// window rather than replacing the page.
func TestWorkInsightsQuietWindowKeepsBacklog(t *testing.T) {
	f := &fakeMemory{workItemStats: workInsightsQuietBacklogFixture()}
	rec := workInsightsGet(t, f, "/work/insights", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	for _, want := range []string{
		`data-testid="work-insights-backlog"`,
		`data-testid="insights-backlog-phase"`,
		"7 open across 2 phases",
		"90d+ · 5", // the oldest bucket is real data, not a zero
		`data-testid="work-insights-quiet"`,
		`data-testid="work-insights-stats"`, // window-scoped sections still render
	} {
		if !strings.Contains(body, want) {
			t.Errorf("quiet window missing %q:\n%s", want, body)
		}
	}
	for _, unwanted := range []string{
		`data-testid="work-insights-empty"`,
		"Nothing has moved in this window",
	} {
		if strings.Contains(body, unwanted) {
			t.Errorf("quiet window rendered the empty state %q:\n%s", unwanted, body)
		}
	}
}

// TestWorkInsightsPaging pins server-side paging boundaries: the first page, the
// last page, a one-page window, and out-of-range pages clamping instead of
// rendering an empty feed.
func TestWorkInsightsPaging(t *testing.T) {
	cases := []struct {
		name      string
		days      int
		page      string
		wantLabel string
		wantRows  int
		prevOn    bool
		nextOn    bool
	}{
		{name: "first page", days: 30, page: "", wantLabel: "Page 1 of 3 · 30 days", wantRows: 10, prevOn: false, nextOn: true},
		{name: "middle page", days: 30, page: "2", wantLabel: "Page 2 of 3 · 30 days", wantRows: 10, prevOn: true, nextOn: true},
		{name: "last page", days: 30, page: "3", wantLabel: "Page 3 of 3 · 30 days", wantRows: 10, prevOn: true, nextOn: false},
		{name: "one page", days: 7, page: "", wantLabel: "Page 1 of 1 · 7 days", wantRows: 7, prevOn: false, nextOn: false},
		{name: "past the end clamps", days: 30, page: "999", wantLabel: "Page 3 of 3 · 30 days", wantRows: 10, prevOn: true, nextOn: false},
		{name: "zero clamps to first", days: 30, page: "0", wantLabel: "Page 1 of 3 · 30 days", wantRows: 10, prevOn: false, nextOn: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeMemory{workItemStats: workInsightsFixture(tc.days)}
			path := "/work/insights"
			if tc.page != "" {
				path += "?page=" + tc.page
			}
			body := workInsightsGet(t, f, path, nil).Body.String()
			if !strings.Contains(body, tc.wantLabel) {
				t.Errorf("missing pager label %q", tc.wantLabel)
			}
			if got := strings.Count(body, `data-testid="insights-feed-day"`); got != tc.wantRows {
				t.Errorf("feed rows = %d, want %d", got, tc.wantRows)
			}
			// The narrow list is the same page of days: paging must not
			// leave a phone reader with a different slice than the table.
			if got := strings.Count(body, `data-testid="insights-feed-day-mobile"`); got != tc.wantRows {
				t.Errorf("narrow feed rows = %d, want %d", got, tc.wantRows)
			}
			prev := tagWith(body, `data-testid="work-insights-feed-prev"`)
			next := tagWith(body, `data-testid="work-insights-feed-next"`)
			if got := strings.Contains(prev, "disabled"); got != !tc.prevOn {
				t.Errorf("previous disabled = %v, want %v: %s", got, !tc.prevOn, prev)
			}
			if got := strings.Contains(next, "disabled"); got != !tc.nextOn {
				t.Errorf("next disabled = %v, want %v: %s", got, !tc.nextOn, next)
			}
		})
	}
}

// TestWorkInsightsErrorState pins the failure state: the section says it failed
// and offers a retry, instead of panicking, rendering a blank region or turning
// the page into a 500.
func TestWorkInsightsErrorState(t *testing.T) {
	f := &fakeMemory{workItemStatsErr: errors.New("stats read failed")}
	rec := workInsightsGet(t, f, "/work/insights?window=7d", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the page must degrade, not fail)", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`data-testid="work-insights-error"`,
		"Insights unavailable",
		genericErrorMessage,
		"Try again",
		`hx-get="/work/insights?window=7d"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("error state missing %q", want)
		}
	}
	for _, unwanted := range []string{
		`data-testid="work-insights-stats"`,
		`data-testid="work-insights-feed"`,
	} {
		if strings.Contains(body, unwanted) {
			t.Errorf("error state rendered %q", unwanted)
		}
	}
}

// TestWorkInsightsPartialSwap pins the htmx region swap: a request aimed at
// #work-insights answers with the region alone (no page header, no shell), which
// is what keeps a window switch from re-rendering the page around it.
func TestWorkInsightsPartialSwap(t *testing.T) {
	f := &fakeMemory{workItemStats: workInsightsFixture(7)}
	rec := workInsightsGet(t, f, "/work/insights?window=7d", map[string]string{
		"HX-Request": "true",
		"HX-Target":  "section#work-insights",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="work-insights"`) {
		t.Errorf("partial is not the insights region:\n%s", body)
	}
	if strings.Contains(body, "page-insights") || strings.Contains(body, "<h1") {
		t.Errorf("partial rendered the page shell/header:\n%s", body)
	}

	// A request aimed elsewhere (or a plain load) still gets the whole page.
	full := workInsightsGet(t, f, "/work/insights?window=7d", map[string]string{
		"HX-Request":      "true",
		"HX-Request-Type": "full",
		"HX-Target":       "main#main-content",
	}).Body.String()
	if !strings.Contains(full, "page-insights") {
		t.Errorf("a non-region htmx request did not render the page:\n%s", full)
	}
}

// TestWorkInsightsFormatting pins the hours→days and fraction→percent helpers the
// page's figures depend on, including the zero cases.
func TestWorkInsightsFormatting(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"days from hours", formatStatsDays(120), "5.0d"},
		{"days zero", formatStatsDays(0), "0d"},
		{"measured days", formatStatsMeasuredDays(120, 3), "5.0d"},
		{"unmeasured days over no items", formatStatsMeasuredDays(120, 0), statsUnmeasured},
		{"share fraction", formatStatsShare(0.71), "71%"},
		{"share clamps above one", formatStatsShare(1.2), "100%"},
		{"share zero", formatStatsShare(0), "0%"},
		{"unmeasured share over no items", formatStatsMeasuredShare(0.71, 0), statsUnmeasured},
		{"bucket label", insightsBucketLabel("8-30"), "8–30d"},
		{"bucket label open-ended", insightsBucketLabel("90+"), "90d+"},
		{"phase label", insightsPhaseLabel("in_progress"), "In progress"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("got %q, want %q", tc.got, tc.want)
			}
		})
	}
}

// TestWorkInsightsWindowNormalisation pins that only the three API windows are
// ever forwarded, so the page can never provoke the endpoint's 400.
func TestWorkInsightsWindowNormalisation(t *testing.T) {
	for _, w := range []string{"7d", "30d", "90d"} {
		if got := normalizeWorkInsightsWindow(w); got != w {
			t.Errorf("normalize(%q) = %q, want itself", w, got)
		}
	}
	for _, w := range []string{"", "1d", "90", "30D", " 30d "} {
		got := normalizeWorkInsightsWindow(w)
		if got != workInsightsWindow30d {
			t.Errorf("normalize(%q) = %q, want %q", w, got, workInsightsWindow30d)
		}
	}
}

// TestWorkInsightsWindowLinksCarryState pins that a page link keeps the window
// and that page 1 is omitted from the canonical URL.
func TestWorkInsightsWindowLinksCarryState(t *testing.T) {
	if got := insightsWindowHref("7d", 1); got != "/work/insights?window=7d" {
		t.Errorf("page 1 href = %q", got)
	}
	if got := insightsWindowHref("90d", 3); got != "/work/insights?window=90d&page=3" {
		t.Errorf("page 3 href = %q", got)
	}
}

// TestWorkInsightsNavEntry pins the Work group's third entry and its position:
// Insights sits between Board and Work Settings.
func TestWorkInsightsNavEntry(t *testing.T) {
	groups := sidebarGroups("", false)
	var work []string
	found := false
	for _, g := range groups {
		if g.Label != "Work" {
			continue
		}
		found = true
		for _, it := range g.Items {
			work = append(work, it.Label+":"+it.Icon)
		}
	}
	if !found {
		t.Fatalf("no Work sidebar group")
	}
	want := []string{
		"Board:lucide--kanban-square",
		"Insights:lucide--chart-column",
		"Work Settings:lucide--list-checks",
	}
	got := strings.Join(work, ",")
	if got != strings.Join(want, ",") {
		t.Errorf("Work group = %q, want %q", got, strings.Join(want, ","))
	}
}
