package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blerglab/blerg-ai/runner/internal/persontime"

	"github.com/blerglab/blerg-ai/contracts/failurelog"
	"github.com/blerglab/blerg-ai/contracts/pluginspec"
	"github.com/blerglab/blerg-ai/runner/internal/activity"
	agent "github.com/blerglab/blerg-ai/runner/internal/agent"
	"github.com/blerglab/blerg-ai/runner/internal/agent/anthropic"
	"github.com/blerglab/blerg-ai/runner/internal/agent/skills"
	"github.com/blerglab/blerg-ai/runner/internal/agent/tools"
	"github.com/blerglab/blerg-ai/runner/internal/commandsteps"
	"github.com/blerglab/blerg-ai/runner/internal/models"
	"github.com/blerglab/blerg-ai/runner/internal/pluginsinstall"
	"github.com/blerglab/blerg-ai/runner/internal/processtelemetry"
	"github.com/blerglab/blerg-ai/runner/internal/protocol"
)

// AgentHostConfig configures agent-kind session hosting inside the daemon.
type AgentHostConfig struct {
	// WorkspaceGuide is trusted launch context supplied by the cluster pod.
	WorkspaceGuide string
	// AdditionalWorkspaceGuide provides trusted context known after workspace preparation.
	AdditionalWorkspaceGuide func() string
	// AdoptContinueDelay overrides the legacy reconnect grace; zero uses the default.
	AdoptContinueDelay time.Duration

	// ResultBundleRoot is the prepared cluster workspace projects directory.
	ResultBundleRoot       string
	WorkerPriority         *WorkerPriority
	FixedCommandStepsInPod bool // set only by the trusted pod entrypoint
	// GenerationDir keeps the last host generation beside it across restarts (askrecovery.go). Empty: kept
	// in memory only, and a pod's server supplies SpawnSession.HostGenerationFloor.
	GenerationDir string
	// DaemonTokenSource reads the daemon's current credential when enrollment can replace
	// DaemonToken while it runs. Nil: DaemonToken is current.
	DaemonTokenSource func() string
	// AttachmentsStateDir is the pod's private home state, outside /workspace.
	// Empty uses the host daemon state directory.
	AttachmentsStateDir string
	// SkillReadGroup exposes only generated skills to the trusted pod agent group.
	// Credentials and daemon state keep their private permissions.
	SkillReadGroup bool
	// BeforeDriverStop obtains the pod containment receipt before a CLI driver
	// can kill its transport/helper process.
	BeforeDriverStop func(sessionID string) error
	// StartCommand installs the trusted pod process boundary before any engine starts.
	StartCommand         func(*exec.Cmd) error
	Workspaces           *LocalWorkspaceService
	PrepareHostWorkspace func(context.Context, protocol.SpawnSession) (string, WorkspaceExplorer, error)
	PlanNudges           func() bool
	CredentialSource     EngineCredentialSource
	// SpawnKilled, when set, reports whether a kill_session arrived for a spawn that is still being prepared.
	// The Manager sets it; the cluster pod has no such window. It is checked after the plugin install, which
	// can run for minutes after the Manager's own kill checks.
	SpawnKilled func(sessionID string) bool
	// ClaudeCode switches sessions to the subscription-billed Claude Code
	// driver (headless `claude -p`) instead of the native API loop. Set when
	// CLAUDE_CODE_OAUTH_TOKEN is present and no ANTHROPIC_API_KEY is.
	ClaudeCode bool
	// PreferClaudeCLI (desktop daemon): a Claude agent session runs the
	// user's own `claude` CLI — their Claude Code login — whenever it is on
	// the daemon's PATH, falling back to the native loop only when it is not
	// and an API key is set. Like every agent session it runs without
	// permission prompts (`--dangerously-skip-permissions`). See
	// chooseAgentDriver.
	PreferClaudeCLI bool
	ReposRoot       string
	// ReposRootFn, when set, is the live repos root (the desktop daemon's
	// changeable setting) and wins over ReposRoot.
	ReposRootFn func() string
	ServerHTTP  string // messages API base, e.g. http://server:8080
	DaemonToken string
	APIKey      string         // ANTHROPIC_API_KEY
	HomeDir     string         // "" → os.UserHomeDir()
	Provider    agent.Provider // override for tests; nil → anthropic.New(APIKey, "")
	BudgetUSD   float64
	Pricing     map[string]agent.Price
	// OnTurnDone fires after each completed turn (runner: wip safety push).
	OnTurnDone func(sessionID string)
	// Sandbox is the network/CLI-mount setup a sandboxed session's container
	// gets (sandbox.go). Zero value — the cluster pod's — joins no network.
	Sandbox SandboxOptions
	// Plugins is the daemon's plugin workshop (pluginworkshop.go), where a
	// session's always-on plugins (SpawnSession.Plugins) are installed. nil —
	// the cluster pod's, and a daemon without a state dir — loads none.
	Plugins *pluginWorkshop
	// RecordsDir is where recovery records of agent sessions are kept (agentrecord.go), so a
	// session survives a restart of the daemon process. "" — the cluster pod's, and a daemon
	// with no state directory — keeps none.
	RecordsDir string
	// NativeHistory is the pod's session-scoped conversation-only volume.
	NativeHistory *NativeHistoryConfig
	// RestartCause is why the previous run of the daemon ended (restartcause.go): what a session
	// it cut off is told about it. The zero value says the run crashed.
	RestartCause RestartCause
	// UsageLimits hears what moves the providers' usage limits (limits.go): a Codex or Claude
	// Code turn ended, Claude refused a call for its limit. nil — the cluster pod's — reports none.
	UsageLimits UsageLimitsSink
}

// UsageLimitsSink is what agent sessions tell the daemon's UsageLimitsTracker.
type UsageLimitsSink interface {
	CodexTurnEnded()
	ClaudeTurnEnded()
	ClaudeRateLimited(resetsAt time.Time)
}

// reposRoot is the repos root in effect now.
func (c AgentHostConfig) reposRoot() string {
	if c.ReposRootFn != nil {
		return c.ReposRootFn()
	}
	return c.ReposRoot
}

// AgentHost manages agent-kind sessions inside the daemon: one Loop per
// session, events shipped to the server over the existing WS with
// client-event-ID idempotency and resend-on-reconnect.
type AgentHost struct {
	skillStateDir string // captured per host; another daemon's state is never swept
	explorer      WorkspaceExplorerRouter
	// sandboxWatches tracks watcher teardown independently of driver teardown.
	sandboxWatches sync.WaitGroup
	initialPlanMu  sync.Mutex
	initialPlans   map[string]chan protocol.PlanInputResult
	sender         Sender
	cfg            AgentHostConfig

	mu       sync.Mutex
	sessions map[string]*agentSession

	// frozen stops every recovery-record write once the daemon is stopping (Freeze).
	frozen atomic.Bool
	// Adoption after a daemon restart (agentadopt.go), all guarded by mu. adopting are the
	// recorded sessions not hosted again yet: they are reported as this daemon's (the server
	// must not write them off while they are being brought back) and messages for them are
	// held. adoptFailed are those that could not be hosted; their pause is reported once the
	// daemon is connected.
	adopting    map[string]*adoptingSession
	adoptFailed []string
	adoptionMu  sync.Mutex
	// openAsks are the sessions the server says have a `blerg-runner ask` open (NoteOpenAsks): an
	// adopted interactive session among them waits for the person.
	openAsks map[string]bool
	// connected is closed the first time the daemon has a connection to its server.
	connected     chan struct{}
	connectedOnce sync.Once
	// questionRecovery holds restarted sessions whose dead question waiters the
	// server has not withdrawn yet (askrecovery.go), guarded by mu.
	questionRecovery    map[string]protocol.SpawnSession
	waiterNoticeWorkers map[string]bool
	// hostGeneration is the last generation minted (nextHostGeneration).
	hostGeneration atomic.Int64
	// hostGenerationMu serializes minting and its file; Loaded: the file has been read.
	hostGenerationMu     sync.Mutex
	hostGenerationLoaded bool
	hostGenerationClock  func() time.Time // test override
	// Test overrides of the recovery timeout and the pause between attempts.
	questionRecoveryWait, questionRecoveryPause time.Duration
	recoveryMu                                  sync.Mutex
	recovery                                    RecoveryState
	recoveryChanged                             chan struct{}
}

type agentSession struct {
	inputClock agent.PersonClock
	// stepMu keeps external input and Stop behind initial prompt delivery.
	stepMu               sync.Mutex
	stepsPending         bool
	stepInputs           []agent.Input
	processMonitor       *toolProcessMonitor
	verbosityUpdated     atomic.Bool
	verbosity            atomic.Value
	stopInProgress       bool
	stopBackground       map[string]bool
	stopCompleted        time.Time
	stopMu               sync.Mutex
	scratch              *scratchFolder
	workspaceV2          bool // immutable launch version; never inferred from request generations
	localWorkspace       *LocalWorkspace
	requireRecoveryReady bool
	// incomingNoted: the session was told once that its commits go to wip/<id>.incoming while
	// the person has wip/<id> checked out.
	incomingNoted atomic.Bool
	// workspace is the host folder mounted at /workspace for sandbox sessions.
	// It stays bound to this launch even if the daemon's repos root changes.
	workspace     string
	workspaceInfo os.FileInfo
	workspaceCtx  context.Context
	loop          sessionDriver
	cancel        context.CancelFunc
	// runDone closes only after the driver has finished subprocess and file cleanup.
	runDone <-chan struct{}
	emitter *wsEmitter
	status  atomic.Value // last status string for heartbeats
	skills  []skills.Skill
	// sandboxed marks a session whose engine runs inside a container, so Kill
	// tears down the session container.
	sandboxed bool
	// sandboxCheck asks the watch of a sandboxed session's container (watchSandbox) to look now: an
	// engine failure may be the container's. nil when the session has no sandbox.
	sandboxCheck      chan struct{}
	plugins           bool                                     // holds a Claude plugin snapshot in the workshop (released on Kill)
	pluginSpecs       []pluginspec.Entry                       // applied specs, guarded by AgentHost.mu
	pluginRequests    map[string]protocol.SessionPluginsResult // guarded by AgentHost.mu
	pluginGenerations []string                                 // live-update snapshots, cleaned after the driver stops
	pluginHome        bool                                     // holds a native plugin home, released on Kill
	// mcp is the session's MCP gateway config file (nil: no grant), removed
	// when the session ends.
	mcp             *mcpConfigFile
	mcpState        atomic.Pointer[mcpTracker]
	codexRestricted *codexRestrictedRuntime
	// engine is the session's engine id ("" = Claude): the rules every
	// in-session model/effort change is checked against (changeModel).
	engine string
	// record is the session's recovery record (nil: not recoverable, see recordable).
	record *recordKeeper
	inputs *inputJournal
	// processLimit is the process limit's line, until an input carries it to the agent.
	processLimit atomic.Pointer[string]
	inputFault   atomic.Bool
	// stopReason is the non-retryable error the engine reported since its last turn started:
	// what the session is said to have ended with when its runtime stops (trackStopReason).
	stopReason atomic.Pointer[string]
}

// trackStopReason keeps stopReason to the error that caused a stop: a non-retryable error is
// remembered (reason, already scrubbed), and a turn that starts after it forgets it, since an
// error the engine went on from cannot be why it stops later.
func (sess *agentSession) trackStopReason(ev agent.Event, reason string) {
	switch p := ev.Payload.(type) {
	case agent.ErrorPayload:
		if ev.Kind == "error" && !p.Retryable && reason != "" {
			sess.stopReason.Store(&reason)
		}
	case agent.StatusPayload:
		if ev.Kind == "status_changed" && p.Status == "running" {
			sess.stopReason.Store(nil)
		}
	}
}

// The two reasons a sandboxed agent-kind spawn is refused: the Claude
// engine in the sandbox runs Claude Code inside the container, which needs a
// credential the container can see, and OpenClaw stays host-only.
const (
	sandboxNoClaudeCredentialRefusal = "no Claude login or API key is available to the sandbox — run `claude` login on this machine, set ANTHROPIC_API_KEY for the daemon, pick Codex/Hermes, or choose This machine"
	sandboxOpenclawRefusal           = "OpenClaw runs only on the host"
	// sandboxUnsupportedDriverRefusal covers the branch the two above are
	// meant to make unreachable: a driver that cannot be routed into the
	// container got past them. Refusing beats running the engine on the host
	// under a "sandboxed" label, and the text claims nothing more than it knows.
	sandboxUnsupportedDriverRefusal = "this engine cannot run in the sandbox"
	// mcpGatewayNeedsClaudeRefusal: a grant is delivered as Claude Code flags
	// (--mcp-config, --strict-mcp-config, --tools); any other driver would
	// ignore it and run with every tool and no MCP, so it is refused instead.
	mcpGatewayNeedsClaudeRefusal = "an MCP gateway grant needs the Claude Code engine"
	// restrictToolsNeedsClaudeRefusal: the same for the tool restriction of an
	// unattended session, which is Claude Code flags too.
	restrictToolsNeedsClaudeRefusal = "a restricted (unattended) session needs the Claude Code engine"
)

// sandboxCredential is how a sandboxed session's Claude credential reaches the
// container.
//
// args are `-e NAME` docker-run arguments — the variable's NAME only, never its
// value: docker then reads the value from its own environment. That keeps the
// secret out of the daemon's argv, which every other user of the machine can
// read out of `ps` for as long as the `docker run` takes.
//
// clientEnv is what that environment has to carry, for the one source that is
// not already in the daemon's own (an API key configured on AgentHostConfig).
// It is set on the docker client process, not exported anywhere lasting.
type sandboxCredential struct {
	args      []string
	clientEnv []string
}

