package server

// The structured outcome of a runner session (agent contract v1, spec §3).
//
// GET /api/runner/sessions/{id}/result answers "what happened?" in one object,
// so a broker does not have to replay the whole transcript to find out. The
// builder is a plain function rather than handler-only logic because the SSE
// stream's terminal `end` event, the completion webhook and the MCP
// get_result tool all owe the caller the SAME body.

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/blerglab/blerg-ai/runner/internal/workbranch"
	"log"
	"net/http"
	"time"

	"github.com/blerglab/blerg-ai/runner/internal/db"
	"github.com/blerglab/blerg-ai/runner/internal/protocol"
	"github.com/blerglab/blerg-ai/runner/internal/scratch"
)

// assistantTextKind is the agent-loop event kind carrying assistant prose
// (internal/agent/events.go: AssistantTextPayload). Only the consolidated
// done=true event is persisted as the final text of a turn — streaming deltas
// are transient — so the result reports the newest done=true one.
const assistantTextKind = "assistant_text"

// resultAssistantScanLimit bounds how many of a session's newest assistant_text, error and
// turn_done events the builder reads looking for the last turn's answer. A long session can have
// thousands of events; its last turn is essentially always within a short tail, and an unbounded
// read here would be a cheap way to make the runner do expensive work.
const resultAssistantScanLimit = 400

type childNote struct {
	MessageID string `json:"message_id"`
	Body      string `json:"body"`
}

// sessionResult is the documented Result schema (openapi.json). Every field is
// emitted, including the empty ones: a broker's schema check should not have to
// treat "absent" and "empty" as the same thing. There is deliberately no
// callback_secret field — the secret signs webhooks and never leaves the server.
type sessionResult struct {
	Notes                []childNote            `json:"notes,omitempty"`
	Truncated            bool                   `json:"truncated,omitempty"`
	ClosedQuestions      []childQuestionOutcome `json:"closed_questions,omitempty"`
	OpenAsks             []childOpenAsk         `json:"open_asks,omitempty"`
	WorkerDataNotice     string                 `json:"worker_data_notice,omitempty"`
	SyncProblem          string                 `json:"sync_problem,omitempty"`
	RuntimeTargetID      string                 `json:"runtime_target_id,omitempty"`
	SessionID            string                 `json:"session_id"`
	Lifecycle            string                 `json:"lifecycle"`
	Status               string                 `json:"status"`
	TurnComplete         bool                   `json:"turn_complete"`
	Terminal             bool                   `json:"terminal"`
	Runtime              string                 `json:"runtime"`
	Repo                 string                 `json:"repo"`
	GitURL               string                 `json:"git_url"`
	Branch               string                 `json:"branch"`
	LastAssistantMessage string                 `json:"last_assistant_message"`
	ErrorReason          string                 `json:"error_reason"`
	// EndReason is why the session ended (a fixed code, "" while it has not
	// or when nothing was recorded); EndedBy the kind of actor that ended it,
	// null when none did. The actor's account is never included here.
	EndReason        string                           `json:"end_reason"`
	EndedBy          *protocol.EndedBy                `json:"ended_by"`
	AutoStop         bool                             `json:"auto_stop"`
	StartedAt        string                           `json:"started_at"`
	EndedAt          *string                          `json:"ended_at"`
	Artifacts        []map[string]any                 `json:"artifacts"`
	Workspace        *protocol.WorkspaceManifest      `json:"workspace,omitempty"`
	WorkspaceResults []protocol.WorkspaceMemberResult `json:"workspace_results"`
}

// runnerLifecycle projects a sessions.status value onto the five documented
// lifecycle values (spec §3). The session state machine (sessions.go) is finer
// grained than the contract — waiting/idle are both "running" as far as a
// broker is concerned, and stopped is just how a session ends — so the raw
// column must never be handed out directly.
//
// jobFinished is the cluster fact that the session's Job has exited: combined
// with a session that never got past "starting", that is a startup failure
// (bad repo, image pull, crash before the runner connected), not a session
// still booting, so it reports terminal rather than "starting" forever.
//
// An unrecognised status maps to "running": a value this build does not know
// is not evidence the work is over, and reporting a false terminal state would
// have a broker close out a session that is still going.
func runnerLifecycle(status string, jobFinished bool) string {
	if jobFinished && status == "starting" {
		return "error"
	}
	switch status {
	case "starting":
		return "starting"
	case "running", "waiting", "idle":
		return "running"
	case "disconnected":
		return "disconnected"
	case "ended", "stopped":
		return "ended"
	case "error":
		return "error"
	default:
		return "running"
	}
}

