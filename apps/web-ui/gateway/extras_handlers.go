package main

import (
	"errors"
	"net/http"

	"github.com/labstack/echo/v4"
)

func (s *Server) getConversation(c echo.Context) error {
	out, err := s.memory.GetConversation(c.Request().Context(), c.Param("id"))
	if err != nil {
		// A conversation from another project, or a deleted one, is a 404 —
		// not a memory outage. Mapping it to 502 made a stale client-side
		// conversation id read as "memory service unavailable".
		if isSessionNotFound(err) {
			return c.JSON(http.StatusNotFound, map[string]string{"error": "conversation not found"})
		}
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	// A caller reads this detail before opening the transcript; seed the
	// transcript's header cache from it so the same record is not read twice.
	s.rememberConversationMeta(c.Request().Context(), c.Param("id"), out)
	return c.JSON(http.StatusOK, out)
}

// getSessionHistory implements GET /api/sessions/:id/history — the one
// transcript resolver. The id names either a conversation (resumable) or a
// recorded agent run (read-only); the payload says which via kind/origin/
// can_compose, so the workspace renders from the response instead of inferring
// the surface from the URL.
func (s *Server) getSessionHistory(c echo.Context) error {
	ctx := c.Request().Context()
	id := sessionParam(c)
	out, err := s.sessionTimeline(ctx, id)
	if err != nil {
		// A transcript the caller cannot see — another project's, another user's
		// private one, a deleted id, or a run outside the project — is a 404, not
		// an outage. Memory answers 404 for them under its owner-or-shared scope,
		// and the device contract is "the token's own visible sessions only".
		// Mapping this to 502 made a foreign id look like a memory failure a
		// client would retry.
		if errors.Is(err, errSessionNotFound) || isSessionNotFound(err) {
			return c.JSON(http.StatusNotFound, map[string]string{"error": "session not found"})
		}
		if isMemoryStatus(err, http.StatusForbidden) {
			return c.JSON(http.StatusForbidden, map[string]string{"error": "session forbidden"})
		}
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	out.Items = renderHistoryHTML(out.Items)
	// Annotate ask_user tool calls with the question's lifecycle state and the
	// user's response, so the client renders an interactive card only while the
	// question is pending and a static record once it has been answered,
	// cancelled or expired. Non-fatal: on failure the history still renders.
	if items, aerr := injectQuestionState(ctx, s.memory, out.Items); aerr == nil {
		out.Items = items
	}
	// Surface pending tool approvals (run paused awaiting a decision) so the
	// transcript shows the interactive Approve/Reject/Cancel card. A conversation
	// approval names the conversation, a run approval names the run, so the
	// resolved id matches whichever the record is. Non-fatal: on failure the
	// history still renders, just without the approval cards.
	if approvals, aerr := s.memory.ListToolApprovals(ctx); aerr == nil {
		for _, a := range approvals {
			if a.Decision != "pending" || (a.ConversationID != id && a.RunID != id) {
				continue
			}
			out.PendingApprovals = append(out.PendingApprovals, PendingApprovalItem{
				QuestionID: a.QuestionID,
				Tool:       a.ToolName,
				Input:      a.ArgsSummary,
			})
		}
	}
	data, err := marshalNoEscape(out)
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "internal server error"})
	}
	return c.Blob(http.StatusOK, echo.MIMEApplicationJSON, data)
}

// sessionParam is the transcript id of the three history routes: the canonical
// /api/sessions/:id/history names it `id`, the run alias `runId`.
func sessionParam(c echo.Context) string {
	if id := c.Param("id"); id != "" {
		return id
	}
	return c.Param("runId")
}

// getConversationHistory and getRunHistory are the legacy spellings of
// getSessionHistory: a bookmark, a rail row or a notification that names the
// kind keeps working and answers the same payload. Successful responses are
// unchanged; the one deliberate failure-path difference is the run alias, where
// a missing or foreign run is now a 404 (through the resolver) instead of the
// old 502, so it no longer looks retryable.
func (s *Server) getConversationHistory(c echo.Context) error { return s.getSessionHistory(c) }
func (s *Server) getRunHistory(c echo.Context) error          { return s.getSessionHistory(c) }

func (s *Server) listMCPServers(c echo.Context) error {
	out, err := s.memory.ListMCPServers(c.Request().Context())
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusOK, out)
}

func (s *Server) getMCPServer(c echo.Context) error {
	out, err := s.memory.GetMCPServer(c.Request().Context(), c.Param("id"))
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusOK, out)
}

func (s *Server) createMCPServer(c echo.Context) error {
	var in MCPServer
	if err := c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid body: " + err.Error()})
	}
	out, err := s.memory.CreateMCPServer(c.Request().Context(), &in)
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusCreated, out)
}

func (s *Server) updateMCPServer(c echo.Context) error {
	var in MCPServer
	if err := c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid body"})
	}
	out, err := s.memory.UpdateMCPServer(c.Request().Context(), c.Param("id"), &in)
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusOK, out)
}

func (s *Server) deleteMCPServer(c echo.Context) error {
	if err := s.memory.DeleteMCPServer(c.Request().Context(), c.Param("id")); err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.NoContent(http.StatusNoContent)
}

// listChatModels returns the project's configured generative models for the
// chat composer's model picker, grouped client-side by provider.
func (s *Server) listChatModels(c echo.Context) error {
	ctx := c.Request().Context()
	providers, err := s.memory.ListProjectProviders(ctx)
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusOK, s.configuredGenerativeModels(ctx, providers))
}

func (s *Server) listModels(c echo.Context) error {
	out, err := s.memory.ListModels(c.Request().Context())
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusOK, out)
}