// sandboxClaudeCredentialEnv reports how a sandboxed Claude session
// authenticates, and whether any credential exists at all.
//
// Three sources, in preference order:
//   - a `claude` subscription login on this host: the session's sandbox home
//     carries a copy of it (sandboxhome.go), so nothing has to be passed — this
//     is the path the launch sheet's default assumes;
//   - CLAUDE_CODE_OAUTH_TOKEN, or
//   - ANTHROPIC_API_KEY on the daemon.
//
// The last two are the ONLY variables outside the BLERG_RUNNER_* allowlist
// that ever enter a sandbox, and only on this path: with the engine running
// inside the container, a credential the host-side driver would have read from
// its own environment has to travel with it, and that is the same exposure as
// the login copy in the session's sandbox home. The daemon master token is not
// among them and never will be.
func sandboxClaudeCredentialEnv(apiKey string) (sandboxCredential, bool) {
	return sandboxClaudeCredentialEnvFor(apiKey, homeDir())
}

func sandboxClaudeCredentialEnvFor(apiKey, home string) (sandboxCredential, bool) {
	if claudeFileAvailable(home, true) {
		return sandboxCredential{}, true
	}
	if os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != "" {
		// Already in the daemon's environment, so the docker client inherits it.
		return sandboxCredential{args: []string{"-e", "CLAUDE_CODE_OAUTH_TOKEN"}}, true
	}
	if apiKey != "" {
		return sandboxCredential{
			args:      []string{"-e", "ANTHROPIC_API_KEY"},
			clientEnv: []string{"ANTHROPIC_API_KEY=" + apiKey},
		}, true
	}
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		return sandboxCredential{args: []string{"-e", "ANTHROPIC_API_KEY"}}, true
	}
	return sandboxCredential{}, false
}

// sandboxClaudeCredentialReport is what the hello/heartbeat say about
// sandboxClaudeCredentialEnv: whether a sandboxed Claude spawn would find a
// credential right now. The daemon's API key is ANTHROPIC_API_KEY (see
// manager.go), so the environment is the whole answer.
func sandboxClaudeCredentialReport() *bool {
	_, ok := sandboxClaudeCredentialEnv(os.Getenv("ANTHROPIC_API_KEY"))
	return &ok
}

// NewAgentHost builds an AgentHost. Sender is the WS client (or a test fake).
func NewAgentHost(sender Sender, cfg AgentHostConfig) *AgentHost {
	if cfg.PreferClaudeCLI && cfg.WorkerPriority == nil {
		cfg.WorkerPriority = NewWorkerPriority("")
	}
	processHome, _ := os.UserHomeDir()
	skillStateDir := agentSkillStateDir(cfg.HomeDir, processHome, DaemonStateDir(), cfg.SkillReadGroup, runtime.GOOS)
	if cfg.HomeDir == "" {
		cfg.HomeDir = processHome
	}
	host := &AgentHost{sender: sender, cfg: cfg, skillStateDir: skillStateDir, sessions: make(map[string]*agentSession),
		adopting: make(map[string]*adoptingSession), connected: make(chan struct{}), recoveryChanged: make(chan struct{})}
	if client, ok := sender.(interface{ SetRecoveryStateHandler(func(RecoveryState)) }); ok {
		client.SetRecoveryStateHandler(host.NoteRecoveryState)
	}
	if client, ok := sender.(interface{ SetRecoveryRequiredSessions(func() []string) }); ok {
		client.SetRecoveryRequiredSessions(host.RecoveryRequiredSessions)
	}
	return host
}

// ─── Event emitter with pending buffer ───────────────────────────────────────

// pendingCap bounds the unacked-event buffer. At the cap the emitter blocks
// (spec: buffering) rather than dropping — dropping would break the
// transcript's rebuild guarantee. Transient deltas are never buffered.
const pendingCap = 10_000

type pendingEvent struct {
	clientEventID string
	raw           []byte
	stopNoticeKey string
}

// wsEmitter implements agent.Emitter: marshals events onto the WS and keeps
// non-transient events pending until the server acks persistence.
type wsEmitter struct {
	sender    Sender
	sessionID string

	mu      sync.Mutex
	pending []pendingEvent // FIFO, insert order == emit order
	notFull *sync.Cond
	closed  bool // set by Kill: Emit becomes a drop, waiters are released

	// sendMu serializes append-to-pending + Send in Emit against resend's
	// full replay. Without it a resend racing a live emit can put a NEWER
	// event on the wire before an older unacked one — and the server assigns
	// seq per arrival, permanently corrupting transcript order.
	sendMu sync.Mutex

	// onEvent lets the host observe events (status tracking) without a
	// second emitter wrapper.
	onEvent func(agent.Event)

	// markerNonce is the session's marker code: emit replaces it in every payload, so a tool
	// result (a `ps` listing, the agent reading its own transcript), the model's text or an echo
	// never carries it to the server or a viewer.
	markerNonce   string
	skillObserver *skillObserver
}

func newWSEmitter(sender Sender, sessionID string, onEvent func(agent.Event)) *wsEmitter {
	e := &wsEmitter{sender: sender, sessionID: sessionID, onEvent: onEvent}
	e.notFull = sync.NewCond(&e.mu)
	return e
}

func (e *wsEmitter) Emit(ev agent.Event) { e.emit(ev, true) }

// Replay resends a receipt without applying old turn/status bookkeeping again.
func (e *wsEmitter) Replay(ev agent.Event) { e.emit(ev, false) }

func (e *wsEmitter) emit(ev agent.Event, observe bool) {
	if observe && e.skillObserver != nil {
		e.skillObserver.delivered(ev, e)
	}
	if observe && e.skillObserver != nil && (ev.Kind == "tool_call" || ev.Kind == "tool_result") {
		for _, load := range e.skillObserver.observe(ev) {
			e.emit(load, false)
		}
	}
	if observe && e.onEvent != nil {
		e.onEvent(ev)
	}
	payload, err := json.Marshal(ev.Payload)
	if err != nil {
		log.Printf("agent %s: marshal %s payload: %v", e.sessionID, ev.Kind, err)
		return
	}
	payload = agent.ScrubCodeJSON(payload, e.markerNonce)
	// A NUL in tool output would make the server's jsonb insert fail forever (see protocol.StripNUL).
	payload = protocol.StripNUL(payload)
	transient := agent.IsTransient(ev)
	msg := protocol.AgentEvent{
		Type:          "agent_event",
		SessionID:     e.sessionID,
		ClientEventID: ev.ClientEventID,
		Ts:            ev.Ts.UTC().Format(time.RFC3339Nano),
		Kind:          ev.Kind,
		Payload:       payload,
		Transient:     transient,
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	if transient {
		_ = e.sender.Send(msg) // best-effort, never buffered or ordered
		return
	}
	// Stop outcomes need bounded reserved space: ordinary output can be blocked
	// while cancellation is the only way to release the turn producing it.
	key := ""
	switch ev.Kind {
	case "stop_result":
		if p, ok := ev.Payload.(map[string]string); ok {
			switch p["state"] {
			case "stopping", "stopped", "idle":
				key = "stop:" + p["state"]
			}
		}
	case "background_wait_stopped":
		key = "background_wait_stopped"
	case "error":
		if p, ok := ev.Payload.(agent.ErrorPayload); ok && p.Code == agent.ErrorCodeStopFailed {
			key = "stop_failed"
		}
	}
	for {
		e.mu.Lock()
		buffered := func() bool {
			if !observe {
				for _, pending := range e.pending {
					if pending.clientEventID == ev.ClientEventID {
						return true
					}
				}
			}
			return false
		}
		for len(e.pending) >= pendingCap && key == "" && !e.closed && !buffered() {
			e.notFull.Wait()
		}
		if e.closed {
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()
		e.sendMu.Lock()
		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			e.sendMu.Unlock()
			return
		}
		if len(e.pending) >= pendingCap && key == "" && !buffered() {
			e.mu.Unlock()
			e.sendMu.Unlock()
			continue
		}
		// At capacity, replay an outstanding outcome of the same kind instead of
		// growing the reserve on repeated Stop presses. Its persistence ID stays stable.
		if len(e.pending) >= pendingCap && key != "" {
			for _, pending := range e.pending {
				if pending.stopNoticeKey == key {
					_ = json.Unmarshal(pending.raw, &msg)
					e.mu.Unlock()
					_ = e.sender.Send(msg)
					e.sendMu.Unlock()
					return
				}
			}
		}
		if !buffered() {
			e.pending = append(e.pending, pendingEvent{clientEventID: ev.ClientEventID, raw: raw, stopNoticeKey: key})
		}
		e.mu.Unlock()
		_ = e.sender.Send(msg) // send failure is fine: resend covers it
		e.sendMu.Unlock()
		return
	}
}

// ack removes a persisted event from the pending buffer.
func (e *wsEmitter) ack(clientEventID string) {
	if e.skillObserver != nil {
		e.skillObserver.ackInitial(clientEventID)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, p := range e.pending {
		if p.clientEventID == clientEventID {
			copy(e.pending[i:], e.pending[i+1:])
			// The backing array survives the shortened slice. Release the removed
			// payload reference as well as its logical slot (BLG-431).
			e.pending[len(e.pending)-1] = pendingEvent{}
			e.pending = e.pending[:len(e.pending)-1]
			e.notFull.Broadcast()
			return
		}
	}
}

// close releases any blocked Emit and turns future Emits into drops.
func (e *wsEmitter) close() {
	e.mu.Lock()
	e.closed = true
	e.notFull.Broadcast()
	e.mu.Unlock()
}

// resend re-sends all unacked events in order (after a reconnect, or on the
// periodic retry tick that covers lost acks / transient persist failures).
// Holds sendMu for the whole replay so live emits can't interleave.
func (e *wsEmitter) resend() {
	e.sendMu.Lock()
	defer e.sendMu.Unlock()
	e.mu.Lock()
	snapshot := make([]pendingEvent, len(e.pending))
	copy(snapshot, e.pending)
	e.mu.Unlock()
	for _, p := range snapshot {
		var msg protocol.AgentEvent
		if json.Unmarshal(p.raw, &msg) == nil {
			_ = e.sender.Send(msg)
		}
	}
}

func (e *wsEmitter) pendingCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.pending)
}

// ─── Messenger over the existing messages HTTP API ───────────────────────────

// httpMessenger implements agent.Messenger against the server's messages API
// — the same endpoints the blerg-runner CLI uses, so the Chat tab, push
// notifications, and answer routing work unchanged.
type httpMessenger struct {
	hostGeneration int64
	base           string
	token          string
	tokenSource    func() string
	sessionID      string
	turnID         string // optional native-question turn, recorded atomically with its server ask
	client         *http.Client
	waitNotice     func(context.Context, time.Duration) bool
	ctx            context.Context       // session lifetime; bounds answer polling
	onAnswerFrame  func(agent.AskAnswer) // called from the answer-poll goroutine
	onPollEnd      func()                // optional: lets native requests stop waiting when the ask expires
	// lateAnswerRelay: nothing here can take an answer once the waiter left, so CloseAsk leaves an
	// answer committed first to the server, which sends it to the session as a message.
	lateAnswerRelay bool
	ownerOnly       bool // asks are answerable only by the session's signed-in owner (approvals)
	// markerNonce is the session's marker code, taken out of every body posted (the model's
	// update, note or question).
	markerNonce string

	pollMu sync.Mutex
	polls  map[string]context.CancelFunc // ask id → its answer poll, while it runs
}

// messagesAPIError is a refusal from POST /api/messages, with its status, so a caller can tell
// the server's answer (409: an owner-only approval in a runner-key session) from a failure.
type messagesAPIError struct {
	status int
	body   string
}

func (e *messagesAPIError) Error() string {
	return fmt.Sprintf("messages api: %d: %s", e.status, e.body)
}

func (m *httpMessenger) authToken() string {
	if m.tokenSource != nil {
		return m.tokenSource()
	}
	return m.token
}

// A personal daemon never lends its desktop credential to agent HTTP helpers.
// Session credentials rotate independently and are read on each request.
func (h *AgentHost) nativeHTTPToken(msg protocol.SpawnSession) func() string {
	if !strings.HasPrefix(h.cfg.DaemonToken, "bdt_") {
		return func() string { return h.cfg.DaemonToken }
	}
	return func() string {
		token := msg.SessionToken
		if name := SessionTokenPath(DaemonStateDir(), msg.SessionID); name != "" {
			if f, err := os.Open(name); err == nil { //nolint:gosec // daemon-owned private token path, derived from a validated session ID
				raw, err := io.ReadAll(io.LimitReader(f, 8193))
				_ = f.Close()
				if err != nil || len(raw) > 8192 {
					return ""
				}
				if current := strings.TrimSpace(string(raw)); current != "" {
					token = current
				}
			}
		}
		return token
	}
}

func (m *httpMessenger) post(kind, body string) (string, error) {
	fields := map[string]any{
		"session_id": m.sessionID, "kind": kind, "body": agent.ScrubCode(body, m.markerNonce), "turn_id": m.turnID,
	}
	if m.ownerOnly && kind == "ask" {
		fields["owner_only"] = true
	}
	if m.hostGeneration > 0 && kind == "ask" {
		fields["host_generation"] = m.hostGeneration
	}
	payload, _ := json.Marshal(fields)
	ctx := m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.base+"/api/messages", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+m.authToken())
	resp, err := m.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", &messagesAPIError{status: resp.StatusCode, body: string(raw)}
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return out.ID, nil
}

func (m *httpMessenger) SendUpdate(body string) error { _, err := m.post("update", body); return err }
func (m *httpMessenger) SendNote(body string) error   { _, err := m.post("note", body); return err }

func (m *httpMessenger) SendAsk(body string) (string, error) {
	id, err := m.post("ask", body)
	if err != nil {
		return "", err
	}
	ctx := m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithCancel(ctx)
	m.pollMu.Lock()
	if m.polls == nil {
		m.polls = make(map[string]context.CancelFunc)
	}
	m.polls[id] = cancel
	m.pollMu.Unlock()
	go func() {
		if m.onPollEnd != nil {
			defer m.onPollEnd()
		}
		defer func() {
			m.pollMu.Lock()
			delete(m.polls, id)
			m.pollMu.Unlock()
			cancel()
		}()
		m.pollAnswer(pctx, id)
	}()
	return id, nil
}

