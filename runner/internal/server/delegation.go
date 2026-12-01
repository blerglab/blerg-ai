package server

// Sessions start sessions (0.4.0). A running session (the parent) starts, drives and stops other
// sessions (its children) with its owner's approval: on its own desktop daemon, or as cluster pods
// (delegation_cluster.go): always for a parent running in a cluster pod (0.4.3), and on request
// (runtime "cluster") for a desktop parent on an install that has a cluster runtime (0.4.4).
//
// The credential is the parent's own session token and nothing else (delegateParent). It is turned
// into an in-process principal of kind sessionDelegateKind (delegatePrincipal) whose visibility is
// narrowed to the parent's own children (canSee). authRunner never yields that kind, so the runner
// contract and /mcp can never act as a delegate; the principal is built only in delegation*.go
// (TestDelegatePrincipalBuiltOnlyInDelegationFiles). Every start goes through startChild, which
// builds the contract request from the allowlisted childStart and never from a caller's body.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/blerglab/blerg-ai/contracts/childlimits"
	"github.com/blerglab/blerg-ai/runner/internal/db"
	"github.com/blerglab/blerg-ai/runner/internal/protocol"
)

const (
	sessionDelegateKind = "session_delegate" // never produced by authRunner

	delegationRequestTTL    = 10 * time.Minute
	delegationSweepEvery    = 5 * time.Minute
	childrenChangedThrottle = 2 * time.Second
	delegationMaxWait       = 25 * time.Second // long-poll cap, like maxAnswerHold

	maxRunningChildrenPerParent  = childlimits.DefaultParallel
	defaultMaxChildStartsPerHour = childlimits.DefaultStartsPerHour
	maxRunningChildrenPerAccount = 6
	maxStartsPerAccountPerHour   = 60

	delegationPromptExcerpt  = 500      // runes in the event and card
	maxDelegationPromptBytes = 64 << 10 // 413 above this
	maxDelegationTitleRunes  = 200
)

// The children_changed throttle belongs to a later part of the feature; this keeps it referenced
// until then.
var _ = childrenChangedThrottle

var delegationAllowedFields = map[string]bool{
	"engine": true, "model": true, "effort": true, "repo": true, "repos": true, "all_repos": true, "no_repo": true,
	"kind": true, "runtime": true, "title": true, "prompt": true, "keep_running": true, "verbosity": true, "boards": true,
	// base is BLG-501's required --base <branch> for a host Main's explicit --runtime
	// cluster child (design §3.3); meaningless and refused everywhere else.
	"base": true,
}

// The refusals delegateParent and the start path answer with. The CLI shows them as they are.
const (
	msgDelegateDaemonToken  = "use the session's own token"
	msgDelegateBoardToken   = "a board token cannot start sessions"
	msgDelegateOtherSession = "a session's token acts only for its own session"
	msgDelegateEnded        = "the session has ended"
	msgDelegateNoOwner      = "delegation needs a session owned by a person"
	msgDelegateDepth        = "a started session cannot start sessions"
	msgChildrenOnDaemon     = "children run on the parent's desktop daemon"
	msgClusterNotConfigured = "the cluster runtime is not configured"
	msgClusterChildRuntime  = `a cluster parent's children run on the cluster: runtime must be "cluster"`
	msgDelegateDisconnected = "the session's daemon is not connected"
	msgDelegateFields       = "a started session's start carries only the allowlisted fields"
)

// delegateOpts tunes delegateParent for one route. AllowDisconnected admits a parent whose daemon
// is not connected (the returned *DaemonConn is then nil): the child routes that read or stop
// (Task 7) still answer while the laptop sleeps; a start never sets it.
type delegateOpts struct {
	AllowDisconnected bool
}

