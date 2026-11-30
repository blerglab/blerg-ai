package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/blerglab/blerg-ai/contracts/desktopauth"
	"github.com/blerglab/blerg-ai/contracts/failurelog"

	"github.com/blerglab/blerg-ai/runner/internal/clusterworkspace"
	"github.com/blerglab/blerg-ai/runner/internal/db"
	"github.com/blerglab/blerg-ai/runner/internal/protocol"
	"github.com/blerglab/blerg-ai/runner/internal/shellruntime"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
)

var daemonUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	// Allow connections from any origin; the caller controls access via the
	// daemon token.
	CheckOrigin: func(_ *http.Request) bool { return true },
}

// Read limits on the daemon socket (gorilla closes the connection with 1009
// when a frame is larger). Variables only so tests can shrink them.
var (
	// daemonHelloReadLimit bounds daemon_hello, which is read before the
	// token is checked. A worst-case legitimate hello — 2,000 checked-out
	// folders and 1,000 remotes with long names, 500 active sessions, and
	// every engine that can report a list at the full per-engine cap with
	// maximum-length fields — measures ~0.75 MB
	// (TestDaemonReadLimitFitsWorstCaseHello); 4 MiB is well above that.
	daemonHelloReadLimit int64 = 4 << 20
	// daemonMessageReadLimit bounds every later message. It must fit the
	// largest legitimate one: an agent_event carrying a large tool result.
	daemonMessageReadLimit int64 = 64 << 20
)

// envelope is used to peek at the "type" field of an incoming message before
// full decoding.
type envelope struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
}

// runnerBoundSession is the one session a runner pod may speak for. A runner
// pod (mode "runner", named "runner-<session id>" by internal/runner) hosts
// exactly one session, but authenticates with the shared daemon token — so
// without this binding any pod could report status, events or start stages
// for any other session. "" for ordinary daemons, which host many.
func runnerBoundSession(mode, name string) string {
	if mode == "runner" && strings.HasPrefix(name, "runner-") {
		return strings.TrimPrefix(name, "runner-")
	}
	return ""
}

// boundSessionIDs keeps only the ids a daemon may report (see
// runnerBoundSession); ordinary daemons' lists pass through untouched.
func boundSessionIDs(mode, name string, ids []string) []string {
	bound := runnerBoundSession(mode, name)
	if bound == "" {
		return ids
	}
	out := make([]string, 0, 1)
	for _, id := range ids {
		if strings.EqualFold(id, bound) {
			out = append(out, id)
		} else {
			log.Printf("runner %s reported foreign session %s — ignored", name, id)
		}
	}
	return out
}