// CloseAsk implements agent.AskCloser for an interrupted waiter. It stops the
// poll and closes the question without recording the supplied text as approval.
func (m *httpMessenger) CloseAsk(id, _ string) {
	path := ""
	if m.lateAnswerRelay {
		var err error
		path, err = m.saveWaiterNotice(id)
		if err != nil {
			log.Printf("agent session %s: saving waiter notice: %v", m.sessionID, err)
		}
	}
	m.pollMu.Lock()
	if cancel := m.polls[id]; cancel != nil {
		cancel()
		delete(m.polls, id)
	}
	m.pollMu.Unlock()
	if m.lateAnswerRelay {
		go m.retryWaiterNotice(id, path)
		return
	}
	go func() {
		fields := map[string]bool{}
		if m.lateAnswerRelay {
			fields["waiter_ended"] = true
		}
		payload, _ := json.Marshal(fields)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
			m.base+"/api/messages/"+url.PathEscape(id)+"/expire", bytes.NewReader(payload))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+m.authToken())
		resp, err := m.client.Do(req)
		if err != nil {
			log.Printf("agent session %s: closing ask %s: %v", m.sessionID, id, err)
			return
		}
		// A refused interruption close leaves a dead question open, so it must
		// not pass silently. 409 is a question that is already closed; 403 one
		// the server kept for the person.
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusConflict && resp.StatusCode != http.StatusForbidden {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			log.Printf("agent session %s: closing ask %s: server answered %d: %s", m.sessionID, id, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		_ = resp.Body.Close()
		// An answer the server committed before this close would otherwise be lost.
		if m.onAnswerFrame != nil && !m.lateAnswerRelay {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if answer, ok, _ := m.fetchAnswer(ctx, id, "?wait=1"); ok && answer.Outcome == "answered" {
				m.onAnswerFrame(answer)
			}
		}
	}()
}

// askDismissedAnswer is what an engine reads for a question the person dismissed (the words of
// `blerg-runner ask`'s exit 4).
const askDismissedAnswer = "[the person dismissed this question without answering it; they may have answered in the chat instead. Ask again if you still need an answer]"

