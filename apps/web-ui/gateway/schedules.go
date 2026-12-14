package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/emergent-company/go-daisy/components/ui"
	"github.com/labstack/echo/v4"
)

// --- Schedules (scheduled agents) UI ---

// scheduleCronHint is the cron field's help text. Memory rejects a cadence
// below 15 minutes for an unconditional schedule, but 5 minutes for one that
// declares a triggerCondition (agents.MinCronIntervalForConfig), so the hint
// names both floors instead of letting a save be the way an operator discovers
// the lower one.
const scheduleCronHint = "5-field cron (min hour dom mon dow), e.g. 0 8 * * * for 08:00 daily. Minimum interval is 15 minutes — or 5 minutes when a run condition below is set."

// uiSchedules renders the Schedules page: the list of scheduled agents with
// run-now and edit actions. A failed list fetch renders the whole-page error
// state; the agent-definition catalog is best-effort (a failure renders the
// page with an empty selector). ?created=1 / ?updated=1 / ?deleted=1 /
// ?triggered=1 / ?err=1 surface PRG feedback.
//
// ListScheduledAgents is a raw proxy of memory GET /projects/:id/agents, which
// returns ALL runtime agents (manual, webhook, reaction, …) — not just
// scheduled ones. Only triggerType "schedule" agents belong on this page, so
// the list is filtered here (matching scheduledSessionSummaries).
func (s *Server) uiSchedules(c echo.Context) error {
	ctx := c.Request().Context()
	all, err := s.memory.ListScheduledAgents(ctx)
	if err != nil {
		// Sanitize the raw backend error before it reaches the pageError
		// surface; the guard keeps err nil on success so the empty-state
		// gating (loadErr == nil) is preserved.
		err = userFacingError(err)
	}
	var schedules []ScheduledAgent
	for _, a := range all {
		if a.TriggerType == "schedule" {
			schedules = append(schedules, a)
		}
	}
	defs, defsErr := s.memory.ListAgentDefinitions(ctx)
	captureError(defsErr)
	flashErr := flashError(c)
	flashMsg := flashFromQuery(c, []flashParam{
		{key: "created", msg: "Schedule created."},
		{key: "updated", msg: "Schedule updated."},
		{key: "deleted", msg: "Schedule deleted."},
		{key: "triggered", msg: "Run triggered."},
	})
	ent, entErr := s.memory.GetSandboxEntitlement(ctx)
	captureError(entErr)
	return s.page(c, pageTitle("Schedules"), SchedulesPage(schedules, defs, err, flashMsg, flashErr, ent))
}

// scheduleDetailData is the payload for ScheduleDetailPage: the scheduled
// agent being edited, its recent runs, the agent-definition catalog for the
// selector, and PRG feedback. A failed agent fetch renders the whole-page
// error state.
type scheduleDetailData struct {
	Agent *ScheduledAgent
	Runs  []ScheduledAgentRun
	Defs  []AgentDefinitionSummary
	// WorkSources is the pending-work picker, resolved from the server's
	// trigger registry; empty falls back to the v1 list in the template.
	WorkSources []scheduleWorkSourceOption
	// Entitlement is the organization's resolved plan status, used to disable
	// Run now (and explain the upgrade path) for a sandboxed schedule.
	Entitlement *SandboxEntitlement
	LoadErr     error
	FlashMsg    string
	FlashErr    error
}