// newUUID returns a random UUID v4 string.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ServeDaemon returns an http.HandlerFunc that upgrades the connection to
// WebSocket, validates the daemon hello, and registers the daemon with the hub.
func (h *Hub) ServeDaemon(daemonToken string, dbPool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		wsConn, err := daemonUpgrader.Upgrade(w, r, nil)
		if err != nil {
			log.Printf("daemon ws upgrade error: %v", err)
			return
		}

		// Bound every frame the daemon can make the server buffer: the hello
		// tightly (it is read before the token is checked), the rest of the
		// connection at the size of the largest legitimate message.
		wsConn.SetReadLimit(daemonHelloReadLimit)

		// ── Step 1: read the hello message ────────────────────────────────────
		_ = wsConn.SetReadDeadline(time.Now().Add(15 * time.Second))
		_, raw, err := wsConn.ReadMessage()
		if err != nil {
			log.Printf("daemon hello read error: %v", err)
			closeDaemonSocket(wsConn, "hello_read", nil)
			return
		}
		_ = wsConn.SetReadDeadline(time.Time{}) // clear deadline

		var env envelope
		if err := json.Unmarshal(raw, &env); err != nil || env.Type != "daemon_hello" {
			_ = wsConn.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(4400, "expected daemon_hello"))
			closeDaemonSocket(wsConn, "hello_type", nil)
			return
		}

		var hello protocol.DaemonHello
		if err := json.Unmarshal(raw, &hello); err != nil {
			_ = wsConn.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(4400, "malformed daemon_hello"))
			closeDaemonSocket(wsConn, "hello_decode", nil)
			return
		}

		// Normalise name to lowercase so "WSL-DESKTOP" and "wsl-desktop" resolve
		// to the same DB row.
		hello.Name = strings.ToLower(hello.Name)

		// ── Step 2: validate token ─────────────────────────────────────────────
		var runtimeToken db.BoardTokenRow
		var desktop *desktopauth.Binding
		legacy := tokenEqual(hello.Token, daemonToken)
		var legacyRow *db.DesktopRow
		if legacy && hello.Mode != "runner" && dbPool != nil {
			legacyRow, err = db.FindUnownedDesktopByName(r.Context(), dbPool, hello.Name)
			if err != nil {
				_ = wsConn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4401, desktopEnrollmentGuidance), time.Now().Add(time.Second))
				closeDaemonSocket(wsConn, "legacy_lookup", nil)
				return
			}
		}
		err = nil
		switch {
		case strings.HasPrefix(hello.Token, "bdt_"):
			if h.desktopAuthenticate == nil {
				err = errDesktopCredential
			} else {
				var binding desktopauth.Binding
				binding, err = h.desktopAuthenticate(r.Context(), hello.Token)
				if err == nil && (hello.DesktopID != binding.DesktopID || hello.Mode == "runner") {
					err = errDesktopCredential
				}
				if err == nil {
					desktop = &binding
				}
			}
		case legacy:
			if !legacyDesktopAllowed(legacyRow != nil && legacyRow.Compatibility) || hello.DesktopID != "" {
				err = errDesktopCredential
			}
		default:
			runtimeToken, err = db.ValidateRuntimeToken(r.Context(), dbPool, hello.Token)
		}
		if err != nil {
			if legacy && hello.Mode != "runner" && dbPool != nil {
				h.recordLegacyRefusal(r.Context(), dbPool, hello.Name)
			}
			reason := "unauthorized"
			if hello.Mode != "runner" {
				reason = desktopEnrollmentGuidance
			}
			_ = wsConn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(4401, reason))
			closeDaemonSocket(wsConn, "authentication", nil)
			return
		}
		desktopGeneration := newUUID()

		if runtimeToken.ID != "" {
			// The bearer, never self-reported hello metadata, chooses identity.
			hello.Name = "runner-" + runtimeToken.SessionID
			hello.Mode = "runner"
			hello.ReposRoot = "/repos"
		}

		legacyID := ""
		var legacyRevision int64
		scopedLegacy := legacy && hello.Mode != "runner" && h.desktopAuthenticate != nil
		if scopedLegacy {
			if dbPool == nil {
				closeDaemonSocket(wsConn, "legacy_pool", nil)
				return
			}
			old, e := db.FindUnownedDesktopByName(r.Context(), dbPool, hello.Name)
			if e != nil {
				closeDaemonSocket(wsConn, "legacy_identity", nil)
				return
			}
			if old != nil {
				legacyID = old.ID
			} else {
				legacyID = newUUID()
			}
		}

		var attachedReplay func()
		attach := func(ctx context.Context) error {
			// ── Step 3: assign a stable daemon ID ────────────────────────────────
			// Look up by name so reconnecting daemons reuse the same UUID, keeping
			// existing session rows associated with this daemon.
			// The connection outlives the upgrade request, so its work keeps the
			// request's values but not its cancellation.

			daemonID := legacyID
			if desktop != nil {
				daemonID = desktop.DesktopID
			}
			var workspaceRef protocol.WorkspaceRuntimeRef
			if runtimeToken.ID != "" {
				if !hello.WorkBranches {
					row, err := db.GetSession(ctx, dbPool, runtimeToken.SessionID)
					if err != nil || row == nil {
						return db.ErrTokenInvalid
					}
					if !recordedBranchCompatible(row.ID, row.WorkBranch, false) {
						advanceStart(ctx, h, dbPool, row.ID, true, stage(protocol.StageConnect, "", protocol.StageStateDone, "Authenticated pod hello received"), stage("negotiation", "", protocol.StageStateFailed, "Update the agent image to use custom branch names"))
						closeDaemonSocket(wsConn, "branch_negotiation", nil)
						return db.ErrTokenInvalid
					}
				}

				w, e := db.GetSessionWorkspace(ctx, dbPool, runtimeToken.SessionID)
				if e != nil {
					return e
				}
				if w != nil && w.Manifest != nil && protocol.NegotiateWorkspaceCapabilities(h.workspaceCapabilities(), hello.WorkspaceCapabilities).Require(*w.Manifest, false) != nil {
					advanceStart(ctx, h, dbPool, runtimeToken.SessionID, true, stage(protocol.StageConnect, "", protocol.StageStateDone, "Authenticated pod hello received"), stage("negotiation", "", protocol.StageStateFailed, "Server and pod workspace capabilities do not match"))
					closeDaemonSocket(wsConn, "workspace_negotiation", nil)
					return db.ErrTokenInvalid
				}
				if w != nil && w.Manifest != nil {
					generation, _, err := db.GetWorkspaceRuntime(ctx, dbPool, runtimeToken.SessionID)
					if err != nil {
						return err
					}
					if generation > 0 {
						if hello.WorkspaceCapabilities.ManifestVersion != protocol.WorkspaceVersion {
							return db.ErrTokenInvalid
						}
						revoked, err := clusterWorkspaceWorkRevoked(ctx, dbPool, runtimeToken.SessionID)
						if err != nil || revoked {
							return db.ErrTokenInvalid
						}
						workspaceRef = protocol.WorkspaceRuntimeRef{LaunchGeneration: w.Manifest.LaunchGeneration, Generation: generation}
						hello.ReposRoot = clusterworkspace.PublicRoot
					} else if w.Manifest.Kind == "folder" {
						return db.ErrTokenInvalid
					}
				}
				daemonID, err = db.RuntimeDaemonID(ctx, dbPool, runtimeToken.SessionID, runtimeToken.ID)
				if err != nil {
					closeDaemonSocket(wsConn, "runtime_identity", nil)
					return err
				}
			} else if desktop == nil && !scopedLegacy && dbPool != nil {
				existing, err := db.GetDaemonByName(ctx, dbPool, hello.Name)
				if err != nil {
					log.Printf("lookup daemon by name %q: %v", hello.Name, err)
				} else if existing != nil {
					daemonID = existing.ID
				}
			}
			if daemonID == "" {
				daemonID = newUUID()
			}

			// ── Step 4: upsert daemon in Postgres ─────────────────────────────────
			if desktop != nil {
				if db.PendingDesktopBinding(ctx, dbPool, *desktop) {
					pending, e := db.GetDesktopEnrollment(ctx, dbPool, daemonID)
					if e != nil {
						return e
					}
					if e = db.CompleteDesktopEnrollment(ctx, dbPool, daemonID, pending); e != nil {
						return e
					}
				}
				if err := db.BindDesktopConnection(ctx, dbPool, *desktop, hello.Name, hello.Mode, hello.ReposRoot, desktopGeneration); err != nil {
					return err
				}
			}
			if dbPool != nil && desktop == nil {
				if err := db.UpsertDaemon(ctx, dbPool, daemonID, hello.Name, hello.Mode, hello.ReposRoot); err != nil {
					log.Printf("upsert daemon %s: %v", daemonID, err)
				}
			}

			if scopedLegacy {
				var e error
				legacyRevision, e = db.BindLegacyDesktop(ctx, dbPool, daemonID, desktopGeneration)
				if e != nil {
					return e
				}
			}

			if desktop != nil {
				allowed, err := db.DesktopSessionIDs(ctx, dbPool, daemonID, desktop.OwnerID)
				if err != nil {
					return err
				}
				hello.ActiveSessions = desktopSelectedSessions(hello.ActiveSessions, allowed)
				hello.QueuedSessions = desktopSelectedSessions(hello.QueuedSessions, allowed)
				hello.RecoveryRequiredSessions = desktopSelectedSessions(hello.RecoveryRequiredSessions, allowed)
				hello.BackgroundTasks = desktopBackgroundInventory(hello.BackgroundTasks, allowed)
			}

			// The token is accepted and the daemon has its id: say so now, before the
			// reconnect's slower work below (reconcile, kills, token heal, replays), so
			// the daemon does not read a slow attach as an unconfirmed connection.
			negotiated := protocol.NegotiateWorkspaceCapabilities(h.workspaceCapabilities(), hello.WorkspaceCapabilities)
			recoveryCapable := hello.Welcome && hello.RecoveryReady
			if hello.Welcome {
				if err := sendDaemonWelcomeWithShellLink(wsConn, daemonID, hello.Name, runtimeToken.SessionID, negotiated, h.personalShellWelcome(hello.ShellLink, desktop), recoveryCapable); err != nil {
					closeDaemonSocket(wsConn, "welcome_write", nil)
					return err
				}
			}

			// ── Step 5: reconcile active_sessions ───────────────────────────────────────
			// Mark sessions active in the DB but absent from the daemon's list as stopped.
			var stoppedWhileAway []string
			if dbPool != nil {
				var policyErr error
				stoppedWhileAway, policyErr = reconcileSessionsQueuedChecked(ctx, h, dbPool, daemonID,
					boundSessionIDs(hello.Mode, hello.Name, hello.ActiveSessions),
					boundSessionIDs(hello.Mode, hello.Name, hello.QueuedSessions), nil)
				if policyErr != nil {
					return policyErr
				}
				if err := h.delegationDaemonHello(ctx, daemonID); err != nil {
					return err
				}
			}

			// ── Step 6: build DaemonConn and register ─────────────────────────────
			checkedOut := hello.CheckedOutRepos
			if checkedOut == nil {
				checkedOut = []string{}
			}
			dc := &DaemonConn{
				ShellLink: h.personalShellWelcome(hello.ShellLink, desktop),
				Hostname:  hello.Hostname, OSUser: hello.OSUser,
				ConnectedSince: time.Now().UTC(), SourceAddress: r.RemoteAddr,
				DiscoveryVersion: hello.DiscoveryVersion, RepositoryCloneVersion: hello.RepositoryCloneVersion, WorkspaceCapabilities: negotiated,
				DesktopBinding: desktop, DesktopGeneration: desktopGeneration, desktopToken: hello.Token,
				DesktopEnrollment: hello.DesktopEnrollment, Compatibility: legacyRow != nil && legacyRow.Compatibility, LegacyDesktop: scopedLegacy, LegacyRevision: legacyRevision, desktopClose: func() { closeDaemonSocket(wsConn, "desktop_revoked", nil) }, desktopDone: make(chan struct{}),
				BoundSessionID:       runtimeToken.SessionID,
				RuntimeTokenID:       runtimeToken.ID,
				WorkspaceRuntime:     workspaceRef,
				RecoveryReadyCapable: recoveryCapable,
				FixedCommandSteps:    hello.FixedCommandSteps,
				ID:                   daemonID,
				Name:                 hello.Name,
				Mode:                 hello.Mode,
				ReposRoot:            hello.ReposRoot,
				Version:              hello.Version,
				// Room for the bounded hello inventory's required kill/token frames
				// before the write pump starts, plus ordinary concurrent traffic.
				send:         make(chan []byte, max(256, len(stoppedWhileAway)+len(hello.ActiveSessions)+256)),
				shellControl: make(chan []byte, 32),
				shellData:    make(chan []byte, 16),
			}
			dc.SetCheckedOutRepos(checkedOut)
			dc.SetInventoryLimited(hello.RepoInventoryLimited)
			dc.SetRepoOrigins(hello.RepoOrigins, hello.RepoRemotes)
			dc.SetGitProviders(hello.GitProviders)
			dc.SetCloneFrom(hello.CloneFrom)
			dc.SetMCPGateway(hello.MCPGateway)
			dc.SetMCPGatewayViaServer(hello.MCPGatewayViaServer)
			dc.SetSessionTokenFile(hello.SessionTokenFile)
			dc.SetInputReceipts(hello.InputReceipts)
			dc.SetAuthoritativeAnswers(hello.AuthoritativeAnswers)
			dc.liveMu.Lock()
			dc.planNudges = hello.PlanNudges
			dc.usageNotices = hello.UsageNotices
			dc.liveMu.Unlock()
			dc.SetRestrictTools(hello.RestrictTools)
			dc.SetCodexRestricted(hello.CodexRestricted)
			dc.SetSandboxClones(hello.SandboxClones)
			dc.SetWorkBranches(hello.WorkBranches)
			dc.SetPlugins(hello.Plugins)
			dc.SetPluginEngines(hello.PluginEngines)
			dc.PluginPolicy = hello.PluginPolicy
			dc.SetSessionPluginEngines(hello.SessionPluginEngines)
			dc.SetExtensionEngines(hello.PluginCatalogEngines, hello.MCPSignInEngines)
			dc.SetAllowHostCredentialClone(hello.AllowHostCredentialClone)
			dc.SetSandboxAvailable(hello.SandboxAvailable)
			dc.SetHostClaude(hello.ClaudeCLIAvailable, hello.AnthropicKeySet, hello.SandboxClaudeCredential)
			dc.SetAvailableEngines(hello.AvailableEngines)
			dc.SetEngineStatuses(hello.EngineStatuses)
			dc.SetLocalEngines(hello.LocalEngines)
			dc.SetEngineModels(hello.EngineModels)
			if protocol.ValidBackgroundTaskInventory(hello.BackgroundTasks) {
				dc.BackgroundTaskLifetime = hello.BackgroundTasks.Lifetime
			}
			h.Register(dc)
			attached := false
			defer func() { //nolint:contextcheck // Detaching a failed handshake must finish after its runtime-scoped context expires.
				if !attached {
					handleDaemonDisconnect(h, dc, dbPool)
				}
			}()
			if _, pinned := daemonAuthorityPin(dc); !pinned {
				reconcileBackgroundTaskInventory(ctx, h, dbPool, dc, hello.BackgroundTasks)
			}
			// Sessions the daemon still has but that were stopped while it was away: tell it so.
			if !killStoppedSessions(dc, stoppedWhileAway) {
				return errors.New("recovery stop inventory could not be delivered")
			}
			// Their public-route MCP grants are renewed: the daemon is back with them running.
			if dbPool != nil {
				if err := db.RenewPublicMCPGrants(ctx, dbPool, dc.ID, boundSessionIDs(hello.Mode, hello.Name, hello.ActiveSessions)); err != nil {
					log.Printf("daemon %s: %v", dc.ID, err)
				}
			}
			// Which of them have a question open: a session it hosts again after a restart waits for
			// its answer instead of continuing by itself (sessionpaused.go).
			asksSent := sendOpenAsks(ctx, dbPool, dc, boundSessionIDs(hello.Mode, hello.Name, hello.ActiveSessions))
			if recoveryCapable {
				if !asksSent {
					return errors.New("recovery question inventory could not be delivered")
				}
				ids := append(boundSessionIDs(hello.Mode, hello.Name, hello.ActiveSessions), boundSessionIDs(hello.Mode, hello.Name, hello.QueuedSessions)...)
				required := append(boundSessionIDs(hello.Mode, hello.Name, hello.RecoveryRequiredSessions), boundSessionIDs(hello.Mode, hello.Name, hello.QueuedSessions)...)
				if err := queueDelegationRecoveryReady(ctx, h, dbPool, dc, ids, required); err != nil {
					return err
				}
			}
			// Messages typed for its sessions while it was away (daemongrace.go).
			h.deliverHeld(ctx, dc)
			attachedReplay = func() {
				if pin, pinned := daemonAuthorityPin(dc); pinned {
					workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
					start := time.Now()
					err := reconcilePinnedBackgroundHello(workCtx, h, dbPool, dc, pin, hello.BackgroundTasks)
					logHeartbeatReconcileTiming("background", time.Since(start), err)
					cancel()
				}
				scheduleDaemonReplay(ctx, h, dbPool, dc, boundSessionIDs(hello.Mode, hello.Name, hello.ActiveSessions))
			}

			// Store wsConn on the stack so goroutines below close over it.
			conn := wsConn
			conn.SetReadLimit(daemonMessageReadLimit)

			// ── Step 7: start read / write goroutines ─────────────────────────────
			stopLiveness := startDaemonLiveness(conn, daemonPingInterval, daemonPongLease, dc.ID)
			go func() {
				defer stopLiveness()
				daemonWritePump(context.WithoutCancel(ctx), dc, conn, dbPool)
			}()
			go daemonReadPump(h, dc, conn, dbPool) //nolint:gosec,contextcheck // the read pump outlives the upgrade request (hijacked websocket); it ends when the connection closes; contextcheck: a websocket read pump has no request context to inherit; the disconnect cleanup deliberately uses its own
			attached = true
			return nil
		}
		ctx := context.WithoutCancel(r.Context())
		switch {
		case runtimeToken.ID != "":
			err = db.WithRuntimeLaunchFence(ctx, dbPool, runtimeToken.SessionID, func(fenced context.Context) error {
				if e := db.ValidateRuntimeBinding(fenced, dbPool, runtimeToken.SessionID, runtimeToken.ID, false); e != nil {
					return e
				}
				return attach(db.WithRuntimeAuthority(fenced, runtimeToken.ID))
			})
		case desktop != nil:
			if h.desktopAttachContext != nil {
				ctx = h.desktopAttachContext(ctx)
			}
			err = db.WithDesktopFence(ctx, dbPool, desktop.DesktopID, func(fenced context.Context) error {
				observed, err := db.GetDesktop(fenced, dbPool, desktop.DesktopID)
				if err != nil {
					return err
				}
				err = attach(fenced)
				if err != nil && observed != nil {
					h.recordPersonalRefusal(fenced, dbPool, *observed)
				}
				return err
			})
		case scopedLegacy:
			err = db.WithDesktopFence(ctx, dbPool, legacyID, func(fenced context.Context) error {
				current, e := db.GetDesktop(fenced, dbPool, legacyID)
				if e != nil {
					return e
				}
				if current != nil && current.OwnerID != "" {
					return db.ErrDesktopAuthority
				}
				return attach(fenced)
			})
		default:
			err = attach(ctx)
		}
		if err == nil && attachedReplay != nil {
			attachedReplay()
		}
		if err != nil {
			if desktop != nil {
				// Binding may have persisted this attempt's generation before a later
				// attach step failed. Clean it up after releasing the hello fence;
				// pre-bind refusals and live or newer connections remain untouched.
				h.recordDaemonClosed(ctx, &DaemonConn{ID: desktop.DesktopID, DesktopGeneration: desktopGeneration}, dbPool)
			} else if scopedLegacy {
				h.recordDaemonClosed(ctx, &DaemonConn{ID: legacyID, DesktopGeneration: desktopGeneration}, dbPool)
			}
			reason := "unauthorized"
			if hello.Mode != "runner" {
				reason = desktopEnrollmentGuidance
			}
			_ = wsConn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4401, reason), time.Now().Add(time.Second))
			closeDaemonSocket(wsConn, "attach_failed", nil)
		}
	}
}