// fetchAnswer reads one answer poll: the question's result when it has one, and
// the HTTP status (0 when the request or its response failed).
func (m *httpMessenger) fetchAnswer(ctx context.Context, id, query string) (agent.AskAnswer, bool, int) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.base+"/api/messages/"+id+"/answer"+query, nil)
	if err != nil {
		return agent.AskAnswer{}, false, 0
	}
	req.Header.Set("Authorization", "Bearer "+m.authToken())
	resp, err := m.client.Do(req)
	if err != nil {
		return agent.AskAnswer{}, false, 0
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return agent.AskAnswer{}, false, resp.StatusCode
	}
	// Server shape: {"answered": bool, "answer": string|null} (long-poll
	// holds the request ≤25s while open).
	var out struct {
		QuestionID   string  `json:"question_id"`
		AnsweredBy   string  `json:"answered_by"`
		Outcome      string  `json:"outcome"`
		Withdrawn    bool    `json:"withdrawn"`
		AnswerPrefix string  `json:"answer_prefix"`
		Answered     bool    `json:"answered"`
		Answer       *string `json:"answer"`
		Dismissed    bool    `json:"dismissed"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return agent.AskAnswer{}, false, 0
	}
	if (!out.Answered && !out.Withdrawn) || (out.QuestionID != "" && out.QuestionID != id) {
		return agent.AskAnswer{}, false, resp.StatusCode
	}
	answer := ""
	if out.Answer != nil {
		answer = *out.Answer
	}
	switch {
	case out.Withdrawn:
		answer = "[question withdrawn without an answer]"
	case out.Dismissed:
		// The person dismissed it from Needs you (card #155): the CLI's words, not a bare close.
		answer = askDismissedAnswer
	case answer == "":
		answer = "[ask closed without an answer]"
	}
	if out.Outcome == "" {
		switch {
		case out.Withdrawn:
			out.Outcome = "withdrawn"
		case out.Dismissed:
			out.Outcome = "dismissed"
		case out.Answer == nil || *out.Answer == "":
			out.Outcome = "closed"
		default:
			out.Outcome = "answered"
		}
	}
	return agent.AskAnswer{QuestionID: id, Text: answer, Label: out.AnswerPrefix, AnsweredBy: out.AnsweredBy, Outcome: out.Outcome}, true, resp.StatusCode
}

// pollAnswer long-polls the answer endpoint (the CLI's protocol) and delivers
// the reply into the loop. Terminates on session shutdown (ctx), on a
// non-retryable HTTP status (message expired/deleted), or on the answer.
func (m *httpMessenger) pollAnswer(ctx context.Context, id string) {
	for ctx.Err() == nil {
		answer, done, status := m.fetchAnswer(ctx, id, "")
		if done {
			if m.onAnswerFrame != nil {
				m.onAnswerFrame(answer)
			}
			return
		}
		if status == http.StatusNotFound || status == http.StatusGone {
			// The message is gone. Chat cannot resolve a blocked native ask, so
			// release it here; a native request hears through onPollEnd.
			if m.onAnswerFrame != nil && m.onPollEnd == nil {
				m.onAnswerFrame(agent.AskAnswer{QuestionID: id, Text: "[question no longer available]", Outcome: "withdrawn"})
			}
			return
		}
		if status != http.StatusOK {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		// still open — the long-poll already waited server-side; loop again.
	}
}

// ─── Host lifecycle ──────────────────────────────────────────────────────────

// Spawn starts an agent-kind session for a spawn_session message.
func (h *AgentHost) Spawn(msg protocol.SpawnSession) { h.spawn(msg, nil, "", nil) }

// SpawnResumed starts a session with provider context rebuilt from persisted
// transcript events (pod/daemon restart). wsState describes the workspace
// ("resumed-from-wip" | "fresh-clone"); a fresh clone means uncommitted work
// from before the restart is gone, and the model is told so.
// WorkspaceInitialised is the workspace state of a "New repository" session
// whose repository could not be cloned (runner.PrepareWorkspace).
const WorkspaceInitialised = "initialised"

func (h *AgentHost) SpawnResumed(msg protocol.SpawnSession, events []agent.RestoredEvent, wsState string) {
	note := ""
	switch wsState {
	case "empty":
		// A "No repository" cluster session (runner.WorkspaceEmpty): nothing
		// to clone, and nothing survived the old pod.
		note = "[system] Session resumed after a restart. This session has no repository, so its workspace is a new, empty directory: nothing written before the restart survived. Re-create anything you still need."
	case WorkspaceInitialised:
		// A "New repository" cluster session whose repository still does not
		// exist (runner.WorkspaceInitialised): nothing could be cloned back.
		note = "[system] Session resumed after a restart. This session's repository could not be cloned (it was never created on its git host, or is not reachable), so the workspace is a new, empty repository again: nothing written before the restart survived. Re-create anything you still need, and create the remote before pushing."
	case "resumed-from-wip":
	default:
		note = "[system] Session resumed after a restart. The workspace is a fresh clone: committed work on the wip branch survived, but any uncommitted changes from before the restart are gone. Re-verify workspace state before continuing."
	}
	// A non-nil restore distinguishes a restart even when no event was acknowledged.
	if events == nil {
		events = []agent.RestoredEvent{}
	}
	h.spawn(msg, events, note, nil)
}

// spawn hosts a session. With ad (agentadopt.go) it hosts one AGAIN, from a recovery record,
// after a daemon restart: the same environment, tools and driver, but nothing that belongs to a
// start — no session_started (it would reset the row to "starting"), no start-stage events, no
// initial prompt, no state change — and a refusal is returned in ad instead of being sent as the
// session's error.
func (h *AgentHost) spawn(msg protocol.SpawnSession, restore []agent.RestoredEvent, note string, ad *adoptRequest) {
	msg.HostGeneration = h.nextHostGeneration(msg.HostGenerationFloor)
	// A clone made for this spawn is removed if the spawn fails before the session exists.
	clonePath := ""
	defer func() {
		if clonePath != "" {
			discardSandboxClone(clonePath, msg.SessionID)
		}
	}()
	fail := func(reason string) {
		if ad != nil {
			ad.failed = reason
			return
		}
		h.sendError(msg.SessionID, reason)
	}
	if !filepath.IsAbs(h.skillStateDir) {
		failurelog.Default.Event("session_skill_pack", slog.LevelError, "cause", "state_unavailable")
		fail("Session skills require private daemon state")
		return
	}
	if msg.CommandSteps != nil && ad == nil && !msg.RecoverQuestions && runtime.GOOS != "linux" {
		fail("fixed command steps are supported only on Linux")
		return
	}
	if err := recordWorkBranch(msg); err != nil {
		fail(err.Error())
		return
	}
	var local *LocalWorkspace
	if msg.Sandbox && msg.Workspace != nil {
		var err error
		local, err = h.cfg.Workspaces.Prepare(context.Background(), msg)
		if err != nil {
			fail(err.Error())
			return
		}
	}
	h.mu.Lock()
	if _, dup := h.sessions[msg.SessionID]; dup {
		h.mu.Unlock()
		log.Printf("agent session %s: duplicate spawn ignored", msg.SessionID)
		return
	}
	h.mu.Unlock()
	// Checked here as well as in Manager.handleSpawnSession: the cluster pod
	// (cmd/runner) calls Spawn directly, never through the Manager.
	if problem := spawnModelProblem(msg); problem != "" {
		fail(problem)
		return
	}
	workDir := msg.ProjectPath
	var productionExplorer WorkspaceExplorer
	if msg.Workspace != nil && !msg.Sandbox {
		if h.cfg.PrepareHostWorkspace == nil {
			fail("host workspace reader authority unavailable")
			return
		}
		var err error
		workDir, productionExplorer, err = h.cfg.PrepareHostWorkspace(context.Background(), msg)
		if err != nil {
			fail(err.Error())
			return
		}
		defer func() {
			if productionExplorer != nil {
				if c, ok := productionExplorer.(interface{ Close() error }); ok {
					_ = c.Close()
				}
			}
		}()
	}
	if prepared, ok := productionExplorer.(*authorizedHostExplorer); ok {
		local = prepared.workspace
	}
	if local != nil && !local.state.Host {
		workDir = local.state.Root
	}
	if workDir == "" {
		// Applied here too, not just in Manager.handleSpawnSession: agent-kind
		// spawns branch off before that check runs, so this is the only guard
		// standing between an unvalidated Repo and a filesystem path outside
		// ReposRoot.
		wd, err := resolveProjectPath(h.cfg.reposRoot(), msg.Repo)
		if err != nil {
			fail("invalid folder path")
			return
		}
		workDir = wd
	}
	if msg.ProjectPath == "" {
		msg.ProjectPath = workDir
	}
	// Backstop: Manager.prepareWorkspace already creates/clones the workspace
	// before every spawn_session reaches here, so this only fires for callers
	// that bypass it (recovery with a stale path). Name the repo, not just the
	// path — this text becomes the session's error_reason.
	var workspaceInfo os.FileInfo
	var workspaceErr error
	// A VM allocation has no host pathname. Its mount and root are verified by
	// Runtime before any engine/discovery starts, never by a host mirror.
	remoteWorkspace := local != nil && !local.state.Host && local.state.RemoteMountSource != ""
	if !remoteWorkspace {
		workspaceInfo, workspaceErr = os.Stat(workDir)
	}
	if workspaceErr != nil {
		fail(fmt.Sprintf("workspace not found for repo %q: %s is missing — clone it under this daemon's repos root", msg.Repo, workDir))
		return
	}
	// Every sandboxed session works in a clone of its own (sandboxclone.go), never in the
	// person's checkout and with no write access to the repository's .git: a launch-sheet or board
	// or cron sandbox as much as a child. Made once, at the start; a recovery (ad) already has the
	// clone's path in its record. No fallback: a session that cannot have its own clone does not
	// start.
	if msg.Sandbox && local == nil && ad == nil && !isSandboxClone(workDir, msg.SessionID) {
		clone, err := createSandboxClone(workDir, msg.SessionID, h.cfg.reposRoot())
		if err != nil {
			fail(err.Error())
			return
		}
		clonePath, workDir = clone, clone
		if workspaceInfo, workspaceErr = os.Stat(workDir); workspaceErr != nil {
			fail("the session's clone disappeared before the session started")
			return
		}
	}

	// Which driver runs this session is one decision (chooseAgentDriver),
	// shared with the engine preflight and recovery.
	if msg.Sandbox && msg.Engine == "openclaw" {
		fail(sandboxOpenclawRefusal)
		return
	}
	kind, refusal := h.driverFor(msg)
	if kind == driverNone {
		fail(refusal)
		return
	}
	cliEngine := kind == driverCLI
	useClaudeCode := kind == driverClaudeCode
	useCodex := cliEngine && msg.Engine == "codex"

	// In the sandbox Claude Code runs inside the container, and the
	// credential travels with it — see sandboxClaudeCredentialEnv.
	var sandboxCred sandboxCredential
	if msg.Sandbox && useClaudeCode {
		cred, ok := sandboxClaudeCredentialEnv(h.cfg.APIKey)
		if !ok {
			fail(sandboxNoClaudeCredentialRefusal)
			return
		}
		sandboxCred = cred
	}

	if msg.RestrictTools && !useClaudeCode && !useCodex {
		fail(restrictToolsNeedsClaudeRefusal)
		return
	}
	if msg.MCPGateway != nil {
		if !useClaudeCode && !useCodex {
			fail(mcpGatewayNeedsClaudeRefusal)
			return
		}
		// The error names the problem, never a token.
		if err := ValidateMCPGateway(msg.MCPGateway); err != nil {
			fail(err.Error())
			return
		}
	}
	var native *nativeHistoryKeeper
	if h.cfg.NativeHistory != nil {
		var err error
		native, err = openNativeHistory(*h.cfg.NativeHistory, msg.SessionID, msg.Engine, workDir)
		if err != nil {
			fail(err.Error())
			return
		}
	}
	nativeOwned := false
	defer func() {
		if native != nil && !nativeOwned {
			_ = native.root.Close()
		}
	}()

	var skillList []skills.Skill
	var agentTypes []agent.AgentTypeDef
	if !remoteWorkspace {
		skillList, _ = skills.Discover(workDir, h.cfg.HomeDir)
		agentTypes = agent.DiscoverAgentTypes(workDir, h.cfg.HomeDir)
	}

	journalDir := ""
	if h.cfg.RecordsDir != "" {
		journalDir = filepath.Join(h.cfg.RecordsDir, "inputs")
	}
	if h.cfg.NativeHistory != nil {
		journalDir = filepath.Join(h.cfg.NativeHistory.Directory, "receipts")
	}
	inputs, err := newInputJournal(journalDir, msg.SessionID)
	if err != nil {
		fail("the session's message receipt journal could not be opened")
		return
	}
	sess := &agentSession{stepsPending: msg.CommandSteps != nil && ad == nil && !msg.RecoverQuestions, scratch: bindScratchFolder(h.cfg.reposRoot(), msg.ProjectPath, msg.Repo), workspaceV2: msg.Workspace != nil, localWorkspace: local, skills: skillList, engine: msg.Engine, inputs: inputs, workspace: workDir, workspaceInfo: workspaceInfo, requireRecoveryReady: msg.RequireRecoveryReady}
	sess.verbosity.Store(msg.Verbosity)
	// A new session is idle until its first turn starts (the driver says
	// "running" then). Reporting "running" here made a session with no
	// initial prompt look busy — spinner, working indicator — while it was
	// really waiting for its first message.
	sess.status.Store("idle")
	// The session's marker code for relayed decisions (markernonce.go): only the engine is told it,
	// and the emitter takes it out of every event before the event leaves the daemon.
	markerNonce := sessionMarkerNonce(h.markerKeyDirFor(), msg.SessionID)
	emitter := newWSEmitter(h.sender, msg.SessionID, func(ev agent.Event) {
		if sess.processMonitor != nil {
			sess.processMonitor.observe(ev)
		}
		if native != nil && native.observe(ev) != nil {
			if sess.inputFault.CompareAndSwap(false, true) {
				if sess.cancel != nil {
					sess.cancel()
				}
				go h.sendError(msg.SessionID, "Native conversation state could not be retained; the session stopped before accepting more work.")
				go h.kill(msg.SessionID, 1)
			}
		}
		if err := sess.inputs.settle(ev); err != nil {
			log.Printf("agent session %s: message receipt could not be saved: %v", msg.SessionID, err)
			if sess.inputFault.CompareAndSwap(false, true) {
				if sess.cancel != nil {
					sess.cancel()
				}
				// A full event buffer must not hold teardown hostage. The server also
				// fails any remaining outbox entries when the session's end arrives.
				go h.kill(msg.SessionID, 1)
				go func() {
					payload, _ := json.Marshal(agent.ErrorPayload{Message: "The session stopped because its message receipt could not be saved. Check what ran before retrying.", Retryable: false, ClientID: inputEventClientID(ev)})
					_ = h.sender.Send(protocol.AgentEvent{Type: "agent_event", SessionID: msg.SessionID, ClientEventID: ccUUID(), Ts: time.Now().UTC().Format(time.RFC3339Nano), Kind: "error", Payload: payload})
				}()
			}
		}
		switch p := ev.Payload.(type) {
		case agent.BackgroundTaskStartedPayload:
			if ev.Kind == "background_task_started" {
				sess.stopMu.Lock()
				if sess.stopBackground == nil {
					sess.stopBackground = map[string]bool{}
				}
				sess.stopBackground[p.TaskID] = true
				sess.stopMu.Unlock()
			}
		case agent.BackgroundTaskDonePayload:
			if ev.Kind == "background_task_done" {
				sess.stopMu.Lock()
				delete(sess.stopBackground, p.TaskID)
				sess.stopMu.Unlock()
			}
		}
		// An engine failure in a sandbox may be its container's: the watch looks at once rather than
		// at its next tick, so the session hears the real reason before an engine retries.
		switch p := ev.Payload.(type) {
		case agent.ErrorPayload:
			if p.Code == agent.ErrorCodeStopFailed {
				sess.stopMu.Lock()
				sess.stopInProgress = false
				sess.stopCompleted = time.Time{}
				sess.stopMu.Unlock()
			}
			if ev.Kind == "error" && p.SandboxExit == nil {
				askSandboxCheck(sess.sandboxCheck)
			}
		case agent.StatusPayload:
			if ev.Kind == "status_changed" && p.Reason == "engine_unavailable" {
				askSandboxCheck(sess.sandboxCheck)
			}
		}
		if ev.Kind == "status_changed" {
			if p, ok := ev.Payload.(agent.StatusPayload); ok {
				sess.trackStopReason(ev, "")
				sess.stopMu.Lock()

				sess.status.Store(p.Status)
				sess.stopMu.Unlock()
				sess.record.setStatus(p.Status)
			}
		}
		if ev.Kind == "turn_done" && (local != nil || isSandboxClone(workDir, msg.SessionID)) {
			workStart := time.Now()
			workCtx, work := activity.NewWork(context.Background())
			// The session's commits reach the repository before its turn's end does, so a person
			// (or a parent) told the turn ended finds them on wip/<id>.
			var err error
			if local != nil {
				syncCtx, cancelSync := context.WithTimeout(context.WithValue(workCtx, workspaceSyncKey{}, true), time.Duration(protocol.DefaultWorkspaceBudget().SyncSeconds)*time.Second)
				_, err = local.Sync(syncCtx)
				cancelSync()
				// Reporting acknowledges results with the server; it does not deliver Git commits.
				// Keep its deadline/refusal separate from the already completed sync.
				reportStart := time.Now()
				if reportErr := h.cfg.Workspaces.Report(context.Background(), local); reportErr != nil {
					message := "The workspace result report failed: " + reportErr.Error()
					if err == nil {
						message = "Workspace sync completed; workspace result report failed: " + reportErr.Error()
					}
					log.Printf("agent session %s: workspace result report after %s: %v", msg.SessionID, time.Since(reportStart), reportErr)
					if sess.emitter != nil {
						sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "error", Payload: agent.ErrorPayload{Message: message, Retryable: true}})
					}
				}
			} else {
				err = syncSandboxAtTurnEndContext(workCtx, workDir, msg.SessionID)
			}
			workEnd := time.Now()
			if sess.emitter != nil {
				sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: workEnd, Kind: "turn_work", Payload: map[string]any{"started_at": workStart, "ended_at": workEnd, "seconds": work.Seconds(workEnd.Sub(workStart)), "machine": activity.SampleMachine(msg.SessionID, workDir)}})
			}
			var checkedOut *sandboxCheckedOutError
			if errors.As(err, &checkedOut) {
				// Fetched, to wip/<id>.incoming: said once, not at every turn.
				if sess.incomingNoted.CompareAndSwap(false, true) && sess.emitter != nil {
					sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "error", Payload: agent.ErrorPayload{
						Message: err.Error(), Retryable: true, Code: agent.ErrorCodeChildSync}})
				}
				err = nil
			}
			if err != nil {
				log.Printf("agent session %s: %v", msg.SessionID, err)
				// Said in the session's transcript, and for a child in the parent's turn-end note
				// (the server reads this code), before the turn's end leaves the daemon.
				if sess.emitter != nil {
					sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "error", Payload: agent.ErrorPayload{
						Message: "This turn's commits were not brought back to " + sandboxBranch(msg.SessionID) + ": " + err.Error(), Retryable: true, Code: agent.ErrorCodeChildSync}})
				}
			}
		}
		if ev.Kind == "turn_done" && local == nil && !isSandboxClone(workDir, msg.SessionID) && sess.emitter != nil {
			sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "turn_work", Payload: map[string]any{"basis": "unknown", "machine": activity.SampleMachine(msg.SessionID, workDir)}})
		}
		if ev.Kind == "turn_done" {
			bundleRoot := workDir
			if h.cfg.ResultBundleRoot != "" {
				bundleRoot = h.cfg.ResultBundleRoot
			}
			if err := publishWorkspaceResultBundles(context.Background(), bundleRoot, msg.SessionID, msg.Workspace); err != nil {
				log.Printf("agent session %s: result bundle: %v", msg.SessionID, err)
			}
		}
		if ev.Kind == "turn_done" && h.cfg.OnTurnDone != nil {
			h.cfg.OnTurnDone(msg.SessionID)
		}
		if ev.Kind == "turn_done" && h.cfg.UsageLimits != nil {
			switch {
			case msg.Engine == "codex":
				h.cfg.UsageLimits.CodexTurnEnded()
			case useClaudeCode: // the native loop bills an API key, not the account's limits
				h.cfg.UsageLimits.ClaudeTurnEnded()
			}
		}
		terminalStop := false
		if ev.Kind == "stop_result" {
			if p, ok := ev.Payload.(map[string]string); ok {
				terminalStop = p["state"] != "stopping" && p["notice_only"] != "true"
			}
		}
		if ev.Kind == "turn_done" || ev.Kind == "background_wait_stopped" || terminalStop || (ev.Kind == "subagent_done" && sess.status.Load() == "idle") {
			sess.stopMu.Lock()
			stopping := sess.stopInProgress
			sess.stopInProgress = false
			if stopping {
				sess.stopCompleted = time.Now()
			}
			sess.stopMu.Unlock()
			if terminalStop || ev.Kind == "background_wait_stopped" {
				sess.record.turnEnded("interrupted")
			}
			if stopping && !terminalStop {
				if p, ok := ev.Payload.(agent.TurnDonePayload); ok && p.StopReason != "interrupted" {
					sess.emitStopResult("idle", "The current work ended before Stop took effect.")
				} else {
					sess.emitStopResult("stopped", "Stopped the current work; background work may still be running.")
				}
			}
		}

		// What the recovery record keeps up with (a nil record ignores it all).
		switch p := ev.Payload.(type) {
		case agent.UserMessagePayload:
			if ev.Kind == "user_message" && p.Source != "system" && !p.StoppedTurn {
				sess.record.setCurrentTurnID(p.TurnID)
			}
		case agent.TurnDonePayload:
			if ev.Kind == "turn_done" {
				sess.record.turnEnded(p.StopReason)
			}
		case agent.ToolCallPayload:
			if ev.Kind == "tool_call" {
				sess.record.toolCall(p.CallID, p.Tool, p.Input, p.ParentCallID, true)
			}
		case agent.ToolResultPayload:
			if ev.Kind == "tool_result" {
				sess.record.toolCall(p.CallID, "", nil, p.ParentCallID, false)
			}
		case agent.ModelChangedPayload:
			if ev.Kind == "model_changed" {
				sess.record.setModel(p.Model, p.Effort)
			}
		}
		// A driver failure is an agent *event*; only session_state_changed
		// reaches SetSessionError, which is the only thing that writes
		// error_reason and so the only way a board card shows a reason
		// instead of sitting at "running". Retryable errors (a dropped queue
		// message, an engine exit the driver will try again) stay
		// transcript-only: "error" is a terminal session status, so marking
		// one would end a session that is still alive.
		if ev.Kind == "error" {
			if p, ok := ev.Payload.(agent.ErrorPayload); ok && !p.Retryable && p.Message != "" {
				reason := agent.ScrubCode(p.Message, markerNonce)
				sess.trackStopReason(ev, reason)
				// A runtime that has stopped for good ends the session (runtimeStopped,
				// once its driver returns), and the end carries this reason.
				if p.Code != agent.ErrorCodeRuntimeStopped {
					h.sendError(msg.SessionID, reason)
				}
			}
		}
	})
	emitter.markerNonce = markerNonce
	sess.emitter = emitter
	var processSource func([]processtelemetry.SampleRoot) processtelemetry.Batch
	if local != nil && local.host != nil {
		if source, ok := local.host.writers.(interface {
			ProcessActivityForRoots([]processtelemetry.SampleRoot) processtelemetry.Batch
		}); ok {
			processSource = source.ProcessActivityForRoots
		}
	}
	sess.processMonitor = newToolProcessMonitor(processSource, emitter.Emit)

	model := msg.Model
	// claude-sonnet-5 is only a sensible default for the native loop and the
	// claude-code driver — passing it to codex (an invalid model name there)
	// made every codex agent-kind session fail immediately with exit status
	// 1, caught live: real turn ran, but codex rejected the bogus --model.
	// Every other registered engine's model names are provider/model shaped
	// too, so they all get the same treatment: no guessed default, empty
	// means "use the engine's own configured default".
	if model == "" && !cliEngine {
		model = "claude-sonnet-5"
	}

	ctx, cancel := context.WithCancel(context.Background())
	sess.workspaceCtx = ctx

	// The environment every subprocess of this session starts from — engine
	// CLIs and the native loop's bash tool alike. It is built by the SAME
	// builder every other spawn kind uses, so an agent-kind session gets the
	// session id, the server URL and the ~/.local/bin PATH prepend that make
	// its per-session messaging token usable, not just the token itself.
	// The daemon master token is still absent (sanitizedEnviron) and ExtraEnv
	// is still filtered (extraEnvPairs); h.cfg.DaemonToken stays with the
	// host's own server calls below and never enters a child process.
	env := buildSessionEnv(sessionEnvOpts{
		AttachmentsStateDir: h.cfg.AttachmentsStateDir,
		SessionID:           msg.SessionID,
		ServerHTTP:          h.cfg.ServerHTTP,
		Assist:              msg.Assist,
		BoardID:             msg.BoardID,
		BoardToken:          msg.BoardToken,
		SessionToken:        msg.SessionToken,
		Extra:               msg.ExtraEnv,
	})
	env = append(env, selectedBoardCLIEnv(msg.BoardID, msg.MCPGateway)...)
	env = hostedSessionEnv(env, msg.HostGeneration)

	// A sandboxed agent session gets a hardened container for its engine.
	// Every turn below is wrapped in `docker
	// exec` by this prefix, so the engine sees only /workspace and the
	// credential mounts, never the rest of the host.
	// Always-on plugins (pluginworkshop.go), installed before the container
	// starts because a sandbox mounts the session's snapshot at `docker run`.
	// The list is dropped — whatever the server sent — for any session that
	// must not load code of its own: a restricted or granted one (--plugin-dir
	// survives the hardening flags), a non-Claude engine, a terminal kind; and
	// for a daemon with no workshop. A dropped non-empty list is said so in
	// the start panel, never shown as installed.
	var pluginDirs []string
	var appliedPluginSpecs []pluginspec.Entry
	var pluginHome string
	var pluginConfig map[string]any
	nativePluginPrepare := engineRegistry[msg.Engine].PreparePlugins
	if len(msg.Plugins) > 0 {
		stages := daemonStageReporter{sender: h.sender, sessionID: msg.SessionID}
		if ad != nil {
			stages.sender = nil // an adoption is not a start: there is no start panel to fill
		}
		reason := ""
		switch {
		case msg.RestrictTools:
			reason = "not loaded: a restricted session runs without plugins"
		case (!useClaudeCode && nativePluginPrepare == nil) || msg.Kind != "agent":
			reason = "not loaded: this engine has no native plugin installer"
		case h.cfg.Plugins == nil:
			reason = "not loaded: this daemon has no plugin workshop (no state directory)"
		}
		if reason != "" {
			if ad != nil {
				ad.pluginsLost = true
			}
			stages.report(protocol.StartStage{ID: protocol.StagePlugins, Label: "Installing plugins", State: protocol.StageStateWarning, Detail: reason})
		} else {
			stages.report(protocol.StartStage{ID: protocol.StagePlugins, Label: "Installing plugins",
				State: protocol.StageStateActive, Detail: fmt.Sprintf("Installing %d plugin(s)", len(msg.Plugins))})
			var dirs []string
			var res pluginsinstall.Result
			if nativePluginPrepare != nil {
				pluginHome, pluginConfig, res = nativePluginPrepare(ctx, h.cfg.Plugins, msg.SessionID, msg.Plugins)
			} else {
				dirs, res = h.cfg.Plugins.prepare(ctx, msg.SessionID, msg.Plugins)
				pluginDirs = dirs
			}
			if h.cfg.SpawnKilled != nil && h.cfg.SpawnKilled(msg.SessionID) {
				// Stopped while the plugins installed: the session must not start behind the user's back.
				log.Printf("agent session %s: spawn abandoned — killed while its plugins were being prepared", msg.SessionID)
				cancel()
				if pluginHome != "" {
					h.cfg.Plugins.releaseCodex(msg.SessionID)
				}
				if len(dirs) > 0 {
					h.cfg.Plugins.release(msg.SessionID)
				}
				return
			}
			appliedPluginSpecs = append([]pluginspec.Entry(nil), res.Entries...)
			log.Printf("agent session %s: plugins: %s", msg.SessionID, res.Detail())
			state := protocol.StageStateDone
			if len(res.Failed)+len(res.Skipped) > 0 {
				state = protocol.StageStateWarning
				if ad != nil {
					ad.pluginsLost = true
				}
			}
			stages.report(protocol.StartStage{ID: protocol.StagePlugins, Label: "Installing plugins", State: state, Detail: res.Detail()})
		}
	}
	// Interactive grant homes are prepared before Docker mounts are assembled.
	runtimeHome := pluginHome
	standaloneGrantHome := ""
	grantSource := engineHome(h.cfg.HomeDir, "CODEX_HOME", ".codex")
	if useCodex && msg.MCPGateway != nil && !msg.RestrictTools {
		runtimeWork := workDir
		if msg.Sandbox {
			runtimeWork = sandboxWorkdir
		}
		var err error
		if runtimeHome == "" {
			runtimeHome, err = prepareCodexInteractiveHomeFor(ctx, grantSource, runtimeWork, msg.Sandbox)
			standaloneGrantHome = runtimeHome
		} else {
			err = sanitizeCodexInteractiveHomeFor(ctx, runtimeHome, grantSource, runtimeWork, msg.Sandbox)
		}
		if err != nil {
			cancel()
			if pluginHome != "" {
				h.cfg.Plugins.releaseCodex(msg.SessionID)
			}
			fail("Codex interactive MCP isolation could not be prepared")
			return
		}
	}
	// releasePlugins drops the session's plugin snapshot when the spawn fails
	// after preparing it; a started session's goes on Kill.
	releasePlugins := func() {
		if standaloneGrantHome != "" {
			_ = os.RemoveAll(standaloneGrantHome)
		}
		if pluginHome != "" {
			h.cfg.Plugins.releaseCodex(msg.SessionID)
		}
		if len(pluginDirs) > 0 {
			h.cfg.Plugins.release(msg.SessionID)
		}
	}

	guide := workspaceGuideForRuntime(msg.Workspace, local)
	if h.cfg.WorkspaceGuide != "" {
		guide = h.cfg.WorkspaceGuide
	}
	if h.cfg.AdditionalWorkspaceGuide != nil {
		guide += h.cfg.AdditionalWorkspaceGuide()
	}
	startCommand := h.cfg.StartCommand
	if local != nil && local.host != nil {
		startCommand = local.host.writers.Start
		local.host.writers.OnLimit(func(message string) { h.TaskLimit(msg.SessionID, message) })
	}
	yieldToPerson := h.cfg.WorkerPriority.Enabled()
	baseStart := startCommand
	startCommand = func(cmd *exec.Cmd) error {
		if yieldToPerson {
			if msg.Sandbox {
				wrapSandboxWorkerCommand(cmd)
			} else {
				wrapWorkerCommand(cmd, h.cfg.WorkerPriority.prefix)
			}
		}
		start := baseStart
		if start == nil {
			start = func(c *exec.Cmd) error { return c.Start() }
		}
		if err := start(cmd); err != nil {
			if yieldToPerson {
				logDaemonFailure("worker priority launch", err)
			}
			return err
		}
		sess.processMonitor.started(cmd)
		return nil
	}
	var prefix sandboxExec
	if msg.Sandbox {
		sbOpts := h.cfg.Sandbox
		sbOpts.YieldToPerson = yieldToPerson
		sbOpts.Workspace = local
		if runtimeHome != "" {
			sbOpts.CodexHome = runtimeHome
			sbOpts.CodexSourceHome = grantSource
		}
		sbOpts.Engine = msg.Engine
		if useCodex && msg.RestrictTools {
			sbOpts.RestrictedEngine = "codex"
		}
		if len(pluginDirs) > 0 {
			sbOpts.PluginCache = h.cfg.Plugins.sessionDir(msg.SessionID)
			pluginDirs = translatePluginDirs(pluginDirs, sbOpts.PluginCache)
		}
		if local != nil {
			if err := h.cfg.Workspaces.BeginRuntime(ctx, local); err != nil {
				cancel()
				releasePlugins()
				fail("workspace launch authority: " + err.Error())
				return
			}
		}
		container, err := startSandboxContainer(msg.SessionID, workDir, env, sandboxCred, sbOpts)
		if err != nil {
			cancel()
			releasePlugins()
			releaseSandboxHome(msg.SessionID)
			fail("could not start the sandbox container: " + err.Error())
			return
		}
		if local != nil {
			runtime, runtimeErr := h.cfg.Workspaces.Runtime(ctx, local, container)
			if runtimeErr != nil {
				cancel()
				releasePlugins()
				fail("workspace runtime authority: " + runtimeErr.Error())
				return
			}
			container = runtime.ID
			if remoteWorkspace {
				instructions, discoverErr := runtime.discoverInstructions(ctx)
				if discoverErr != nil {
					cancel()
					releasePlugins()
					fail("workspace runtime discovery unavailable")
					return
				}
				skillList, agentTypes = instructions.Skills, instructions.Agents
				sess.skills = skillList
			}
			productionExplorer, runtimeErr = local.runtimeExplorer(ctx, runtime)
			if runtimeErr != nil {
				cancel()
				releasePlugins()
				fail("workspace explorer: " + runtimeErr.Error())
				return
			}
		}
		prefix = sandboxExecPrefix(container)
		sess.sandboxed = true
		sess.sandboxCheck = make(chan struct{}, 1)
		// The session hears it when the sign-in its sandbox got needs refreshing on this machine.
		setSandboxHomeNotifier(msg.SessionID, func(text string) {
			emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "error", Payload: agent.ErrorPayload{Message: text, Retryable: true}})
		})
	}

	if msg.CommandSteps != nil && ad == nil && !msg.RecoverQuestions {
		if !msg.RestrictTools || (!msg.Sandbox && !h.cfg.FixedCommandStepsInPod) || msg.CommandSteps.Validate() != nil {
			cancel()
			releasePlugins()
			if msg.Sandbox {
				removeSandboxContainer(msg.SessionID)
			}
			fail("fixed command steps require an approved definition and an isolated unattended runtime")
			return
		}
	}

	// Install trusted bodies outside the repository and shared home. Restricted
	// sessions retain the compact rules because their file tools cannot read here.
	var pack *skillPack
	if !msg.RestrictTools && msg.Engine != "openclaw" {
		pack, err = prepareSkillPackWithAccess(prefix, effectiveSkillPolicy(msg.SkillPolicy), sessionSkillDir(h.skillStateDir, msg.SessionID), h.cfg.SkillReadGroup)
		if err != nil {
			// A stopped runtime is owned by the driver's existing terminal path. Do
			// not replace its Docker exit evidence with a generic preparation error.
			dead := false
			if prefix.enabled() {
				_, dead = sandboxContainerExit(prefix.container())
			}
			if !prefix.enabled() || !dead {
				cancel()
				releasePlugins()
				if prefix.enabled() {
					removeSandboxContainer(msg.SessionID)
				}
				fail("Could not prepare session skills")
				return
			}
			pack = nil
		}
		if pack != nil {
			guide += pack.guide()
		}

		if useClaudeCode && pack != nil {
			pluginDirs = append(pluginDirs, pack.dir)
		}
		if pack != nil && !prefix.enabled() {
			// The reserved namespace belongs only to this verified pack. Project
			// frontmatter must not win the built-in resolver's first-name match.
			trusted := make([]skills.Skill, 0, len(pack.entries)+len(skillList))
			for _, entry := range pack.entries {
				trusted = append(trusted, skills.Skill{Name: "blerg:" + entry.Name, Description: entry.Description, Dir: pack.dir + "/skills/" + entry.Name})
			}
			for _, entry := range skillList {
				if !strings.HasPrefix(entry.Name, "blerg:") {
					trusted = append(trusted, entry)
				}
			}
			skillList = trusted
			sess.skills = skillList
		}
	}
	emitter.skillObserver = newSkillObserver(ctx, msg.SessionID, msg.Engine, effectiveSkillPolicy(msg.SkillPolicy))
	emitter.skillObserver.pack = pack
	emitter.skillObserver.initialPath = filepath.Join(sessionSkillDir(h.skillStateDir, msg.SessionID), "initial-delivered")
	emitter.skillObserver.compact = pack == nil
	// The MCP gateway config file, written before any turn (inside the
	// container for a sandbox) so a session that cannot get its grant fails
	// here rather than running without it.
	var mcpFile *mcpConfigFile
	var ccOpts []ccOption
	if msg.RestrictTools {
		// Restricted (a cron's, or a board-started grant session). A grant alone
		// is not: the driver adds only the grant's own flags for it.
		ccOpts = append(ccOpts, withRestrictTools())
	}
	// Whether a person is reading the chat as the session works: the driver says so in the
	// system prompt of every unrestricted turn ("" from an older server is interactive).
	ccOpts = append(ccOpts, withInteraction(msg.Interaction), func(o *ccOptions) {
		o.Verbosity = msg.Verbosity
		o.SkillPolicy = msg.SkillPolicy
		o.VerbositySource = func() string { value, _ := sess.verbosity.Load().(string); return value }
	}, withMarkerNonce(markerNonce))
	if !msg.Sandbox && !msg.RestrictTools {
		// Claude Code's own sandbox, when the person runs it: the session's settings let the
		// messaging CLI through (claudesandbox.go). A restricted session has no shell to need it.
		sandboxSettings, note := claudeSandboxException(env, h.cfg.HomeDir, workDir)
		ccOpts = append(ccOpts, withClaudeSandboxSettings(sandboxSettings))
		if note != "" {
			log.Printf("agent session %s: %s", msg.SessionID, note)
			emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "error", Payload: agent.ErrorPayload{Message: note, Retryable: true}})
		}
	}
	if len(pluginDirs) > 0 {
		ccOpts = append(ccOpts, withPluginDirs(pluginDirs))
	}
	if !useCodex && useClaudeCode && (msg.MCPGateway != nil || (h.cfg.ServerHTTP != "" && msg.SessionToken != "")) {
		mcpFile = newMCPConfigFile(msg.MCPGateway, prefix)
		mcpFile.sessionFiling = h.cfg.ServerHTTP != "" && msg.SessionToken != ""
		if _, err := mcpFile.Ensure(); err != nil {
			cancel()
			if msg.Sandbox {
				removeSandboxContainer(msg.SessionID)
			}
			releasePlugins()
			fail(err.Error())
			return
		}
		ccOpts = append(ccOpts, withMCPConfigSource(mcpFile))
		sess.mcp = mcpFile
	}
	if useCodex && (msg.RestrictTools || msg.MCPGateway != nil) {
		var runtime *codexRestrictedRuntime
		var err error
		if msg.RestrictTools {
			runtime, err = prepareCodexRestrictedRuntime(ctx, workDir, grantSource, prefix, msg.MCPGateway, h.cfg.CredentialSource != nil)
		} else {
			runtime, err = prepareCodexGrantedRuntime(ctx, runtimeHome, prefix, msg.MCPGateway)
		}
		if err != nil {
			cancel()
			if msg.Sandbox {
				removeSandboxContainer(msg.SessionID)
			}
			releasePlugins()
			fail(err.Error())
			return
		}
		sess.codexRestricted = runtime
	}

	var loop *agent.Loop
	var driver sessionDriver
	switch {
	case cliEngine:
		spec := engineRegistry[msg.Engine]
		log.Printf("agent session %s: %s driver", msg.SessionID, spec.DisplayName)
		driver = spec.NewAgentDriver(AgentDriverOpts{
			CredentialSource: h.cfg.CredentialSource, Spec: spec, WorkDir: workDir, Model: model, Effort: msg.Effort,
			SessionID: msg.SessionID, MarkerNonce: markerNonce, Emitter: emitter, Env: env,
		})
		if cx, ok := driver.(*codexDriver); ok {
			cx.Verbosity = msg.Verbosity
			cx.SkillPolicy = msg.SkillPolicy
			cx.skillPack = pack
			cx.DeveloperInstructions = ccSystemPromptForPolicy(msg.Interaction, effectiveSkillPolicy(msg.SkillPolicy)) + verbosityParagraph(msg.Verbosity) + guide
			cx.AskUser = h.questionAskerAt(msg.HostGeneration, msg.SessionID, emitter, markerNonce, func() string { cx.mu.Lock(); defer cx.mu.Unlock(); return cx.usageTurnID }, msg.SessionToken)
			cx.CodexHome = pluginHome
			if pluginConfig != nil {
				cx.RuntimeConfig = pluginConfig
			}

			if sess.codexRestricted != nil {
				cx.RestrictedRuntime = sess.codexRestricted
				if h.cfg.ServerHTTP != "" && msg.SessionToken != "" {
					cx.RestrictedRuntime.filing = &sessionFilingTool{server: h.cfg.ServerHTTP, session: msg.SessionID, initialToken: msg.SessionToken, stateDir: DaemonStateDir()}
					cx.RestrictedRuntime.specs = append(cx.RestrictedRuntime.specs, sessionBuiltinSpecs()...)
				}
				cx.CodexHome = sess.codexRestricted.Home
			}
		}
		if cx, ok := driver.(*codexDriver); ok && sess.codexRestricted == nil && h.cfg.ServerHTTP != "" && msg.SessionToken != "" {
			if cx.RuntimeConfig == nil {
				cx.RuntimeConfig = map[string]any{}
			}
			cx.RuntimeConfig["mcp_servers."+sessionFilingMCPName] = codexSessionFilingStdio()
		}
		if cx, ok := driver.(*codexDriver); ok && h.recordable(msg) {
			sess.record = h.keepRecord(msg, workDir, model, ad)
			cx.onThreadID = func(id string) { sess.record.update(func(r *AgentRecord) bool { r.CodexThreadID = id; return true }) }
			cx.onEngine = sess.record.setEngine
			cx.onOpenWork = sess.record.setOpenWork
			cx.onKnownChildren = sess.record.setKnownSubagents
			if ad != nil {
				cx.threadID = ad.resumeID
				cx.seedKnownChildren(append(append([]OpenSubagent(nil), ad.rec.KnownSubagents...), ad.rec.OpenSubagents...))
				cx.usageTurnID = ad.rec.CurrentTurnID
				// What was cut off, then why the daemon restarted (as finishAdoption shows it).
				note := h.adoptionWork(ad.rec)
				if note != "" && ad.resumeID != "" {
					note += "\n\n" + h.restartCauseWords(ad.rec)
				}
				cx.adoptionNote = note
			}
		}

		if nativeDriver, ok := driver.(engineSessionDriver); ok && h.recordable(msg) {
			sess.record = h.keepRecord(msg, workDir, model, ad)
			var state *EngineSessionState
			if ad != nil {
				state = ad.rec.EngineSession
			}
			if err := nativeDriver.SetEngineSession(state, func(s EngineSessionState) {
				sess.record.update(func(r *AgentRecord) bool { r.EngineSession = &s; return true })
			}); err != nil {
				cancel()
				fail("The native engine conversation identity is invalid")
				return
			}
			nativeDriver.SetEngineObserver(sess.record.setEngine)
			if msg.RequireRecoveryReady {
				nativeDriver.SetNativeResumeGate(h.waitRecoveryReady)
			}
		}
		if ox, ok := driver.(*openclawDriver); ok {
			ox.skillGuide = compactSessionGuide(msg.Interaction, effectiveSkillPolicy(msg.SkillPolicy)) + guide + " " + agent.MarkerInstructions(markerNonce)
		}
		if hx, ok := driver.(*hermesDriver); ok {
			if sess.record != nil {
				hx.onOpenWork = sess.record.setOpenWork
			}
			hx.DeveloperInstructions = ccSystemPromptForPolicy(msg.Interaction, effectiveSkillPolicy(msg.SkillPolicy)) + verbosityParagraph(msg.Verbosity) + guide + " " + agent.MarkerInstructions(markerNonce)
			if ad != nil {
				hx.adoptionNote = h.adoptionWork(ad.rec)
				if hx.adoptionNote != "" {
					hx.adoptionNote += "\n\n" + h.restartCauseWords(ad.rec)
				}
			}
			hx.AskUser = h.questionAskerAt(msg.HostGeneration, msg.SessionID, emitter, markerNonce, nil, msg.SessionToken)
		}
	case useClaudeCode:
		log.Printf("agent session %s: claude-code driver (the engine's own login)", msg.SessionID)
		cc := newClaudeCodeDriver(workDir, model, msg.Effort, emitter, env, ccOpts...)
		cc.skills, cc.home = skillList, h.cfg.HomeDir
		cc.workspaceGuide = guide
		if pack != nil {
			cc.workflowPluginDir = pack.dir
		}
		if h.cfg.UsageLimits != nil {
			cc.onRateLimit = h.cfg.UsageLimits.ClaudeRateLimited
		}
		driver = cc
		if h.recordable(msg) {
			sess.record = h.keepRecord(msg, workDir, model, ad)
			cc.onSessionID = sess.record.setClaudeSessionID
			cc.onEngine = sess.record.setEngine
			cc.onOpenWork = sess.record.setOpenWork
		}
		if ad != nil {
			// What was cut off goes with the next message: the person's, or recovery's own continue
			// (finishAdoption).
			a := adoption{hadConversation: ad.rec.ClaudeSessionID != "", cutOff: ad.rec.TurnActive,
				work:  h.adoptionWork(ad.rec),
				cause: h.restartCauseWords(ad.rec)}
			cc.adopt(ad.resumeID, a)
			cc.usageTurnID = ad.rec.CurrentTurnID
			// The agent may resume what the restart cut off: its runs open as resumed subagents.
			_, agents := cutOffSplit(ad.rec.OpenTasks, ad.rec.OpenSubagents)
			cc.seedKnownAgents(agents)
		}
	default:
		// The native loop's provider, registry, data-plane context and system prompt (with the
		// enabled plugins' SessionStart hook context) are built here, after the engine decision:
		// a CLI engine never uses them, and preparing them runs plugin hook commands.
		messenger := NewLoopMessenger(LoopMessengerConfig{
			Context: ctx, BaseURL: h.cfg.ServerHTTP, TokenSource: h.nativeHTTPToken(msg), SessionID: msg.SessionID, MarkerNonce: markerNonce, HostGeneration: msg.HostGeneration,
			OnAnswer: func(answer agent.AskAnswer) {
				if loop != nil {
					loop.AnswerAsk(answer)
				}
			},
		})
		loopCfg := h.nativeLoopConfig(msg, nativeLoopInputs{
			workDir: workDir, env: env, model: model, skills: skillList, agentTypes: agentTypes, workspaceGuide: guide, startCommand: startCommand,
			emitter: emitter, messenger: messenger, confined: msg.Sandbox || msg.RestrictTools || prefix.enabled(),
		})
		loopCfg.MarkerNonce = markerNonce
		loop = agent.NewLoop(loopCfg)
		loop.AddTool(agent.AgentTool(loop, agentTypes, agent.DefaultSpawn))
		loop.InstallMessagingTools()
		driver = loop
	}
	{
		bounded, ok := driver.(interface{ useCommandBoundary(func(*exec.Cmd) error) })
		_, native := driver.(*agent.Loop)
		if !ok && !native {
			cancel()
			mcpFile.Remove()
			releasePlugins()
			fail("engine cannot enter the cluster process boundary")
			return
		}
		if ok {
			bounded.useCommandBoundary(startCommand)
		}
	}
	if prefix.enabled() {
		// Belt and braces: the refusals above mean only a containable driver
		// can get here, so a driver that cannot take the prefix is a bug —
		// refuse rather than silently run the engine on the host.
		sb, ok := driver.(sandboxedDriver)
		if !ok {
			cancel()
			mcpFile.Remove()
			removeSandboxContainer(msg.SessionID)
			releasePlugins()
			fail(sandboxUnsupportedDriverRefusal)
			return
		}
		sb.useSandbox(prefix)
	}
	if restore != nil || note != "" || ad != nil || msg.RecoverQuestions {
		h.recoverOrDeferQuestions(ctx, msg)
	}
	if len(restore) > 0 {
		driver.RestoreContext(restore)
	}
	if native != nil {
		fault := func() {
			if sess.inputFault.CompareAndSwap(false, true) {
				cancel()
				go h.sendError(msg.SessionID, "Native conversation identity could not be retained; the session stopped before accepting more work.")
				go h.kill(msg.SessionID, 1)
			}
		}
		if err := native.bind(driver, h.cfg.HomeDir, fault); err != nil {
			cancel()
			mcpFile.Remove()
			if sess.codexRestricted != nil {
				sess.codexRestricted.Close()
			}
			releasePlugins()
			fail(err.Error())
			return
		}
	}

	if local != nil && local.host != nil {
		if err := local.host.driverStarting(); err != nil {
			cancel()
			releasePlugins()
			fail(hostDriverStartRefusal(err))
			return
		}
	}
	runDone := make(chan struct{})
	sess.runDone = runDone
	sess.loop = driver
	var savedClock *persontime.Account
	if ad != nil {
		savedClock = ad.rec.PersonTime
	}
	sess.bindInputClock(driver, savedClock)
	sess.cancel = cancel
	go sess.processMonitor.run(ctx)
	sess.plugins = len(pluginDirs) > 0
	sess.pluginSpecs = appliedPluginSpecs
	if ad != nil {
		sess.pluginRequests = maps.Clone(ad.rec.PluginRequests)
		// A queued selection was never confirmed by the replacement engine.
		// Let the server replay its durable approval after adoption; only
		// terminal results can suppress a new attempt on this driver.
		for id, result := range sess.pluginRequests {
			if result.State == "queued" {
				delete(sess.pluginRequests, id)
			}
		}
	}
	sess.pluginHome = pluginHome != ""

	h.mu.Lock()
	h.sessions[msg.SessionID] = sess
	h.mu.Unlock()
	clonePath = "" // the session owns it now: kill releases it
	if productionExplorer != nil {
		h.BindWorkspaceExplorer(msg.SessionID, productionExplorer)
		productionExplorer = nil
	} else if sess.sandboxed {
		h.BindWorkspaceExplorer(msg.SessionID, &legacySandboxExplorer{id: msg.SessionID, alias: workDir, live: h.workspaceFileBinding(msg.SessionID).live})
	}

	// Periodic resend covers lost acks and transient server-side persist
	// failures (the server acks only after a successful DB append).
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if emitter.pendingCount() > 0 {
					emitter.resend()
				}
			}
		}
	}()

	if ad == nil {
		_ = h.sender.Send(protocol.SessionStarted{
			Type: "session_started", SessionID: msg.SessionID,
			ProjectPath: workDir, Repo: msg.Repo, Title: msg.Title, Model: model,
			Kind: "agent",
		})
	}
	// What the session has loaded, for the Skills & plugins panel. Claude
	// Code reports its own from each turn's init line (claudeCodeDriver); the
	// native loop knows its lists; other engines may have a best-effort
	// source on their EngineSpec. Nothing else is guessed.
	var caps capEmitter
	switch {
	case loop != nil:
		caps.emit(emitter, nativeCapabilities(model, skillList, agentTypes, loop.ToolDefs(), workDir, h.cfg.HomeDir))
	case cliEngine:
		_, codexRuntimeCaps := driver.(*codexDriver)
		_, genericRuntimeCaps := driver.(engineSessionDriver)
		if codexRuntimeCaps || genericRuntimeCaps {
			break
		}
		if p, ok := engineCapabilities(engineRegistry[msg.Engine], model, CapabilityContext{
			WorkDir: workDir, HomeDir: h.cfg.HomeDir, Sandboxed: prefix.enabled(),
		}); ok {
			caps.emit(emitter, p)
		}
	}
	if msg.RequireRecoveryReady {
		gated, ok := driver.(interface {
			SetRecoveryInputGate(func(context.Context), func() bool)
		})
		if !ok {
			// A future recoverable engine must implement worker admission before it can run delegated work.
			cancel()
			h.Kill(msg.SessionID)
			return
		}
		gated.SetRecoveryInputGate(h.waitRecoveryReady, h.recoveryInputReady)
	}
	var initialInput agent.Input
	metadata := h.initialPlanNudge(ctx, msg.SessionID, agent.Input{ClientID: msg.InitialPromptClientID, Source: msg.InitialPromptSource}, ad != nil || strings.TrimSpace(msg.InitialPrompt) == "")
	sess.inputClock.Apply(agent.Input{PersonTime: metadata.PersonTime})
	if ad == nil && strings.TrimSpace(msg.InitialPrompt) != "" {
		source := msg.InitialPromptSource
		if source == "" {
			source = "chat"
		}
		initialInput = agent.Input{Text: msg.InitialPrompt, Source: source, ClientID: msg.InitialPromptClientID}
		initialInput.PlanNudge, initialInput.PersonTime = metadata.PlanNudge, metadata.PersonTime
	}
	nativeOwned = true
	startSession := func() {
		runOwnsRoot := false
		defer func() {
			if native != nil && !runOwnsRoot {
				_ = native.root.Close()
			}
		}()
		if msg.CommandSteps != nil && ad == nil && !msg.RecoverQuestions {
			redactions := []string{msg.SessionToken, msg.BoardToken, msg.GitToken, h.cfg.DaemonToken, h.cfg.APIKey}
			for _, value := range msg.ExtraEnv {
				redactions = append(redactions, value)
			}
			if h.cfg.DaemonTokenSource != nil {
				redactions = append(redactions, h.cfg.DaemonTokenSource())
			}
			if msg.MCPGateway != nil {
				for _, server := range msg.MCPGateway.Servers {
					redactions = append(redactions, server.Token)
				}
			}
			results, err := commandsteps.RunWithStart(ctx, msg.CommandSteps, workDir, env, []string(prefix), startCommand, redactions...)
			for _, result := range results {
				emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "cron_command_result", Payload: result})
			}
			if err != nil {
				exitCode, reason := 1, "fixed command steps could not complete"
				if ctx.Err() != nil {
					exitCode, reason = 0, "Stopped fixed command steps and the pending turn."
				}
				cancel()
				close(runDone)
				h.killWith(msg.SessionID, exitCode, reason) //nolint:contextcheck // teardown must finish after startup cancellation using its own bounded cleanup deadline
				return
			}
			initialInput.Text += commandsteps.Prompt(results)
		}
		if msg.CommandSteps != nil && ad == nil && !msg.RecoverQuestions {
			sess.stepMu.Lock()
			defer sess.stepMu.Unlock()
		}
		if ctx.Err() != nil {
			close(runDone)
			if msg.CommandSteps != nil && ad == nil && !msg.RecoverQuestions {
				h.killWith(msg.SessionID, 0, "Stopped fixed command steps and the pending turn.") //nolint:contextcheck // startup owns teardown after cancellation
			}
			return
		}
		driver.Start()
		if prefix.enabled() {
			// A container that stops ends the session with Docker's reason, whatever the engine.
			h.sandboxWatches.Add(1)
			go func() {
				defer h.sandboxWatches.Done()
				h.watchSandbox(ctx, msg.SessionID, sess, prefix.container(), sess.sandboxCheck)
			}()
		}
		if source, ok := driver.(mcpStatusSource); ok {
			if gate, supported := driver.(interface{ SetMCPInputGate(func(context.Context)) }); supported {
				engine := msg.Engine
				if engine == "" {
					engine = "claude"
				}
				tracker := newMCPTracker(ctx, engine, source, emitter, mcpTrackerOptions{
					Wait:      parseMCPPromptWait(os.Getenv("BLERG_RUNNER_MCP_PROMPT_WAIT_S")),
					FirstUsed: mcpFirstPromptUsed(restore, ad),
				})
				sess.mcpState.Store(tracker)
				gate.SetMCPInputGate(tracker.beforeFirstPrompt)
			}
		}
		runOwnsRoot = true
		go func() {
			func() {
				defer close(runDone)
				if native != nil {
					defer func() { _ = native.root.Close() }()
				}
				driver.Run(ctx)
			}()
			if ctx.Err() == nil {
				h.runtimeStopped(msg.SessionID, sess) //nolint:contextcheck // teardown deliberately uses its own bounded deadline after engine cancellation
			}
		}()
		if ad != nil {
			h.finishAdoption(ad, sess, driver, msg)
			return
		}
		if note != "" {
			// The daemon's note, not the person's: source "system" keeps it off their name.
			driver.EnqueueInput(agent.Input{Text: note, Source: "system"})
		}
		if strings.TrimSpace(msg.InitialPrompt) != "" {
			if msg.CommandSteps != nil && ad == nil && !msg.RecoverQuestions {
				h.deliverInput(sess, msg.SessionID, initialInput)
			} else {
				h.UserInput(msg.SessionID, initialInput) //nolint:contextcheck // durable input and adoption queues own delivery lifetime independently of startup
			}
		} else if note == "" {
			// Nothing queued: the session is ready and waiting for its first
			// message. Say so now — otherwise the row sits at "starting" until
			// the next heartbeat reconciles it, and the browser keeps showing
			// the start panel for a session that is already live. (With work
			// queued, the driver's own "running" is the transition.)
			_ = h.sender.Send(protocol.SessionStateChanged{
				Type: "session_state_changed", SessionID: msg.SessionID, Status: "idle",
			})
		}
		if msg.CommandSteps != nil && ad == nil && !msg.RecoverQuestions {
			for _, in := range sess.stepInputs {
				h.deliverInput(sess, msg.SessionID, in)
			}
			sess.stepInputs = nil
			sess.stepsPending = false
		}
	}
	if msg.CommandSteps != nil && ad == nil && !msg.RecoverQuestions {
		go startSession()
	} else {
		startSession()
	}
}