// sessionLifecycle keeps stop admission revoked while the durable workspace
// cleanup transaction is outstanding. A stop request is not a removal receipt.
func (a *API) sessionLifecycle(ctx context.Context, row *db.SessionRow, jobFinished bool) (string, error) {
	lifecycle := runnerLifecycle(row.Status, jobFinished)
	if lifecycle != "ended" || a.dbPool == nil {
		return lifecycle, nil
	}
	pending, err := a.workspaceCleanupPending(ctx, row.ID)
	if err != nil {
		return "", err
	}
	if pending {
		return "ending", nil
	}
	return lifecycle, nil
}

// runnerLifecycleTerminal reports whether a lifecycle value means the work is
// over — the `terminal` field, and the trigger for the SSE end event and the
// completion webhook.
func runnerLifecycleTerminal(lifecycle string) bool {
	return lifecycle == "ended" || lifecycle == "error"
}

// runnerRuntimeAxis reports the hosting layer for a session: where it lives
// right now, which is not the same question as what state it is in. Connected
// daemon sessions retain their stored sandbox/host distinction.
func (a *API) runnerRuntimeAxis(sessionID, storedRuntime string) string {
	jm := a.hub.JobManager()
	switch {
	case a.hub.FindDaemonForSession(sessionID) != nil:
		if storedRuntime == "docker" || storedRuntime == "daemon" {
			return storedRuntime
		}
		return "daemon"
	case storedRuntime != "" && storedRuntime != "cluster":
		return "none"
	case jm != nil && jm.jobFinished(sessionID):
		return "job_finished"
	case jm != nil:
		return "cluster"
	default:
		return "none"
	}
}

// sessionWorkBranch is the branch a session's commits land on, when its runtime makes one. It is
// a persisted launch fact, with a legacy fallback for older rows. Two runtimes make one: a cluster
// pod and any sandboxed session (its own clone, fetched into the
// repository on the daemon's machine). A host session works in its checkout, on whatever branch is
// there; a session with no repository has no branch. Those report "".
func sessionWorkBranch(row *db.SessionRow) string {
	if scratch.IsNoRepo(row.Repo) || derefOrEmpty(row.Runtime) == runnerRuntimeDaemon {
		return ""
	}
	return workbranch.Effective(row.ID, row.WorkBranch)
}