// sendDaemonWelcome writes the daemon_welcome straight to the socket. It runs
// before the write pump starts, so nothing else writes to conn yet; a session
// pod's welcome carries its bound session, as every message to it does.
func sendDaemonWelcomeWithShellLink(conn *websocket.Conn, daemonID, name, boundSession string, capabilities protocol.WorkspaceCapabilities, link *protocol.ShellLinkWelcome, hold bool) error {
	raw, err := json.Marshal(protocol.DaemonWelcome{ShellLink: link, Type: "daemon_welcome", DaemonID: daemonID, Name: name, SessionID: boundSession, RecoveryHold: hold, PlanNudges: true, WorkspaceFileChunks: true, WorkspaceCapabilities: capabilities})
	if err != nil {
		return err
	}
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	if err := conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		return err
	}
	return conn.SetWriteDeadline(time.Time{})
}

// daemonWritePump drains dc.send and writes outbound messages to the daemon.
func daemonWritePump(parent context.Context, dc *DaemonConn, conn *websocket.Conn, dbPool *pgxpool.Pool) {
	defer func() { closeDaemonSocket(conn, "write_pump_stopped", parent.Err(), dc.ID) }()
	burst := 0
	turn := false
	for {
		msg, ok := nextDaemonFrame(parent, dc, &burst, &turn)
		if !ok {
			return
		}

		if dc.RuntimeTokenID != "" {
			var target envelope
			if json.Unmarshal(msg, &target) != nil || target.SessionID != dc.BoundSessionID {
				continue
			}
		}
		write := func(ctx context.Context) error {
			var outbound envelope
			if json.Unmarshal(msg, &outbound) != nil {
				return errDesktopCredential
			}
			if outbound.Type == "desktop_enroll" && !enrollmentDeliveryCurrent(ctx, dbPool, dc, msg) {
				return nil
			}
			if dc.LegacyDesktop {
				if err := db.ValidateLegacyDesktop(ctx, dbPool, dc.ID, dc.DesktopGeneration, dc.LegacyRevision); err != nil {
					return err
				}
			}
			if dc.DesktopBinding != nil {
				var target envelope
				if json.Unmarshal(msg, &target) != nil {
					return errDesktopCredential
				}
				if target.SessionID != "" && !db.DesktopOwnsSession(ctx, dbPool, dc.ID, dc.DesktopBinding.OwnerID, target.SessionID) {
					return errDesktopCredential
				}
				if !dc.DesktopBinding.ExpiresAt.After(time.Now()) {
					return errDesktopCredential
				}
				if err := db.ValidateDesktopConnection(ctx, dbPool, *dc.DesktopBinding, dc.DesktopGeneration); err != nil {
					return err
				}
			}
			if dc.RuntimeTokenID != "" {
				if err := db.ValidateRuntimeBinding(ctx, dbPool, dc.BoundSessionID, dc.RuntimeTokenID, false); err != nil {
					return err
				}
			}
			// A silent or stalled pod cannot hold launch rotation behind a socket
			// write forever. The authorization check and actual delivery share one
			// epoch fence, so no newer launch can overtake an accepted delivery.
			// Authority bounds admission, not an already-started frame. A context
			// deadline installed on the shared socket poisons Gorilla's writer
			// when it expires, dropping all sessions on this connection.
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := conn.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
				return err
			}
			defer func() { _ = conn.SetWriteDeadline(time.Time{}) }()
			err := conn.WriteMessage(websocket.TextMessage, msg)
			if err != nil {
				return &daemonSocketWriteError{err}
			}
			return nil
		}
		err := withDaemonAuthority(parent, "write_authority", dc.ID, func(completed func()) error {
			deliver := func(ctx context.Context) error {
				err := write(ctx)
				if err == nil {
					completed()
				}
				return err
			}
			switch {
			case dc.RuntimeTokenID != "":
				return db.WithRuntimeLaunchFenceRetry(parent, dbPool, dc.BoundSessionID, deliver)
			case dc.DesktopBinding != nil || dc.LegacyDesktop:
				return db.WithDesktopDeliveryFence(parent, dbPool, dc.ID, deliver)
			default:
				return deliver(parent)
			}
		})
		if err != nil {
			logDaemonSocketFailure("write_or_authority", err, dc.ID)
			return
		}
	}
}

// One bounded socket scheduler: four controls, then an alternating shell-data
// or ordinary agent/file turn. Input/resize cannot fill the revocation FIFO.
func nextDaemonFrame(ctx context.Context, dc *DaemonConn, burst *int, turn *bool) ([]byte, bool) {
	if *burst < 4 {
		select {
		case msg := <-dc.shellControl:
			*burst++
			return msg, true
		default:
		}
	}
	first, second := dc.shellData, dc.send
	if *turn {
		first, second = second, first
	}
	for _, lane := range []chan []byte{first, second} {
		select {
		case msg, ok := <-lane:
			*burst = 0
			*turn = !*turn
			return msg, ok
		default:
		}
	}
	select {
	case <-ctx.Done():
		return nil, false
	case <-dc.desktopDone:
		return nil, false
	case msg := <-dc.shellControl:
		*burst++
		return msg, true
	case msg := <-dc.shellData:
		*burst = 0
		*turn = true
		return msg, true
	case msg, ok := <-dc.send:
		*burst = 0
		*turn = false
		return msg, ok
	}
}