func (h *AgentHost) get(sessionID string) *agentSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[sessionID]
}

// UserMessage delivers a user message: harness slash-commands are
// intercepted, skill slash-commands resolve to skill content, plain text is
// enqueued as-is.
func (h *AgentHost) UserMessage(sessionID, text, source string) {
	h.UserInput(sessionID, agent.Input{Text: text, Source: source})
}

// UserInput is UserMessage with the sender's client id (in.ClientID), echoed on the message's
// user_message.
func (h *AgentHost) UserInput(sessionID string, in agent.Input) {
	sess := h.get(sessionID)
	if sess == nil {
		// Being brought back after a restart: the message waits for it.
		if h.holdForAdoption(sessionID, in) {
			return
		}
		// Not a session this daemon is hosting (it ended, or it was lost in a restart and could
		// not be adopted). Say so in its transcript rather than swallowing the message.
		h.reportUndelivered(sessionID, in.ClientID)
		return
	}
	in = sess.inputClock.Apply(in)
	sess.stepMu.Lock()
	defer sess.stepMu.Unlock()
	if sess.stepsPending {
		sess.stepInputs = append(sess.stepInputs, in)
		return
	}
	h.deliverInput(sess, sessionID, in)
}

func (h *AgentHost) deliverInput(sess *agentSession, sessionID string, in agent.Input) {
	if sess.inputFault.Load() {
		h.reportUndelivered(sessionID, in.ClientID)
		return
	}
	if in.Source == "" {
		in.Source = "chat"
	}
	text := in.Text
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "/model ") {
		sess.changeModel(strings.TrimSpace(strings.TrimPrefix(trimmed, "/model ")), "", "command")
		return
	}
	if strings.HasPrefix(trimmed, "/effort ") {
		sess.changeModel("", strings.TrimSpace(strings.TrimPrefix(trimmed, "/effort ")), "command")
		return
	}
	send, receipt, err := sess.inputs.accept(in)
	if err != nil {
		sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "error", Payload: agent.ErrorPayload{Message: "Message not delivered: it could not be safely queued (" + err.Error() + ").", Retryable: true, ClientID: in.ClientID}})
		return
	}
	if receipt != nil {
		sess.emitter.Replay(*receipt)
		return
	}
	if !send {
		return
	}
	if notice := sess.processLimit.Swap(nil); notice != nil {
		in.ProcessLimit = *notice
	}
	if resolved, ok, err := skills.ResolveSlash(sess.skills, trimmed); sess.engine != "codex" && err == nil && ok {
		// The engine gets the skill's instructions; the transcript keeps what the person typed.
		in.Text, in.Shown = resolved, text
		sess.loop.EnqueueInput(sess.withVerbosity(in))
		return
	}
	sess.loop.EnqueueInput(sess.withVerbosity(in))
}