// buildSessionResult assembles the result body for one session. It returns an
// error when the session does not exist (the handler turns that into a 404) or
// when the lookup fails — never a zero-valued result, which a caller could
// mistake for a real one.
func (a *API) buildSessionResult(ctx context.Context, sessionID string, viewers ...string) (sessionResult, error) {
	row, err := db.GetSession(ctx, a.dbPool, sessionID)
	if err != nil {
		return sessionResult{}, fmt.Errorf("session lookup: %w", err)
	}
	if row == nil {
		return sessionResult{}, fmt.Errorf("session %s not found", sessionID)
	}
	visible := len(viewers) == 0 || a.hub.desktopSessionVisible(ctx, viewers[0], row)
	if !visible {
		row.Repo = ""
		row.GitURL = nil
		row.ProjectPath = ""
		row.ErrorReason = nil
	}
	runtime := "none"
	if visible {
		runtime = a.runnerRuntimeAxis(sessionID, derefOrEmpty(row.Runtime)) //nolint:contextcheck // JobManager bounds this cluster status probe independently
	}
	lifecycle, err := a.sessionLifecycle(ctx, row, runtime == "job_finished")
	if err != nil {
		return sessionResult{}, fmt.Errorf("session lifecycle lookup: %w", err)
	}
	res := sessionResult{
		SessionID:       row.ID,
		Lifecycle:       lifecycle,
		Status:          row.Status,
		Terminal:        runnerLifecycleTerminal(lifecycle),
		Runtime:         runtime,
		RuntimeTargetID: derefOrEmpty(row.RuntimeTargetID),
		Repo:            row.Repo,
		GitURL:          derefOrEmpty(row.GitURL),
		Branch:          sessionWorkBranch(row),
		ErrorReason:     derefOrEmpty(row.ErrorReason),
		AutoStop:        row.AutoStop,
		StartedAt:       row.StartedAt.UTC().Format(time.RFC3339),
		Artifacts:       []map[string]any{},
	}
	viewer := ""
	if len(viewers) > 0 {
		viewer = viewers[0]
	}
	res.ErrorReason = podErrorReasonFor(row, viewer, res.ErrorReason)
	if clusterPodInterrupted(row) && ownsSession(viewer, row) {
		recovery, _ := failureWork(ctx, a.dbPool, row)
		res.ErrorReason += " " + recovery
	}
	res.WorkspaceResults = []protocol.WorkspaceMemberResult{}
	ws, err := db.GetSessionWorkspace(ctx, a.dbPool, sessionID)
	if err != nil {
		return sessionResult{}, fmt.Errorf("workspace result lookup: %w", err)
	}
	if ws != nil && ws.Kind == "folder" {
		res.Repo, res.GitURL, res.Branch = "", "", ""
	}
	// A missing viewer is an internal caller, not permission to expose desktop
	// member or recovery metadata. Callbacks supply their persisted recipient.
	if workspaceResultVisible(visible, row, ws, viewer) {
		res.Workspace = ws.Manifest
		res.WorkspaceResults = ws.Results
		if ws.Kind != "folder" && ws.Manifest.Runtime == "host" && derefOrEmpty(row.ParentSessionID) != "" {
			res.Branch = workbranch.Effective(row.ID, row.WorkBranch)
		}
		if res.WorkspaceResults == nil {
			res.WorkspaceResults = []protocol.WorkspaceMemberResult{}
		}
	}
	if !visible {
		res.Branch = ""
	}
	var turnErr string
	res.LastAssistantMessage, turnErr = a.lastTurnAnswer(ctx, sessionID)
	// An idle screen can precede dispatch of a newly accepted input. Do not
	// report its previous turn as complete while the new one is queued.
	turnRows, err := db.ListAgentEventsTailKinds(ctx, a.dbPool, sessionID,
		[]string{turnDoneKind, "user_message", "input_accepted"}, 1)
	if err != nil {
		return sessionResult{}, fmt.Errorf("turn state lookup: %w", err)
	}
	res.TurnComplete = len(turnRows) > 0 && turnRows[0].Kind == turnDoneKind

	if res.ErrorReason == "" {
		// The session did not fail, but its last turn did: that is the reason the caller lacks
		// an answer.
		res.ErrorReason = turnErr
	}
	if !visible {
		res.ErrorReason = ""
	}
	if row.EndedAt != nil {
		ended := row.EndedAt.UTC().Format(time.RFC3339)
		res.EndedAt = &ended
	}
	res.EndReason, res.EndedBy = endAttribution(row, "")
	return res, nil
}

func workspaceResultVisible(visible bool, row *db.SessionRow, ws *db.SessionWorkspace, viewer string) bool {
	expectedRuntime := derefOrEmpty(row.Runtime)
	switch expectedRuntime {
	case "daemon":
		expectedRuntime = "host"
	case "docker":
		expectedRuntime = "sandbox"
	}
	return visible && ws != nil && ws.Manifest != nil && viewer != "" &&
		ws.Manifest.OwnerID == derefOrEmpty(row.SpawningAccountID) && ws.Manifest.Runtime == expectedRuntime &&
		ownsSession(viewer, row)
}

// lastTurnAnswer reads the session's last turn — the one in progress, or else the last one to end
// (its turn_done and the events since the turn_done before it) — and returns the main agent's last
// completed text in it. A turn that failed (stop reason "error") has no answer: the text is "" and
// failure is that turn's newest error message (never an API retry notice). A text from an
// earlier turn is never returned. A failure to read events is logged and reported as "": the rest
// of the result (including the error reason a caller most needs when something went wrong) is
// still worth returning.
func (a *API) lastTurnAnswer(ctx context.Context, sessionID string) (text, failure string) {
	rows, err := db.ListAgentEventsTailKinds(ctx, a.dbPool, sessionID,
		[]string{assistantTextKind, turnDoneKind, "error"}, resultAssistantScanLimit)
	if err != nil {
		log.Printf("runner result %s: assistant event query: %v", sessionID, err)
		return "", ""
	}
	return turnAnswer(rows)
}