// daemonReadPump reads inbound messages from the daemon, handles heartbeats,
// and cleans up on disconnect.
func daemonReadPump(h *Hub, dc *DaemonConn, conn *websocket.Conn, dbPool *pgxpool.Pool) {
	// Create one context for the lifetime of the read pump rather than
	// allocating a new one on every heartbeat message.
	ctx := context.Background()

	defer func() {
		dc.desktopDoneOnce.Do(func() {
			if dc.desktopDone != nil {
				close(dc.desktopDone)
			}
		})
		closeDaemonSocket(conn, "read_pump_stopped", nil, dc.ID)
		handleDaemonDisconnect(h, dc, dbPool)
	}()

	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			logDaemonSocketFailure("read_closed", err, dc.ID)
			return
		}

		var env envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}
		// Issuer HTTP I/O must not hold the desktop advisory transaction. A
		// slow core used to block explorer delivery and cleanup for this daemon.
		if dc.DesktopBinding != nil && env.Type == "daemon_heartbeat" {
			check, cancel := context.WithTimeout(ctx, 5*time.Second)
			binding, authErr := h.desktopAuthenticate(check, helloTokenForDesktop(dc))
			cancel()
			if authErr != nil {
				logDaemonSocketFailure("read_authority_issuer", authErr, dc.ID)
				if daemonAuthorityTimeout(authErr) || errors.Is(authErr, errDesktopUnavailable) {
					continue
				}
				return
			}
			if binding.TokenID != dc.DesktopBinding.TokenID {
				logDaemonSocketFailure("read_authority_issuer", errDesktopCredential, dc.ID)
				return
			}
		}
		var afterFence func()
		err = withDaemonAuthority(ctx, "read_authority", dc.ID, func(started func()) error {
			handle := func(fenced context.Context) error {
				started()
				if !handleDaemonFrame(fenced, h, dc, dbPool, raw, env, func(work func()) { afterFence = work }) {
					if err := fenced.Err(); err != nil {
						return err
					}
					return db.ErrDesktopAuthority
				}
				return nil
			}
			switch {
			case dc.RuntimeTokenID != "":
				return db.WithRuntimeLaunchFenceRetry(ctx, dbPool, dc.BoundSessionID, handle)
			case dc.LegacyDesktop:
				return db.WithDesktopDeliveryFence(ctx, dbPool, dc.ID, func(fenced context.Context) error {
					if err := db.ValidateLegacyDesktop(fenced, dbPool, dc.ID, dc.DesktopGeneration, dc.LegacyRevision); err != nil {
						return err
					}
					return handle(fenced)
				})
			case dc.DesktopBinding != nil:
				return db.WithDesktopDeliveryFence(ctx, dbPool, dc.ID, func(fenced context.Context) error {
					if !dc.DesktopBinding.ExpiresAt.After(time.Now()) {
						return errDesktopCredential
					}
					if err := db.ValidateDesktopConnection(fenced, dbPool, *dc.DesktopBinding, dc.DesktopGeneration); err != nil {
						return err
					}

					return handle(fenced)
				})
			default:
				return handle(ctx)
			}
		})
		if err == nil && afterFence != nil {
			afterFence()
		}
		if err != nil {
			logDaemonSocketFailure("read_authority", err, dc.ID)
			return
		}
	}
}

