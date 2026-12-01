package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/blerglab/blerg-ai/board/internal/auth"
	"github.com/blerglab/blerg-ai/board/internal/db"
	"github.com/blerglab/blerg-ai/board/internal/runner"
	"github.com/blerglab/blerg-ai/contracts/identity"
)

// Board automation identity: WHO the sessions a board starts run as.
//
// Every session blerg-board starts — Run board's dispatcher, the quiet-worker
// respawn, reviewer and conflict-worker spawns, standing agents, AND the ones
// a human asks for from the UI (card Run/Discuss, board chat) — reaches the
// runner through one call, startOnRunnerConfigured. Before this, that call carried the
// shared BLERG_RUNNER_KEY, a credential with no account behind it, so a
// cluster session could only use the operator's shared engine credential —
// which a self-service install deliberately does not have, and the session
// died at start with "No Claude credential reached the pod".
//
// Now each board carries an automation token: a blerg-core agent token
// (preset run-sessions) that a board admin minted for THEMSELVES and saved in
// the board's settings, plus the engine to run (claude, codex or hermes). The
// runner resolves the token to its owner (on_behalf_of) and fetches that
// person's own engine credential from core — the path it already takes for any
// agent-token caller. Board never sees the engine credential.
//
// There is no fallback. A board with no token, or a token that is expired or
// revoked, starts nothing and says why; it never quietly reverts to the shared
// key.

// automationAud/automationCap: what an automation token must be — a token the
// runner will accept for a start (runner/internal/server/runner.go's
// coreAuthAudience and coreAuthRunnerCap; core's run-sessions preset).
const (
	automationAud = "blerg-runner"
	automationCap = "session.start"
)

// maxAutomationTokenLen bounds what a PATCH may store: a core agent token is a
// few hundred bytes, and this column is read on every start.
const maxAutomationTokenLen = 8 << 10

// automationHowTo is the one sentence every refusal ends with, so a human
// reading a card comment or a 422 knows exactly what to do.
const automationHowTo = "a board admin can choose Run as me in this board's settings under Automation " +
	"(or save a run-sessions agent token minted in blerg-core Settings → Agent tokens)"

// automationError is a board-level start-identity problem: nothing about the
// card being started, everything about the board's configuration. The
// dispatcher stops the run on one rather than flagging card after card.
type automationError struct{ msg string }

func (e *automationError) Error() string { return e.msg }

// isAutomationErr reports whether a start failed because of the board's
// automation identity: missing or dead locally, or refused by the runner.
func isAutomationErr(err error) bool {
	var ae *automationError
	return errors.As(err, &ae) ||
		errors.Is(err, runner.ErrStartUnauthorized) ||
		errors.Is(err, runner.ErrNoStartIdentity)
}

// automationErrText is what a human is told about an automation failure.
// ErrStartUnauthorized comes from the runner and is re-worded here; the
// others already say what to do.
func automationErrText(err error) string {
	if errors.Is(err, runner.ErrStartUnauthorized) {
		return "the runner refused this board's automation token (expired, revoked, or not a run-sessions token) — " +
			automationHowTo
	}
	return err.Error()
}

// requiresStartIdentity: the configured driver starts sessions under a
// per-call identity. The production driver (runner.BlergRunner) always does.
func (a *API) requiresStartIdentity() bool {
	is, ok := a.runner.Driver.(runner.IdentityStarter)
	return ok && is.RequiresStartIdentity()
}

// tokenProblem turns a verification failure into words. Never includes the
// token.
func tokenProblem(err error) string {
	switch {
	case errors.Is(err, identity.ErrExpired):
		return "it has expired"
	case errors.Is(err, identity.ErrRevoked):
		return "it has been revoked"
	case errors.Is(err, identity.ErrWrongAudience):
		return "it is not a run-sessions token"
	default:
		return "it is not a valid blerg-core agent token"
	}
}

// startIdentity resolves the token a board's sessions start under,
// refusing (automationError) when the board has none or the one it has is
// dead. For a driver that does not take a per-call identity it returns empty
// values and no error.
func (a *API) startIdentity(ctx context.Context, boardID string) (token string, err error) {
	authority, err := a.startAuthority(ctx, boardID)
	return authority.Token, err
}