// delegateParent authenticates a children-route request: the parent's own session token
// (board_tokens row with cap "message" and BoardID == "") or a runtime token, for the path's {id}.
// Refused: the daemon master token (403 "use the session's own token"), a board-scoped (assist)
// token (403 "a board token cannot start sessions"), an agent token or a browser login (401), another
// session's token (403). Then: parent missing → 404; terminal status → 409 "the session has ended";
// SpawningAccountID nil → 403 "delegation needs a session owned by a person"; ParentSessionID set →
// 403 "a started session cannot start sessions"; a cluster parent (onClusterParent) is admitted with
// a nil *DaemonConn while the cluster runtime is configured, else 422 "the cluster runtime is not
// configured"; any other non-workstation session → 422 "children run on the parent's desktop
// daemon"; daemon not connected (a.hub.GetHostDaemon(row.DaemonID)==nil) → 409 "the session's
// daemon is not connected" unless opts.AllowDisconnected. Writes the response itself on failure.
// Logs nothing about the token.
func (a *API) delegateParent(w http.ResponseWriter, r *http.Request, opts delegateOpts) (*db.SessionRow, *DaemonConn, bool) {
	if a.dbPool == nil {
		writeError(w, http.StatusServiceUnavailable, noDatabaseMsg)
		return nil, nil, false
	}
	raw := a.rawBearer(r)
	if raw == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil, nil, false
	}
	if a.isDaemonToken(raw) {
		writeError(w, http.StatusForbidden, msgDelegateDaemonToken)
		return nil, nil, false
	}
	tokenSession, ok := a.delegateTokenSession(w, r, raw)
	if !ok {
		return nil, nil, false
	}
	sid := r.PathValue("id")
	if tokenSession == "" || tokenSession != sid {
		writeError(w, http.StatusForbidden, msgDelegateOtherSession)
		return nil, nil, false
	}
	parent, err := db.GetSession(r.Context(), a.dbPool, sid)
	if err != nil {
		writeDatabaseFailure(w, "check the session", "delegate GetSession", err)
		return nil, nil, false
	}
	if parent == nil {
		writeError(w, http.StatusNotFound, "session not found")
		return nil, nil, false
	}
	if parent.DiscardRequestedAt != nil || terminalSessionStatus(parent.Status) && (!opts.AllowDisconnected || db.TerminallyEnded(parent)) {
		writeError(w, http.StatusConflict, msgDelegateEnded)
		return nil, nil, false
	}
	if derefOrEmpty(parent.SpawningAccountID) == "" {
		writeError(w, http.StatusForbidden, msgDelegateNoOwner)
		return nil, nil, false
	}
	*r = *r.WithContext(withDesktopViewer(r.Context(), a.desktopRecipient(r, derefOrEmpty(parent.SpawningAccountID))))
	if parent.DelegationVia == "person" {
		writeError(w, http.StatusForbidden, msgChannelNoWorkers)
		return nil, nil, false
	}
	if isChildSession(parent) {
		writeError(w, http.StatusForbidden, msgDelegateDepth)
		return nil, nil, false
	}
	if onClusterParent(parent) {
		if a.hub.JobManager() == nil {
			writeError(w, http.StatusUnprocessableEntity, msgClusterNotConfigured)
			return nil, nil, false
		}
		return parent, nil, true
	}
	if !onDesktopDaemon(parent) {
		writeError(w, http.StatusUnprocessableEntity, msgChildrenOnDaemon)
		return nil, nil, false
	}
	dc := a.hub.ownedHostDaemon(r.Context(), derefOrEmpty(parent.SpawningAccountID), parent.DaemonID)
	if dc == nil {
		if a.hub.GetDaemon(parent.DaemonID) != nil {
			// Connected, but not a workstation (a cluster pod's own daemon).
			writeError(w, http.StatusUnprocessableEntity, msgChildrenOnDaemon)
			return nil, nil, false
		}
		if !opts.AllowDisconnected {
			writeError(w, http.StatusConflict, msgDelegateDisconnected)
			return nil, nil, false
		}
	}
	return parent, dc, true
}

// delegateTokenSession resolves a raw session credential to its session: a runtime token, or a
// board_tokens row with no board and the "message" capability (the session's own token). Anything
// else is refused here (the response written), core tokens and the runner key included.
func (a *API) delegateTokenSession(w http.ResponseWriter, r *http.Request, raw string) (string, bool) {
	if runtime, err := db.ValidateRuntimeToken(r.Context(), a.dbPool, raw); err == nil {
		return runtime.SessionID, true
	}
	row, err := db.ValidateBoardToken(r.Context(), a.dbPool, raw)
	if err != nil {
		if errors.Is(err, db.ErrTokenRevoked) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "session token revoked or expired", "code": sessionTokenRevokedCode,
			})
			return "", false
		}
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return "", false
	}
	if row.BoardID != "" {
		writeError(w, http.StatusForbidden, msgDelegateBoardToken)
		return "", false
	}
	for _, c := range row.Capabilities {
		if c == "message" {
			a.slideTokenExpiry(r.Context(), row)
			return row.SessionID, true
		}
	}
	writeError(w, http.StatusForbidden, "forbidden")
	return "", false
}