// Production callers defer replay until the surrounding authority fence returns.
// Direct callers without a fence can schedule the same bounded work immediately.
func handleDaemonFrame(ctx context.Context, h *Hub, dc *DaemonConn, dbPool *pgxpool.Pool, raw []byte, env envelope, deferWork ...func(func())) bool {
	if dc.DesktopBinding != nil && env.SessionID != "" && !db.DesktopOwnsSession(ctx, dbPool, dc.ID, dc.DesktopBinding.OwnerID, env.SessionID) {
		return false
	}

	if dc.RuntimeTokenID != "" {
		ctx = db.WithRuntimeAuthority(ctx, dc.RuntimeTokenID)
	}
	if dc.RuntimeTokenID != "" {
		if err := db.ValidateRuntimeBinding(ctx, dbPool, dc.BoundSessionID, dc.RuntimeTokenID, env.Type == "daemon_heartbeat"); err != nil {
			return false
		}
		// Global daemon control responses are never a pod capability.
		switch env.Type {
		case "owner_shell_output", "owner_shell_phase", "workspace_explorer_result", "owner_shell_result", "workspace_runtime_prepared", "cluster_workspace_results", "daemon_heartbeat", "session_started", "session_state_changed", "session_ended", "session_paused", "session_meta_changed", "session_output", "agent_event", "session_scrollback", "workspace_file_chunk", "workspace_file_result", "session_origin_result", "progress_origin_result", "commit_result", "plan_input_request":
		default:
			return true
		}
	}
	// A runner pod speaks for its own session only.
	if bound := runnerBoundSession(dc.Mode, dc.Name); bound != "" && env.Type != "daemon_heartbeat" &&
		!strings.EqualFold(env.SessionID, bound) {
		log.Printf("runner %s: dropping %s for foreign session %q", dc.Name, env.Type, env.SessionID)
		return true
	}

	switch env.Type {
	case "desktop_enroll_ack":
		return acknowledgeDesktopEnrollment(ctx, h, dc, raw)
	case "attachment_cleanup":
		if dc.Mode == "runner" || len(raw) > 32768 {
			return true
		}
		var request protocol.AttachmentCleanupRequest
		if json.Unmarshal(raw, &request) != nil || request.RequestID == "" || len(request.RequestID) > 128 || len(request.SessionIDs) > 128 {
			return true
		}
		response := attachmentCleanup(ctx, dbPool, dc.ID, request)
		encoded, _ := json.Marshal(response)
		h.trySendToDaemon(dc, encoded)
		return true
	case "local_workspace_control":
		if len(raw) > 1<<20 || (dc.DesktopBinding == nil && !dc.Compatibility) {
			return false
		}
		var request protocol.LocalWorkspaceControl
		if json.Unmarshal(raw, &request) != nil {
			return false
		}
		response := h.localWorkspaceControl(ctx, dbPool, dc, request)
		encoded, _ := json.Marshal(response)
		h.trySendToDaemon(dc, encoded)
		return true
	case "daemon_shell_hello":
		// This refresh changes shell authority only. It neither replaces the
		// authenticated daemon connection nor pauses its agents.
		if len(raw) > 4096 || dc.DesktopBinding == nil || dc.RuntimeTokenID != "" {
			return refuseKeeperRefresh("unavailable_authority_or_frame_limit")
		}
		var request struct {
			Hello *protocol.ShellLinkHello `json:"shell_hello"`
		}
		if json.Unmarshal(raw, &request) != nil {
			return refuseKeeperRefresh("frame_shape")
		}
		link := h.personalShellWelcome(request.Hello, dc.DesktopBinding)
		if link == nil {
			return refuseKeeperRefresh("shell_authority")
		}
		dc.refreshedShellLink.Store(link)
		reply, _ := json.Marshal(struct {
			Type  string                     `json:"type"`
			Hello *protocol.ShellLinkHello   `json:"shell_hello"`
			Link  *protocol.ShellLinkWelcome `json:"shell_link"`
		}{"daemon_shell_welcome", request.Hello, link})
		if !h.trySendToDaemon(dc, reply) {
			return refuseKeeperRefresh("reply_unavailable")
		}
	case "owner_shell_result", "owner_shell_output", "owner_shell_phase":
		if len(raw) > 32768 {
			return false
		}
		var header struct {
			Version int `json:"version"`
		}
		if json.Unmarshal(raw, &header) != nil {
			return false
		}
		if header.Version == 0 && env.Type == "owner_shell_result" && dc.RuntimeTokenID != "" {
			return dc.deliverClusterWorkspaceReply(ctx, dbPool, raw)
		}
		var frame shellruntime.RPC
		if (header.Version == 1 || header.Version == 2) && json.Unmarshal(raw, &frame) == nil {
			h.deliverShell(dc, frame)
		}
		return true
	case "cluster_workspace_results":
		if len(raw) > 1<<20 {
			return false
		}
		if dc.RuntimeTokenID == "" {
			return true
		}
		var msg struct {
			SessionID string                           `json:"session_id"`
			Results   []protocol.WorkspaceMemberResult `json:"results"`
			Revision  int64                            `json:"revision"`
		}
		if json.Unmarshal(raw, &msg) != nil {
			return true
		}
		if err := persistClusterWorkspaceResults(ctx, dbPool, msg.SessionID, dc.WorkspaceRuntime, msg.Revision, msg.Results); err != nil {
			return false
		}

	case "plan_input_request":
		var req protocol.PlanInputRequest
		if json.Unmarshal(raw, &req) != nil || !protocol.ValidChildBranchID(req.RequestID) || len(req.ClientID) > db.SessionInputMaxClientIDBytes || h.FindDaemonForSession(req.SessionID) != dc || h.planInitialInput == nil {
			return true
		}
		go func() {
			work := func(workCtx context.Context) error {
				if dc.DesktopBinding != nil {
					if err := db.ValidateDesktopConnection(workCtx, dbPool, *dc.DesktopBinding, dc.DesktopGeneration); err != nil {
						return err
					}
				}
				source := req.Source
				if req.ClockOnly {
					source = "clock_metadata"
				}
				frame, _ := json.Marshal(protocol.AgentUserMessage{Type: "agent_user_message", SessionID: req.SessionID, Text: "startup input", Source: source, ClientID: req.ClientID})
				out, finish := h.planInitialInput(dc, frame)
				var in protocol.AgentUserMessage
				_ = json.Unmarshal(out, &in)
				reply, _ := json.Marshal(protocol.PlanInputResult{Type: "plan_input_result", SessionID: req.SessionID, RequestID: req.RequestID, PlanNudge: in.PlanNudge, PersonTime: in.PersonTime})
				sent := h.trySendToDaemon(dc, reply)
				if finish != nil {
					finish(sent)
				}
				return nil
			}
			if dc.DesktopBinding != nil {
				_ = db.WithDesktopDeliveryFence(context.WithoutCancel(ctx), dbPool, dc.ID, work)
			} else {
				_ = work(ctx)
			}
		}()
	case "daemon_heartbeat":
		var hb protocol.DaemonHeartbeat
		hbOK := json.Unmarshal(raw, &hb) == nil
		if hbOK && dc.DesktopBinding != nil {
			allowed, err := db.DesktopSessionIDs(ctx, dbPool, dc.ID, dc.DesktopBinding.OwnerID)
			if err != nil {
				return false
			}
			hb.ActiveSessions = desktopSelectedSessions(hb.ActiveSessions, allowed)
			hb.QueuedSessions = desktopSelectedSessions(hb.QueuedSessions, allowed)
			hb.BackgroundTasks = desktopBackgroundInventory(hb.BackgroundTasks, allowed)
			for id := range hb.SessionStates {
				if !allowed[id] {
					delete(hb.SessionStates, id)
				}
			}
		}
		if hbOK {
			dc.SetSandboxAvailable(hb.SandboxAvailable)
			dc.SetHostClaude(hb.ClaudeCLIAvailable, hb.AnthropicKeySet, hb.SandboxClaudeCredential)
			dc.SetCheckedOutRepos(hb.CheckedOutRepos)
			dc.SetInventoryLimited(hb.RepoInventoryLimited)
			dc.SetRepoOrigins(hb.RepoOrigins, hb.RepoRemotes)
			dc.SetAvailableEngines(hb.AvailableEngines)
			if hb.EngineStatuses != nil {
				dc.SetEngineStatuses(hb.EngineStatuses)
			}
			dc.SetLocalEngines(hb.LocalEngines)
			// Absent = unchanged: the daemon only resends its model
			// lists when one changed.
			if hb.EngineModels != nil {
				dc.SetEngineModels(hb.EngineModels)
			}
		}
		// Serialize only ownership-sensitive reconciliation with replacement and
		// work writes for this daemon. Token healing and replay run after release.
		unlock := h.lockDaemonWork(dc.ID)
		if current := h.GetDaemon(dc.ID); current != dc && (current != nil || dc.workRegistered) {
			unlock()
			return true
		}
		// This update also writes daemon metadata in Postgres, so a replaced
		// socket must not perform it outside the ownership fence.
		if hbOK && hb.ReposRoot != "" && dc.RuntimeTokenID == "" {
			previousRoot := dc.CurrentReposRoot()
			applyReposRoot(ctx, dbPool, dc, hb.ReposRoot)
			if previousRoot != dc.CurrentReposRoot() {
				h.abandonWorkspaceDiscoveryRequests(dc)
				h.broadcastOwnedDesktop(dc, func() any { return map[string]string{"type": "desktop_sources_changed", "desktop_id": dc.ID} }) //nolint:contextcheck // bounded owner-only invalidation is independent of a heartbeat
			}
		}
		if pin, pinned := daemonAuthorityPin(dc); pinned && dbPool != nil && hbOK {
			reported := boundSessionIDs(dc.Mode, dc.Name, hb.ActiveSessions)
			queued := boundSessionIDs(dc.Mode, dc.Name, hb.QueuedSessions)
			for _, id := range append(append([]string(nil), reported...), queued...) {
				h.SetSessionOwner(id, dc.ID)
			}
			if _, err := db.TouchPinnedDaemon(ctx, dbPool, pin); err != nil {
				logHeartbeatReconcileTiming("status_update", 0, err)
			}
			unlock()
			work := func() { reconcilePinnedHeartbeat(ctx, h, dbPool, dc, pin, hb, reported, queued) }
			if len(deferWork) > 0 {
				deferWork[0](work)
			} else {
				work()
			}
			break
		}
		var changes []db.BackgroundTaskReconciliation
		var stopped, reported []string
		if dbPool != nil {
			if err := db.SetDaemonStatus(ctx, dbPool, dc.ID, "connected"); err != nil {
				log.Printf("heartbeat update %s: %v", dc.ID, err)
			}
			if hbOK {
				changes = reconcileBackgroundTaskInventoryLocked(ctx, h, dbPool, dc, hb.BackgroundTasks)
				reported = boundSessionIDs(dc.Mode, dc.Name, hb.ActiveSessions)
				queued := boundSessionIDs(dc.Mode, dc.Name, hb.QueuedSessions)
				stopped = reconcileSessionsQueued(ctx, h, dbPool, dc.ID, reported, queued, hb.SessionStates)
			}
		}
		unlock()
		publishBackgroundTaskReconciliation(ctx, h, dbPool, changes)
		if dbPool != nil && hbOK {
			killStoppedSessions(dc, stopped)
			work := func() { scheduleDaemonReplay(ctx, h, dbPool, dc, reported) }
			if len(deferWork) > 0 {
				deferWork[0](work)
			} else {
				work() // direct callers have no outer authority fence
			}
		}

	case "workspace_discovery_result":
		if len(raw) > 1<<20 {
			return false
		}
		var res protocol.WorkspaceDiscoveryResult
		if json.Unmarshal(raw, &res) == nil {
			h.deliverWorkspaceDiscovery(dc, res)
		}
	case "session_origin_result":
		if len(raw) <= 512 {
			var msg protocol.SessionOriginResult
			if json.Unmarshal(raw, &msg) == nil {
				h.deliverSessionOriginResult(dc, msg)
			}
		}
	case "session_plugins_result":
		if len(raw) > 32<<10 {
			return true
		}
		var msg protocol.SessionPluginsResult
		if json.Unmarshal(raw, &msg) == nil {
			handleSessionPluginsResult(ctx, h, dbPool, dc, msg)
		}
	case "progress_origin_result":
		if len(raw) > 4096 {
			return true
		}
		var msg protocol.ProgressOriginResult
		if json.Unmarshal(raw, &msg) == nil {
			h.deliverProgressOriginResult(dc, msg)
		}
	case "workspace_storage_result":
		if len(raw) <= 256<<10 {
			h.deliverExtResult(dc, env.Type, raw)
		} else {
			failurelog.Default.Event("storage:result_frame_too_large", slog.LevelWarn, "component", "server", "operation", "release_storage", "cause", "result_frame_too_large", "bytes", len(raw))
		}
	case "plugin_catalog_result":
		if len(raw) > protocol.CatalogResultMaxFrame {
			return true
		}
		h.deliverExtResult(dc, env.Type, raw)
	case "mcp_sign_in_result":
		if len(raw) > 16<<10 {
			return true
		}
		h.deliverExtResult(dc, env.Type, raw)
	case "commit_result":
		if len(raw) > commitResultMaxFrame {
			return true
		}
		var msg protocol.CommitResult
		if json.Unmarshal(raw, &msg) == nil {
			h.deliverCommitResult(dc, msg)
		}
	case "workspace_runtime_prepared":
		if len(raw) > 16384 {
			return true
		}
		var msg protocol.WorkspaceRuntimePrepared
		if json.Unmarshal(raw, &msg) == nil {
			if dc.RuntimeTokenID != "" {
				ref := dc.WorkspaceRuntime
				if ref.Generation == 0 {
					ref, _ = dc.authorizedWorkspaceRuntime(msg.SessionID)
				}
				if persistClusterWorkspacePrepared(ctx, dbPool, dc.BoundSessionID, ref, raw) != nil {
					return false
				}
				dc.AuthorizeWorkspaceRuntime(msg.SessionID, ref)
			} else {
				h.bindPreparedWorkspaceRuntime(ctx, dbPool, dc, msg)
			}
		}
	case "workspace_explorer_result":
		if dc.RuntimeTokenID != "" && !dc.deliverClusterWorkspaceReply(ctx, dbPool, raw) {
			return false
		}
		if len(raw) > protocol.WorkspaceExplorerReplyBytes {
			return true
		}
		var msg protocol.WorkspaceExplorerResult
		if json.Unmarshal(raw, &msg) == nil {
			h.deliverWorkspaceExplorerResult(dc, msg)
		}
	case "workspace_file_chunk":
		if len(raw) > workspaceFileMaxChunkFrame {
			return true
		}
		var msg protocol.WorkspaceFileChunk
		if json.Unmarshal(raw, &msg) == nil {
			h.collectWorkspaceFileChunk(dc, msg)
		}
	case "workspace_file_result":
		if len(raw) > workspaceFileMaxFrame {
			return true
		}
		var msg protocol.WorkspaceFileResult
		if json.Unmarshal(raw, &msg) == nil {
			h.deliverWorkspaceFileResult(dc, msg)
		}

	case "engine_check_result":
		var msg protocol.EngineCheckResult
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed engine_check_result: %v", dc.ID, err)
			return true
		}
		h.handleEngineCheckResult(dc, msg)

	case "worker_priority_result":
		var msg protocol.WorkerPriorityResult
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("worker priority reply: invalid JSON")
			return true
		}
		h.deliverWorkerPriorityResult(dc, msg)

	case "repos_root_result":
		var msg protocol.ReposRootResult
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed repos_root_result: %v", dc.ID, err)
			return true
		}
		handleReposRootResult(ctx, h, dbPool, dc, msg)

	case "session_token_result":
		var msg protocol.SessionTokenResult
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed session_token_result: %v", dc.ID, err)
			return true
		}
		handleSessionTokenResult(ctx, h, dbPool, msg)

	case "session_started":
		var msg protocol.SessionStarted
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed session_started: %v", dc.ID, err)
			return true
		}
		if dc.RuntimeTokenID != "" {
			var scopeErr error
			msg.Repo, msg.ProjectPath, scopeErr = db.RuntimeScope(ctx, dbPool, dc.BoundSessionID, dc.RuntimeTokenID)
			if scopeErr != nil {
				return false
			}
		}
		HandleSessionStarted(ctx, h, dbPool, dc.ID, msg)

	case "session_state_changed":
		var msg protocol.SessionStateChanged
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed session_state_changed: %v", dc.ID, err)
			return true
		}
		if pin, pinned := daemonAuthorityPin(dc); pinned && dbPool != nil {
			work := func() { applyPinnedStateFrame(ctx, h, dbPool, pin, msg) }
			if len(deferWork) > 0 {
				deferWork[0](work)
			} else {
				work()
			}
			break
		}
		if err := HandleSessionStateChanged(ctx, h, dbPool, msg); err != nil {
			log.Printf("daemon %s session_state_changed %s: %v", dc.ID, msg.SessionID, err)
		}

	case "session_ended":
		var msg protocol.SessionEnded
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed session_ended: %v", dc.ID, err)
			return true
		}
		if !daemonHostsSession(ctx, dbPool, dc, msg.SessionID) {
			log.Printf("daemon %s: session_ended for a session it does not host (%s) — ignored", dc.ID, msg.SessionID)
			return true
		}
		if dc.RuntimeTokenID != "" && len(msg.WorkspaceResults) > 0 {
			var header struct {
				Revision int64  `json:"workspace_revision"`
				StopID   string `json:"workspace_stop_id"`
			}
			if json.Unmarshal(raw, &header) != nil {
				return false
			}
			if header.StopID != "" {
				// A matching final report and its durable seal commit before
				// waking the cleanup coordinator. Stale revisions cannot ack.
				return dc.acknowledgeClusterStop(ctx, dbPool, msg.SessionID, header.StopID, dc.WorkspaceRuntime, header.Revision, msg.WorkspaceResults)
			}
			if persistClusterWorkspaceResults(ctx, dbPool, msg.SessionID, dc.WorkspaceRuntime, header.Revision, msg.WorkspaceResults) != nil {
				return false
			}
		}
		if dc.DesktopBinding != nil || dc.Compatibility {
			var err error
			ctx, err = localWorkspaceTerminalContext(ctx, dbPool, msg.SessionID, msg)
			if err != nil {
				return true
			}
		}
		HandleSessionEnded(ctx, h, dbPool, msg)

	case "session_paused":
		var msg protocol.SessionPaused
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed session_paused: %v", dc.ID, err)
			return true
		}
		handleSessionPaused(ctx, h, dbPool, dc, msg)

	case "session_meta_changed":
		var msg protocol.SessionMetaChanged
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed session_meta_changed: %v", dc.ID, err)
			return true
		}
		HandleSessionMetaChanged(ctx, h, dbPool, msg)

	case "session_output":
		var msg protocol.SessionOutput
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed session_output: %v", dc.ID, err)
			return true
		}
		HandleSessionOutput(ctx, h, dbPool, msg)

	case "agent_event":
		var msg protocol.AgentEvent
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed agent_event: %v", dc.ID, err)
			return true
		}
		if msg.Transient && msg.Kind != protocol.MCPStatusKind && msg.Kind != protocol.PlanUpdatedKind && msg.Kind != protocol.ProgressUpdatedKind && msg.Kind != protocol.UsageUpdatedKind && msg.Kind != backgroundStartedKind && msg.Kind != backgroundDoneKind && msg.Kind != "subagent_started" && msg.Kind != "subagent_update" && msg.Kind != "subagent_done" {
			// Streaming deltas: fan out only — no DB, no ack.
			h.FanOutSessionOutput(msg.SessionID, raw)
			return true
		}
		HandleAgentEvent(ctx, h, dbPool, dc, msg)

	case "usage_limits":
		var msg protocol.UsageLimits
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed usage_limits: %v", dc.ID, err)
			return true
		}
		handleUsageLimits(h, dc, msg) //nolint:contextcheck // broadcasts have independent bounded delivery checks and outlive this request

	case "session_scrollback":
		var msg protocol.SessionScrollback
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("daemon %s malformed session_scrollback: %v", dc.ID, err)
			return true
		}
		// Snapshot, not part of the stream — fan out to subscribers only, no
		// DB recording. (FanOutSessionOutput is a generic subscriber fan-out.)
		if data, err := json.Marshal(msg); err == nil {
			h.FanOutSessionOutput(msg.SessionID, data)
		}

	default:
		log.Printf("daemon %s unknown message type: %s", dc.ID, env.Type)
	}
	return true

}

