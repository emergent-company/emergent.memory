package agents

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/emergent-company/emergent.memory/internal/echoresp"
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/domain/events"
	"github.com/emergent-company/emergent.memory/pkg/a2ui"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/sse"
)

// A2A message-flow handlers (POST /message:send, GET /tasks/{id}, GET /tasks,
// POST /tasks/{id}:cancel, POST /tasks/{id}:subscribe).
//
// These are a stateless facade over the existing run engine: a Task maps to an
// AgentRun, a Task.contextId maps to kb.sessions, and HITL resume reuses the
// existing question-claim pattern (repo.AnswerQuestion) + executor.Resume.

// ---------------------------------------------------------------------------
// Local error helpers (validation / invalid-state envelope). The A2A error
// envelope already covers protocol errors; these fill the "client supplied
// something invalid" gap without touching the committed a2a_errors.go.
// ---------------------------------------------------------------------------

const (
	a2aReasonInvalidArgument A2AErrorReason = "INVALID_ARGUMENT"
	a2aReasonInvalidState    A2AErrorReason = "INVALID_STATE"
	a2aReasonSkillNotFound   A2AErrorReason = "SKILL_NOT_FOUND"
	// a2aReasonResumeInProgress is a distinct reason from INVALID_STATE so a
	// client can tell "another follow-up is already resuming this task" from
	// "this task cannot be resumed at all" (the latter is what a legacy client
	// safety net recovers from by starting a new task).
	a2aReasonResumeInProgress A2AErrorReason = "RESUME_IN_PROGRESS"
)

// a2aSkillIDMetadataKey is the canonical message.metadata key under which a
// first-party client encodes the target AgentSkill id. Mirrors the SDK's
// pkg/sdk/a2a.SkillIDMetadataKey (kept local here: the SDK is a separate module
// and the agents package must not import it).
const a2aSkillIDMetadataKey = "skillId"

// a2aProfileMetadataKey is the message.metadata key under which a first-party
// client selects the run's agent profile (plan, build, …). Mirrors the SDK's
// pkg/sdk/a2a.ProfileMetadataKey. Empty means the default build profile.
const a2aProfileMetadataKey = "profile"

// errA2ASkillNotFound is returned by resolveA2AAgent when a message.metadata
// skill id matches no agent definition in the project. Distinct from a generic
// internal error so startA2ATask can map it to a 400 SKILL_NOT_FOUND envelope.
var errA2ASkillNotFound = errors.New("skill not found")

// a2aValidationError builds a 400 INVALID_ARGUMENT envelope for malformed
// requests (empty message, unknown context, context/task mismatch).
func a2aValidationError(message string) *A2AError {
	return &A2AError{Code: A2AErrorCode(http.StatusBadRequest), Reason: a2aReasonInvalidArgument, Message: message}
}

// a2aInvalidStateError builds a 400 INVALID_STATE envelope for resume-guard
// rejections (task not awaiting input, lost a concurrent question claim).
func a2aInvalidStateError(message string) *A2AError {
	return &A2AError{Code: A2AErrorCode(http.StatusBadRequest), Reason: a2aReasonInvalidState, Message: message}
}

// a2aSkillNotFoundError builds a 400 SKILL_NOT_FOUND envelope for an unknown
// message.metadata skill id.
func a2aSkillNotFoundError(skillID string) *A2AError {
	return &A2AError{Code: A2AErrorCode(http.StatusBadRequest), Reason: a2aReasonSkillNotFound, Message: "unknown skill: " + skillID}
}

// ---------------------------------------------------------------------------
// Pure helpers
// ---------------------------------------------------------------------------

// a2aUserMessageFromParts concatenates the text members of a message's parts.
// A2A Part is a member-presence union; only the `text` member contributes.
func a2aUserMessageFromParts(parts []Part) string {
	var text string
	for _, p := range parts {
		if p.Text != nil && *p.Text != "" {
			text += *p.Text
		}
	}
	return text
}

// a2aSkillIDFromMetadata extracts the target skill id from message metadata.
// The canonical key is "skillId"; "skill_id" is tolerated. Empty/nil returns "".
func a2aSkillIDFromMetadata(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	if v, ok := metadata[a2aSkillIDMetadataKey].(string); ok && v != "" {
		return v
	}
	if v, ok := metadata["skill_id"].(string); ok && v != "" {
		return v
	}
	return ""
}