// uiSchedule renders the per-schedule detail/edit page: breadcrumbs, run-now,
// the edit form (name, prompt, cron, enabled, agent definition), recent runs,
// and delete. ?updated=1 / ?err=1 surface PRG feedback from the update flow.
func (s *Server) uiSchedule(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.Param("id")

	data := scheduleDetailData{}
	if c.QueryParam("updated") != "" {
		data.FlashMsg = "Schedule updated."
	}
	data.FlashErr = flashError(c)

	agent, err := s.memory.GetScheduledAgent(ctx, id)
	if err != nil {
		data.LoadErr = userFacingError(err)
		return s.page(c, pageTitle("Schedule"), ScheduleDetailPage(data))
	}
	data.Agent = agent
	data.WorkSources = s.scheduleWorkSourcesForPage(ctx)
	defs, err := s.memory.ListAgentDefinitions(ctx)
	captureError(err)
	data.Defs = defs
	ent, entErr := s.memory.GetSandboxEntitlement(ctx)
	captureError(entErr)
	data.Entitlement = ent
	// Runs are best-effort: a failure leaves the section empty rather than
	// failing the whole page.
	runs, err := s.memory.ListScheduledAgentRuns(ctx, id)
	captureError(err)
	data.Runs = runs

	return s.page(c, pageTitle(agent.Name), ScheduleDetailPage(data))
}

// uiSchedulesNew renders the create form for a new schedule.
func (s *Server) uiSchedulesNew(c echo.Context) error {
	ctx := c.Request().Context()
	defs, err := s.memory.ListAgentDefinitions(ctx)
	captureError(err)
	return s.page(c, pageTitle("New schedule"), SchedulesNewPage(defs, nil, s.scheduleWorkSourcesForPage(ctx)))
}

// scheduleFromForm parses the schedule create/edit form. strategyType is
// always "definition" and agentDefinitionId is required — the schedule runs
// the selected agent definition (memory resolves model/system-prompt/tools
// through the FK).
//
// base is the config already stored on the agent (nil on create). The form's
// trigger-condition and concurrency fields are MERGED into it: memory's
// UpdateAgent replaces config wholesale when the field is present, so sending a
// freshly-built minimal object would drop every key the form does not model.
func scheduleFromForm(c echo.Context, base map[string]any, workSources []scheduleWorkSourceOption) (*ScheduledAgent, error) {
	name := strings.TrimSpace(c.FormValue("name"))
	cron := strings.TrimSpace(c.FormValue("cronSchedule"))
	defID := strings.TrimSpace(c.FormValue("agentDefinitionId"))
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	if cron == "" {
		return nil, fmt.Errorf("cron schedule is required")
	}
	if fields := strings.Fields(cron); len(fields) != 5 {
		return nil, fmt.Errorf("cron schedule must be 5 fields (minute hour day month weekday), e.g. \"0 9 * * *\"")
	}
	if defID == "" {
		return nil, fmt.Errorf("pick an agent definition — the schedule runs that agent")
	}
	trigger, err := scheduleTriggerFromForm(c, workSources)
	if err != nil {
		return nil, err
	}
	prompt := c.FormValue("prompt")
	a := &ScheduledAgent{
		StrategyType:      "definition",
		Name:              name,
		Prompt:            &prompt,
		CronSchedule:      cron,
		Enabled:           c.FormValue("enabled") == "on",
		TriggerType:       "schedule",
		AgentDefinitionID: &defID,
		Config:            trigger.applyTo(base),
	}
	if d := strings.TrimSpace(c.FormValue("description")); d != "" {
		a.Description = &d
	}
	return a, nil
}

// uiScheduleCreate handles the new-schedule form (PRG): it forwards the fields
// to memory and redirects back to the list, or re-renders the form with the
// submitted values and the error when validation or memory rejects the write.
func (s *Server) uiScheduleCreate(c echo.Context) error {
	ctx := c.Request().Context()
	workSources := s.scheduleWorkSourcesForPage(ctx)
	in, err := scheduleFromForm(c, nil, workSources)
	if err != nil {
		return s.renderScheduleCreate(c, scheduleDraftFromForm(c, workSources), err)
	}
	if _, err := s.memory.CreateScheduledAgent(ctx, in); err != nil {
		return s.renderScheduleCreate(c, scheduleDraftFromForm(c, workSources), scheduleWriteError(err))
	}
	return c.Redirect(http.StatusSeeOther, "/schedules?created=1")
}

// scheduleDraft carries the create form's submitted values so a rejected
// submission re-renders the same fields instead of blanking them (issue #239).
type scheduleDraft struct {
	Name              string
	Prompt            string
	CronSchedule      string
	AgentDefinitionID string
	Enabled           bool
	Trigger           scheduleTriggerForm
	Error             string
}