func refuseKeeperRefresh(cause string) bool {
	failurelog.Default.Event("shell_keeper.refresh_refused", slog.LevelError, "cause", cause)
	return true // shell refusal never closes the agent stream
}

// isActiveStatus reports whether a session status represents a live session.
func isActiveStatus(status string) bool {
	return status == "running" || status == "idle" || status == "waiting" || status == "starting"
}

// revokeSessionTokens revokes a session's credentials (per-session messaging
// token, assist board token) at a genuinely final end — one after which the
// session's process will never run again: the daemon's session_ended, a
// user-requested delete of a session no daemon owns, the assist abort, and
// reconcile finding a session the daemon no longer knows about. Not on a
// daemon disconnect (the session usually resumes). Best-effort, logged.
func revokeSessionTokens(ctx context.Context, dbPool *pgxpool.Pool, sessionID, why string) {
	if dbPool == nil {
		return
	}
	if err := db.RevokeBoardTokensForSession(ctx, dbPool, sessionID); err != nil {
		log.Printf("revoke tokens %s (%s): %v", sessionID, why, err)
	}
	// The MCP gateway tokens (mcpstart.go) die with the session's other credentials.
	revokeSessionGrants(ctx, dbPool, sessionID, why)
}

// reconcileDesiredStatus computes the status a session should have, given the
// daemon's heartbeat report. It returns (status, true) if the session must be
// updated, or ("", false) to leave it unchanged.
//
//   - Not reported but active in DB → the daemon no longer owns it → "stopped".
//   - Not reported and already terminal → no change.
//   - Reported with a detector state (running/idle/waiting) → adopt it. This is
//     what self-heals a dropped state change: the daemon re-asserts the truth
//     every heartbeat and the server converges to it.
//   - Reported without a usable detector state → revive a terminal session to
//     "running", otherwise keep the current active status (don't clobber a
//     known idle/waiting just because the detector hasn't reported yet).
func reconcileDesiredStatus(current string, reported bool, reportedState string) (string, bool) {
	if !reported {
		if isActiveStatus(current) {
			return "stopped", true
		}
		return "", false
	}
	desired := "running"
	if isActiveStatus(reportedState) {
		desired = reportedState
	} else if isActiveStatus(current) {
		desired = current
	}
	if desired == current {
		return "", false
	}
	return desired, true
}

// setSessionStatus authoritatively updates a session's status: it writes the DB,
// appends a state_change event, and broadcasts to browsers. Unlike
// HandleSessionStateChanged it does not enforce the transition state machine —
// it is used by reconciliation and disconnect handling, which are authoritative
// about session liveness (e.g. reviving a session out of a terminal state when
// its daemon reconnects).
// final says whether this write is the session's real end, and so whether it
// may fire the completion webhook. It is NOT the same question as "is the
// status terminal": a daemon WS drop marks a desktop session "error" and
// reconcileSessions revives it minutes later when the daemon reattaches, so
// notifying there would report a completion for a session that is still going
// — and, because delivery is claimed once per session, would burn the one
// delivery the caller was promised. Only writes that genuinely end a session
// (reconcile's "stopped", the orphan cleanup) pass true.
func setSessionStatus(ctx context.Context, h *Hub, dbPool *pgxpool.Pool, sessionID, status string, endedAt *time.Time, message *string, final bool) { //nolint:unparam // final is a deliberate decision at each call site (see above); no current caller ends a session through this path
	setSessionStatusEnd(ctx, h, dbPool, sessionID, status, endedAt, message, final, db.SessionEnd{})
}

