package skills

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/notifications/taxonomy"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// Skill lifecycle event keys. They alias the constants registered in the
// notifications taxonomy, which is the authority for scope, delivery and
// category: an unregistered key is rejected by the notifications service. The
// aliases exist so this package's own call sites read as skill events; they must
// never be re-declared as string literals, or a taxonomy rename would leave the
// producer emitting an unknown key that the fan-out only logs at warn.
const (
	// SkillEventCreated announces a new project skill.
	SkillEventCreated = taxonomy.EventSkillCreated
	// SkillEventUpdated announces a change to an existing project skill.
	SkillEventUpdated = taxonomy.EventSkillUpdated
)

// SkillEventNotifier delivers one skill lifecycle announcement to a project's
// members. It is declared here, rather than importing the notifications domain,
// so this package stays usable without it: the CLI, the dev MCP and unit tests
// all build a Repository with no notifier.
//
// *notifications.Service is adapted to it in cmd/server, which is the only place
// the two domains meet. This domain owns the wording because it knows what
// changed; the adapter owns delivery.
type SkillEventNotifier interface {
	NotifySkillEvent(ctx context.Context, projectID string, notice SkillEventNotice) error
}

// SkillEventNotice is the payload of a lifecycle announcement. It is plain data
// on purpose: the skills domain must not depend on the notifications domain's
// input type.
type SkillEventNotice struct {
	// EventKey is SkillEventCreated or SkillEventUpdated.
	EventKey  string
	Title     string
	Message   string
	SkillID   string
	SkillName string
	// Author is the display name of the agent that produced an agent-sourced
	// skill, or of the member whose action produced it. Empty when unknown; the
	// message then omits the attribution rather than inventing one.
	Author string
	// AuthorKind is "agent" or "member". It exists so the message names an
	// agent as an agent and a person as a person.
	AuthorKind string
	// ActorUserID is the member whose action produced the event. Delivery skips
	// them: a member is never notified about something they just did.
	ActorUserID string
}

// newSkillNotice builds the announcement for one write. authorKind/author are
// resolved by the caller (the agent name from provenance, or the acting member
// from the request context) because only the caller can see both.
func newSkillNotice(eventKey string, s *Skill, authorKind, author string) SkillEventNotice {
	n := SkillEventNotice{
		EventKey:   eventKey,
		SkillID:    s.ID.String(),
		SkillName:  s.Name,
		Author:     author,
		AuthorKind: authorKind,
	}
	switch eventKey {
	case SkillEventCreated:
		n.Title = "Skill created"
		n.Message = s.Name
		if author != "" {
			n.Message = fmt.Sprintf("%s — created by %s", s.Name, attributed(authorKind, author))
		}
	case SkillEventUpdated:
		n.Title = "Skill updated"
		n.Message = s.Name
		if author != "" {
			n.Message = fmt.Sprintf("%s — updated by %s", s.Name, attributed(authorKind, author))
		}
	default:
		n.Title = "Skill changed"
		n.Message = s.Name
	}
	return n
}

// attributed names an agent as an agent, and anything else by name only.
func attributed(kind, author string) string {
	if kind == "agent" {
		return "agent " + author
	}
	return author
}

// announce delivers the lifecycle event for one write. A global skill has no
// project members to fan out to, and a missing notifier means this process has
// no notifications domain (CLI, dev MCP), so both are silent by design. A
// delivery failure is logged and never returned: the skill write has already
// committed, and a lost announcement is not a failed write.
func (r *Repository) announce(ctx context.Context, eventKey string, s *Skill) {
	if r.notifier == nil || s == nil || s.ProjectID == nil || *s.ProjectID == "" {
		return
	}
	kind, author, actorID := r.authorship(ctx, s)
	notice := newSkillNotice(eventKey, s, kind, author)
	notice.ActorUserID = actorID
	if err := r.notifier.NotifySkillEvent(ctx, *s.ProjectID, notice); err != nil {
		r.log.Warn("skill lifecycle notification failed",
			logger.Error(err),
			slog.String("event", eventKey),
			slog.String("skill_id", s.ID.String()))
	}
}

// authorship resolves who produced a write. Agent-sourced skills carry their
// author in provenance; anything else was written by the member in the request
// context, whose display name is looked up (an unknown user is not an error —
// the announcement is still worth delivering without a name).
//
// The actor id is returned only for a member-authored write: the fan-out skips
// the actor, and "my agent learned a skill" is news the triggering member wants.
func (r *Repository) authorship(ctx context.Context, s *Skill) (kind, author, actorID string) {
	if s.IsAgentCreated() {
		if s.Metadata != nil {
			return "agent", s.Metadata.Author, ""
		}
		return "agent", "", ""
	}
	if u := auth.UserFromContext(ctx); u != nil && u.ID != "" {
		return "member", r.userDisplayName(ctx, u.ID), u.ID
	}
	return "", "", ""
}

// userDisplayName returns a user's display name, or "" when the profile has
// none. Mirrors the documents repository helper of the same name.
func (r *Repository) userDisplayName(ctx context.Context, userID string) string {
	id, err := uuid.Parse(userID)
	if err != nil {
		return ""
	}
	var name string
	err = r.db.NewRaw(
		`SELECT COALESCE(display_name, '') FROM core.user_profiles WHERE id = ?`, id,
	).Scan(ctx, &name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ""
		}
		r.log.Warn("skill notification: display name lookup failed", logger.Error(err))
		return ""
	}
	return name
}