// isChildSession reports automation delegation. Person-started channels share the
// launch machinery but retain a personal trust class. An automated child never
// starts sessions. Any one automation mark suffices: parent_session_id is SET NULL when the parent row is
// deleted (059), so a kept-running child whose parent is gone is still known by how it was allowed
// and who started it.
// hasCoordinator distinguishes worker question routing from a person's channel.
func hasCoordinator(row *db.SessionRow) bool {
	// Deleting Main clears the parent FK, but does not turn a worker's
	// questions into top-level questions for the person.
	return isChildSession(row)
}

func isChildSession(row *db.SessionRow) bool {
	return row != nil && row.DelegationVia != "person" && (row.ParentSessionID != nil || row.DelegationVia != "" || row.StartedByKind == "session")
}

// isClusterPodWorker is isChildSession's cousin, for exactly one purpose: deciding whether a
// cluster pod gets write-capable git credentials (BLG-460 option B). isChildSession
// deliberately exempts DelegationVia=="person" (a channel) for notification/recovery
// semantics elsewhere (RequireRecoveryReady compensates with its own "|| person" clause) —
// but the standing credential rule has no such exemption: every cluster pod that is not the
// workspace's own top-level Main is read-only, channels included. Use this, not
// isChildSession, for any check that decides whether a pod may hold a write credential or
// attach a write-capable MCP connection, so that rule is the same everywhere it's enforced.
func isClusterPodWorker(row *db.SessionRow) bool {
	return row != nil && (row.ParentSessionID != nil || row.DelegationVia != "" || row.StartedByKind == "session")
}

// onDesktopDaemon reports whether a session runs on a workstation daemon (docker or the bare host),
// whose children run on that same daemon.
func onDesktopDaemon(row *db.SessionRow) bool {
	if row == nil || row.DaemonID == "" || row.DaemonID == clusterDaemonID {
		return false
	}
	return derefOrEmpty(row.Runtime) != runnerRuntimeCluster
}

// onClusterParent reports whether a session runs in a cluster pod, whose children run as cluster
// pods (0.4.3).
//
// The runtime column alone says so. Only the server writes it (InsertClusterSessionAs, and
// SetSessionPosture for its own desktop launches); a daemon's session_started upsert never touches
// it. daemon_id does not: a cluster session is inserted on the placeholder clusterDaemonID, and its
// pod's session_started moves the row to the pod's own ephemeral daemon id (insertSessionAs), so a
// running cluster session is almost never on clusterDaemonID.
func onClusterParent(row *db.SessionRow) bool {
	return row != nil && derefOrEmpty(row.Runtime) == runnerRuntimeCluster
}

// delegationDaemonID is the daemon a session's delegation rows (rules, grants, requests) are keyed
// on: the stable clusterDaemonID for a cluster session, whatever pod currently carries it (a resume
// brings a new pod with a new id), else the session's own desktop daemon.
func delegationDaemonID(row *db.SessionRow) string {
	if onClusterParent(row) {
		return clusterDaemonID
	}
	return row.DaemonID
}

// childDaemonID is the daemon the delegation rows (rules, grants, requests) of a parent's child on
// runtime are keyed on: the stable clusterDaemonID for a child on the cluster (a cluster parent's,
// or a desktop parent's cluster child), else the parent's own (delegationDaemonID). A desktop
// parent's rows are thus in two sets: its desktop's (docker, daemon) and the cluster's.
func childDaemonID(parent *db.SessionRow, runtime string) string {
	if runtime == runnerRuntimeCluster {
		return clusterDaemonID
	}
	return delegationDaemonID(parent)
}

// delegatePrincipal is the in-process principal a parent acts as. Never built from a request body.
// It carries no liveness proof; delegatePrincipalFor and delegateFor add the owner's.
func delegatePrincipal(parent *db.SessionRow) runnerPrincipal {
	return runnerPrincipal{Kind: sessionDelegateKind, Sub: parent.ID,
		OnBehalfOf: derefOrEmpty(parent.SpawningAccountID), Aud: coreAuthAudience, Caps: []string{coreAuthRunnerCap}}
}

// delegatePrincipalFor is delegatePrincipal with, for a cluster parent, the owner's liveness proof
// core needs to release the owner's credentials to a child pod (a start, or a resume of an idle
// child by a message): decidedSid (the browser session of the person who just allowed the start)
// when given, else the parent's recorded launch proof (clusterOwnerProof). A desktop parent's
// delegate carries none: its children run on the owner's own workstation.
func (a *API) delegatePrincipalFor(ctx context.Context, parent *db.SessionRow, decidedSid string) runnerPrincipal {
	return a.delegateFor(ctx, parent, "", decidedSid)
}