func turnAnswer(rows []db.AgentEventRow) (text, failure string) {
	errored, lastErr := false, ""
scan:
	for i, ev := range rows { // newest first
		switch ev.Kind {
		case turnDoneKind:
			if i > 0 {
				// The end of the turn before: the last turn is complete.
				break scan
			}
			var p struct {
				StopReason string `json:"stop_reason"`
			}
			_ = json.Unmarshal([]byte(ev.Payload), &p)
			errored = p.StopReason == "error"
		case "error":
			var p struct {
				Message string `json:"message"`
				Code    string `json:"code"`
			}
			if json.Unmarshal([]byte(ev.Payload), &p) == nil && lastErr == "" && p.Message != "" && p.Code != "api_retry" && p.Code != "session_recovery" && p.Code != childSyncErrorCode {
				lastErr = p.Message
			}
		case assistantTextKind:
			var payload struct {
				Text         string `json:"text"`
				Done         bool   `json:"done"`
				ParentCallID string `json:"parent_call_id"`
			}
			if err := json.Unmarshal([]byte(ev.Payload), &payload); err != nil {
				continue
			}
			// Streaming deltas (done=false) are partial text; only a consolidated
			// event is the assistant's actual message. A subagent's text (it has a
			// parent_call_id) is a report to the agent, not the session's answer.
			if text == "" && payload.Done && payload.Text != "" && payload.ParentCallID == "" {
				text = payload.Text
			}
		}
	}
	if errored {
		if lastErr == "" {
			lastErr = "the last turn failed"
		}
		return "", lastErr
	}
	return text, ""
}

// SessionResult is sessionResult under a name other packages can write down
// (the MCP get_result tool returns exactly this body).
type SessionResult = sessionResult

// Result is the body of GET /api/runner/sessions/{id}/result, shared with the
// MCP get_result tool. A session that does not exist — or that this principal
// may not see — is the same 404 either way.
func (a *API) Result(ctx context.Context, principal RunnerPrincipal, sessionID string) (SessionResult, *APIError) {
	if _, apiErr := a.requireSessionAccess(ctx, principal, sessionID); apiErr != nil {
		return SessionResult{}, apiErr
	}
	res, err := a.buildSessionResult(ctx, sessionID, desktopViewer(ctx, principal.spawningAccountID()))
	if err != nil {
		return SessionResult{}, apiErrorf(http.StatusNotFound, "session not found")
	}
	// A parent read its child's result: a child that does nothing after this looks finished to
	// the parent's plan check (plansync.go).
	if principal.Kind == sessionDelegateKind && principal.Sub != "" && principal.Sub != sessionID && a.dbPool != nil {
		if err := db.RecordChildResultRead(ctx, a.dbPool, principal.Sub, sessionID); err != nil {
			log.Printf("record child result read %s: %v", sessionID, err)
		}
	}
	return res, nil
}

// HandleRunnerResult serves GET /api/runner/sessions/{id}/result.
func (a *API) HandleRunnerResult(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.authRunner(w, r)
	if !ok {
		return
	}
	ctx, sid := r.Context(), r.PathValue("id")
	row, apiErr := a.requireSessionAccess(ctx, principal, sid)
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	viewer := desktopViewer(ctx, principal.spawningAccountID())
	dc, sessionDC := a.hub.GetDaemon(row.DaemonID), a.hub.FindDaemonForSession(sid)
	visible := a.hub.desktopSessionVisible(ctx, viewer, row)
	res, apiErr := a.Result(ctx, principal, sid)
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	// Build the complete body before taking authority; only bounded local
	// recipient/connection checks and socket delivery belong under the fence.
	raw, err := json.Marshal(res)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session result unavailable")
		return
	}
	raw = append(raw, '\n')
	started := false
	err = a.sessionReadFence(ctx, sid, func(fenced context.Context) error {
		latest, accessErr := a.requireSessionAccess(fenced, principal, sid)
		if accessErr != nil || latest.DaemonID != row.DaemonID ||
			derefOrEmpty(latest.Runtime) != derefOrEmpty(row.Runtime) ||
			derefOrEmpty(latest.SpawningAccountID) != derefOrEmpty(row.SpawningAccountID) ||
			latest.Private != row.Private || a.hub.GetDaemon(row.DaemonID) != dc ||
			a.hub.FindDaemonForSession(sid) != sessionDC ||
			a.hub.desktopSessionVisible(fenced, viewer, latest) != visible {
			return errWorkspaceUnavailable
		}
		if visible && derefOrEmpty(row.Runtime) != runnerRuntimeCluster && dc != nil && a.hub.ownedHostDaemon(fenced, viewer, dc.ID) != dc {
			return errWorkspaceUnavailable
		}
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Content-Type", "application/json")
		var writeErr error
		started, writeErr = writeFencedResponse(fenced, w, http.StatusOK, raw)
		return writeErr
	})
	if err != nil && !started {
		writeError(w, http.StatusConflict, "session source changed; refresh")
	}
}