// setSessionStatusEnd is setSessionStatus for a write that ends the session
// and knows why: end (non-zero) is recorded with the status in one statement,
// first write wins (db.EndSessionStatus). A zero end is exactly
// setSessionStatus. Any live status clears an earlier attribution — a session
// the daemon reports alive again has not ended, whatever was recorded before.
func setSessionStatusEnd(ctx context.Context, h *Hub, dbPool *pgxpool.Pool, sessionID, status string, endedAt *time.Time, message *string, final bool, end db.SessionEnd) {
	var err error
	if end.Reason != "" {
		err = db.EndSessionStatus(ctx, dbPool, sessionID, status, endedAt, end)
	} else {
		err = db.UpdateSessionStatusGuarded(ctx, dbPool, sessionID, status, endedAt)
	}
	if errors.Is(err, db.ErrDelegationEnded) {
		_ = endOrphanedSession(ctx, h, dbPool, sessionID, h.FindDaemonForSession(sessionID))
		return
	}
	if err != nil {
		log.Printf("setSessionStatus %s → %s: %v", sessionID, status, err)
		return
	}
	if status != "idle" {
		h.CancelIdleNotice(sessionID) // stopped, lost or revived busy: no idle notice is owed (notices.go)
	}
	// A revive into a live status drops the end attribution inside
	// UpdateSessionStatus's own statement (migration 018) — not here, where a
	// session_ended landing between two writes would lose its reason.
	// Any transition away from "error" must drop the stale reason — a
	// revived session (e.g. reconcileSessions healing a transient disconnect
	// back to "running") is no longer explained by whatever failed before.
	// This is the one place that clears it so every consumer (session card,
	// SessionDetail, Task 15's status endpoint) reads a reason only while the
	// session is actually in "error".
	if status != "error" {
		if err := db.ClearSessionError(ctx, dbPool, sessionID); err != nil {
			log.Printf("ClearSessionError %s: %v", sessionID, err)
		}
		// The same transition is what "the daemon came back" looks like:
		// reconcileSessions revives the session to running/idle/waiting, so
		// the lost-daemon marker must go with the stale error, or the sweep
		// that finalises abandoned sessions would later end a live one.
		if err := db.ClearSessionDaemonLost(ctx, dbPool, sessionID); err != nil {
			log.Printf("ClearSessionDaemonLost %s: %v", sessionID, err)
		}
	}
	// A start still in progress in this process ends here too (tracker-only:
	// this is a hot path, so no history lookup).
	if isLiveStatus(status) {
		markStartReady(ctx, h, dbPool, sessionID, false)
	} else if status == "error" || status == "stopped" {
		reason := "The session ended before it was ready"
		if message != nil && *message != "" {
			reason = *message
		}
		failStart(ctx, h, dbPool, sessionID, reason, "")
	}
	// Deliberately no token revocation here: a status written through this
	// helper is not necessarily final. handleDaemonDisconnect marks sessions
	// "error" on any WS drop (laptop sleep, network blip, daemon restart),
	// and on reconnect the daemon reattaches the still-running pane and
	// reconcileSessions revives the row — the process keeps the token it was
	// spawned with, so revoking on that transition would 401 every later
	// `blerg-runner ask`. Callers that know an end is final revoke
	// themselves (revokeSessionTokens).
	data, _ := json.Marshal(map[string]string{"status": status})
	if err := db.AppendSessionEvent(ctx, dbPool, sessionID, "state_change", string(data), 0); err != nil {
		log.Printf("setSessionStatus append %s: %v", sessionID, err)
	}
	// Read the current unread value from the DB so reconcile/disconnect broadcasts
	// never accidentally clear a session's unread badge. UpdateSessionStatus does
	// not touch the unread column, so the stored value is still authoritative.
	var unread bool
	var shown sessionEnd
	if row, err := db.GetSession(ctx, dbPool, sessionID); err != nil {
		log.Printf("setSessionStatus getSession %s: %v", sessionID, err)
	} else if row != nil {
		unread = row.Unread
		shown = rowEnd(row)
	}
	// Reconciliation can also be how a session ends — a session its daemon no
	// longer reports is "stopped" for good — so a final terminal write owes
	// the broker a webhook too.
	if final && terminalSessionStatus(status) {
		failPendingSessionInputs(ctx, h, dbPool, sessionID)
		h.NotifyCompletion(sessionID)
	}
	broadcastWithEnd(h, shown, func(endReason string, endedBy *protocol.EndedBy) any { //nolint:contextcheck // broadcasts have independent bounded delivery checks and outlive this request
		return protocol.SessionStateChanged{
			Type:      "session_state_changed",
			SessionID: sessionID,
			Status:    status,
			Message:   message,
			Unread:    unread,
			EndReason: endReason,
			EndedBy:   endedBy,
		}

	})
}

// reconcileSessions makes the server's view of daemonID's sessions match the
// daemon's reported active set. It always (re)asserts hub ownership for reported
// sessions so input/kill routing works after a reconnect or server restart —
// recovered agent sessions never re-send session_started. Sessions active in the DB
// but absent from the report are stopped; sessions the daemon reports alive but
// the DB has in a terminal state (e.g. errored by a transient disconnect) are
// revived, because the daemon is authoritative about what is actually running.
//
// With one exception, which is what it returns: a session that was STOPPED — by its person, by
// its own agent, or by auto-stop — is not revived by a daemon that still reports it. That
// happens when the stop was made while the daemon was away (a daemon restart brings its agent
// sessions back from their recovery records): nobody
// could tell the daemon then. The ids are returned for the caller to send kill_session for
// (killStoppedSessions), since during a hello the connection is not registered yet.
func reconcileSessions(ctx context.Context, h *Hub, dbPool *pgxpool.Pool, daemonID string, activeSessions []string, states map[string]string) (stopped []string) {
	return reconcileSessionsQueued(ctx, h, dbPool, daemonID, activeSessions, nil, states)
}

// reconcileSessionsQueued is reconcileSessions that also knows the daemon's
// queued spawns (DaemonHello.QueuedSessions): a session waiting in the
// daemon's queue is alive however long it waits, so it is left exactly as it
// is — not stopped, its credentials kept, no completion fired. Its ownership
// is asserted so a kill reaches it. (unreportedGrace remains the backstop for
// a daemon too old to report its queue.)
func reconcileSessionsQueued(ctx context.Context, h *Hub, dbPool *pgxpool.Pool, daemonID string, activeSessions, queuedSessions []string, states map[string]string) (stopped []string) {
	stopped, err := reconcileSessionsQueuedChecked(ctx, h, dbPool, daemonID, activeSessions, queuedSessions, states)
	if err != nil {
		log.Printf("reconcile sessions for daemon %s: recovery policy failed", daemonID)
	}
	return stopped
}

func reconcileSessionsQueuedChecked(ctx context.Context, h *Hub, dbPool *pgxpool.Pool, daemonID string, activeSessions, queuedSessions []string, states map[string]string) (stopped []string, policyErr error) {
	active := make(map[string]struct{}, len(activeSessions))
	for _, id := range activeSessions {
		active[id] = struct{}{}
		h.SetSessionOwner(id, daemonID)
	}
	queued := make(map[string]struct{}, len(queuedSessions))
	for _, id := range queuedSessions {
		queued[id] = struct{}{}
		h.SetSessionOwner(id, daemonID)
	}

	sessions, err := db.ListSessionsByDaemon(ctx, dbPool, daemonID)
	if err != nil {
		log.Printf("reconcile sessions for daemon %s: %v", daemonID, err)
		return nil, err
	}
	desktop, err := db.GetDesktop(ctx, dbPool, daemonID)
	if err != nil {
		return nil, err
	}
	reportedIDs := append(append([]string(nil), activeSessions...), queuedSessions...)
	orphans, err := db.OrphanedChildren(ctx, dbPool, reportedIDs)
	if err != nil {
		return nil, err
	}
	orphaned := make(map[string]bool, len(orphans))
	for _, id := range orphans {
		if err := endOrphanedSession(ctx, h, dbPool, id, nil); err != nil {
			return stopped, err
		}
		orphaned[id] = true
		stopped = append(stopped, id)
	}
	now := time.Now()
	for _, s := range sessions {
		if desktop != nil && desktop.OwnerID != "" && (s.SpawningAccountID == nil || *s.SpawningAccountID != desktop.OwnerID) {
			continue
		}
		_, reported := active[s.ID]
		_, waiting := queued[s.ID]
		if orphaned[s.ID] {
			continue
		}
		if (reported || waiting) && stoppedForGood(s.Status, s.EndReason) {
			log.Printf("reconcile: daemon %s still reports session %s, which was stopped (%s) — not revived, kill sent", daemonID, s.ID, *s.EndReason)
			stopped = append(stopped, s.ID)
			continue
		}
		// A session the daemon still reports alive, long after a stop was
		// requested for it, did not stop: drop the pending attribution so a
		// later, unrelated ending is not blamed on that request. Its status
		// may never change, so this cannot wait for a transition.
		if reported && s.EndReason != nil && !terminalSessionStatus(s.Status) {
			if _, err := db.ExpirePendingSessionEnd(ctx, dbPool, s.ID); err != nil {
				log.Printf("reconcile %s: expire pending end: %v", s.ID, err)
			}
		}
		// A session made moments ago that the daemon does not list yet is most
		// likely still in its spawn queue (a clone, plugins): the daemon lists
		// a session only once it runs. Reading it as lost would stop it and
		// revoke the token it is about to start with.
		if _, waiting := queued[s.ID]; waiting && !reported {
			continue
		}
		if !reported && isActiveStatus(s.Status) && now.Sub(s.StartedAt) < unreportedGrace {
			continue
		}
		desired, change := reconcileDesiredStatus(s.Status, reported, states[s.ID])
		if !change {
			continue
		}
		var endedAt *time.Time
		var end db.SessionEnd
		if desired == "stopped" {
			// The daemon is connected and does not report this session: its
			// process is gone for good, so its credentials go with it.
			endedAt = &now
			end = systemEnd(db.EndReasonDaemonUnreported)
			revokeSessionTokens(ctx, dbPool, s.ID, "reconcile: unreported by daemon")
		}
		setSessionStatusEnd(ctx, h, dbPool, s.ID, desired, endedAt, nil, desired == "stopped", end)
	}
	return stopped, nil
}

// daemonHostsSession reports whether dc may end sessionID: the session's row names dc as its
// daemon. A runner pod is already held to its one session (runnerBoundSession) and a runtime-token
// connection to its binding, so either passes; so does an id with no row, which has nothing to end.
func daemonHostsSession(ctx context.Context, dbPool *pgxpool.Pool, dc *DaemonConn, sessionID string) bool {
	if dbPool == nil || dc.BoundSessionID != "" || runnerBoundSession(dc.Mode, dc.Name) != "" {
		return true
	}
	row, err := db.GetSession(ctx, dbPool, sessionID)
	if err != nil {
		log.Printf("daemon %s: session_ended %s: %v", dc.ID, sessionID, err)
		return false
	}
	return row == nil || row.DaemonID == dc.ID
}