// TaskLimit tells a session that its process tree refused a new task. The person reads the line at
// once. The agent reads it with its next input, whatever that is: this never sends one, because a
// background process must not start turns, and no engine can promise that a message sent during a turn
// starts no other (the turn can end first, or its last response can already be on its way).
func (h *AgentHost) TaskLimit(sessionID, message string) {
	sess := h.get(sessionID)
	if sess == nil {
		return
	}
	sess.processLimit.Store(&message)
	sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "user_message", Payload: agent.UserMessagePayload{Text: message, Source: "system"}})
}

// SetModel applies a model/effort change from the UI.
func (h *AgentHost) SetModel(sessionID, model, effort string) {
	if sess := h.get(sessionID); sess != nil {
		sess.changeModel(model, effort, "ui")
	}
}

// RefreshTools asks the session's engine to list its MCP tools again (a grant was re-pinned or
// extended). Engines that cannot are left alone.
func (h *AgentHost) RefreshTools(sessionID string) {
	sess := h.get(sessionID)
	if sess == nil {
		return
	}
	if r, ok := sess.loop.(toolRefresher); ok {
		r.refreshTools()
	}
}

// changeModel is the ONE gate every in-session model/effort change passes —
// a /model or /effort chat command, or the UI's switch — before any driver
// sees it: both values are checked against the session engine's rules
// (internal/models), and a refused change never reaches the driver (whose
// SetModel checks again) or the session row (model_changed). The refusal is
// said in the transcript instead.
func (sess *agentSession) changeModel(model, effort, source string) {
	if model == "" && effort == "" {
		return
	}
	if !models.ValidModelFor(sess.engine, model) || !models.ValidEffortFor(sess.engine, effort) {
		msg := fmt.Sprintf("ignored invalid model %q / effort %q", model, effort)
		if levels := models.EffortsFor(sess.engine); effort != "" && len(levels) > 0 {
			msg += " — effort is one of " + strings.Join(levels, ", ")
		} else if effort != "" {
			msg += " — this engine takes no effort"
		}
		if sess.emitter != nil {
			sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "error",
				Payload: agent.ErrorPayload{Message: msg, Retryable: true}})
		}
		return
	}
	sess.loop.SetModel(model, effort, source)
}