// delegateFor is the delegate for a child on runtime: delegatePrincipalFor, plus, for a desktop
// parent's child on the cluster, the same owner proof a cluster parent's delegate carries (the
// decider's sid, else the parent's recorded launch proof). The proof stays in this process: it is
// sent only to core, never to the desktop daemon or the parent agent; a desktop child's delegate
// (docker, daemon) still carries none.
func (a *API) delegateFor(ctx context.Context, parent *db.SessionRow, runtime, decidedSid string) runnerPrincipal {
	p := delegatePrincipal(parent)
	if onClusterParent(parent) || runtime == runnerRuntimeCluster && onDesktopDaemon(parent) {
		p.delegateProof = a.clusterOwnerProof(ctx, parent.ID, decidedSid)
	}
	return p
}

// childStart is the allowlisted start (Task 4 parses it from the body; Task 5 from the stored row).
const msgChannelNoWorkers = "Channels cannot start workers yet. Start a worker from Main."

type childStart struct {
	WorkerKind         string `json:"kind,omitempty"`
	workerKindInferred bool
	channelInput       *channelStart
	channelRestricted  bool
	channelGrant       *ResolvedGrant
	personChannel      bool
	channelPrivate     bool
	channelSid         string
	Repos              []string                    `json:"repos,omitempty"`
	AllRepos           bool                        `json:"all_repos,omitempty"`
	WorkspaceLaunch    string                      `json:"workspace_launch,omitempty"`
	Workspace          *protocol.WorkspaceManifest `json:"-"`
	// Base is BLG-501's required branch for a host Main's explicit --runtime cluster
	// child (design §3.3) — never a default, and meaningless for any other runtime.
	Base string `json:"base,omitempty"`

	// Set only by origin resolution; the child request allowlist rejects caller-supplied provider.
	Provider    string `json:"provider,omitempty"`
	Engine      string `json:"engine"`
	Model       string `json:"model,omitempty"`
	Verbosity   string `json:"verbosity,omitempty"`
	Effort      string `json:"effort,omitempty"`
	Repo        string `json:"repo,omitempty"`
	NoRepo      bool   `json:"no_repo,omitempty"`
	Runtime     string `json:"runtime"` // resolved: "docker" | "daemon" | "cluster"
	Title       string `json:"title"`
	Prompt      string `json:"prompt"`
	KeepRunning bool   `json:"keep_running,omitempty"`
	// Boards are the board levels passed down (child_board_access.go), resolved by the server.
	Boards []childBoard `json:"boards,omitempty"`
}

// startChild starts a child of parent from cs, as the delegate principal, on the parent's own daemon
// or, for a cluster parent or a desktop parent's runtime "cluster" child, on the cluster. via is "rule:<id>" | "grant:<id>" | "request:<id>".
// idemKey is passed to StartSession (scope session_delegate:<parent>). It never sets Env,
// CallbackURL, CallbackSecret, GitURL, AutoStop or Grant. Provider may only come from the server's origin resolver.
func (a *API) startChild(ctx context.Context, parent *db.SessionRow, cs childStart, via, idemKey string) (StartResponse, *APIError) {
	return a.startChildScoped(ctx, parent, cs, via, idemKey, "", "")
}