// a2aProfileFromMetadata extracts the requested agent profile from message
// metadata. Empty/nil returns "" — the default build profile.
func a2aProfileFromMetadata(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	if v, ok := metadata[a2aProfileMetadataKey].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// a2uiActionMetadataKey is the message.metadata key carrying a client→server
// surface action ({"surfaceId": "...", "action": {...}}).
const a2uiActionMetadataKey = "a2uiAction"

// A2UIAction is a client→server surface action: which UI surface the user acted
// on, and the payload that surface's component carries.
//
// The A2A metadata path and the chat stream both carry it, and both frame it
// with A2UIActionMessage below, so the agent sees one wording whichever
// transport delivered the click.
type A2UIAction struct {
	SurfaceID string `json:"surfaceId"`
	Action    any    `json:"action"`
}

// a2uiActionFromMetadata extracts a surface action from message metadata. It
// reports ok=false when the metadata carries no valid surface action.
func a2uiActionFromMetadata(metadata map[string]any) (A2UIAction, bool) {
	if metadata == nil {
		return A2UIAction{}, false
	}
	raw, ok := metadata[a2uiActionMetadataKey]
	if !ok || raw == nil {
		return A2UIAction{}, false
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return A2UIAction{}, false
	}
	surfaceID, _ := obj["surfaceId"].(string)
	if surfaceID == "" {
		return A2UIAction{}, false
	}
	return A2UIAction{SurfaceID: surfaceID, Action: obj["action"]}, true
}

// A2UIActionMessage formats a surface action as the user message the agent
// receives, so it can respond with updated surfaces for the same surfaceId.
//
// The id shown to the model is the bare surface id it wrote, not the wire id the
// renderer rendered: the wire id is scoped to the run and step that emitted it
// (see a2ui.NamespaceID), and handing that back to the model would (a) put a raw
// run UUID in the persisted user turn and (b) invite an echo that the next turn
// would scope again, nesting the id one layer per card click (#592).
func A2UIActionMessage(action A2UIAction, userText string) string {
	// An action with no payload (the A2A metadata path tolerates one) must not
	// reach the agent as `null`, which reads as a bug rather than a click.
	payload := action.Action
	if payload == nil {
		payload = map[string]any{}
	}
	actionJSON, err := json.Marshal(payload)
	if err != nil {
		actionJSON = []byte("{}")
	}
	msg := fmt.Sprintf("The user took an action on UI surface %q:\n%s", a2ui.BareSurfaceID(action.SurfaceID), actionJSON)
	if userText != "" {
		msg += "\n\n" + userText
	}
	return msg
}

// a2uiSurfaceActionContext resolves the context id for a surface-action
// follow-up: message.contextId when present, else the session of the referenced
// task. It returns an *A2AError when neither yields a context.
func (h *A2AHandler) a2uiSurfaceActionContext(ctx context.Context, req SendMessageRequest) (string, *A2AError) {
	if req.Message.ContextID != "" {
		return req.Message.ContextID, nil
	}
	if req.Message.TaskID == "" {
		return "", a2aValidationError("surface action requires a contextId or taskId")
	}
	orig, err := h.repo.FindRunByID(ctx, req.Message.TaskID)
	if err != nil {
		h.log.Error("surface action: failed to load task", "task_id", req.Message.TaskID, "error", err.Error())
		return "", NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to load task")
	}
	if orig == nil {
		return "", a2aValidationError("surface action references an unknown task")
	}
	if cid := derefString(orig.SessionID); cid != "" {
		return cid, nil
	}
	return "", a2aValidationError("surface action references a task with no context")
}

// isTerminalRunStatus reports whether an internal run status is terminal.
func isTerminalRunStatus(s AgentRunStatus) bool {
	switch s {
	case RunStatusSuccess, RunStatusSkipped, RunStatusError, RunStatusCancelled:
		return true
	default:
		return false
	}
}

// isTerminalTaskState reports whether an A2A TaskState is terminal (the stream
// should close once it is delivered). INPUT_REQUIRED is deliberately not
// terminal: a HITL pause keeps the subscribe stream open for the answer.
func isTerminalTaskState(s TaskState) bool {
	switch s {
	case TaskStateCompleted, TaskStateFailed, TaskStateCanceled:
		return true
	default:
		return false
	}
}

// isValidA2ARole reports whether an incoming A2A message role is one of the
// valid wire values (ROLE_USER / ROLE_AGENT). Empty / ROLE_UNSPECIFIED / any
// arbitrary string is rejected.
func isValidA2ARole(r Role) bool {
	return r == RoleUser || r == RoleAgent
}

// a2aReturnImmediately reports whether a SendMessageConfiguration requests
// non-blocking execution.
func a2aReturnImmediately(cfg *SendMessageConfiguration) bool {
	return cfg != nil && cfg.ReturnImmediately
}

// hitlMetadata builds task metadata distinguishing the pause source for a
// paused run so A2A callers can tell an ask_user question from a tool-approval
// gate or the executor's step-limit pause (issue #867). The source is read off
// the persisted suspend marker; a pause whose marker is missing or unrecognised
// reports "unknown", never "step_limit", so a client is not told to auto-continue
// a pause of undetermined origin. Returns nil for non-paused runs.
func hitlMetadata(run *AgentRun) map[string]any {
	if run == nil || run.Status != RunStatusPaused {
		return nil
	}
	source := "unknown"
	if sc := SuspendSignalFromMap(run.SuspendContext); sc != nil {
		switch sc.Reason {
		case SuspendReasonAwaitingHuman:
			source = "ask_user"
		case SuspendReasonAwaitingToolConfirm:
			source = "tool_approval"
		default:
			source = string(sc.Reason)
		}
	}
	return map[string]any{
		"pauseSource":   source,
		"inputRequired": true,
	}
}

// a2aResumeQuestion picks the pending question a follow-up message answers, or
// nil when the paused run is a continuation with nothing to answer.
//
// A pause does not always write a question row: the executor pauses a run that
// reached its step limit without one (issue #867), and an ask_user pause whose
// question was consumed by a resume that then failed is left with its suspend
// signal but no pending row. Both are advanced by the follow-up message itself,
// so they continue. The pause must be POSITIVELY identified as one of those by
// its persisted marker (a2aPauseIsContinuation); a pause with no marker, or one
// whose marker did not persist, is rejected, so a fail-closed gate is never
// turned into a continuation by missing evidence. A pause that is structurally
// waiting on something else (tool approval, a spawned child, a client-side tool)
// is rejected too.
func a2aResumeQuestion(run *AgentRun, questions []*AgentQuestion) (*AgentQuestion, *A2AError) {
	if len(questions) > 0 && questions[0] != nil {
		return questions[0], nil
	}
	if a2aPauseIsContinuation(run) {
		return nil, nil
	}
	return nil, a2aInvalidStateError("no pending question for task")
}

// a2aPauseIsContinuation reports whether a paused run with no pending question
// may be advanced by a plain follow-up message. Only pauses whose persisted
// suspend marker says so qualify: the executor's step-limit pause, and an
// ask_user pause whose question was already consumed. Everything else — no
// marker at all (a legacy row or a partially persisted pause), a tool-approval
// gate, a spawned child, a client-side tool — stays fail-closed.
func a2aPauseIsContinuation(run *AgentRun) bool {
	if run == nil {
		return false
	}
	sc := SuspendSignalFromMap(run.SuspendContext)
	if sc == nil {
		return false
	}
	switch sc.Reason {
	case SuspendReasonStepLimit, SuspendReasonAwaitingHuman:
		return true
	default:
		return false
	}
}

// a2aResumeUserMessage builds the prompt handed to a resumed run: the answer to
// a pending question, or the continuation prompt for a pause that asked nothing
// (notably the step-limit pause).
func a2aResumeUserMessage(question *AgentQuestion, userMessage string) string {
	if question != nil {
		return fmt.Sprintf(
			"Previously you asked: \"%s\"\nThe user responded: \"%s\"\nContinue from where you left off.",
			question.Question, userMessage,
		)
	}
	return fmt.Sprintf(
		"Your previous turn was paused before it finished (for example, at its step limit).\nContinue from where you left off. The user says: \"%s\"",
		userMessage,
	)
}

// prepareA2AResume validates a paused run for a follow-up message, applies the
// execution kill switch, atomically claims what the message is advancing, and
// returns the message to hand the resumed run plus whether the pause itself was
// claimed here.
//
// A pending question is claimed through AnswerQuestion. A pause with nothing to
// answer — the step-limit continuation of issue #867 — has no question row, so
// the pause is consumed here through ClaimPausedRunForResume (issue #887): of
// two concurrent follow-ups exactly one proceeds, and the loser is rejected
// before anything executes. The returned pauseClaimed flag is passed on as
// ExecuteRequest.PauseClaimed so the executor does not claim the consumed pause a
// second time.
func (h *A2AHandler) prepareA2AResume(ctx context.Context, latest *AgentRun, userMessage, userID string) (string, bool, *A2AError) {
	questions, err := h.repo.FindPendingQuestionsByRunID(ctx, latest.ID)
	if err != nil {
		h.log.Error("failed to load pending questions", "run_id", latest.ID, "error", err)
		return "", false, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to load pending questions")
	}

	question, a2aErr := a2aResumeQuestion(latest, questions)
	if a2aErr != nil {
		return "", false, a2aErr
	}

	// Kill switch: check BEFORE claiming anything, otherwise a disabled resume
	// consumes the question (or the pause) and strands the task (same guarantee
	// as the JSON /message path).
	if h.executor != nil {
		if err := h.executor.EnsureExecutionEnabled(); err != nil {
			return "", false, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, err.Error())
		}
	}

	// A resume cannot exceed the global cumulative step cap (executor.Resume
	// refuses the same threshold). Check it BEFORE claiming: claiming first and
	// then discovering the run cannot continue would consume the pause and leave
	// the task with nothing to answer — the stall this fix exists to remove
	// (same guard as chat's resume path).
	if latest.StepCount >= MaxTotalStepsPerRun {
		return "", false, a2aInvalidStateError(fmt.Sprintf(
			"run reached its total step limit (%d) and cannot be resumed; start a new task", MaxTotalStepsPerRun))
	}

	if question == nil {
		// Claimed here — before execution, and on the streaming surface before
		// the SSE stream starts — so a concurrent follower gets a clean error
		// instead of executing the same turn twice.
		claimed, err := h.repo.ClaimPausedRunForResume(ctx, latest.ID)
		if err != nil {
			h.log.Error("failed to claim paused run", "run_id", latest.ID, "error", err)
			return "", false, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to resume task")
		}
		if !claimed {
			// The claim only says the pause left input-required; classify why
			// before telling the client anything about a turn running elsewhere
			// (issue #912).
			return "", false, a2aResumeClaimLostError(h.repo.ResumeClaimLostError(ctx, latest.ID))
		}
		return a2aResumeUserMessage(nil, userMessage), true, nil
	}

	// Atomically claim the pending question (mirror ACP AnswerQuestion path); a
	// concurrent responder wins and this call loses.
	claimed, err := h.repo.AnswerQuestion(ctx, question.ID, userMessage, userID)
	if err != nil {
		h.log.Error("failed to answer question", "run_id", latest.ID, "question_id", question.ID, "error", err)
		return "", false, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to answer question")
	}
	if !claimed {
		return "", false, a2aInvalidStateError("question is no longer pending")
	}
	return a2aResumeUserMessage(question, userMessage), false, nil
}