// scheduleDraftFromForm reads the raw create-form values without validation, so
// the re-rendered form keeps exactly what the user typed. The trigger section is
// parsed leniently: when it is itself what failed validation, the partial result
// (values assigned before the failing check) is what gets re-rendered.
func scheduleDraftFromForm(c echo.Context, workSources []scheduleWorkSourceOption) scheduleDraft {
	trigger, _ := scheduleTriggerFromForm(c, workSources)
	return scheduleDraft{
		Name:              strings.TrimSpace(c.FormValue("name")),
		Prompt:            c.FormValue("prompt"),
		CronSchedule:      strings.TrimSpace(c.FormValue("cronSchedule")),
		AgentDefinitionID: strings.TrimSpace(c.FormValue("agentDefinitionId")),
		Enabled:           c.FormValue("enabled") == "on",
		Trigger:           trigger,
	}
}

// renderScheduleCreate re-renders the new-schedule form with the submitted
// values and the error, so a rejected save never blanks the fields the user
// already filled in.
func (s *Server) renderScheduleCreate(c echo.Context, draft scheduleDraft, err error) error {
	ctx := c.Request().Context()
	draft.Error = err.Error()
	defs, derr := s.memory.ListAgentDefinitions(ctx)
	captureError(derr)
	return s.page(c, pageTitle("New schedule"), SchedulesNewPage(defs, &draft, s.scheduleWorkSourcesForPage(ctx)))
}

// uiScheduleUpdate handles the edit form on the detail page (PRG). All form
// fields are sent, so the update is a full replacement of the editable fields —
// except config, which is merged into the agent's stored config (see
// scheduleFromForm): the edit form cannot model a consolidation lane's
// source/merge_cap/queue_limit, and UpdateAgent would otherwise drop them.
func (s *Server) uiScheduleUpdate(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.Param("id")
	// Read the stored config first: it is the base the form's condition and
	// overlap edits merge into.
	existing, err := s.memory.GetScheduledAgent(ctx, id)
	if err != nil {
		return redirectWithError(c, "/schedules", scheduleWriteError(err))
	}
	in, err := scheduleFromForm(c, existing.Config, s.scheduleWorkSourcesForPage(ctx))
	if err != nil {
		return redirectWithError(c, "/schedules", err)
	}
	if _, err := s.memory.UpdateScheduledAgent(ctx, id, in); err != nil {
		return redirectWithError(c, "/schedules", scheduleWriteError(err))
	}
	return c.Redirect(http.StatusSeeOther, "/schedules?updated=1")
}

// scheduleWriteError turns a memory rejection of a schedule write into the copy
// a form shows. A client-class (4xx) rejection carries actionable validation
// text — "cron interval 5m is below minimum 15m", "unknown work source …" — and
// that text is what the operator needs; a 5xx or transport failure stays
// sanitized by userFacingError so no host or backend detail leaks into a page.
func scheduleWriteError(err error) error {
	if err == nil {
		return nil
	}
	if status := memoryStatus(err); status >= http.StatusBadRequest && status < http.StatusInternalServerError {
		if msg := memoryHTTPErrorMessage(err); msg != "" {
			return fmt.Errorf("%s", msg)
		}
	}
	return userFacingError(err)
}

// uiScheduleDelete handles the delete confirm form on the detail page (PRG).
func (s *Server) uiScheduleDelete(c echo.Context) error {
	id := c.Param("id")
	if err := s.memory.DeleteScheduledAgent(c.Request().Context(), id); err != nil {
		return redirectWithError(c, "/schedules", err)
	}
	return c.Redirect(http.StatusSeeOther, "/schedules?deleted=1")
}