// startChildScoped is startChild with an idempotency scope: "" is the parent's own
// (session_delegate:<parent>); the server's start of a decided request passes
// delegateDecideScope(parent), the only other scope delegateStartProblem admits, and the decider's
// browser session (decidedSid), which a cluster child's credentials are released against.
func (a *API) startChildScoped(ctx context.Context, parent *db.SessionRow, cs childStart, via, idemKey, scope, decidedSid string) (StartResponse, *APIError) {
	if parent == nil || derefOrEmpty(parent.SpawningAccountID) == "" {
		return StartResponse{}, apiErrorf(http.StatusForbidden, "%s", msgDelegateNoOwner)
	}
	if parent.DelegationVia == "person" {
		return StartResponse{}, apiErrorf(http.StatusForbidden, "%s", msgChannelNoWorkers)
	}
	if isChildSession(parent) {
		return StartResponse{}, apiErrorf(http.StatusForbidden, "%s", msgDelegateDepth)
	}
	if !onDesktopDaemon(parent) && !onClusterParent(parent) {
		return StartResponse{}, apiErrorf(http.StatusUnprocessableEntity, "%s", msgChildrenOnDaemon)
	}
	// Board levels passed down are checked again against the parent's levels now: a start can run
	// later than it was asked (a decided card), and the parent may have been lowered since.
	if apiErr := a.childBoardsProblem(ctx, parent, cs.Boards); apiErr != nil {
		return StartResponse{}, apiErr
	}
	if a.dbPool != nil {
		ws, err := db.GetSessionWorkspace(ctx, a.dbPool, parent.ID)
		if err != nil {
			return StartResponse{}, apiErrorf(409, "parent workspace unavailable")
		}
		if ws != nil && ws.Manifest != nil {
			// BLG-501: a host Main's explicit --runtime cluster child (design §3) takes its
			// own selection path — the pure, no-network half only; a.hostClusterChildWorkspace
			// (startClusterChild's own dispatch) resolves each member's provider repository
			// and checks --base once a session row exists to authorize it against.
			if ws.Manifest.Runtime == "host" && cs.Runtime == runnerRuntimeCluster {
				if apiErr := selectHostClusterChildSelectors(&cs, *ws.Manifest); apiErr != nil {
					return StartResponse{}, apiErr
				}
			} else {
				if ws.Manifest.Runtime == "cluster" {
					if apiErr := selectClusterChild(&cs, *ws.Manifest); apiErr != nil {
						return StartResponse{}, apiErr
					}
				}
				if apiErr := selectWorkspaceChild(&cs, *ws.Manifest); apiErr != nil {
					return StartResponse{}, apiErr
				}
			}
		} else if len(cs.Repos) > 0 || cs.AllRepos {
			return StartResponse{}, apiErrorf(422, "repository member selection requires a workspace parent")
		}
	}
	req := childRunnerRequest(parent, cs, via)
	req.IdemScope = scope
	req.personChannel, req.channelPrivate = cs.personChannel, cs.channelPrivate
	req.Grant = cs.channelGrant
	req.channelInput = cs.channelInput
	req.channelRestricted = cs.channelRestricted
	if cs.personChannel {
		req.Interaction = protocol.InteractionInteractive
	}
	var resp StartResponse
	var apiErr *APIError
	var boundDesktop *DaemonConn
	if cs.Workspace != nil && cs.Workspace.Runtime != "cluster" {
		fenced := ctx
		ws, err := db.GetSessionWorkspace(fenced, a.dbPool, parent.ID)
		dc := a.hub.ownedHostDaemon(fenced, derefOrEmpty(parent.SpawningAccountID), parent.DaemonID)
		if err != nil || ws == nil || ws.Manifest == nil || dc == nil || !dc.WorkspaceCapabilities.Supports(ws.Manifest.Runtime, false) {
			return StartResponse{}, apiErrorf(409, "workspace runtime unavailable")
		}
		boundDesktop = dc
		res, err := a.hub.requestWorkspaceDiscovery(fenced, cs.Workspace.OwnerID, dc, protocol.DiscoverWorkspace{Operation: "bind_child", ParentLaunchGeneration: ws.Manifest.LaunchGeneration, Manifest: cs.Workspace})
		if err != nil || !res.OK {
			return StartResponse{}, apiErrorf(409, "workspace runtime unavailable")
		}
	}
	start := func(fenced context.Context) error {
		if boundDesktop != nil && a.hub.ownedHostDaemon(fenced, cs.Workspace.OwnerID, parent.DaemonID) != boundDesktop {
			return errDiscoveryUnavailable
		}
		p := a.delegateFor(fenced, parent, cs.Runtime, decidedSid)
		if cs.personChannel {
			p.delegateProof = coreProof{SessionID: cs.channelSid}
		}
		resp, apiErr = a.StartSession(fenced, p, req, idemKey)
		return nil
	}
	if cs.Workspace != nil && cs.Workspace.Runtime != "cluster" {
		if err := db.WithDesktopDeliveryFence(ctx, a.dbPool, parent.DaemonID, start); err != nil {
			apiErr = apiErrorf(409, "workspace selection changed or runtime unavailable")
		}
	} else if err := start(ctx); err != nil {
		apiErr = apiErrorf(409, "workspace runtime unavailable")
	}
	if apiErr == nil && len(cs.Boards) > 0 {
		a.seedChildBoards(context.WithoutCancel(ctx), parent, resp.SessionID, cs.Boards)
	}
	return resp, apiErr
}