// Read identity and its owner-selected placement together, so a concurrent settings change
// cannot pair the previous owner's credential with the next owner's desktop.
func (a *API) startAuthority(ctx context.Context, boardID string) (db.BoardAutomation, error) {
	if !a.requiresStartIdentity() {
		return db.BoardAutomation{}, nil
	}
	ba, err := db.GetBoardAutomation(ctx, a.Pool, boardID)
	switch {
	case errors.Is(err, db.ErrAutomationUndecryptable):
		return db.BoardAutomation{}, &automationError{"this board's " + db.ErrAutomationUndecryptable.Error() +
			" in this board's settings under Automation (the encryption key changed or the stored value is damaged): " + automationHowTo}
	case errors.Is(err, db.ErrAutomationKeyMissing):
		return db.BoardAutomation{}, &automationError{"this board's automation token cannot be used: " + db.SecretKeyEnv +
			" is not set on blerg-board, so it cannot decrypt it — the administrator must set the key the token was saved under"}
	case err != nil:
		return db.BoardAutomation{}, err
	}
	if ba.Token == "" {
		return db.BoardAutomation{}, &automationError{"this board has no automation token, so it cannot start sessions: " + automationHowTo}
	}
	// Check it locally first when core is wired: expiry and revocation are
	// known here without a round trip, and "your token expired" is a far
	// better message than the runner's bare 401. A stale revocation list is
	// core's problem, not the token's — let the runner decide that one.
	if a.Auth != nil && a.Auth.Core() != nil {
		if _, verr := a.Auth.VerifyAgentToken(ba.Token, automationAud); verr != nil && !errors.Is(verr, identity.ErrFailClosed) { //nolint:contextcheck // verification is synchronous; only an unknown signing key triggers a bounded (10 s), rate-limited key refresh that must not be canceled by one request
			return db.BoardAutomation{}, &automationError{"this board's automation token can no longer start sessions (" +
				tokenProblem(verr) + "): " + automationHowTo}
		}
	}
	return ba, nil
}

// modelForEngine is a compatibility repair for boards saved before engine
// changes invalidated future model/effort settings. Old Claude defaults must
// not become another engine's CLI arguments. New engine changes clear all
// future overrides transactionally, without guessing from model prefixes.
func modelForEngine(engine, model string) string {
	if engine != "" && engine != db.EngineClaude && strings.HasPrefix(model, "claude") {
		return ""
	}
	return model
}

// startOnRunnerConfigured is the shared launch entry: it resolves current
// automation authority and returns the settings actually sent to the runner.
// Credentials are removed from that metadata before it is returned.
func (a *API) startOnRunnerConfigured(ctx context.Context, boardID string, req runner.StartRequest) (string, runner.StartRequest, error) {
	authority, err := a.startAuthority(ctx, boardID)
	if err != nil {
		return "", runner.StartRequest{}, err
	}
	if req.TargetAccount != "" && a.requiresStartIdentity() && req.TargetAccount != authority.AccountID {
		return "", runner.StartRequest{}, &automationError{"the board's automation owner changed while this run target was being selected; choose where it runs again"}
	}
	snapshots := []db.BoardAutomation{}
	if a.requiresStartIdentity() {
		snapshots = append(snapshots, authority)
	}
	target, err := a.resolveBoardTarget(ctx, boardID, runTarget{Runtime: req.Runtime, DaemonID: req.DaemonID}, snapshots...)
	if err != nil {
		return "", runner.StartRequest{}, err
	}
	// A start nobody placed (no per-run choice, no board target) never lands on a desktop's host.
	chosen := req.Runtime != "" || req.DaemonID != "" || authority.RunRuntime != ""
	if !chosen && !a.requiresStartIdentity() {
		if board, err := db.GetBoard(ctx, a.Pool, boardID); err == nil {
			chosen = board.RunRuntime != ""
		}
	}
	if !chosen {
		switch {
		case target.Runtime == "daemon":
			return "", runner.StartRequest{}, &automationError{msgNoSandbox("this desktop")}
		case target.Runtime == "" && a.defaultRunRuntime() == "daemon":
			target.Runtime = "docker" // the runner never demotes an explicit sandbox to the host
		}
	}
	if target == (runTarget{}) && req.GitURL == "" && bareRepo(req.Repo) {
		if target, err = a.bareRepoTarget(ctx, boardID, req.Repo); err != nil {
			return "", runner.StartRequest{}, err
		}
	}
	if !chosen && target == (runTarget{}) && a.defaultRunRuntime() == "" {
		// Nothing placed this start and nothing will be sent to place it: the runner would choose,
		// possibly a desktop's host. With target inventory, resolveBoardTarget already placed any
		// desktop start in a sandbox, so the runner's choice is the cluster; with none (an older
		// runner) the placement cannot be checked, so refuse.
		options, err := a.discoverRunTargets(ctx, boardID, req.Repo)
		switch {
		case errors.Is(err, runner.ErrUnsupported):
			// a driver with no placement inventory at all (not the production runner)
		case err != nil:
			return "", runner.StartRequest{}, &automationError{"could not check where this board runs; retry after the runner reconnects"}
		case options.Targets == nil:
			return "", runner.StartRequest{}, &automationError{msgNoInventory}
		}
	}
	if target.Runtime == "cluster" && req.GitURL == "" {
		board, err := db.GetBoard(ctx, a.Pool, boardID)
		if err != nil {
			return "", runner.StartRequest{}, err
		}
		if err := a.clusterReposProblem(ctx, board, startRepositoryNames(req)); err != nil {
			return "", runner.StartRequest{}, err
		}
	}
	token, engine := authority.Token, authority.Engine

	req.Runtime, req.DaemonID = target.Runtime, target.DaemonID
	if target.Runtime == "cluster" {
		req.RuntimeTargetID = "cluster"
	} else if target.Runtime != "" {
		req.RuntimeTargetID = ""
	}
	req.Token, req.Engine = token, engine
	model := modelForEngine(engine, req.Model)
	if model != req.Model {
		req.Effort = ""
	}
	req.Model = model
	id, err := a.runner.Driver.Start(ctx, req)
	req.Token = "" // never return authority as launch metadata
	var refused *runner.StartRefusedError
	if errors.As(err, &refused) && strings.HasPrefix(refused.Message, runner.ClusterBareRepoRefusal) {
		err = &automationError{msgBareRepoCluster(req.Repo)}
	}
	return id, req, err
}