// Has reports whether sessionID is a live agent session on this host.
func (h *AgentHost) Has(sessionID string) bool { return h.get(sessionID) != nil }

// Interrupt cancels the session's in-flight turn.
// ReleaseHeldPrompt is idempotent and never creates or resumes a session.
func (h *AgentHost) ReleaseHeldPrompt(sessionID string) {
	if sess := h.get(sessionID); sess != nil {
		if tracker := sess.mcpState.Load(); tracker != nil {
			tracker.release()
		}
	}
}

// The optional legacy target is accepted for wire compatibility, never compared.
func (h *AgentHost) Interrupt(sessionID string, _ ...string) {
	sess := h.get(sessionID)
	if sess == nil {
		h.mu.Lock()
		pending := h.adopting[sessionID]
		reason := "The worker is not available. No work was deleted."
		if pending != nil && pending.failed != "" {
			reason = pending.failed + " Stop cannot finish until workspace cleanup can be verified. All work is retained."
		}
		h.mu.Unlock()
		newWSEmitter(h.sender, sessionID, nil).Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "stop_result", Payload: map[string]string{"state": "failed", "message": reason}})
		return
	}
	sess.stepMu.Lock()
	if sess.stepsPending {
		sess.cancel()
		sess.stepInputs = nil
		sess.stepMu.Unlock()
		sess.emitStopResult("stopped", "Stopped fixed command steps and the pending turn.")
		return
	}
	sess.stepMu.Unlock()
	work := sess.status.Load() != "idle"
	if driver, ok := sess.loop.(interface{ HasInterruptibleWork() bool }); ok {
		work = driver.HasInterruptibleWork()
	}
	sess.stopMu.Lock()
	if sess.stopInProgress {
		sess.stopMu.Unlock()
		sess.emitStopResult("stopping", "Stopping the current work.")
		return
	}
	if !sess.stopCompleted.IsZero() && time.Since(sess.stopCompleted) < 500*time.Millisecond {
		sess.stopMu.Unlock()
		// This reports the previous Stop without settling the new turn's recovery state.
		sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "stop_result", Payload: map[string]string{"state": "stopped", "message": "Stopped the previous work. The next turn is starting; try Stop again.", "notice_only": "true"}})
		return
	}
	if !work && len(sess.stopBackground) > 0 {
		sess.stopCompleted = time.Now()
		sess.stopMu.Unlock()
		sess.record.requestStop()
		sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "background_wait_stopped", Payload: map[string]string{"message": "Stopped waiting; background work may still be running."}})
		sess.emitStopResult("stopped", "Stopped waiting; background work may still be running.")
		return
	}
	if !work {
		sess.stopMu.Unlock()
		sess.emitStopResult("idle", "There is no active turn to stop.")
		return
	}
	sess.stopInProgress = true
	sess.stopMu.Unlock()
	sess.record.requestStop()
	sess.emitStopResult("stopping", "Stopping the current work.")
	sess.loop.Interrupt()
	// A natural completion can race admission of Stop. Do not retain intent for
	// unrelated queued work when the driver found nothing left to interrupt.
	remaining := sess.status.Load() != "idle"
	if driver, ok := sess.loop.(interface{ HasInterruptibleWork() bool }); ok {
		remaining = driver.HasInterruptibleWork()
	}
	if !remaining {
		sess.stopMu.Lock()
		pending := sess.stopInProgress
		sess.stopInProgress = false
		sess.stopMu.Unlock()
		if pending {
			sess.record.turnEnded("interrupted")
			sess.emitStopResult("idle", "There is no active turn to stop.")
		}
	}
}

func (sess *agentSession) emitStopResult(state, message string) {
	sess.emitter.Emit(agent.Event{ClientEventID: ccUUID(), Ts: time.Now(), Kind: "stop_result", Payload: map[string]string{"state": state, "message": message}})
}

// agentDriverStopTimeout bounds teardown when a driver fails to honor cancellation.
var agentDriverStopTimeout = 5 * time.Second

// Kill stops the session entirely.
func (h *AgentHost) Kill(sessionID string) { h.kill(sessionID, 0) }

func (h *AgentHost) kill(sessionID string, exitCode int) { h.killWith(sessionID, exitCode, "") }