// uiScheduleTrigger handles the manual-trigger button (PRG): it fires the
// agent immediately and redirects back to the list. A rejected trigger (e.g.
// memory refusing the run) surfaces its error via ?err=1.
func (s *Server) uiScheduleTrigger(c echo.Context) error {
	id := c.Param("id")
	if err := s.scheduleSandboxBlockError(c.Request().Context(), id); err != nil {
		return redirectWithError(c, "/schedules", err)
	}
	res, err := s.memory.TriggerScheduledAgent(c.Request().Context(), id)
	if err != nil {
		return redirectWithError(c, "/schedules", err)
	}
	if res != nil && !res.Success {
		msg := "trigger rejected"
		if res.Error != nil && *res.Error != "" {
			msg = *res.Error
		}
		return redirectWithError(c, "/schedules", fmt.Errorf("%s", msg))
	}
	return c.Redirect(http.StatusSeeOther, "/schedules?triggered=1")
}

// uiScheduleToggle flips a schedule's enabled state from the row switch (PRG).
// The switch is a checkbox: checked → enabled, unchecked → disabled.
func (s *Server) uiScheduleToggle(c echo.Context) error {
	id := c.Param("id")
	enabled := c.FormValue("enabled") == "on"
	// return_to is how the board's health row comes back to the board after
	// enabling an agent; the schedules page (the default) is unchanged.
	returnTo := safeLocalPath(c.FormValue("return_to"))
	if returnTo == "" {
		returnTo = "/schedules"
	}
	if _, err := s.memory.SetScheduledAgentEnabled(c.Request().Context(), id, enabled); err != nil {
		return redirectWithError(c, returnTo, err)
	}
	return c.Redirect(http.StatusSeeOther, returnTo)
}

// --- schedules display helpers (used by SchedulesPage) ---

// scheduleSandboxBlocked reports whether a schedule's linked agent definition
// enables a sandbox while the organization's plan does not grant sandboxes.
// Unknown entitlement (nil) does not block the control; the backend still
// enforces the entitlement on trigger.
func scheduleSandboxBlocked(defs []AgentDefinitionSummary, a ScheduledAgent, ent *SandboxEntitlement) bool {
	if ent == nil || ent.SandboxEnabled || a.AgentDefinitionID == nil {
		return false
	}
	for _, d := range defs {
		if d.ID == *a.AgentDefinitionID {
			return d.SandboxEnabled
		}
	}
	return false
}

// scheduleSandboxBlockError pre-checks the schedule's linked definition against
// the plan entitlement so the Run now control rejects legibly before asking
// memory to start the run (memory enforces the same rule server-side).
func (s *Server) scheduleSandboxBlockError(ctx context.Context, id string) error {
	schedule, err := s.memory.GetScheduledAgent(ctx, id)
	if err != nil || schedule == nil || schedule.AgentDefinitionID == nil {
		return nil
	}
	ent, err := s.memory.GetSandboxEntitlement(ctx)
	if err != nil || ent == nil || ent.SandboxEnabled {
		return nil
	}
	defs, err := s.memory.ListAgentDefinitions(ctx)
	if err != nil {
		return nil
	}
	if scheduleSandboxBlocked(defs, *schedule, ent) {
		return fmt.Errorf("%s", sandboxPlanRequirementMessage(ent))
	}
	return nil
}

// scheduleDefinitionName resolves the linked agent definition's name for
// display ("" when the id is unknown or unset).
func scheduleDefinitionName(defs []AgentDefinitionSummary, a ScheduledAgent) string {
	if a.AgentDefinitionID == nil {
		return ""
	}
	for _, d := range defs {
		if d.ID == *a.AgentDefinitionID {
			return d.Name
		}
	}
	return shortID(*a.AgentDefinitionID)
}

// scheduleDefinitionUI resolves the linked agent definition's declared
// appearance for a schedule's agent chip (zero agentUI when unset/unknown).
func scheduleDefinitionUI(defs []AgentDefinitionSummary, a ScheduledAgent) agentUI {
	if a.AgentDefinitionID == nil {
		return agentUI{}
	}
	return agentUIForList(defs, *a.AgentDefinitionID)
}

// scheduleLastRunLabel renders the "never run" state for agents without a
// last-run timestamp, else the relative time.
func scheduleLastRunLabel(a ScheduledAgent) string {
	if a.LastRunAt == nil || *a.LastRunAt == "" {
		return "Never run"
	}
	return relTime(*a.LastRunAt)
}