// a2aResumeClaimLostError maps a lost resume claim onto the A2A envelope. A
// pause another caller claimed reads as "someone else is resuming this task"
// (RESUME_IN_PROGRESS); a pause that left input-required for another reason —
// cancelled, failed — is INVALID_STATE carrying the run's real status instead,
// so the client is never told a dead turn is running (issue #912). Anything else
// (e.g. the run row could not be read) keeps the generic failure.
func a2aResumeClaimLostError(err error) *A2AError {
	switch {
	case errors.Is(err, ErrRunAlreadyResumed):
		return a2aResumeInProgressError()
	case errors.Is(err, ErrRunPauseNotResumable):
		return a2aInvalidStateError(err.Error())
	default:
		return NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to resume task")
	}
}

// a2aResumeInProgressError reports that another follow-up consumed the pause
// before this one reached the executor, so this follower must not execute the
// turn again. It carries its own reason so a client can tell "someone else is
// resuming this task" from "this task cannot be resumed at all" (INVALID_STATE).
func a2aResumeInProgressError() *A2AError {
	return &A2AError{
		Code:    A2AErrorCode(http.StatusBadRequest),
		Reason:  a2aReasonResumeInProgress,
		Message: "task is already being resumed",
	}
}

// internalStatusesForTaskState maps an A2A TaskState filter to the set of
// internal statuses it represents. Returns nil when the state is unknown.
func internalStatusesForTaskState(state TaskState) []AgentRunStatus {
	switch state {
	case TaskStateSubmitted:
		return []AgentRunStatus{RunStatusQueued}
	case TaskStateWorking:
		return []AgentRunStatus{RunStatusRunning, RunStatusCancelling}
	case TaskStateCompleted:
		return []AgentRunStatus{RunStatusSuccess, RunStatusSkipped}
	case TaskStateFailed:
		return []AgentRunStatus{RunStatusError}
	case TaskStateInputRequired:
		return []AgentRunStatus{RunStatusPaused}
	case TaskStateCanceled:
		return []AgentRunStatus{RunStatusCancelled}
	default:
		return nil
	}
}

// a2aPageSize normalises a caller-supplied page size to the [1,100] range with
// a default of 50.
func a2aPageSize(n int) int {
	if n <= 0 {
		return 50
	}
	if n > 100 {
		return 100
	}
	return n
}