// killWith is kill with the reason a failed session's end carries (SessionEnded.Message).
func (h *AgentHost) killWith(sessionID string, exitCode int, reason string) {
	h.explorer.Unbind(sessionID)
	h.mu.Lock()
	sess := h.sessions[sessionID]
	delete(h.sessions, sessionID)
	delete(h.questionRecovery, sessionID)
	h.mu.Unlock()
	if sess == nil {
		return
	}
	if sess.localWorkspace != nil {
		message := protocol.SessionEnded{Type: "session_ended", SessionID: sessionID, ExitCode: exitCode, Message: reason}
		if err := sess.localWorkspace.RequestStop(message); err != nil {
			h.mu.Lock()
			if h.sessions[sessionID] == nil {
				h.sessions[sessionID] = sess
			}
			h.mu.Unlock()
			log.Printf("workspace stop intent retained: %v", err)
			return
		}
	}
	cleanupProven := true
	if sess.localWorkspace != nil && sess.localWorkspace.host != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := sess.localWorkspace.host.writers.Stop(cleanup)
		cancel()
		if err != nil {
			exitCode = 1
			reason = "host writer cleanup unproven"
			cleanupProven = false
		}
	}
	if h.cfg.BeforeDriverStop != nil {
		if err := h.cfg.BeforeDriverStop(sessionID); err != nil {
			exitCode = 1
			reason = "workspace writer cleanup unproven; storage retained"
			cleanupProven = false
		}
	}
	sess.emitter.close() // release any Emit blocked on a full buffer
	sess.loop.Interrupt()
	sess.cancel()
	// Drivers finish subprocess teardown and final filesystem writes after their
	// context is canceled. Keep their container, plugin home and records intact
	// until then; otherwise cleanup can race deletion or recreate killed state.
	writersStopped := true
	if sess.runDone != nil {
		timer := time.NewTimer(agentDriverStopTimeout)
		select {
		case <-sess.runDone:
		case <-timer.C:
			writersStopped = false
			log.Printf("agent session %s: driver did not stop before the cleanup deadline", sessionID)
		}
		timer.Stop()
	}
	if writersStopped && !h.frozen.Load() {
		if sess.emitter.skillObserver != nil {
			sess.emitter.skillObserver.pack.remove()
		}
		if err := os.RemoveAll(sessionSkillDir(h.skillStateDir, sessionID)); err != nil {
			failurelog.Default.Event("session_skill_cleanup", slog.LevelWarn, "cause", failurelog.Cause(err))
		}
	}
	sess.mcp.Remove() // before the container goes, so the file is deleted in it too
	if sess.codexRestricted != nil {
		sess.codexRestricted.Close()
	}
	if sess.localWorkspace != nil && sess.localWorkspace.host != nil {
		if sess.runDone != nil {
			select {
			case <-sess.runDone:
				_ = sess.localWorkspace.host.driverStopped()
			default:
			}
		}
	}
	if sess.localWorkspace != nil {
		var stopErr error
		_, stopErr = sess.localWorkspace.Stop(context.Background())

		if stopErr != nil {
			exitCode = 1
			reason = "workspace stop retained unresolved work"
			cleanupProven = false
		}
	} else if sess.sandboxed {
		// The clone's leftover work is committed inside the container before it goes, the
		// container is removed, then the branch is fetched into the repository and the clone
		// removed if it holds nothing else (sandboxclone.go). Work is never deleted.
		finishSandbox(sessionID)
	}
	if sess.pluginHome {
		h.cfg.Plugins.releaseCodex(sessionID)
	}
	if sess.plugins {
		h.cfg.Plugins.release(sessionID) // after the container: the snapshot was mounted in it
	}
	for _, generation := range sess.pluginGenerations {
		h.cfg.Plugins.release(generation)
		h.cfg.Plugins.releaseCodex(generation)
	}
	if sess.scratch != nil {
		report := ""
		if !writersStopped || scratchClonePending(sessionID) || (sess.sandboxed && !sandboxContainerGone(dockerContainerName(sessionID))) || !cleanupProven || h.scratchInUse(sess.scratch) {
			report = fmt.Sprintf("Scratch folder kept at %s: session cleanup needs attention", sess.scratch.path)
		} else {
			report = sess.scratch.remove()
		}
		if report != "" {
			log.Printf("%s", report)
		}
		reason = appendScratchReport(reason, report)
	}
	if sess.localWorkspace != nil {
		message := protocol.SessionEnded{Type: "session_ended", SessionID: sessionID, ExitCode: exitCode, Message: reason}
		if err := h.cfg.Workspaces.Finalize(context.Background(), sess.localWorkspace, message, func(message protocol.SessionEnded) error { return h.sender.Send(message) }); err != nil {
			log.Printf("workspace final delivery retained for %s: %v", sessionID, err)
			return
		}
		sess.record.delete()
		sess.inputs.close()
		removeSessionTokenFile(DaemonStateDir(), sessionID)
		removeSessionAttachments(attachmentsStateDir(h.cfg.AttachmentsStateDir), sessionID)
		return
	}
	sess.record.delete() // killed for good: nothing to host again after a restart
	sess.inputs.close()
	removeSessionTokenFile(DaemonStateDir(), sessionID)
	removeSessionAttachments(attachmentsStateDir(h.cfg.AttachmentsStateDir), sessionID)
	_ = h.sender.Send(protocol.SessionEnded{Type: "session_ended", SessionID: sessionID, ExitCode: exitCode, Message: reason})
}

// runtimeStoppedReason is what a session whose engine runtime stopped by itself is said to have
// ended with when the engine gave no reason of its own.
const runtimeStoppedReason = "The engine runtime stopped; start a new session to continue the work"

// runtimeStopped ends a session whose driver returned while the session was still meant to run:
// the engine gave up (Codex's app-server failed three times in a row, for example because its
// sandbox container is gone, or the Hermes gateway could not be kept). Nothing is left to take a
// turn, so the session must not stay listed: a daemon that still reports it has its server revive
// it to "running" at every heartbeat, and a parent watching it waits for a turn that never comes.
// It ends with a non-zero exit and the engine's reason, so its row ends as "error"
// (process_failed) with that reason, its parent is told, and its recovery record is deleted. A
// retryable failure the driver recovers from never gets here: only a Run that returned does.
func (h *AgentHost) runtimeStopped(sessionID string, sess *agentSession) {
	if h.get(sessionID) != sess {
		return // already killed (or replaced) by someone else
	}
	reason := runtimeStoppedReason
	if p := sess.stopReason.Load(); p != nil && *p != "" {
		reason = *p
	}
	log.Printf("agent session %s: the engine runtime stopped (%s); ending the session", sessionID, reason)
	h.killWith(sessionID, 1, reason)
}

// HandleAck removes a server-persisted event from the pending buffer.
func (h *AgentHost) HandleAck(sessionID, clientEventID string) {
	if sess := h.get(sessionID); sess != nil {
		if err := sess.inputs.ack(clientEventID); err != nil {
			log.Printf("agent session %s: message receipt acknowledgment could not be saved: %v", sessionID, err)
		}
		sess.emitter.ack(clientEventID)
	}
}

// ResendPending re-sends unacked events for every session (on reconnect).
func (h *AgentHost) ResendPending() {
	h.mu.Lock()
	sessions := make([]*agentSession, 0, len(h.sessions))
	for _, s := range h.sessions {
		sessions = append(sessions, s)
	}
	h.mu.Unlock()
	for _, s := range sessions {
		s.emitter.resend()
	}
}

// ActiveIDs lists live agent session IDs.
func (h *AgentHost) ActiveIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make([]string, 0, len(h.sessions)+len(h.adopting))
	for id := range h.sessions {
		ids = append(ids, id)
	}
	// Sessions still being brought back after a restart are this daemon's too: left out, the
	// server would end them as "no longer reported" while they are being restored.
	for id := range h.adopting {
		if _, hosted := h.sessions[id]; !hosted {
			ids = append(ids, id)
		}
	}
	return mergeSessionIDs(ids, h.cfg.Workspaces.PendingIDs())
}

// States reports each agent session's protocol-derived status for heartbeats.
func (h *AgentHost) States() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]string, len(h.sessions))
	for id, s := range h.sessions {
		if v, ok := s.status.Load().(string); ok {
			out[id] = v
		}
	}
	return out
}

// engineBinary reports the CLI binary an agent-kind spawn would shell out to,
// or "" for the native in-process loop, which has none. It mirrors spawn's
// driver switch and is what Manager.preflightEngine checks, so agent-kind
// gets the same actionable "not on PATH" reason every other kind gets.
func (h *AgentHost) engineBinary(msg protocol.SpawnSession) string {
	if spec, ok := engineRegistry[msg.Engine]; ok {
		return spec.Binary
	}
	// The same decision spawn makes (chooseAgentDriver): a session that will
	// run Claude Code — sandboxed, the cluster pod, or a desktop daemon with
	// `claude` installed — has a binary to preflight; the native loop has none.
	if kind, _ := h.driverFor(msg); kind == driverClaudeCode {
		return "claude"
	}
	return ""
}

func (h *AgentHost) sendError(sessionID, msg string) {
	log.Printf("agent session %s: %s", sessionID, msg)
	_ = h.sender.Send(protocol.SessionStateChanged{
		Type: "session_state_changed", SessionID: sessionID, Status: "error", Message: &msg,
	})
}

// DefaultPricing is the per-model USD/MTok table used for the session budget
// cap. Prices per the Anthropic pricing page (cache writes ≈ 1.25× input,
// cache reads ≈ 0.1× input).
func DefaultPricing() map[string]agent.Price {
	price := func(in, out float64) agent.Price {
		return agent.Price{InputPerM: in, OutputPerM: out, CacheReadPerM: in * 0.1, CacheWritePerM: in * 1.25}
	}
	return map[string]agent.Price{
		"claude-fable-5":    price(10, 50),
		"claude-opus-5":     price(5, 25),
		"claude-opus-4-8":   price(5, 25),
		"claude-sonnet-5":   price(3, 15),
		"claude-sonnet-4-6": price(3, 15),
		"claude-haiku-4-5":  price(1, 5),
	}
}

// nativeLoopInputs is what the native loop's configuration is built from.
type nativeLoopInputs struct {
	startCommand   func(*exec.Cmd) error
	workspaceGuide string
	workDir        string
	env            []string
	model          string
	skills         []skills.Skill
	agentTypes     []agent.AgentTypeDef
	emitter        agent.Emitter
	messenger      agent.Messenger
	// confined: a restricted or sandboxed session. Its preparation runs no plugin hook command
	// on the host (today a confined session never reaches the native loop: this is the backstop).
	confined bool
}

// nativeLoopConfig builds the native API loop's configuration: its provider, tool registry,
// data-plane context and system prompt. Only the native driver calls it.
func (h *AgentHost) nativeLoopConfig(msg protocol.SpawnSession, in nativeLoopInputs) agent.Config {
	skillGuide := filterSkillGuide(sessionWorkGuidePrompt(), effectiveSkillPolicy(msg.SkillPolicy))
	if msg.RestrictTools {
		skillGuide = workflowSkillsPrompt(effectiveSkillPolicy(msg.SkillPolicy))
	}
	provider := h.cfg.Provider
	if provider == nil {
		provider = anthropic.New(h.cfg.APIKey, "")
	}
	registryTools := []agent.Tool{
		tools.ReadFile(in.workDir), tools.Glob(in.workDir), tools.Grep(in.workDir),
		tools.WriteFile(in.workDir), tools.EditFile(in.workDir), tools.BashEnvWithStart(in.workDir, in.env, in.startCommand),
		agent.SkillTool(in.skills),
	}
	dataPlaneCtx := ""
	if h.cfg.ServerHTTP != "" {
		pub := tools.PublishConfig{Base: h.cfg.ServerHTTP, TokenSource: h.nativeHTTPToken(msg)}
		dp := tools.DataPlaneConfig{Base: h.cfg.ServerHTTP, TokenSource: h.nativeHTTPToken(msg), Project: msg.Repo}
		registryTools = append(registryTools,
			tools.PushMockup(in.workDir, pub), tools.PushScreenshot(in.workDir, pub),
			tools.MemoryWrite(dp), tools.MemoryDelete(dp),
			tools.KnowledgeSearch(dp))
		dataPlaneCtx = fetchDataPlaneContext(h.cfg.ServerHTTP, h.nativeHTTPToken(msg)(), msg.Repo)
	}
	return agent.Config{
		Provider:  provider,
		Emitter:   in.emitter,
		Registry:  agent.NewRegistry(registryTools...),
		System:    BuildSystemPrompt(in.workDir, h.cfg.HomeDir, in.skills, in.agentTypes, msg.Interaction, !in.confined) + verbosityParagraph(msg.Verbosity) + dataPlaneCtx + in.workspaceGuide + " " + skillGuide,
		Model:     in.model,
		Effort:    msg.Effort,
		Messenger: in.messenger,
		BudgetUSD: h.cfg.BudgetUSD,
		Pricing:   h.cfg.Pricing,
	}
}

// fetchDataPlaneContext pulls the project's memory index
// for system-prompt injection. Best-effort with a short timeout — a server
// hiccup must not block session spawn.
func fetchDataPlaneContext(base, token, project string) string {
	client := &http.Client{Timeout: 3 * time.Second}
	get := func(path string, out any) bool {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+path, nil)
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		return json.NewDecoder(resp.Body).Decode(out) == nil
	}

	var b strings.Builder
	var memories []struct {
		Name    string `json:"name"`
		Kind    string `json:"kind"`
		Summary string `json:"summary"`
	}
	if get("/api/agent/memories?project="+url.QueryEscape(project), &memories) && len(memories) > 0 {
		b.WriteString("\n\n## Project memory index (retrieve full entries with knowledge_search)\n\n")
		for _, m := range memories {
			b.WriteString("- " + m.Name + " (" + m.Kind + "): " + m.Summary + "\n")
		}
	}
	return b.String()
}

// daemonStageReporter sends start_stage events for a daemon-hosted start,
// the way the cluster pod's reporter does (runner/stages.go): the server
// merges them into the session's start plan as authoritative. Best effort —
// a report the connection drops is only a progress line.
type daemonStageReporter struct {
	sender    Sender
	sessionID string
}

func (r daemonStageReporter) report(stages ...protocol.StartStage) {
	if r.sender == nil || len(stages) == 0 {
		return
	}
	raw, err := json.Marshal(protocol.StartStagePayload{Stages: stages})
	if err != nil {
		return
	}
	_ = r.sender.Send(protocol.AgentEvent{
		Type: "agent_event", SessionID: r.sessionID, ClientEventID: ccUUID(),
		Ts: time.Now().UTC().Format(time.RFC3339Nano), Kind: protocol.StartStageKind, Payload: raw,
	})
}