// delegateStartProblem is the start path's own check of a delegate's request (defense in depth:
// startChild builds only allowlisted requests). A delegate starts only on its parent's pinned
// desktop daemon, explicitly docker or the host, or on the cluster pinned to the cluster's daemon
// (startClusterChild then checks the parent is a cluster or desktop parent), for its own parent, with no
// control channel. Its idempotency scope is its own, or the server's scope for a decided request of
// this parent.
func delegateStartProblem(req runnerStartRequest, p runnerPrincipal) *APIError {
	onCluster := req.Runtime == runnerRuntimeCluster && req.DaemonID == clusterDaemonID
	onDesktop := (req.Runtime == runnerRuntimeDocker || req.Runtime == runnerRuntimeDaemon) && req.DaemonID != "" && req.DaemonID != clusterDaemonID
	if !onCluster && !onDesktop {
		return apiErrorf(http.StatusUnprocessableEntity, "%s", msgChildrenOnDaemon)
	}
	if req.ParentSessionID == "" || req.ParentSessionID != p.Sub || len(req.Env) > 0 || req.CallbackURL != "" ||
		req.CallbackSecret != "" || req.GitURL != "" || (req.Provider != "" && (!onCluster || !req.resolvedRepoProvider)) || req.AutoStop || (req.Grant != nil && !req.personChannel) ||
		req.CronID != "" || req.TargetDaemonID != "" || req.NoOperatorFallback ||
		(req.IdemScope != "" && req.IdemScope != delegateDecideScope(p.Sub) && (!req.personChannel || req.IdemScope != "channel:"+p.Sub)) {
		return apiErrorf(http.StatusUnprocessableEntity, "%s", msgDelegateFields)
	}
	return nil
}

// childParentPrivate reads whether a child's parent is private, so the child is inserted private
// (R24: inherited through the insert, never a later MarkPrivate). A parent that cannot be read
// fails the start.
func (a *API) childParentPrivate(ctx context.Context, parentID string) (bool, *APIError) {
	if parentID == "" || a.dbPool == nil {
		return false, nil
	}
	row, err := db.GetSession(ctx, a.dbPool, parentID)
	if err != nil {
		return false, apiErrorf(http.StatusInternalServerError, "could not read the parent session")
	}
	if row == nil {
		return false, apiErrorf(http.StatusNotFound, "session not found")
	}
	return row.Private, nil
}

// parentLabel is the parent's name in a child's "started by": its title, else its label.
func (a *API) parentLabel(ctx context.Context, parentID string) string {
	if a.dbPool == nil {
		return ""
	}
	row, err := db.GetSession(ctx, a.dbPool, parentID)
	if err != nil || row == nil {
		return ""
	}
	return sessionLabel(derefOrEmpty(row.Title), row.Repo, row.ID)
}

// RegisterDelegationRoutes mounts the children routes (filled in by later tasks). They are not
// part of the agent contract: main.go calls this, never RegisterRunnerContractRoutes.
func (a *API) RegisterDelegationRoutes(mux *http.ServeMux) {
	a.registerDelegationChildRoutes(mux)
	mux.HandleFunc("GET /api/sessions/{id}/child-approval", a.HandleChildApproval)
	mux.HandleFunc("PUT /api/sessions/{id}/child-approval", a.HandleChildApproval)
	mux.HandleFunc("GET /api/sessions/{id}/budget", a.HandleGetSessionBudget)
	mux.HandleFunc("POST /api/sessions/{id}/children", a.HandlePostChildren)
	mux.HandleFunc("GET /api/sessions/{id}/children/models", a.HandleGetChildModels)
	mux.HandleFunc("GET /api/delegation-requests/{id}", a.HandleGetDelegationRequest)
	mux.HandleFunc("POST /api/delegation-requests/{id}/expire", a.HandleExpireDelegationRequest)
	mux.HandleFunc("POST /api/delegation-requests/{id}/decide", a.HandleDecideDelegationRequest)
	mux.HandleFunc("GET /api/delegation-rules", a.HandleGetDelegationRules)
	mux.HandleFunc("POST /api/delegation-rules", a.HandlePostDelegationRule)
	mux.HandleFunc("DELETE /api/delegation-rules/{id}", a.HandleDeleteDelegationRule)
	mux.HandleFunc("POST /api/delegation-grants/{id}/revoke", a.HandleRevokeDelegationGrant)
}