// unreportedGrace is how long after a session's row was made reconcile waits
// before treating a daemon that does not list it as having lost it. A current
// daemon lists its queued spawns (QueuedSessions), so this is the backstop for
// an older one, whose spawn sits unlisted in its queue (clone, plugins): a
// start slower than this is stopped, then revived by its own session_started,
// which gives it a fresh messaging token (healSessionTokens) — but not its MCP
// grants, which the stop deleted.
const unreportedGrace = 2 * time.Minute

// stoppedForGood reports whether an end reason is a decision to stop the session, as opposed to
// the server losing sight of it (daemon_lost, daemon_unreported) or its process ending: only the
// former must hold against a daemon that reports the session alive.
//
// One more case counts as a stop: a row that is "stopped" with the reason daemon_lost. The
// lost-daemon sweep ends a session as "error"; it only becomes "stopped" when somebody then
// clears it from the app. Retained legacy rows can still carry that earlier reason.
func stoppedForGood(status string, endReason *string) bool {
	if endReason == nil || !terminalSessionStatus(status) {
		return false
	}
	switch *endReason {
	case db.EndReasonStoppedByUser, db.EndReasonStoppedByAgent, db.EndReasonAutoStopped, db.EndReasonParentEnded:
		return true
	case db.EndReasonDaemonLost:
		return status == "stopped"
	case db.EndReasonProcessFailed:
		// It failed by itself (its engine runtime stopped): the daemon that ended it no longer
		// hosts it, so a report of it alive is a heartbeat built before the end.
		return status == "error"
	}
	return false
}

// killStoppedSessions sends kill_session for each id: the daemon ends the session if it is
// hosting it and forgets its recovery record either way. Best effort — the next heartbeat that
// still lists the session sends it again.
func killStoppedSessions(dc *DaemonConn, ids []string) bool {
	allSent := true
	for _, id := range ids {
		raw, err := json.Marshal(protocol.KillSession{Type: "kill_session", SessionID: id})
		if err != nil {
			allSent = false
			continue
		}
		select {
		case dc.send <- raw:
		default:
			allSent = false
			log.Printf("daemon %s: send buffer full — kill_session %s deferred to the next heartbeat", dc.ID, id)
		}
	}
	return allSent
}

// handleDaemonDisconnect updates DB state and broadcasts daemon_disconnected to
// all browsers after a daemon's connection is lost. It first claims the
// disconnect via UnregisterIfCurrent: if a reconnect has already replaced this
// connection, the cleanup is stale and its sessions live on under the new
// connection, so it does nothing.
func handleDaemonDisconnect(h *Hub, dc *DaemonConn, dbPool *pgxpool.Pool) {
	// Requests waiting on this connection can never be answered now.
	h.abandonWorkspaceDiscoveryRequests(dc)
	h.abandonReposRootRequests(dc)
	h.abandonWorkerPriorityRequests(dc)
	h.abandonEngineChecks(dc)
	h.abandonWorkspaceFileRequests(dc)
	h.abandonWorkspaceExplorerRequests(dc)
	h.abandonShellRequests(dc)
	h.abandonSessionOriginRequests(dc)
	h.abandonCommitRequests(dc)
	h.abandonExtRequests(dc)
	h.abandonProgressOriginRequests(dc)
	if !h.UnregisterIfCurrent(dc) {
		return
	}
	h.recordDaemonClosed(context.Background(), dc, dbPool)
	// A desktop daemon gets a grace period before its sessions are marked lost
	// (daemongrace.go): most disconnects are a restart that is back in seconds.
	grace := time.Duration(daemonLostGrace.Load())
	if isHostDaemon(dc) && grace > 0 {
		gen := h.away.begin(dc.ID)
		time.AfterFunc(grace, func() {
			if h.GetDaemon(dc.ID) != nil {
				return // back in time: nothing was ever marked
			}
			if _, ended := h.away.end(dc.ID, gen); !ended {
				return // it came back and left again: that absence has its own timer
			}
			finishDaemonDisconnect(h, dc, dbPool)
		})
		return
	}
	finishDaemonDisconnect(h, dc, dbPool)
}

// finishDaemonDisconnect is what a daemon's disconnect comes to once it is certain (at once for
// a cluster pod, after the grace period for a desktop daemon): its sessions are marked and
// browsers are told.
func finishDaemonDisconnect(h *Hub, dc *DaemonConn, dbPool *pgxpool.Pool) {
	ctx := context.Background()
	affectedSessionIDs := markDaemonSessionsLost(ctx, h, dc, dbPool)
	if isHostDaemon(dc) && h.GetDaemon(dc.ID) != nil {
		return // overtaken by the daemon's reconnect: it is not disconnected
	}

	// A cluster session pod (mode "runner") is never shown to browsers as a
	// daemon, so its drop is not announced; its sessions' own status changes
	// (set above) already reach them.
	if !isHostDaemon(dc) {
		return
	}
	// Broadcast daemon_disconnected regardless of DB availability.
	h.broadcastOwnedDesktop(dc, func() any {
		return protocol.DaemonDisconnected{
			OwnershipRevision: dc.ownershipRevision(), ConnectionGeneration: dc.DesktopGeneration,
			Type:               "daemon_disconnected",
			DaemonID:           dc.ID,
			AffectedSessionIDs: affectedSessionIDs,
		}
	})
}

// markDaemonSessionsLost is the database half of a daemon disconnect, run once the old
// connection has been unregistered: the daemon is marked disconnected and each of its live
// sessions lost (or, for a cluster pod, disconnected). It returns the sessions it marked.
func markDaemonSessionsLost(ctx context.Context, h *Hub, dc *DaemonConn, dbPool *pgxpool.Pool) []string {
	if dc.RuntimeTokenID != "" {
		affected := []string{}
		_ = db.WithRuntimeLaunchFence(ctx, dbPool, dc.BoundSessionID, func(fenced context.Context) error {
			if err := db.ValidateRuntimeBinding(fenced, dbPool, dc.BoundSessionID, dc.RuntimeTokenID, false); err != nil {
				// A replaced pod owns only its obsolete daemon row, never the new launch.
				return db.SetDaemonStatus(fenced, dbPool, dc.ID, "disconnected")
			}
			affected = markDaemonSessionsLostCurrent(db.WithRuntimeAuthority(fenced, dc.RuntimeTokenID), h, dc, dbPool)
			return nil
		})
		return affected
	}
	if dc.DesktopBinding != nil || dc.LegacyDesktop {
		affected := []string{}
		_ = db.WithDesktopFence(ctx, dbPool, dc.ID, func(fenced context.Context) error {
			var err error
			if dc.DesktopBinding != nil {
				err = db.ValidateDesktopConnection(fenced, dbPool, *dc.DesktopBinding, dc.DesktopGeneration)
			} else {
				err = db.ValidateLegacyDesktop(fenced, dbPool, dc.ID, dc.DesktopGeneration, dc.LegacyRevision)
			}
			if err != nil {
				return err
			}
			affected = markDaemonSessionsLostCurrent(fenced, h, dc, dbPool)
			return nil
		})
		return affected
	}

	return markDaemonSessionsLostCurrent(ctx, h, dc, dbPool)
}
func markDaemonSessionsLostCurrent(ctx context.Context, h *Hub, dc *DaemonConn, dbPool *pgxpool.Pool) []string {
	affectedSessionIDs := []string{}

	if dbPool != nil {
		// The daemon may be back already (a restart takes about a second): then this cleanup
		// has been overtaken, and neither the daemon nor its sessions are marked.
		if isHostDaemon(dc) && h.GetDaemon(dc.ID) != nil {
			return affectedSessionIDs
		}
		// Recovery grace may outlive a later refused hello. Preserve its guidance
		// while still marking this connection's sessions lost.
		if err := db.FinishDaemonDisconnect(ctx, dbPool, dc.ID); err != nil {
			log.Printf("set daemon %s disconnected: %v", dc.ID, err)
		}

		// Error-out active sessions owned by this daemon. If the daemon restarts
		// and recovers its agents, reconcileSessions revives them.
		sessions, err := db.ListSessionsByDaemon(ctx, dbPool, dc.ID)
		if err != nil {
			log.Printf("list sessions on disconnect %s: %v", dc.ID, err)
		} else {
			now := time.Now()
			errMsg := "daemon disconnected"
			for _, s := range sessions {
				if dc.DesktopBinding != nil && (s.SpawningAccountID == nil || *s.SpawningAccountID != dc.DesktopBinding.OwnerID) {
					continue
				}
				if !isActiveStatus(s.Status) {
					continue
				}
				// The daemon may have reconnected since this cleanup claimed the old
				// connection (a restart takes about a second): its hello has then reconciled
				// these rows, and marking them lost now would undo that until its next
				// heartbeat — during which the sessions take no status and no message.
				if isHostDaemon(dc) && h.GetDaemon(dc.ID) != nil {
					log.Printf("daemon %s reconnected during its disconnect cleanup — remaining sessions left as they are", dc.ID)
					break
				}
				if !isHostDaemon(dc) {
					// Pod death is not session death: the session resumes when
					// a new Job re-connects (or is re-created on demand).
					setSessionStatus(ctx, h, dbPool, s.ID, "disconnected", nil, nil, false)
				} else {
					// Revivable, so not final — but remember WHEN the daemon
					// was lost, so the reconciler can finalise the session if
					// it never comes back.
					setSessionStatus(ctx, h, dbPool, s.ID, "error", &now, &errMsg, false)
					if err := db.SetSessionDaemonLost(ctx, dbPool, s.ID); err != nil {
						log.Printf("SetSessionDaemonLost %s: %v", s.ID, err)
					}
				}
				affectedSessionIDs = append(affectedSessionIDs, s.ID)
			}
		}
	}
	return affectedSessionIDs
}