// a2aEncodePageToken encodes an offset into an opaque page token.
func a2aEncodePageToken(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

// a2aDecodePageToken decodes a page token back into an offset. Invalid or empty
// tokens resolve to offset 0.
func a2aDecodePageToken(token string) int {
	if token == "" {
		return 0
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(string(raw))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// a2aQueryInt parses an integer query parameter with a default fallback.
func a2aQueryInt(c *echo.Context, key string, def int) int {
	s := c.QueryParam(key)
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// a2aEventTypeToTaskState maps an ACP lifecycle event type to an A2A TaskState.
func a2aEventTypeToTaskState(eventType string) (TaskState, bool) {
	switch eventType {
	case ACPEventRunCreated:
		return TaskStateSubmitted, true
	case ACPEventRunInProgress:
		return TaskStateWorking, true
	case ACPEventRunAwaiting:
		return TaskStateInputRequired, true
	case ACPEventRunCompleted:
		return TaskStateCompleted, true
	case ACPEventRunFailed:
		return TaskStateFailed, true
	case ACPEventRunCancelled:
		return TaskStateCanceled, true
	default:
		return TaskStateUnspecified, false
	}
}

// a2aStreamResponseFromEventType builds a statusUpdate StreamResponse for a
// lifecycle event type, or false when the event has no A2A mapping.
func a2aStreamResponseFromEventType(eventType, taskID, contextID string) (StreamResponse, bool) {
	state, ok := a2aEventTypeToTaskState(eventType)
	if !ok {
		return StreamResponse{}, false
	}
	return StreamResponse{
		StatusUpdate: &TaskStatusUpdateEvent{
			TaskID:    taskID,
			ContextID: contextID,
			Status:    TaskStatus{State: state},
		},
	}, true
}

// a2aStreamResponseFromEventData decodes the translated StreamResponse payload
// carried on a persisted/bus run event (under the "stream" key), returning
// false when the event has no such payload so callers fall back to the
// lifecycle-type mapping. The payload survives the jsonb round-trip as a nested
// map[string]any, so it is re-marshalled before decoding.
func a2aStreamResponseFromEventData(data map[string]any, taskID, contextID string) (StreamResponse, bool) {
	raw, ok := data["stream"]
	if !ok || raw == nil {
		return StreamResponse{}, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return StreamResponse{}, false
	}
	var sr StreamResponse
	if err := json.Unmarshal(b, &sr); err != nil {
		return StreamResponse{}, false
	}
	return sr, true
}

// buildA2ATask assembles an A2A Task from the latest run in a resume chain,
// forcing Task.id to the caller-supplied (stable) task ID rather than the
// internal run/resume-run ID. historyLength > 0 truncates history to the last
// N messages.
func buildA2ATask(latest *AgentRun, messages []AgentRunMessage, question *AgentQuestion, taskID string, historyLength int) Task {
	taskRun := *latest
	taskRun.ID = taskID
	task := RunToA2ATask(&taskRun, messages, question, nil)
	if historyLength > 0 && len(task.History) > historyLength {
		task.History = task.History[len(task.History)-historyLength:]
	}
	if md := hitlMetadata(latest); md != nil {
		task.Metadata = md
	}
	return task
}

// asyncTaskSnapshot builds the immediate task snapshot returned by an async
// send. UpdateRunSessionID only persists the context link to the DB — the
// in-memory run's SessionID is still nil — so this attaches the context id
// before mapping so the returned task carries a non-empty contextId, matching
// the synchronous path.
func asyncTaskSnapshot(run *AgentRun, contextID string) Task {
	r := *run
	r.SessionID = strPtr(contextID)
	return RunToA2ATask(&r, nil, nil, nil)
}

// resumeAsyncSnapshot synthesizes the immediate WORKING task returned by an
// async resume WITHOUT mutating the persisted run row. It forces the in-memory
// status to WORKING (RunStatusRunning) so the client sees a non-terminal state,
// while the persisted run stays paused until executor.Resume actually creates
// the child run and marks it resumed. This avoids wedging a task as "running"
// with no child run when Resume fails (max steps, DB error).
func resumeAsyncSnapshot(latest *AgentRun, taskID string) Task {
	r := *latest
	r.ID = taskID
	r.Status = RunStatusRunning
	return RunToA2ATask(&r, nil, nil, nil)
}

// ---------------------------------------------------------------------------
// Handler helpers
// ---------------------------------------------------------------------------

// a2aOrgID resolves the org ID for the project, mirroring ACP's acpOrgID.
func (h *A2AHandler) a2aOrgID(ctx context.Context, c *echo.Context, projectID string) string {
	user := auth.GetUser(c)
	if user != nil && user.OrgID != "" {
		return user.OrgID
	}
	orgID, _ := h.repo.GetOrgIDByProjectID(ctx, projectID)
	return orgID
}

// resolveA2AAgent resolves the runtime agent + definition for a new A2A task.
//
// Routing contract: the A2A SendMessageRequest has no skill selector, so a
// first-party client targets a specific skill by encoding the AgentSkill id in
// message.metadata["skillId"] (the SDK's pkg/sdk/a2a.SkillIDMetadataKey). When
// that key is present the definition is resolved by slug with visibility
// precedence: external definitions are preferred, a project-visibility
// definition is an accepted fallback, and an internal-visibility definition is
// never resolvable via A2A. An unknown or internal skill id is a hard 400
// (SKILL_NOT_FOUND), never a fallback to the CLI assistant. When the key is
// absent, the project's general-purpose CLI assistant is used, mirroring the
// platform /api/ask behaviour.
func (h *A2AHandler) resolveA2AAgent(ctx context.Context, projectID, skillID string) (*AgentDefinition, *Agent, error) {
	var def *AgentDefinition
	var err error

	if skillID != "" {
		def, err = h.resolveA2AAgentBySkillID(ctx, projectID, skillID)
		if err != nil {
			return nil, nil, err
		}
		if def == nil {
			return nil, nil, errA2ASkillNotFound
		}
	} else {
		def, err = h.repo.EnsureCliAssistantAgent(ctx, projectID, "")
		if err != nil {
			return nil, nil, fmt.Errorf("failed to ensure platform assistant: %w", err)
		}
	}

	agent, err := h.resolveRuntimeAgent(ctx, def)
	if err != nil {
		return nil, nil, err
	}
	return def, agent, nil
}

// a2aPickResolvableDefinition chooses the definition to serve for an A2A skill
// slug, applying the visibility contract: an external match wins outright; a
// fallback match is used only when its visibility is project or external; an
// internal-visibility definition is never resolvable via A2A (hidden/system
// agents stay out of the external call surface).
func a2aPickResolvableDefinition(external, fallback *AgentDefinition) *AgentDefinition {
	if external != nil {
		return external
	}
	if fallback != nil && fallback.Visibility != VisibilityInternal {
		return fallback
	}
	return nil
}

// resolveA2AAgentBySkillID resolves an agent definition by skill id (slug),
// preferring external visibility and falling back to a project-visibility
// definition. Internal-visibility definitions are never returned (they are not
// A2A-callable), so the result is nil when only an internal match exists.
// Returns (nil, nil) when no resolvable definition matches; a non-nil error
// only on DB failure.
func (h *A2AHandler) resolveA2AAgentBySkillID(ctx context.Context, projectID, skillID string) (*AgentDefinition, error) {
	external, err := h.repo.FindExternalAgentBySlug(ctx, projectID, skillID)
	if err != nil {
		return nil, fmt.Errorf("failed to look up skill: %w", err)
	}
	var fallback *AgentDefinition
	if external == nil {
		fallback, err = h.repo.FindAgentDefinitionBySlug(ctx, projectID, skillID)
		if err != nil {
			return nil, fmt.Errorf("failed to look up skill: %w", err)
		}
	}
	return a2aPickResolvableDefinition(external, fallback), nil
}

// resolveRuntimeAgent finds the runtime Agent that backs a definition, creating
// the definition-linked runtime row when the definition has none. Routing
// through FindOrCreateRuntimeAgentForDefinition (rather than a name lookup
// followed by an unlinked Create) reuses any already-linked row and never mints
// an unlinked "agent-def:<id>" duplicate — the state #737 removes.
func (h *A2AHandler) resolveRuntimeAgent(ctx context.Context, def *AgentDefinition) (*Agent, error) {
	agent, err := h.repo.FindOrCreateRuntimeAgentForDefinition(ctx, def)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve runtime agent: %w", err)
	}
	return agent, nil
}

// loadA2ATask loads the original run (project-scoped), resolves the latest run
// in its resume chain, and returns the latest run + its messages + pending
// question. The returned run's status reflects the whole chain (so a chain that
// paused again reports INPUT_REQUIRED), while callers keep Task.id stable via
// buildA2ATask. Tool-call trajectory is loaded separately by a2aToolCallArtifacts.
func (h *A2AHandler) loadA2ATask(ctx context.Context, projectID, taskID string) (*AgentRun, []AgentRunMessage, *AgentQuestion, *A2AError) {
	original, err := h.repo.FindRunByID(ctx, taskID)
	if err != nil {
		h.log.Error("failed to load task", "task_id", taskID, "error", err)
		return nil, nil, nil, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to load task")
	}
	if original == nil || original.Agent == nil || original.Agent.ProjectID != projectID {
		return nil, nil, nil, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found")
	}

	latest, err := h.repo.FindLatestRunInChain(ctx, taskID)
	if err != nil {
		h.log.Error("failed to load task chain", "task_id", taskID, "error", err)
		return nil, nil, nil, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to load task chain")
	}
	if latest == nil {
		return nil, nil, nil, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found")
	}

	msgs, _ := h.repo.FindMessagesByRunID(ctx, latest.ID)
	msgValues := make([]AgentRunMessage, len(msgs))
	for i, m := range msgs {
		msgValues[i] = *m
	}

	var question *AgentQuestion
	if latest.Status == RunStatusPaused {
		questions, _ := h.repo.FindPendingQuestionsByRunID(ctx, latest.ID)
		if len(questions) > 0 {
			question = questions[0]
		}
	}

	return latest, msgValues, question, nil
}

// a2aToolCallArtifacts loads the tool calls for a run and maps them to A2A
// data-part artifacts (toolCallArtifacts). Best-effort: a DB failure yields no
// artifacts rather than failing the whole task read.
func (h *A2AHandler) a2aToolCallArtifacts(ctx context.Context, runID string) []Artifact {
	toolCalls, _ := h.repo.FindToolCallsByRunID(ctx, runID)
	return toolCallArtifacts(toolCalls)
}

// respondWithA2ATask builds the SendMessageResponse carrying the task. The
// response is a member-presence union, so it returns the task variant only:
// the completed task's artifacts already carry the final agent text, and
// populating both `task` and `message` would make oneof-style clients reject
// or ambiguously decode the response.
func (h *A2AHandler) respondWithA2ATask(c *echo.Context, projectID, taskID string) error {
	ctx := c.Request().Context()
	latest, messages, question, a2aErr := h.loadA2ATask(ctx, projectID, taskID)
	if a2aErr != nil {
		return writeA2AError(c, a2aErr)
	}

	task := buildA2ATask(latest, messages, question, taskID, -1)
	task.Artifacts = append(task.Artifacts, h.a2aToolCallArtifacts(ctx, latest.ID)...)
	return writeA2AJSON(c, SendMessageResponse{Task: &task})
}

// ---------------------------------------------------------------------------
// POST /message:send
// ---------------------------------------------------------------------------

// SendMessage handles POST /message:send. With no message.taskId it starts a new
// task; with a taskId it resumes an INPUT_REQUIRED task.
func (h *A2AHandler) SendMessage(c *echo.Context) error {
	if _, a2aErr := ResolveA2AVersion(c); a2aErr != nil {
		return writeA2AError(c, a2aErr)
	}

	projectID, err := h.addressedProject(c)
	if err != nil {
		return err
	}

	var req SendMessageRequest
	if err := json.NewDecoder(c.Request().Body).Decode(&req); err != nil {
		return writeA2AError(c, a2aValidationError("invalid request body"))
	}

	// Validate required A2A Message fields before routing or execution.
	if req.Message.MessageID == "" {
		return writeA2AError(c, a2aValidationError("message.messageId is required"))
	}
	if !isValidA2ARole(req.Message.Role) {
		return writeA2AError(c, a2aValidationError("message.role is required and must be ROLE_USER or ROLE_AGENT"))
	}

	userMessage := a2aUserMessageFromParts(req.Message.Parts)
	surfaceAction, isSurfaceAction := a2uiActionFromMetadata(req.Message.Metadata)
	if userMessage == "" && !isSurfaceAction {
		return writeA2AError(c, a2aValidationError("message must contain at least one text part"))
	}

	userID := ""
	if u := auth.GetUser(c); u != nil {
		userID = u.ID
	}

	if isSurfaceAction {
		contextID, a2aErr := h.a2uiSurfaceActionContext(c.Request().Context(), req)
		if a2aErr != nil {
			return writeA2AError(c, a2aErr)
		}
		return h.startA2ATask(c, projectID, userID, A2UIActionMessage(surfaceAction, userMessage), contextID, a2aSkillIDFromMetadata(req.Message.Metadata), a2aProfileFromMetadata(req.Message.Metadata), req.Configuration)
	}

	if req.Message.TaskID == "" {
		skillID := a2aSkillIDFromMetadata(req.Message.Metadata)
		return h.startA2ATask(c, projectID, userID, userMessage, req.Message.ContextID, skillID, a2aProfileFromMetadata(req.Message.Metadata), req.Configuration)
	}
	return h.resumeA2ATask(c, projectID, userID, userMessage, req.Message.TaskID, req.Message.ContextID, req.Configuration)
}

// startA2ATask creates a new task: resolve/create context, create a run with
// TriggerSource "a2a", then execute (sync block or async fire-and-forget).
func (h *A2AHandler) startA2ATask(c *echo.Context, projectID, userID, userMessage, contextID, skillID, profileID string, cfg *SendMessageConfiguration) error {
	ctx := c.Request().Context()

	def, agent, err := h.resolveA2AAgent(ctx, projectID, skillID)
	if err != nil {
		if errors.Is(err, errA2ASkillNotFound) {
			return writeA2AError(c, a2aSkillNotFoundError(skillID))
		}
		h.log.Error("failed to resolve agent", "project_id", projectID, "error", err)
		return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to resolve agent"))
	}

	// Resolve the requested profile against what this definition actually
	// offers. An unknown one is a client error, not a silent fallback: executing
	// a plan request in build mode would hand the agent the tools it asked not
	// to have. The resolved profile is persisted on the run row below and the
	// executor re-derives its overlay from that row (ApplyRunProfile), so the
	// request does not carry the narrowed definition itself.
	profile, ok := def.ProfileByID(profileID)
	if !ok {
		return writeA2AError(c, a2aValidationError("unknown profile: "+profileID))
	}

	// Resolve or lazily create the context (kb.sessions).
	session, err := h.repo.EnsureSessionForContext(ctx, projectID, contextID, strPtr(def.Name))
	if err != nil {
		h.log.Error("failed to resolve context", "context_id", contextID, "project_id", projectID, "error", err)
		return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to resolve context"))
	}
	if session == nil {
		return writeA2AError(c, a2aValidationError("unknown contextId"))
	}
	contextID = session.ID

	triggerSource := "a2a"
	if h.executor != nil {
		if err := h.executor.EnsureExecutionEnabled(); err != nil {
			return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, err.Error()))
		}
		// Budget pre-flight before creating the run row: a capped project must
		// not leave an A2A run that can never execute.
		if err := h.executor.ensureBudgetAvailable(ctx, projectID, agent.ID, "a2a"); err != nil {
			return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, err.Error()))
		}
		if err := h.executor.CheckSandboxEntitlement(ctx, projectID, def); err != nil {
			return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, apperror.PublicMessage(err)))
		}
	}
	run, err := h.repo.CreateRunWithOptions(ctx, CreateRunOptions{
		AgentID:        agent.ID,
		TriggerSource:  &triggerSource,
		TriggerMessage: &userMessage,
		// An authenticated A2A caller ordered this run; an anonymous one did not.
		OrderedByUserID: OrderedByUser(userID),
		Profile:         strPtrIfNotEmpty(profile.ID),
	})
	if err != nil {
		h.log.Error("failed to create run", "agent_id", agent.ID, "error", err)
		return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to create run"))
	}

	if err := h.repo.UpdateRunSessionID(ctx, run.ID, contextID); err != nil {
		h.log.Warn("failed to link run to context",
			"run_id", run.ID, "context_id", contextID, "error", err.Error(),
		)
	}

	orgID := h.a2aOrgID(ctx, c, projectID)
	execReq := ExecuteRequest{
		Agent:           agent,
		AgentDefinition: def,
		ProjectID:       projectID,
		OrgID:           orgID,
		UserID:          userID,
		UserMessage:     userMessage,
		// TrustedInternal defaults false: an A2A surface must not reach internal agents.
	}

	if a2aReturnImmediately(cfg) {
		go func() {
			bgCtx := context.Background()
			result, execErr := h.executor.ExecuteWithRun(bgCtx, run, execReq)
			if result != nil && result.Cleanup != nil {
				result.Cleanup()
			}
			if execErr != nil {
				h.log.Error("a2a async run failed", "run_id", run.ID, "error", execErr.Error())
				failRunIfExecutionDisabled(bgCtx, h.repo, run, execErr, h.log)
			}
		}()
		task := asyncTaskSnapshot(run, contextID)
		return writeA2AJSON(c, SendMessageResponse{Task: &task})
	}

	result, execErr := h.executor.ExecuteWithRun(ctx, run, execReq)
	if result != nil && result.Cleanup != nil {
		defer result.Cleanup()
	}
	if execErr != nil {
		h.log.Error("a2a sync run failed", "run_id", run.ID, "error", execErr.Error())
		failRunIfExecutionDisabled(ctx, h.repo, run, execErr, h.log)
	}

	return h.respondWithA2ATask(c, projectID, run.ID)
}

