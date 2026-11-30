package main

import (
	"context"
	"net/url"
	"sort"

	"github.com/google/uuid"
)

// objectSession is one session related to an object, rendered on the object's
// Sessions subpage. Two producers feed the list:
//
//   - a chat conversation linked to the object by canonical id (the object's
//     standing chat, and any sub-chat it spawned), and
//   - a board/work agent run dispatched for the object (runs whose
//     subject_object_id is the object's canonical id).
//
// Both are what a reader means by "sessions about this object": someone (or an
// agent) worked on it, and the session can be reopened in the chat workspace.
// Href is that reopening link — the chat workspace's canonical ?s= spelling
// accepts a conversation or a run id (chat.js resolves the kind), so one link
// shape serves both without the page knowing which is which.
type objectSession struct {
	ID   string
	Kind string // "chat" or "run"
	// Title is the row's name: the conversation title, or "Agent run" for a run
	// (the object is the page's title already, so a run adds no subject of its
	// own).
	Title string
	// StartedBy names the actor that started the session at the granularity the
	// data supports: a user-started chat carries no owner on memory's list DTO
	// (canonical object chats are project-shared and unowned), so it reads
	// "a user"; a spawned sub-chat reads "an agent"; a run names its agent.
	// AgentDefinitionID is set when the session is bound to an agent definition,
	// which is what draws the agent's own glyph instead of the neutral person
	// mark.
	StartedBy         string
	AgentDefinitionID string
	ActorIcon         string
	ActorColor        string
	// Status is the derived run bucket (running / needs_input / failed / done),
	// the same state the chat session rail badges a row with.
	Status string
	// Failure is the runner's failure line, empty when it did not fail.
	Failure string
	// IsArchived marks a hidden object chat; the row stays visible here with an
	// Archived marker (the object page is exactly where it must remain findable).
	IsArchived bool
	// ActivityAt is the RFC3339 instant the row is ordered and labelled by.
	ActivityAt string
	Href       string
}

// objectSessions loads the sessions related to obj. A conversation-list failure
// is returned to the page (the chat is the primary row; an error must not look
// like "no sessions"); the agent-appearance, pending-work and run reads are
// best-effort decoration and degrade to zero data.
func (s *Server) objectSessions(ctx context.Context, obj *GraphObject) ([]objectSession, error) {
	if obj == nil {
		return nil, nil
	}
	// memory's canonical ids and run subject ids are UUIDs. An object without a
	// UUID canonical id (a legacy row, or its bare physical id) cannot have a
	// linked conversation or object-scoped run, so there is nothing to ask for —
	// and asking would surface memory's 400 as a page error.
	canonical := objectPreviewCanonicalID(*obj)
	if _, err := uuid.Parse(canonical); err != nil {
		return nil, nil
	}

	convs, err := s.memory.ListObjectConversations(ctx, canonical, true)
	if err != nil {
		return nil, err
	}

	// Agent appearance (icon + colour) decorates the actor mark. Skip the fetch
	// when nothing in the list could use it.
	var agentList []AgentDefinitionSummary
	if len(convs.Conversations) > 0 {
		agents, aerr := s.memory.ListAgentDefinitions(ctx)
		if aerr != nil {
			captureError(aerr)
		} else {
			agentList = agents
		}
	}
	appearances := make(map[string]agentAppearance, len(agentList))
	for _, a := range agentList {
		appearances[a.ID] = agentAppearance{Name: a.Name, Icon: agentIcon(a.UIConfig), Color: agentColor(a.UIConfig)}
	}

	// Project-wide pending-work snapshots, fetched once for every row — the same
	// inputs chatRailData gives conversationState.
	approvals, aerr := s.memory.ListToolApprovals(ctx)
	if aerr != nil {
		captureError(aerr)
		approvals = nil
	}
	questions, qerr := s.memory.ListAgentQuestions(ctx)
	if qerr != nil {
		captureError(qerr)
		questions = nil
	}

	states := make([]*conversationRunState, len(convs.Conversations))
	stateErrs := make([]error, len(convs.Conversations))
	runConcurrently(len(convs.Conversations), func(i int) {
		states[i], stateErrs[i] = s.conversationState(ctx, convs.Conversations[i].ID, approvals, questions)
	})

	out := make([]objectSession, 0, len(convs.Conversations))
	for i, c := range convs.Conversations {
		startedBy := "a user"
		if c.ParentConversationID != "" || c.SpawnSource != "" {
			startedBy = "an agent"
		}
		var ap agentAppearance
		if c.AgentDefinitionID != "" {
			ap = appearances[c.AgentDefinitionID]
		}
		sess := objectSession{
			ID:                c.ID,
			Kind:              "chat",
			Title:             c.Title,
			StartedBy:         startedBy,
			AgentDefinitionID: c.AgentDefinitionID,
			ActorIcon:         ap.Icon,
			ActorColor:        ap.Color,
			Status:            runBucketDone,
			IsArchived:        c.IsArchived,
			ActivityAt:        c.UpdatedAt,
			Href:              "/chat?s=" + url.QueryEscape(c.ID),
		}
		if sess.Title == "" {
			sess.Title = "Object chat"
		}
		if st := states[i]; st != nil && stateErrs[i] == nil {
			sess.Status = st.bucket
			sess.Failure = st.failure
		}
		out = append(out, sess)
	}

	// Object-scoped agent runs. A failed read drops the run rows rather than the
	// chats: the page must still list what it can.
	runs, rerr := s.memory.ListBoardRuns(ctx, 100)
	if rerr != nil {
		captureError(rerr)
		runs = nil
	}
	for _, r := range runs {
		if r.SubjectObjectID == nil || *r.SubjectObjectID != canonical {
			continue
		}
		startedBy := r.AgentName
		var ap agentAppearance
		if r.AgentDefinitionID != "" {
			ap = appearances[r.AgentDefinitionID]
			if ap.Name != "" {
				startedBy = ap.Name
			}
		}
		if startedBy == "" {
			startedBy = "an agent"
		}
		activityAt := r.StartedAt
		if r.CompletedAt != nil && *r.CompletedAt != "" {
			activityAt = *r.CompletedAt
		}
		out = append(out, objectSession{
			ID:                r.ID,
			Kind:              "run",
			Title:             "Agent run",
			StartedBy:         startedBy,
			AgentDefinitionID: r.AgentDefinitionID,
			ActorIcon:         ap.Icon,
			ActorColor:        ap.Color,
			Status:            deriveRunBucket(r.Status, nil, nil),
			Failure:           runFailureText(r.Status, r.ErrorMessage, r.FailureClass, r.Summary),
			ActivityAt:        activityAt,
			Href:              "/chat?s=" + url.QueryEscape(r.ID),
		})
	}

	// Most recent activity first. Timestamps are RFC3339 (memory's ordering
	// contract elsewhere, e.g. the Sessions page), so string order is
	// chronological.
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].ActivityAt > out[j].ActivityAt
	})
	return out, nil
}