// writeStartError answers a failed start for a human-facing endpoint: a
// board-configuration problem is a 422 that says what to fix, anything else is
// the runner's failure (502), as before.
func writeStartError(w http.ResponseWriter, err error) {
	if isAutomationErr(err) {
		writeError(w, http.StatusUnprocessableEntity, automationErrText(err))
		return
	}
	// The runner refused the start for a reason of its own: its words, not the HTTP exchange.
	var refused *runner.StartRefusedError
	if errors.As(err, &refused) {
		writeError(w, http.StatusUnprocessableEntity, refused.Error())
		return
	}
	// Not even an answer (the runner is unreachable): say so plainly; the detail is in the log.
	log.Printf("board start: runner unreachable: %v", err)
	writeError(w, http.StatusBadGateway, "could not reach the runner to start this session; retry in a moment")
}

// checkStartIdentity is the pre-flight a human-facing start runs BEFORE it
// changes anything (claims the card, mints a board token): a board that
// cannot start sessions must not move a card into the work column for a
// session that will never exist. Answers the 422 itself; false = refused.
func (a *API) checkStartIdentity(ctx context.Context, w http.ResponseWriter, boardID string) bool {
	if _, err := a.startIdentity(ctx, boardID); err != nil {
		if isAutomationErr(err) {
			writeStartError(w, err)
		} else {
			writeDBError(w, err)
		}
		return false
	}
	return true
}

// verifyAutomationToken validates a board's new automation token from a PATCH
// (or, for "", a clear) and returns the update to write — it writes nothing,
// so the caller can land it in the same statement as the rest of the PATCH.
// It answers the HTTP error itself and returns false on refusal.
//
// Setting one is a human act and only for yourself: the token must be a live
// run-sessions agent token whose owner (on_behalf_of) is the human making the
// request. Board never mints tokens and never accepts one on someone else's
// behalf — the sessions it starts are attributed to, and billed to, the
// token's owner. Clearing is open to any board admin.
func (a *API) verifyAutomationToken(w http.ResponseWriter, p auth.Principal, raw string) (*db.AutomationTokenUpdate, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return &db.AutomationTokenUpdate{}, true
	}
	if !p.IsHuman() || p.HumanAccountID() == "" {
		writeError(w, http.StatusForbidden,
			"only a signed-in person can set a board's automation token, and it must be their own")
		return nil, false
	}
	if !db.AutomationKeyConfigured() {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error": db.ErrAutomationKeyMissing.Error(), "field": "automation_token",
		})
		return nil, false
	}
	if len(raw) > maxAutomationTokenLen {
		writeError(w, http.StatusUnprocessableEntity, "automation_token is too long to be an agent token")
		return nil, false
	}
	tok, err := a.Auth.VerifyAgentToken(raw, automationAud)
	switch {
	case errors.Is(err, auth.ErrNoCore):
		writeError(w, http.StatusUnprocessableEntity,
			"automation tokens are blerg-core agent tokens, and this board is not connected to blerg-core (BLERG_CORE_URL)")
		return nil, false
	case err != nil:
		writeError(w, http.StatusUnprocessableEntity, fmt.Sprintf(
			"automation_token rejected: %s. Mint a run-sessions agent token in blerg-core Settings → Agent tokens", tokenProblem(err)))
		return nil, false
	case !tok.Has(automationCap):
		writeError(w, http.StatusUnprocessableEntity,
			"automation_token cannot start sessions (it lacks session.start): mint it with the run-sessions preset")
		return nil, false
	case tok.AccountID != p.HumanAccountID():
		writeError(w, http.StatusUnprocessableEntity,
			"automation_token belongs to a different account: mint one for yourself in blerg-core Settings → Agent tokens")
		return nil, false
	}
	exp := tok.ExpiresAt
	return &db.AutomationTokenUpdate{Token: raw, ExpiresAt: &exp, AccountID: tok.AccountID}, true
}

func startRepositoryNames(req runner.StartRequest) []string {
	if len(req.Repositories) == 0 {
		return []string{req.Repo}
	}
	repos := make([]string, len(req.Repositories))
	for i, repo := range req.Repositories {
		repos[i] = repo.Repo
	}
	return repos
}
