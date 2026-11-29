package agents

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/notifications/taxonomy"
)

// workBudgetParkNotifyTimeout bounds the notification fan-out so a slow
// notifications write cannot hold the dispatch callback open indefinitely.
const workBudgetParkNotifyTimeout = 30 * time.Second

// projectMemberNotifier is the slice of *notifications.Service the budget-park
// alert needs. It is an interface so the listener can be unit-tested without a
// database.
type projectMemberNotifier interface {
	CreateForProjectMembers(ctx context.Context, projectID string, in notifications.CreateInput, opts ...notifications.FanoutOptions) error
}

// WorkBudgetParkNotifier turns a dispatch refused by the project spending gate
// into a project-wide in-app alert. Without it the only record that a capped
// project dropped work was the durable park and a WARN in the server log, which
// nobody watching a pull request sees (#1032).
//
// The alert is coalesced by (project, UTC day) so a cap that parks many lanes
// still leaves one item per member rather than one per work item, while a cap
// that persists past the day re-alerts instead of going quiet.
type WorkBudgetParkNotifier struct {
	notifier projectMemberNotifier
	log      *slog.Logger
	now      func() time.Time
}

// NewWorkBudgetParkNotifier creates the listener. A nil notifier makes the
// listener a no-op, so wiring it in an app without the notifications module is
// safe.
func NewWorkBudgetParkNotifier(notifier projectMemberNotifier, log *slog.Logger) *WorkBudgetParkNotifier {
	return &WorkBudgetParkNotifier{notifier: notifier, log: log, now: time.Now}
}

// OnWorkBudgetParked fans the refusal out to the project's members in the
// background. It runs on the dispatch path, so it must never block the park or
// turn a notification failure into a dispatch failure; every error is logged
// and the durable work block remains the primary record.
func (n *WorkBudgetParkNotifier) OnWorkBudgetParked(ctx context.Context, ev WorkBudgetParkedEvent) {
	if n == nil || n.notifier == nil {
		return
	}
	in, ok := workBudgetParkNotification(ev, n.now())
	if !ok {
		return
	}
	projectID := ev.ProjectID
	go func() {
		notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workBudgetParkNotifyTimeout)
		defer cancel()
		if err := n.notifier.CreateForProjectMembers(notifyCtx, projectID, in); err != nil {
			n.logWarn("failed to alert project members about a budget-parked work dispatch",
				slog.String("project_id", projectID),
				slog.String("error", err.Error()),
			)
		}
	}()
}

// workBudgetParkNotification builds the alert payload. It returns ok=false for
// an event without a project, because CreateForProjectMembers cannot fan out to
// a project that is not named.
func workBudgetParkNotification(ev WorkBudgetParkedEvent, now time.Time) (notifications.CreateInput, bool) {
	projectID := strings.TrimSpace(ev.ProjectID)
	if projectID == "" {
		return notifications.CreateInput{}, false
	}

	agent := strings.TrimSpace(ev.AgentName)
	if agent == "" {
		agent = "The assigned agent"
	} else {
		agent = fmt.Sprintf("Agent %q", agent)
	}
	message := fmt.Sprintf(
		"%s could not be scheduled for %s because the project has exceeded its spending budget. "+
			"Raise budget_usd in the project's budget settings or reset the budget window; "+
			"parked items resume automatically once the cap allows.",
		agent, workBudgetParkSubject(ev),
	)

	// One alert per project per UTC day. Many lanes parked by the same cap
	// collapse into a single item, and a cap that is still in force tomorrow
	// re-alerts rather than going silent.
	groupKey := fmt.Sprintf("work-budget-park-%s-%s", projectID, now.UTC().Format("2006-01-02"))
	category := "budget"
	sourceType := "project"
	sourceID := projectID

	return notifications.CreateInput{
		EventKey:   taxonomy.EventWorkBudgetParked,
		Title:      "Agent work parked: project over budget",
		Message:    message,
		Severity:   "critical",
		Importance: "urgent",
		Category:   &category,
		SourceType: &sourceType,
		SourceID:   &sourceID,
		GroupKey:   &groupKey,
	}, true
}

// workBudgetParkSubject names the parked item in the alert: its title when the
// head carries one (review lanes do), otherwise its object type.
func workBudgetParkSubject(ev WorkBudgetParkedEvent) string {
	name := ""
	if ev.Head != nil {
		if title, ok := ev.Head.Properties["title"].(string); ok {
			name = strings.TrimSpace(title)
		}
	}
	objectType := strings.TrimSpace(ev.ObjectType)
	switch {
	case name != "" && objectType != "":
		return fmt.Sprintf("%q (%s)", name, objectType)
	case name != "":
		return fmt.Sprintf("%q", name)
	case objectType != "":
		return objectType + " work"
	default:
		return "a work item"
	}
}

// logWarn is a nil-safe logger shim for the listener.
func (n *WorkBudgetParkNotifier) logWarn(msg string, args ...any) {
	if n != nil && n.log != nil {
		n.log.Warn(msg, args...)
	}
}