// resumeA2ATask resumes an INPUT_REQUIRED task with a follow-up message. The
// returned Task.id is the original task id (never the internal resume run id).
// When configuration.returnImmediately is set, the resume is executed
// asynchronously and the stable task snapshot is returned immediately; the
// default keeps the existing inline blocking behaviour.
func (h *A2AHandler) resumeA2ATask(c *echo.Context, projectID, userID, userMessage, taskID, contextID string, cfg *SendMessageConfiguration) error {
	ctx := c.Request().Context()

	original, err := h.repo.FindRunByID(ctx, taskID)
	if err != nil {
		h.log.Error("failed to load task", "task_id", taskID, "error", err)
		return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to load task"))
	}
	if original == nil || original.Agent == nil || original.Agent.ProjectID != projectID {
		return writeA2AError(c, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found"))
	}
	if contextID != "" && derefString(original.SessionID) != contextID {
		return writeA2AError(c, a2aValidationError("contextId does not match taskId"))
	}

	// Resume the latest run in the chain (handles a chain that paused again).
	latest, err := h.repo.FindLatestRunInChain(ctx, taskID)
	if err != nil || latest == nil {
		return writeA2AError(c, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found"))
	}
	if latest.Status != RunStatusPaused {
		return writeA2AError(c, a2aInvalidStateError(fmt.Sprintf("task is not awaiting input (state %s)", MapRunStatusToTaskState(latest.Status))))
	}

	resumeMsg, pauseClaimed, resumeErr := h.prepareA2AResume(ctx, latest, userMessage, userID)
	if resumeErr != nil {
		return writeA2AError(c, resumeErr)
	}

	def, err := h.repo.ResolveDefinitionForAgent(ctx, latest.Agent)
	if err != nil {
		def = nil
	}
	if def == nil && latest.Agent != nil {
		def, _ = h.repo.FindDefinitionByName(ctx, projectID, latest.Agent.Name)
	}

	orgID := h.a2aOrgID(ctx, c, projectID)
	// Resume in the profile the paused run started in. Re-deriving it from the
	// row (never from the resume message) is what stops a plan run that paused
	// for input from coming back with the write tools it was denied. An
	// unresolvable profile fails closed rather than widening to build. The
	// executor re-applies the overlay from the row it creates for this turn
	// (ApplyRunProfile); the check here turns it into a 4xx instead of a failed
	// run.
	if _, ok := def.ProfileByID(derefString(latest.Profile)); !ok {
		return writeA2AError(c, a2aInvalidStateError(fmt.Sprintf(
			"task was started in profile %q, which the agent no longer offers", derefString(latest.Profile))))
	}
	execReq := ExecuteRequest{
		Agent:           latest.Agent,
		AgentDefinition: def,
		ProjectID:       projectID,
		OrgID:           orgID,
		UserID:          userID,
		UserMessage:     resumeMsg,
		PauseClaimed:    pauseClaimed,
		// TrustedInternal defaults false: an A2A surface must not reach internal agents.
	}

	if a2aReturnImmediately(cfg) {
		go func() {
			bgCtx := context.Background()
			result, execErr := h.executor.Resume(bgCtx, latest, execReq)
			if result != nil && result.Cleanup != nil {
				result.Cleanup()
			}
			switch {
			case errors.Is(execErr, ErrRunAlreadyResumed):
				// Another follow-up consumed the pause first: this one must not
				// execute the turn a second time (issue #887).
				h.log.Info("a2a async resume lost the pause claim", "task_id", taskID)
			case errors.Is(execErr, ErrRunPauseNotResumable):
				// The pause went terminal (cancelled/failed) before this resume
				// reached it: no turn is running, so this is not the benign
				// "someone else has it" case (issue #912). Nothing to fail
				// either — the task already shows its real terminal state.
				h.log.Warn("a2a async resume found the pause no longer resumable",
					"task_id", taskID, "error", execErr.Error())
			case execErr != nil:
				h.log.Error("a2a async resume failed", "task_id", taskID, "error", execErr.Error())
			}
		}()
		// Synthesize the immediate WORKING snapshot without mutating the row: the
		// paused run stays paused until executor.Resume creates the child run and
		// marks it resumed, so a failed Resume cannot wedge the task as stuck
		// "running" with no child run.
		task := resumeAsyncSnapshot(latest, taskID)
		return writeA2AJSON(c, SendMessageResponse{Task: &task})
	}

	result, execErr := h.executor.Resume(ctx, latest, execReq)
	if result != nil && result.Cleanup != nil {
		defer result.Cleanup()
	}
	if errors.Is(execErr, ErrRunAlreadyResumed) || errors.Is(execErr, ErrRunPauseNotResumable) {
		// Another follow-up consumed the pause first (reject this follower with
		// its own reason, #887), or the pause went terminal before the claim
		// (report the run's real state instead of "already being resumed",
		// #912).
		return writeA2AError(c, a2aResumeClaimLostError(execErr))
	}
	if execErr != nil {
		h.log.Error("a2a resume failed", "task_id", taskID, "error", execErr.Error())
	}

	return h.respondWithA2ATask(c, projectID, taskID)
}

// ---------------------------------------------------------------------------
// GET /tasks/{id}
// ---------------------------------------------------------------------------

// GetTask handles GET /tasks/{id}.
func (h *A2AHandler) GetTask(c *echo.Context) error {
	if _, a2aErr := ResolveA2AVersion(c); a2aErr != nil {
		return writeA2AError(c, a2aErr)
	}

	projectID, err := h.addressedProject(c)
	if err != nil {
		return err
	}

	taskID := c.Param("id")
	if taskID == "" {
		return writeA2AError(c, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found"))
	}

	historyLength := a2aQueryInt(c, "historyLength", -1)

	latest, messages, question, a2aErr := h.loadA2ATask(c.Request().Context(), projectID, taskID)
	if a2aErr != nil {
		return writeA2AError(c, a2aErr)
	}

	task := buildA2ATask(latest, messages, question, taskID, historyLength)
	task.Artifacts = append(task.Artifacts, h.a2aToolCallArtifacts(c.Request().Context(), latest.ID)...)
	return writeA2AJSON(c, task)
}

// ---------------------------------------------------------------------------
// GET /tasks
// ---------------------------------------------------------------------------

// ListTasks handles GET /tasks (project-scoped, filtered by contextId/status).
func (h *A2AHandler) ListTasks(c *echo.Context) error {
	if _, a2aErr := ResolveA2AVersion(c); a2aErr != nil {
		return writeA2AError(c, a2aErr)
	}

	projectID, err := h.addressedProject(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()

	pageSize := a2aPageSize(a2aQueryInt(c, "pageSize", 50))
	offset := a2aDecodePageToken(c.QueryParam("pageToken"))
	contextID := c.QueryParam("contextId")
	statusParam := c.QueryParam("status")

	var statuses []AgentRunStatus
	if statusParam != "" {
		statuses = internalStatusesForTaskState(TaskState(statusParam))
		if statuses == nil {
			return writeA2AError(c, a2aValidationError("unknown status filter: "+statusParam))
		}
	}

	runs, total, err := h.repo.ListA2ARuns(ctx, projectID, contextID, statuses, pageSize, offset)
	if err != nil {
		h.log.Error("failed to list tasks", "project_id", projectID, "error", err)
		return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to list tasks"))
	}

	tasks := make([]Task, 0, len(runs))
	for _, r := range runs {
		// ListA2ARuns collapses each chain tail's fields onto the stable root id
		// (r.ID), so re-resolve the tail to load its messages and tool-call
		// artifacts. This keeps GET /tasks consistent with GET /tasks/{id}.
		tail := r
		if t, err := h.repo.FindLatestRunInChain(ctx, r.ID); err == nil && t != nil {
			tail = t
		}
		msgs, _ := h.repo.FindMessagesByRunID(ctx, tail.ID)
		msgValues := make([]AgentRunMessage, len(msgs))
		for i, m := range msgs {
			msgValues[i] = *m
		}
		t := buildA2ATask(tail, msgValues, nil, r.ID, -1)
		t.Artifacts = append(t.Artifacts, h.a2aToolCallArtifacts(ctx, tail.ID)...)
		tasks = append(tasks, t)
	}

	next := ""
	if offset+pageSize < total {
		next = a2aEncodePageToken(offset + pageSize)
	}

	return writeA2AJSON(c, ListTasksResponse{
		Tasks:         tasks,
		NextPageToken: next,
		PageSize:      pageSize,
		TotalSize:     total,
	})
}

// ---------------------------------------------------------------------------
// POST /tasks/{id}:cancel
// ---------------------------------------------------------------------------

// CancelTask handles POST /tasks/{id}:cancel.
func (h *A2AHandler) CancelTask(c *echo.Context) error {
	if _, a2aErr := ResolveA2AVersion(c); a2aErr != nil {
		return writeA2AError(c, a2aErr)
	}

	projectID, err := h.addressedProject(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()

	taskID := c.Param("id")
	if taskID == "" {
		return writeA2AError(c, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found"))
	}

	original, err := h.repo.FindRunByID(ctx, taskID)
	if err != nil {
		h.log.Error("failed to load task", "task_id", taskID, "error", err)
		return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to load task"))
	}
	if original == nil || original.Agent == nil || original.Agent.ProjectID != projectID {
		return writeA2AError(c, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found"))
	}

	latest, err := h.repo.FindLatestRunInChain(ctx, taskID)
	if err != nil || latest == nil {
		return writeA2AError(c, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found"))
	}

	if isTerminalRunStatus(latest.Status) {
		return writeA2AError(c, NewA2AError(A2ACodeTaskNotCancelable, A2AReasonTaskNotCancelable, "task is in terminal state "+string(latest.Status)))
	}

	if latest.Status == RunStatusQueued {
		if _, err := h.repo.CancelRun(ctx, latest.ID, CancelledBy(CancelReasonOperator, CancellerFromContext(ctx))); err != nil {
			h.log.Error("failed to cancel task", "task_id", taskID, "error", err)
			return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to cancel task"))
		}
	} else if err := h.repo.SetRunCancelling(ctx, latest.ID, CancelledBy(CancelReasonOperator, CancellerFromContext(ctx))); err != nil {
		h.log.Error("failed to cancel task", "task_id", taskID, "error", err)
		return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to cancel task"))
	}

	return h.respondWithA2ATask(c, projectID, taskID)
}

// ---------------------------------------------------------------------------
// POST /tasks/{id}:subscribe
// ---------------------------------------------------------------------------

// SubscribeTask handles POST /tasks/{id}:subscribe, streaming the task's events
// as SSE StreamResponse payloads.
//
// DESIGN NOTE: message:send executes synchronously in this milestone and does
// not emit to the events.Service SSE bus (that is the streaming lane's
// concern), so a subscribe on an A2A-originated task currently replays
// persisted events (empty for A2A tasks) plus the current snapshot, then holds
// for any live agent_run bus events keyed to the task. This is a partial
// implementation: live fan-out becomes fully live once the streaming lane wires
// executor StreamCallback → bus emission.
func (h *A2AHandler) SubscribeTask(c *echo.Context) error {
	if _, a2aErr := ResolveA2AVersion(c); a2aErr != nil {
		return writeA2AError(c, a2aErr)
	}

	projectID, err := h.addressedProject(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()

	taskID := c.Param("id")
	if taskID == "" {
		return writeA2AError(c, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found"))
	}

	original, err := h.repo.FindRunByID(ctx, taskID)
	if err != nil {
		h.log.Error("failed to load task", "task_id", taskID, "error", err)
		return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "failed to load task"))
	}
	if original == nil || original.Agent == nil || original.Agent.ProjectID != projectID {
		return writeA2AError(c, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found"))
	}

	latest, err := h.repo.FindLatestRunInChain(ctx, taskID)
	if err != nil || latest == nil {
		return writeA2AError(c, NewA2AError(A2ACodeTaskNotFound, A2AReasonTaskNotFound, "task not found"))
	}
	contextID := derefString(latest.SessionID)

	writer := sse.NewWriter(echoresp.Writer(c))
	if err := writer.Start(); err != nil {
		return writeA2AError(c, NewA2AError(A2ACodeInvalidAgentResponse, A2AReasonInvalidAgentResponse, "SSE streaming not supported"))
	}
	defer writer.Close()

	// Set up the terminal channel and subscribe BEFORE replaying/snapshotting so
	// a terminal bus event emitted during that window is never missed.
	done := c.Request().Context().Done()
	terminal := make(chan struct{})
	var terminalOnce sync.Once

	var unsubscribe func()
	if h.eventsSvc != nil {
		unsubscribe = h.eventsSvc.Subscribe(projectID, func(ev events.EntityEvent) {
			if ev.Entity != events.EntityAgentRun || ev.ID == nil || *ev.ID != taskID {
				return
			}
			if sr, ok := a2aStreamResponseFromEventData(ev.Data, taskID, contextID); ok {
				_ = writer.WriteData(sr)
				if sr.StatusUpdate != nil && isTerminalTaskState(sr.StatusUpdate.Status.State) {
					terminalOnce.Do(func() { close(terminal) })
				}
				return
			}
			typ, _ := ev.Data["type"].(string)
			state, ok := a2aEventTypeToTaskState(typ)
			if !ok {
				return
			}
			_ = writer.WriteData(StreamResponse{
				StatusUpdate: &TaskStatusUpdateEvent{
					TaskID:    taskID,
					ContextID: contextID,
					Status:    TaskStatus{State: state},
				},
			})
			if isTerminalTaskState(state) {
				terminalOnce.Do(func() { close(terminal) })
			}
		})
		defer unsubscribe()
	}

	// Replay persisted events first (best-effort). Events carrying a translated
	// StreamResponse payload (message/artifact/error deltas) replay the payload
	// itself; lifecycle-only events fall back to the type mapping.
	persisted, _ := h.repo.GetRunEvents(ctx, taskID)
	for _, ev := range persisted {
		if sr, ok := a2aStreamResponseFromEventData(ev.Data, taskID, contextID); ok {
			_ = writer.WriteData(sr)
			continue
		}
		if sr, ok := a2aStreamResponseFromEventType(ev.EventType, taskID, contextID); ok {
			_ = writer.WriteData(sr)
		}
	}

	// Emit the current task snapshot.
	msgs, _ := h.repo.FindMessagesByRunID(ctx, latest.ID)
	msgValues := make([]AgentRunMessage, len(msgs))
	for i, m := range msgs {
		msgValues[i] = *m
	}
	var question *AgentQuestion
	if latest.Status == RunStatusPaused {
		questions, _ := h.repo.FindPendingQuestionsByRunID(ctx, latest.ID)
		if len(questions) > 0 {
			question = questions[0]
		}
	}
	task := buildA2ATask(latest, msgValues, question, taskID, -1)
	_ = writer.WriteData(StreamResponse{Task: &task})

	// Already terminal: signal stop so the handler returns and the deferred
	// writer.Close() ends the stream.
	if isTerminalRunStatus(latest.Status) {
		terminalOnce.Do(func() { close(terminal) })
	}
	if h.eventsSvc == nil {
		return nil
	}

	select {
	case <-done:
	case <-terminal:
	}
	return nil
}