// scheduleStatusIntent maps a run status to a badge colour.
func scheduleStatusIntent(status *string) ui.BadgeIntent {
	if status == nil {
		return ui.BadgeNeutral
	}
	switch strings.ToLower(*status) {
	case "completed":
		return ui.BadgeSuccess
	case "failed", "error":
		return ui.BadgeError
	case "working", "submitted":
		return ui.BadgeInfo
	default:
		return ui.BadgeNeutral
	}
}

// scheduleStatusLabel renders the last-run status for display: "Never run"
// when absent, otherwise the raw status.
func scheduleStatusLabel(a ScheduledAgent) string {
	if a.LastRunStatus == nil || *a.LastRunStatus == "" {
		return "Never run"
	}
	return workRunStatusLabel(*a.LastRunStatus)
}

// schedulePromptValue returns the raw prompt text for form prefill ("" when
// unset) — distinct from schedulePrompt, whose placeholder is for display
// only and must never become the textarea's value.
func schedulePromptValue(a *ScheduledAgent) string {
	if a == nil || a.Prompt == nil {
		return ""
	}
	return *a.Prompt
}

// scheduleRunTitle labels a run row: "Run <short id>" plus its status.
func scheduleRunTitle(r ScheduledAgentRun) string {
	t := "Run " + shortID(r.ID)
	if r.Status != "" {
		t += " · " + workRunStatusLabel(r.Status)
	}
	return t
}

// scheduleRunSubtitle is the meta line for a run row: started/finished times
// plus a short summary preview, or — for a skipped tick — why it was skipped.
func scheduleRunSubtitle(r ScheduledAgentRun) string {
	s := "started " + relTime(r.StartedAt)
	if r.CompletedAt != nil && *r.CompletedAt != "" {
		s += " · finished " + relTime(*r.CompletedAt)
	}
	if reason := scheduleRunSkipReason(r); reason != "" {
		s += " · skipped: " + truncateRunes(reason, 70)
	} else if failure := runFailureText(r.Status, r.ErrorMessage, r.FailureClass, r.Summary); failure != "" {
		s += " · " + truncateRunes(failure, 60)
	} else if p := scheduleRunSummary(r); p != "" {
		s += " · " + p
	}
	return s
}

// scheduleRunSkipReason returns the trimmed skip reason of a skipped run, or ""
// for a run that is not skipped or carries no reason. Memory populates
// skipReason whenever a trigger condition (or a work lease) suppresses a tick,
// e.g. "pending_work_min(consolidation_pairs)=0 (min 1)".
func scheduleRunSkipReason(r ScheduledAgentRun) string {
	if strings.ToLower(strings.TrimSpace(r.Status)) != "skipped" {
		return ""
	}
	if r.SkipReason == nil {
		return ""
	}
	return strings.TrimSpace(*r.SkipReason)
}

// scheduleLastSkipReason returns why the schedule's most recent run was
// skipped, so the detail header can pair the "skipped" badge with its cause.
// The agent DTO carries only lastRunStatus, so the reason is read from the runs
// list (newest first); "" when the last run did not skip or the reason is gone
// from the history window.
func scheduleLastSkipReason(a *ScheduledAgent, runs []ScheduledAgentRun) string {
	if a == nil || a.LastRunStatus == nil || strings.ToLower(*a.LastRunStatus) != "skipped" {
		return ""
	}
	for _, r := range runs {
		if strings.ToLower(strings.TrimSpace(r.Status)) != "skipped" {
			continue
		}
		return scheduleRunSkipReason(r)
	}
	return ""
}

// scheduleRunSummary renders a short preview of a run's summary for the
// schedule detail "Latest runs" list ("" when the run has none).
func scheduleRunSummary(r ScheduledAgentRun) string {
	p := scheduledRunPreview(r, r.AgentName)
	if p == "" {
		return ""
	}
	return truncateRunes(p, 60)
}
