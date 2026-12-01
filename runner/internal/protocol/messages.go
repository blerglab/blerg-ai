// Package protocol defines all WebSocket message types exchanged between
// daemon, server, and browser. No logic lives here — only type definitions.
package protocol

import (
	"encoding/json"
	"time"

	"github.com/blerglab/blerg-ai/runner/internal/persontime"

	"github.com/blerglab/blerg-ai/contracts/pluginspec"

	"github.com/blerglab/blerg-ai/runner/internal/commandsteps"
	"github.com/blerglab/blerg-ai/runner/internal/models"
	"github.com/blerglab/blerg-ai/runner/skills"
)

// ─── Domain types ────────────────────────────────────────────────────────────

// DaemonInfo describes a connected daemon.
type DaemonInfo struct {
	Compatibility         bool                  `json:"compatibility,omitempty"`
	RepoInventoryLimited  bool                  `json:"repo_inventory_limited,omitempty"`
	DiscoveryVersion      int                   `json:"discovery_version,omitempty"`
	WorkspaceCapabilities WorkspaceCapabilities `json:"workspace_capabilities,omitzero"`
	OwnershipRevision     int64                 `json:"ownership_revision,omitempty"`
	ConnectionGeneration  string                `json:"connection_generation,omitempty"`
	ID                    string                `json:"id"`
	Name                  string                `json:"name"`
	Mode                  string                `json:"mode"`
	Version               string                `json:"version"`
	ReposRoot             string                `json:"repos_root"`
	Status                string                `json:"status"`
	LastSeenAt            string                `json:"last_seen_at"`
	// SandboxAvailable reports whether this daemon can actually run "Local
	// sandbox" sessions right now (the blerg-runner-sandbox image is present)
	// — surfaced in the launch UI so picking that runtime isn't a guess.
	SandboxAvailable bool `json:"sandbox_available"`
	// ClaudeCLIAvailable: the `claude` CLI is on this daemon's PATH, so a
	// Claude agent session on the host runs the user's Claude Code login.
	// AnthropicKeySet: ANTHROPIC_API_KEY is set for the daemon, so the native
	// loop is the fallback. With neither, a host Claude agent session cannot
	// run — the launch UI says so up front.
	ClaudeCLIAvailable bool `json:"claude_cli_available"`
	AnthropicKeySet    bool `json:"anthropic_key_set"`
	// SandboxClaudeCredential: a sandboxed Claude session on this daemon has
	// a credential to run with — a host ~/.claude login to mount, or
	// CLAUDE_CODE_OAUTH_TOKEN / ANTHROPIC_API_KEY in the daemon's environment
	// (sandboxClaudeCredentialEnv). false means such a spawn is refused, so
	// the launch sheet warns before Launch. nil (an older daemon) claims
	// nothing either way.
	SandboxClaudeCredential *bool `json:"sandbox_claude_credential,omitempty"`
	// AvailableEngines lists the engine IDs ("claude", "codex", "hermes",
	// "openclaw") that appear configured and usable on this daemon's host
	// right now — best-effort, same caveat as SandboxAvailable. Lets the
	// launch UI default its Engine picker to something that will actually
	// work instead of a client-side guess with no awareness of the daemon.
	AvailableEngines []string `json:"available_engines"`
	// EngineStatuses is the daemon's last per-engine report (EngineStatus),
	// with the server's person-facing reason and fix filled in. Absent from
	// an older daemon, which reports only AvailableEngines.
	EngineStatuses []EngineStatus `json:"engine_statuses,omitempty"`
	MCPGateway     bool           `json:"mcp_gateway"`
	// MCPGatewayViaServer: the daemon dials the gateway at the server's web
	// address and takes a board for a session on its host (This machine).
	MCPGatewayViaServer bool     `json:"mcp_gateway_via_server,omitempty"`
	RestrictTools       bool     `json:"restrict_tools"`
	CodexRestricted     bool     `json:"codex_restricted"`
	PluginEngines       []string `json:"plugin_engines,omitempty"`
	// CloneFrom: the daemon can clone a repository named by owner/name or URL
	// into its repos root (POST /api/sessions "clone"/"git_url"). False for
	// an older daemon, which the launch UI then offers only its folders and
	// listed repositories.
	CloneFrom bool `json:"clone_from"`
	// AllowHostCredentialClone: a This machine session on this daemon may
	// clone a private repository with the person's own token (see
	// DaemonHello.AllowHostCredentialClone). False: only Local sandbox can.
	AllowHostCredentialClone bool `json:"allow_host_credential_clone"`
	// UsageLimits is what this daemon last reported about its providers' usage
	// limits (UsageLimits), one entry per provider that has reported. Absent
	// when none has.
	UsageLimits []UsageLimits `json:"usage_limits,omitempty"`
}

// ClusterStatus summarizes the k8s cluster-runtime's configuration and live
// state for the status dashboard and the launch UI's engine gating. Never
// carries secret values — only key presence (AvailableEngines) and
// non-secret config, all safe to show in a browser.
type ClusterStatus struct {
	RuntimeTargetName     string                `json:"runtime_target_name,omitempty"`
	RuntimeTargetID       string                `json:"runtime_target_id,omitempty"`
	WorkspaceCapabilities WorkspaceCapabilities `json:"workspace_capabilities,omitzero"`
	// Configured is false when this server has no cluster runtime at all
	// (not running in k8s, or BLERG_RUNNER_AGENT_IMAGE unset) — every other
	// field is the zero value in that case.
	Configured bool `json:"configured"`
	// SandboxClusterChildren is BLERG_RUNNER_SANDBOX_CLUSTER_CHILDREN as the runner applies it:
	// "once" (a sandboxed desktop session asks for each cluster child) or "any" (it may have them
	// preapproved too). The launch sheet shows its Cluster row by it.
	SandboxClusterChildren string `json:"sandbox_cluster_children,omitempty"`
	Namespace              string `json:"namespace,omitempty"`
	Image                  string `json:"image,omitempty"`
	// DaemonID is the fixed synthetic daemon_id a cluster session is recorded
	// under only until its pod actually connects (each session pod then
	// registers as its own ephemeral per-session daemon, overwriting this).
	// Not useful for listing sessions — use GET /api/sessions?runtime=cluster
	// instead, which matches every cluster session regardless of which
	// per-pod daemon currently owns it.
	DaemonID string `json:"daemon_id,omitempty"`
	// MaxSessions is the effective concurrent cluster session cap: the admin
	// override when one is set, else BLERG_RUNNER_MAX_SESSIONS.
	MaxSessions int `json:"max_sessions,omitempty"`
	// MaxSessionsDefault is the environment value (BLERG_RUNNER_MAX_SESSIONS),
	// what the cap returns to when the override is removed.
	MaxSessionsDefault int `json:"max_sessions_default,omitempty"`
	// ActiveSessions is the count of non-terminal session Jobs, from a k8s
	// API call at most 10 seconds old. -1 means the call failed (RBAC,
	// connectivity) — "couldn't tell", not "zero".
	ActiveSessions int `json:"active_sessions"`
	// AvailableEngines lists the engine IDs whose credential Secret key is
	// actually present right now — see JobManager.AvailableEngines. OpenClaw
	// never appears here: it isn't wired into cluster sessions at all.
	AvailableEngines []string `json:"available_engines"`
	// GitConfigured reports whether the operator Secret carries a shared git
	// token (BLERG_RUNNER_GIT_TOKEN). A user who has connected their own
	// GitHub credential does not need it; a user who has not can only clone
	// when it is present. Never the token itself — only its presence.
	GitConfigured           bool   `json:"git_configured"`
	SecretName              string `json:"secret_name,omitempty"`
	OAuthSecretName         string `json:"oauth_secret_name,omitempty"`
	CPURequest              string `json:"cpu_request,omitempty"`
	MemRequest              string `json:"mem_request,omitempty"`
	CPULimit                string `json:"cpu_limit,omitempty"`
	MemLimit                string `json:"mem_limit,omitempty"`
	PodTTLSeconds           int64  `json:"pod_ttl_seconds,omitempty"`
	PodIdleTimeoutSeconds   int64  `json:"pod_idle_timeout_seconds"`
	TerminationGraceSeconds int64  `json:"termination_grace_seconds,omitempty"`
	TTLSecondsAfterFinished int64  `json:"ttl_seconds_after_finished,omitempty"`
}

// MyCredentials reports which personal credentials the calling account has
// stored in blerg-core — presence only, never a value. Engines are the agent
// engine ids ("claude", "codex", …); git-provider credentials ("github",
// "gitlab", … — every kind gitprovider.Default registers) are reported
// separately as Git/GitProviders because the UI treats them differently
// (they gate cloning and repo listing, not engine choice).
type MyCredentials struct {
	// Engines is never nil, so it serialises as [] rather than null.
	Engines []string `json:"engines"`
	// Git is true when the account holds a token for any git provider;
	// GitProviders names which ("github", "gitlab", …). Never nil.
	Git          bool     `json:"git"`
	GitProviders []string `json:"git_providers"`
	// Unavailable is true when core could not be asked at all (not
	// configured, unreachable, or an error response) — "unknown", as
	// distinct from a definite "none configured", which is an empty
	// Engines with Git false and no Unavailable.
	Unavailable bool `json:"unavailable,omitempty"`
}

// SessionInfo describes a terminal or agent session.
type SessionInfo struct {
	WorkerKind           string                  `json:"worker_kind,omitempty"`
	RuntimeTargetID      string                  `json:"runtime_target_id,omitempty"`
	DesktopCompatibility bool                    `json:"desktop_compatibility,omitempty"`
	DesktopStatus        string                  `json:"desktop_status,omitempty"`
	DesktopStatusReason  string                  `json:"desktop_status_reason,omitempty"`
	Workspace            *WorkspaceManifest      `json:"workspace,omitempty"`
	WorkspaceResults     []WorkspaceMemberResult `json:"workspace_results,omitempty"`
	RepositoryRequest    *RepositoryRequest      `json:"repository_request,omitempty"`

	ArchivedAt           *string `json:"archived_at,omitempty"`
	SteeringSupported    bool    `json:"steering_supported"`
	LimitResumeSupported bool    `json:"limit_resume_supported,omitempty"`
	ID                   string  `json:"id"`
	DaemonID             string  `json:"daemon_id"`
	Status               string  `json:"status"`
	ProjectPath          string  `json:"project_path"`
	Repo                 string  `json:"repo"`
	Title                string  `json:"title"`
	Model                string  `json:"model,omitempty"`
	Engine               string  `json:"engine,omitempty"` // "" (claude) | "codex" | "hermes" | "openclaw"
	Effort               string  `json:"effort,omitempty"`
	StartedAt            string  `json:"started_at"`
	EndedAt              *string `json:"ended_at,omitempty"`
	Unread               bool    `json:"unread"`
	Starred              bool    `json:"starred"`
	Emoji                string  `json:"emoji"`
	Color                string  `json:"color"`
	Kind                 string  `json:"kind,omitempty"` // "" | "tmux" | "agent"
	ParentSessionID      *string `json:"parent_session_id,omitempty"`
	Runtime              string  `json:"runtime,omitempty"` // "daemon" | "docker" | "cluster"
	SkipPermissions      bool    `json:"skip_permissions"`
	ErrorReason          string  `json:"error_reason,omitempty"` // filled by Task 6; declared here so the row/info shapes change once
	// EndReason is why the session ended — a code from a fixed vocabulary
	// (db/session_end.go) — and EndedBy the actor that ended it, when one did.
	// Both absent for a live session and for rows ended before migration 018.
	EndReason string   `json:"end_reason,omitempty"`
	EndedBy   *EndedBy `json:"ended_by,omitempty"`
	// CronID is the cron that started the session (migration 023); absent for every other
	// session. The UI badges such a session as a cron run.
	CronID string `json:"cron_id,omitempty"`
	// StartedBy says the session was not started by the person in the app: a tool with an
	// agent token (Name is the owner's label for it), a cron, or the operator key. Absent for
	// a session the person launched. The app keeps such sessions in their own section.
	StartedBy *StartedBy `json:"started_by,omitempty"`
	// Interaction is the session's interaction mode: InteractionInteractive (a person reads the
	// chat as it works) or InteractionUnattended (nobody does). The effective value, never "".
	Interaction string `json:"interaction,omitempty"`
	Verbosity   string `json:"verbosity,omitempty"`
	// BackgroundTasks is how many background tasks (a background shell, a monitor, a background
	// subagent) the session's agent has running; absent when none, and for a session that ended.
	BackgroundTasks int `json:"background_tasks,omitempty"`
	// PausedReason is why a live session is paused waiting for a message: "restart"
	// (PausedByRestart), a daemon restart cut off what it was doing and it was not continued by
	// itself. "" when it is not paused (migration 043).
	PausedReason string `json:"paused_reason,omitempty"`
	PausedDetail string `json:"paused_detail,omitempty"`
}

// A session's interaction mode, decided by the server at start and told to the engine in its
// system prompt. Interactive: a person is reading the chat as the session works and answers
// there. Unattended: nobody is (a board card run, a cron, a tool's job).
const (
	InteractionInteractive = "interactive"
	InteractionUnattended  = "unattended"
)

// StartedBy is who started a session when it was not the person: Kind "agent", "cron" or
// "runner_key"; Name the agent token's label, when known.
type StartedBy struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
}

// EndedBy is who ended a session: the principal kind ("human", "agent",
// "service", "runner_key") and, for the browser only, whether that actor is —
// or acts for — the viewer's own account. The account itself is never sent:
// the server compares it with the viewer and sends the answer.
type EndedBy struct {
	Kind string `json:"kind"`
	Self bool   `json:"self,omitempty"`
}

// ─── Daemon → Server (/ws/daemon) ────────────────────────────────────────────

// DaemonHello is the first message a daemon sends upon connecting.
type DaemonHello struct {
	RepositoryCloneVersion int             `json:"repository_clone_version,omitempty"`
	FixedCommandSteps      bool            `json:"fixed_command_steps,omitempty"`
	ShellLink              *ShellLinkHello `json:"shell_link,omitempty"`
	PluginPolicy           bool            `json:"plugin_policy,omitempty"`
	// Display-only local identity for a person's enrollment confirmation.
	Hostname              string                `json:"hostname,omitempty"`
	OSUser                string                `json:"os_user,omitempty"`
	DesktopEnrollment     bool                  `json:"desktop_enrollment,omitempty"`
	RepoInventoryLimited  bool                  `json:"repo_inventory_limited,omitempty"`
	DiscoveryVersion      int                   `json:"discovery_version,omitempty"`
	DesktopID             string                `json:"desktop_id,omitempty"`
	WorkspaceCapabilities WorkspaceCapabilities `json:"workspace_capabilities,omitzero"`

	PlanNudges   bool `json:"plan_nudges,omitempty"`
	UsageNotices bool `json:"usage_notices,omitempty"`
	// RecoveryReady negotiates the current-link recovery policy barrier.
	RecoveryReady            bool     `json:"recovery_ready,omitempty"`
	RecoveryRequiredSessions []string `json:"recovery_required_sessions,omitempty"`
	Type                     string   `json:"type"` // "daemon_hello"
	Name                     string   `json:"name"`
	Mode                     string   `json:"mode"`
	ReposRoot                string   `json:"repos_root"`
	Token                    string   `json:"token"`
	ProtocolVersion          string   `json:"protocol_version"`
	Version                  string   `json:"version"`
	ActiveSessions           []string `json:"active_sessions"`
	// BackgroundTasks is a complete snapshot for this daemon process lifetime.
	// Absent on old/unknown peers; empty Sessions is authoritative, never partial.
	BackgroundTasks *BackgroundTaskInventory `json:"background_task_inventory,omitempty"`
	// QueuedSessions are spawns the daemon has received but not started yet
	// (waiting in its queue, or preparing a clone or plugins): alive, so the
	// server does not read them as lost. Absent from older daemons.
	QueuedSessions  []string `json:"queued_sessions,omitempty"`
	CheckedOutRepos []string `json:"checked_out_repos"` // repo names present on disk in repos_root
	// RepoRemotes maps a CheckedOutRepos name to the GitHub "org/name" its
	// origin remote points at. Only recognisable github.com remotes appear;
	// a folder with no origin, another host, or an unparseable URL is simply
	// absent (unknown), never guessed. A folder's name can differ from its
	// remote's repository name, which is why this can't be derived server-side.
	//
	// Legacy, GitHub only: kept so a server that predates providers still
	// learns GitHub remotes (it reads every entry as GitHub, so nothing
	// hosted elsewhere may appear here). RepoOrigins supersedes it.
	RepoRemotes map[string]string `json:"repo_remotes,omitempty"`
	// RepoOrigins maps a CheckedOutRepos name to the hosted repository its
	// origin remote points at on any registered git provider (GitHub,
	// GitLab, …) — the same rules as RepoRemotes, with the provider carried.
	// A server that receives this field uses it and ignores RepoRemotes;
	// when it is absent (an older daemon, or nothing resolved) the server
	// falls back to RepoRemotes as GitHub.
	RepoOrigins map[string]RepoOrigin `json:"repo_origins,omitempty"`
	// GitProviders lists the git providers (gitprovider IDs) this daemon can
	// clone from when a spawn names one (SpawnSession.Provider). Absent from
	// daemons that predate providers, which clone from GitHub only.
	GitProviders []string `json:"git_providers,omitempty"`
	// CloneFrom: this daemon honours SpawnSession.CloneFrom (clone a named
	// hosted repository into a named folder, over HTTPS with an optional
	// GitToken). Absent from older daemons, which would ignore CloneFrom and
	// treat the folder name as a repository to clone from GitHub — so the
	// server never sends CloneFrom to a daemon that does not say this.
	CloneFrom bool `json:"clone_from,omitempty"`
	// MCPGateway: this daemon honours SpawnSession.MCPGateway (it writes the
	// MCP config file and launches Claude with --mcp-config, --strict-mcp-config
	// and the built-in tool allow-list). Absent from older daemons, which would
	// ignore the unknown field and run the session with no MCP at all and every
	// built-in tool — so the server never sends a grant to a daemon that does
	// not say this.
	MCPGateway bool `json:"mcp_gateway,omitempty"`
	// MCPGatewayViaServer: this daemon honours MCPGatewayConfig.ViaServer (it
	// dials the gateway at its own server HTTP base, the address it already
	// reaches the server at) and accepts a board-only grant for an interactive
	// session on its host. Absent from older daemons, which would dial
	// BaseURL, an address only cluster pods may be able to reach.
	MCPGatewayViaServer bool `json:"mcp_gateway_via_server,omitempty"`
	// SessionTokenFile: this daemon handles SessionToken (it writes the token
	// where the session's blerg-runner reads it, and answers with
	// SessionTokenResult). Absent from older daemons, which would drop the
	// message — so the server never sends one to a daemon that does not say this.
	SessionTokenFile bool `json:"session_token_file,omitempty"`
	// InputReceipts: accepts correlated input redelivery without executing it twice.
	InputReceipts bool `json:"input_receipts,omitempty"`
	// AuthoritativeAnswers: a native ask resolves only from the server's answer poll, never from
	// ordinary input. Without it question routing is off for the daemon's sessions.
	AuthoritativeAnswers bool `json:"authoritative_answers,omitempty"`
	// RestrictTools: this daemon honours SpawnSession.RestrictTools (the
	// built-in tool allow-list, no ambient MCP servers, no user settings,
	// plugins, hooks or skills). Absent from older daemons, which would ignore
	// the unknown field and run an unattended session with every built-in tool
	// and the developer's whole Claude configuration — so the server never
	// sends RestrictTools to a daemon that does not say this, and treats such a
	// daemon as unavailable for a cron.
	RestrictTools bool `json:"restrict_tools,omitempty"`
	// SandboxClones: this daemon runs every sandboxed session (Sandbox) in a clone of its own of
	// the repository (git clone --shared, on the branch wip/<session_id>), never in the person's
	// checkout and with no write access to its .git; the host fetches wip/<id> back. Absent from
	// older daemons, which mount the checkout itself, .git included, so the server refuses to
	// start any sandboxed session on one.
	SandboxClones bool `json:"sandbox_clones,omitempty"`
	// WorkBranches honors the immutable branch carried by SpawnSession.
	WorkBranches bool `json:"work_branches,omitempty"`
	// CodexRestricted supports the isolated Codex file/MCP runtime. Older daemons
	// must never receive a Codex grant or an unattended Codex session.
	CodexRestricted bool `json:"codex_restricted,omitempty"`
	// Plugins: this daemon honours SpawnSession.Plugins (it installs the
	// account's always-on plugins into a daemon-owned CLAUDE_CONFIG_DIR and
	// loads them with --plugin-dir). Only a daemon with the claude CLI on its
	// PATH says this. Absent from older daemons, which would ignore the field
	// and start the session without plugins — so the server never sends
	// Plugins to a daemon that does not say this, and the start panel never
	// promises them.
	Plugins bool `json:"plugins,omitempty"`
	// PluginEngines names the native plugin installers this daemon can use.
	// Absent on older daemons, whose plugins capability means Claude only.
	PluginEngines []string `json:"plugin_engines,omitempty"`
	// SessionPluginEngines supports owner-approved live updates on host sessions.
	SessionPluginEngines []string `json:"session_plugin_engines,omitempty"`
	// PluginCatalogEngines: the engines whose host sessions this daemon answers ReadPluginCatalog
	// for (the plugin browser, plugincatalog.go). Absent from older daemons, and an engine not
	// named here has no catalog: the browser falls back to that engine's add form.
	PluginCatalogEngines []string `json:"plugin_catalog_engines,omitempty"`
	// MCPSignInEngines: the engines whose host sessions this daemon answers MCPSignIn for.
	MCPSignInEngines []string `json:"mcp_sign_in_engines,omitempty"`
	// AllowHostCredentialClone: this daemon's owner allows a named clone to
	// use the launching person's own git token on the bare host (a This
	// machine session). Without it the server sends a token only for a
	// Local sandbox session, whose clone runs inside the sandbox image: on
	// the host any other unsandboxed session could read it from git's
	// environment. Meant only for a daemon nobody else uses.
	AllowHostCredentialClone bool `json:"allow_host_credential_clone,omitempty"`
	// SandboxAvailable reports whether blerg-runner-sandbox:latest is present
	// on this host — see DaemonInfo.SandboxAvailable.
	SandboxAvailable bool `json:"sandbox_available"`
	// ClaudeCLIAvailable: the `claude` CLI is on this daemon's PATH, so a
	// Claude agent session on the host runs the user's Claude Code login.
	// AnthropicKeySet: ANTHROPIC_API_KEY is set for the daemon, so the native
	// loop is the fallback. With neither, a host Claude agent session cannot
	// run — the launch UI says so up front.
	ClaudeCLIAvailable bool `json:"claude_cli_available"`
	AnthropicKeySet    bool `json:"anthropic_key_set"`
	// SandboxClaudeCredential: a sandboxed Claude session on this daemon has
	// a credential to run with — a host ~/.claude login to mount, or
	// CLAUDE_CODE_OAUTH_TOKEN / ANTHROPIC_API_KEY in the daemon's environment
	// (sandboxClaudeCredentialEnv). false means such a spawn is refused, so
	// the launch sheet warns before Launch. nil (an older daemon) claims
	// nothing either way.
	SandboxClaudeCredential *bool `json:"sandbox_claude_credential,omitempty"`
	// AvailableEngines — see DaemonInfo.AvailableEngines.
	AvailableEngines []string `json:"available_engines"`
	// EngineStatuses is why each known engine is or is not usable on this
	// host (EngineStatus). Absent from older daemons. A daemon that sends it
	// also answers engine_check.
	EngineStatuses []EngineStatus `json:"engine_statuses,omitempty"`
	// LocalEngines lists the engine ids ("hermes", "openclaw") whose endpoint is on this machine or
	// its LAN with no provider key configured. Absent means none (or an older daemon).
	LocalEngines []string `json:"local_engines,omitempty"`
	// EngineModels is the model lists this daemon probed from its engines'
	// own CLIs or endpoints (the EngineSpec.ListModels hooks), keyed by engine
	// id, one entry per engine that has a probe — an empty Models means
	// "probed, nothing to offer". When present it is the full set and
	// replaces whatever the server held for this daemon. A hello carries it
	// once any probe has finished; a heartbeat only when a list changed since
	// the last message on this connection (absent = unchanged). The server
	// re-validates every entry (models.SanitizeReports): the daemon is
	// authenticated, but a list is still read from an engine's output.
	EngineModels map[string]models.Report `json:"engine_models,omitempty"`
	// Welcome: this daemon understands DaemonWelcome and logs "connected" only
	// when it arrives. Absent from older daemons, which would log an unknown
	// message type for it — so the server sends a welcome only to a daemon that
	// says this. An older server ignores the field and sends none; the daemon
	// then treats a connection that stays open as accepted, unconfirmed.
	Welcome bool `json:"welcome,omitempty"`
}

// DaemonWelcome is the server's answer to an accepted daemon_hello: the token
// was accepted and the daemon attached. Sent only when the hello set Welcome,
// before any other message on the connection. Never carries a credential.
type DaemonWelcome struct {
	ShellLink             *ShellLinkWelcome     `json:"shell_link,omitempty"`
	WorkspaceCapabilities WorkspaceCapabilities `json:"workspace_capabilities,omitzero"`

	PlanNudges bool `json:"plan_nudges,omitempty"`
	// WorkspaceFileChunks: this server reassembles workspace_file_chunk frames.
	WorkspaceFileChunks bool `json:"workspace_file_chunks,omitempty"`
	// RecoveryHold keeps marked recovered children paused until daemon_recovery_ready.
	RecoveryHold bool   `json:"recovery_hold,omitempty"`
	Type         string `json:"type"` // "daemon_welcome"
	DaemonID     string `json:"daemon_id"`
	// Name is the name the server keeps for this daemon (lowercased; a session
	// pod's is "runner-<session id>", whatever its hello said).
	Name string `json:"name"`
	// SessionID is the bound session of a session pod's connection (whose
	// write pump delivers only that session's messages); empty otherwise.
	SessionID string `json:"session_id,omitempty"`
}

// RepoOrigin names a checked-out folder's hosted repository: the git
// provider (a gitprovider ID — also the credential kind a personal token for
// it is stored under) and "owner/name" on it.
type RepoOrigin struct {
	Provider string `json:"provider"`
	FullName string `json:"full_name"`
}

// DaemonHeartbeat is a periodic keep-alive from the daemon. It includes the
// current active session IDs so the server can mark orphaned sessions stopped,
// and each session's current detector state so the server can self-heal from a
// dropped session_state_changed event (a lost "idle" would otherwise leave the
// session stuck on "running" forever).
type DaemonHeartbeat struct {
	RepoInventoryLimited bool                     `json:"repo_inventory_limited,omitempty"`
	Type                 string                   `json:"type"`            // "daemon_heartbeat"
	ActiveSessions       []string                 `json:"active_sessions"` // IDs of currently live sessions
	BackgroundTasks      *BackgroundTaskInventory `json:"background_task_inventory,omitempty"`
	SessionStates        map[string]string        `json:"session_states,omitempty"` // sessionID → "running"|"idle"|"waiting"
	// QueuedSessions refreshes DaemonHello's field of the same name.
	QueuedSessions []string `json:"queued_sessions,omitempty"`
	// SandboxAvailable reports whether blerg-runner-sandbox:latest is present
	// on this host — see DaemonInfo.SandboxAvailable. Refreshed every
	// heartbeat so a manually-removed image doesn't wait for a reconnect.
	SandboxAvailable bool `json:"sandbox_available"`
	// ClaudeCLIAvailable: the `claude` CLI is on this daemon's PATH, so a
	// Claude agent session on the host runs the user's Claude Code login.
	// AnthropicKeySet: ANTHROPIC_API_KEY is set for the daemon, so the native
	// loop is the fallback. With neither, a host Claude agent session cannot
	// run — the launch UI says so up front.
	ClaudeCLIAvailable bool `json:"claude_cli_available"`
	AnthropicKeySet    bool `json:"anthropic_key_set"`
	// SandboxClaudeCredential: a sandboxed Claude session on this daemon has
	// a credential to run with — a host ~/.claude login to mount, or
	// CLAUDE_CODE_OAUTH_TOKEN / ANTHROPIC_API_KEY in the daemon's environment
	// (sandboxClaudeCredentialEnv). false means such a spawn is refused, so
	// the launch sheet warns before Launch. nil (an older daemon) claims
	// nothing either way.
	SandboxClaudeCredential *bool `json:"sandbox_claude_credential,omitempty"`
	// CheckedOutRepos refreshes DaemonHello's field of the same name every
	// heartbeat — a hello-only snapshot meant a repo checked out after the
	// daemon started stayed invisible in the launch UI until a reconnect.
	CheckedOutRepos []string `json:"checked_out_repos"`
	// RepoRemotes refreshes DaemonHello's field of the same name every
	// heartbeat, alongside CheckedOutRepos.
	RepoRemotes map[string]string `json:"repo_remotes,omitempty"`
	// RepoOrigins — see DaemonHello.RepoOrigins; refreshed alongside.
	RepoOrigins map[string]RepoOrigin `json:"repo_origins,omitempty"`
	// AvailableEngines refreshes DaemonHello's field of the same name every
	// heartbeat — see DaemonInfo.AvailableEngines.
	AvailableEngines []string `json:"available_engines"`
	// EngineStatuses refreshes DaemonHello's field of the same name every
	// heartbeat. Absent from older daemons, meaning unknown.
	EngineStatuses []EngineStatus `json:"engine_statuses,omitempty"`
	// LocalEngines refreshes DaemonHello.LocalEngines every heartbeat. Absent means none: the
	// server replaces its copy each time.
	LocalEngines []string `json:"local_engines,omitempty"`
	// EngineModels — see DaemonHello.EngineModels. Only sent when changed.
	EngineModels map[string]models.Report `json:"engine_models,omitempty"`
	// ReposRoot refreshes DaemonHello's field of the same name: the owner can
	// change it from the app (set_repos_root) without a reconnect. Absent
	// from older daemons, meaning unchanged.
	ReposRoot string `json:"repos_root,omitempty"`
}

// UsageLimitsRequest asks the owning daemon to refresh its account meters.
type UsageLimitsRequest struct {
	Type string `json:"type"`
}

// UsageLimits is a daemon's report of one provider's usage limits on its
// machine (daemon → server, "usage_limits"; also carried in DaemonInfo and
// DaemonLimitsChanged). Limits belong to the provider ACCOUNT the machine is
// logged in to, not to a session, so a daemon reports them per provider.
// Only percentages and reset times leave the machine — never an account id,
// plan, credit balance, spend amount, spend limit or currency. An empty Windows clears what was shown for the
// provider (a reactive cap that has expired).
type UsageLimits struct {
	Type      string        `json:"type,omitempty"` // "usage_limits" on the daemon's own message
	Provider  string        `json:"provider"`       // "codex" | "claude"
	Windows   []UsageWindow `json:"windows"`
	FetchedAt time.Time     `json:"fetched_at,omitzero"`
	// Note says why there are no windows: "no_windows" (the provider answered, and the account it
	// is signed in to has no limit window to show) or "not_read" (this daemon does not read the
	// provider's limits: turned off, no sign-in it can read, the engine not installed). Empty
	// otherwise; an empty Windows with no Note withdraws the provider.
	Note string `json:"note,omitempty"`
}

// UsageWindow is one limit window: "5h" (the five-hour window), "7d" (the
// weekly one), "month" (a work or enterprise account's monthly spend limit),
// "day" and "spend-week" (its daily and weekly spend limits, when it has them),
// "spend" (a Codex usage-based work plan's spend limit, with its reset)
// or "capped" (the provider refused a call for its limit, until ResetsAt; a
// reached spend limit has no ResetsAt). UsedPercent is 0–100 and only the
// share: a spend window never carries the amount, the limit or the currency.
// ResetsAt is zero when unknown; a spend window has none.
type UsageWindow struct {
	ID          string    `json:"id"`
	UsedPercent float64   `json:"used_percent"`
	ResetsAt    time.Time `json:"resets_at,omitzero"`
}

// ReposRootResult answers a SetReposRoot (daemon → server). OK with the root
// now in effect, or not OK with a reason a person can act on — in which case
// nothing changed. On success CheckedOutRepos lists the folders under the new
// root, so the launch UI's repo list is right straight away; the folders'
// remotes follow in a heartbeat the daemon sends right after.
type ReposRootResult struct {
	Type            string   `json:"type"` // "repos_root_result"
	RequestID       string   `json:"request_id"`
	OK              bool     `json:"ok"`
	ReposRoot       string   `json:"repos_root,omitempty"`
	Error           string   `json:"error,omitempty"`
	CheckedOutRepos []string `json:"checked_out_repos,omitempty"`
}

// SessionStarted is sent when the daemon has spawned a new session.
type SessionStarted struct {
	Type        string `json:"type"` // "session_started"
	SessionID   string `json:"session_id"`
	ProjectPath string `json:"project_path"`
	Repo        string `json:"repo"`
	Title       string `json:"title"`
	Model       string `json:"model,omitempty"`
	Cols        int    `json:"cols"`
	Rows        int    `json:"rows"`
	Kind        string `json:"kind,omitempty"` // "agent"; legacy rows may contain "tmux"
}

// SessionOutput carries terminal output from a running session.
type SessionOutput struct {
	Type      string `json:"type"` // "session_output"
	SessionID string `json:"session_id"`
	Data      string `json:"data"` // base64-encoded bytes
	Seq       int64  `json:"seq"`
}

// SessionStateChanged notifies that a session's status has changed.
type SessionStateChanged struct {
	Type      string  `json:"type"` // "session_state_changed"
	SessionID string  `json:"session_id"`
	Status    string  `json:"status"`
	Message   *string `json:"message,omitempty"`
	Unread    bool    `json:"unread"`
	// EndReason / EndedBy ride along on a terminal status so an open detail
	// view can say why without a reload. Filled by the server from the row,
	// never taken from what a daemon sent.
	EndReason string   `json:"end_reason,omitempty"`
	EndedBy   *EndedBy `json:"ended_by,omitempty"`
}

// SessionMetaChanged notifies that a session's model or effort has changed.
// Sent by the daemon when it detects a /model or /effort command in PTY output,
// and forwarded by the server to all connected browsers.
type SessionMetaChanged struct {
	Type      string `json:"type"` // "session_meta_changed"
	SessionID string `json:"session_id"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
}

// SessionBackgroundChanged tells browsers how many background tasks a session's agent has running
// now (SessionInfo.BackgroundTasks), each time one starts or ends.
type SessionBackgroundChanged struct {
	Type            string `json:"type"` // "session_background_changed"
	SessionID       string `json:"session_id"`
	BackgroundTasks int    `json:"background_tasks"`
}

// SessionNotice tells browsers to show a "the person is needed" toast for a session: it is
// waiting for input, or it is idle with nothing left running (server/notices.go). The server
// decides when one is due and words it; a browser shows it as given.
type SessionNotice struct {
	Quiet     bool   `json:"quiet,omitempty"`
	Type      string `json:"type"` // "session_notice"
	SessionID string `json:"session_id"`
	Status    string `json:"status"` // "waiting" | "idle"
	Title     string `json:"title"`
	Body      string `json:"body"`
	URL       string `json:"url"`
}

// SessionColorChanged syncs a named theme color after an authorized edit.
type SessionColorChanged struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Color     string `json:"color"`
}

// SessionTitleChanged notifies that a session's title has changed.
type SessionTitleChanged struct {
	Type      string `json:"type"` // "session_title_changed"
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
}

// PausedByRestart is SessionPaused's reason (and sessions.paused_reason) for a session a daemon
// restart cut off and did not pick up again by itself.
const PausedByRestart = "restart"

// SessionPaused is sent by a daemon for an agent session it hosts again after a restart but did
// not continue by itself: what it was doing was cut off, and it waits for a message (it was
// waiting for the person, or it had been continued once already). The server keeps the reason
// on the row (sessions.paused_reason) until the session next runs. Absent from older daemons.
type SessionPaused struct {
	Type      string `json:"type"` // "session_paused"
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`           // PausedByRestart
	Detail    string `json:"detail,omitempty"` // human-readable recovery pause reason
}

// OpenAsks is sent by the server to a daemon after its hello: which of the sessions it reported
// have a `blerg-runner ask` open. A daemon hosting a session again after a restart does not pick
// it up by itself when it was waiting for an answer. Absent from older servers.
type OpenAsks struct {
	Type       string   `json:"type"` // "open_asks"
	SessionIDs []string `json:"session_ids"`
}

// SessionPausedChanged tells browsers that a session's paused reason changed (SessionInfo.PausedReason):
// set when its daemon reports it paused by a restart, "" once it runs again.
type SessionPausedChanged struct {
	Type         string `json:"type"` // "session_paused_changed"
	SessionID    string `json:"session_id"`
	PausedReason string `json:"paused_reason"`
	PausedDetail string `json:"paused_detail,omitempty"`
}

// SessionEnded is sent when a session's process exits.
type SessionEnded struct {
	WorkspaceResults []WorkspaceMemberResult `json:"workspace_results,omitempty"`

	Type      string  `json:"type"` // "session_ended"
	SessionID string  `json:"session_id"`
	ExitCode  int     `json:"exit_code"`
	Signal    *string `json:"signal,omitempty"`
	// Message, with a non-zero exit, is why the session failed (its engine runtime stopped):
	// the server records it as the session's error_reason and relays it to browsers.
	Message string `json:"message,omitempty"`
	// Server → browser only (as BrowserSessionEnded), filled from the row:
	// why the session ended and who ended it. See SessionStateChanged.
	EndReason string   `json:"end_reason,omitempty"`
	EndedBy   *EndedBy `json:"ended_by,omitempty"`
}

// ─── Server → Daemon (/ws/daemon) ────────────────────────────────────────────

// SpawnSession instructs the daemon to start a new session.
type SpawnSession struct {
	SkillPolicy  *skills.Policy           `json:"skill_policy,omitempty"`
	CommandSteps *commandsteps.Definition `json:"command_steps,omitempty"`
	// RecoverQuestions: a resumed pod's earlier host is gone, with its question waiters.
	// Set by the pod itself; it never crosses the wire.
	RecoverQuestions bool `json:"-"`
	// HostGeneration orders this hosting after the session's earlier ones. The daemon mints it
	// before the engine starts; it never crosses the wire.
	HostGeneration int64 `json:"-"`
	// HostGenerationFloor: the session's highest generation the server has seen. Set by a resumed
	// pod, which keeps nothing from its earlier host; it never crosses the wire.
	HostGenerationFloor   int64                 `json:"-"`
	WorkBranch            string                `json:"work_branch,omitempty"`
	Workspace             *WorkspaceManifest    `json:"workspace,omitempty"`
	WorkspaceCapabilities WorkspaceCapabilities `json:"workspace_capabilities,omitzero"`

	// RequireRecoveryReady persists fail-closed recovery for delegated work.
	RequireRecoveryReady  bool   `json:"require_recovery_ready,omitempty"`
	Type                  string `json:"type"` // "spawn_session"
	SessionID             string `json:"session_id"`
	ProjectPath           string `json:"project_path"`
	Repo                  string `json:"repo"`
	Title                 string `json:"title"`
	Cols                  int    `json:"cols"`
	Rows                  int    `json:"rows"`
	InitialPrompt         string `json:"initial_prompt"`
	InitialPromptSource   string `json:"initial_prompt_source,omitempty"`
	InitialPromptClientID string `json:"initial_prompt_client_id,omitempty"`
	Model                 string `json:"model,omitempty"`
	// Effort is the launch reasoning effort for a Claude session ("" = the
	// model's default); one of models.Efforts. Other engines ignore it.
	Effort                     string `json:"effort,omitempty"`
	DangerouslySkipPermissions bool   `json:"dangerously_skip_permissions,omitempty"`
	NewRepo                    bool   `json:"new_repo,omitempty"`
	// NoRepo marks a "No repository" session: Repo is then a scratch folder
	// name (see internal/scratch) to create empty, never clone. The server
	// sends NewRepo with it, so a daemon that predates this field still just
	// creates the folder; a current daemon also refuses a Repo that is not a
	// scratch name.
	NoRepo bool `json:"no_repo,omitempty"`
	// Assist fields: when Assist is true the session is an AI-driven ticket agent.
	// The daemon injects board/token vars.
	Assist     bool   `json:"assist,omitempty"`
	BoardID    string `json:"board_id,omitempty"`
	TicketID   string `json:"ticket_id,omitempty"`
	BoardToken string `json:"board_token,omitempty"`
	// SessionToken is the per-session messaging token (board_tokens row with
	// no board, "message" capability) the server mints on every daemon-routed
	// spawn. The daemon exports it as BLERG_RUNNER_SESSION_TOKEN; the master
	// daemon token is never in any session's environment.
	SessionToken string `json:"session_token,omitempty"`
	// ExtraEnv is caller-supplied env for the session (board-driven starts);
	// never BLERG_RUNNER_* or the engine credential.
	ExtraEnv map[string]string `json:"extra_env,omitempty"`
	Kind     string            `json:"kind,omitempty"` // "agent"; legacy rows may contain "tmux"
	// Sandbox runs the agent engine inside a hardened Docker container.
	Sandbox bool `json:"sandbox,omitempty"`
	// Engine picks which CLI actually drives the session: "" (default) is
	// Claude Code, "codex" is OpenAI's Codex CLI, "hermes" is Nous Research's
	// Hermes Agent CLI. Orthogonal to Runtime/Sandbox — any engine can run
	// bare-host or sandboxed.
	Engine string `json:"engine,omitempty"`
	// Provider is the git provider (gitprovider ID) Repo lives on, when the
	// caller named one. A daemon clones an absent folder from that provider's
	// host and never from GitHub; empty keeps the legacy GitHub default for
	// callers that predate providers. The server only sends a non-GitHub
	// provider to a daemon that lists it in DaemonHello.GitProviders — an
	// older daemon would ignore the field and clone from GitHub.
	Provider string `json:"provider,omitempty"`
	// CloneFrom, when set, is the hosted repository ("owner/name" on
	// Provider, which is then required) to clone into the folder Repo under
	// the repos root — a repository the caller named that need not be
	// checked out anywhere or listed. Repo is then a single folder name. An
	// existing folder is used only when its origin is this repository; any
	// other existing folder is refused, never cloned into or over. Only sent
	// to a daemon whose hello set CloneFrom.
	CloneFrom string `json:"clone_from,omitempty"`
	// GitToken is the launching account's own personal token for Provider,
	// fetched by the server from blerg-core, for a CloneFrom clone of a
	// private repository. Empty for a public clone, or when the account has
	// none. The daemon uses it for that one clone only, sends it to
	// Provider's own host only, and never writes it anywhere: not to a
	// session record, not to the clone's .git/config, not to a log.
	GitToken string `json:"git_token,omitempty"`
	// MCPGateway hands the session its MCP gateway grant: the gateway's base
	// URL and one token per connection. The daemon turns it into an MCP config
	// file; the selected-board CLI also receives its board grant in the
	// environment. Credentials never enter argv or logs. It is only
	// honoured for an agent-kind session in a sandbox or cluster
	// pod, and the server only sends it to a daemon whose hello set
	// DaemonHello.MCPGateway. Absent for every other session.
	MCPGateway *MCPGatewayConfig `json:"mcp_gateway,omitempty"`
	// RestrictTools makes the session run hardened: Claude Code gets only the
	// file tools plus its granted MCP tools (no shell, no direct network, no
	// agent spawning), no ambient MCP servers, and none of the user's settings,
	// plugins, hooks or skills. The server sets it for every cron session and
	// every session with an MCP grant, never from a request body. A grant
	// implies it. Only honoured for a Claude Code agent-kind session in a
	// sandbox or cluster pod, by a daemon whose hello set
	// DaemonHello.RestrictTools. Absent for every other session.
	RestrictTools bool `json:"restrict_tools,omitempty"`
	// Plugins is the launching account's always-on plugin list (blerg-core
	// Settings), already validated against the server's marketplace
	// allow-list. The daemon installs each into its own plugin workshop
	// (never the person's ~/.claude) and starts Claude Code with one
	// --plugin-dir per plugin. Only sent for a Claude Code agent-kind session
	// that is neither restricted nor granted, to a daemon whose hello set
	// DaemonHello.Plugins; the daemon drops it again for any session it would
	// not load plugins into. Absent for every other session.
	Plugins []pluginspec.Entry `json:"plugins,omitempty"`
	// Interaction is the session's interaction mode (InteractionInteractive or
	// InteractionUnattended), which the daemon states in an agent session's system prompt.
	// Empty from a server older than the field, which a daemon reads as interactive; a daemon
	// older than the field ignores it.
	Interaction string `json:"interaction,omitempty"`
	Verbosity   string `json:"verbosity,omitempty"`
}

// MCPGatewayConfig is a session's MCP gateway grant as delivered to a daemon
// or a pod: where the gateway is and the per-connection tokens. It holds
// secrets, so it is never logged. The selected-board CLI receives only its
// board gateway token and URL, never upstream credentials or the full config.
// The receiver validates it (daemon.ValidateMCPGateway).
type MCPGatewayConfig struct {
	// BaseURL is the gateway base URL sessions dial, as configured on the
	// server (not derived from the daemon's WebSocket address). The session's
	// MCP server for connection <name> is <BaseURL>/mcp-gw/<name>.
	BaseURL string `json:"base_url"`
	// ViaServer tells a daemon to dial the gateway through the server's own
	// web address instead of BaseURL: <its server HTTP base>/mcp-gw/<name>,
	// the same base it reaches the server at (inside the sandbox, the
	// runner's address on the sandbox network). The server sets it only for
	// a daemon whose hello set DaemonHello.MCPGatewayViaServer, and never
	// for a cluster pod, which dials BaseURL.
	ViaServer bool `json:"via_server,omitempty"`
	// Servers is one entry per granted connection.
	Servers []MCPGatewayServer `json:"servers"`
}

// MCPGatewayServer is one connection's gateway name and its bearer token (one
// token per session and connection).
type MCPGatewayServer struct {
	Name  string `json:"name"`
	Token string `json:"token"`
}

// Activity is sent by a browser (throttled) on user interaction so the server
// can tell whether anyone is engaged — used to choose between an in-app toast
// (active) and an OS push notification (away).
type Activity struct {
	Type string `json:"type"` // "activity"
}

// SendInput forwards user keystrokes to a session.
type SendInput struct {
	Type      string `json:"type"` // "send_input"
	SessionID string `json:"session_id"`
	Data      string `json:"data"`
}

// KillSession asks the daemon to terminate a session.
type KillSession struct {
	Type      string `json:"type"` // "kill_session"
	SessionID string `json:"session_id"`
}

// SessionToken hands a running session a new per-session messaging token, in
// place of the one it was spawned with when that one no longer works (revoked
// by a start race, or never minted). The server sends it on the session's
// session_started and on every daemon hello/heartbeat that lists a live
// session without a valid token. The daemon writes Token to the session's
// token file (daemon SessionTokenPath), which the `blerg-runner` CLI reads
// before BLERG_RUNNER_SESSION_TOKEN. Token is a secret: never logged.
type SessionToken struct {
	Type      string `json:"type"` // "session_token"
	SessionID string `json:"session_id"`
	Token     string `json:"token"`
}

// SessionTokenResult is the daemon's answer to a SessionToken: whether it
// stored the token where the session's CLI reads it. On OK=false — or no
// answer within the server's ack timeout — the server revokes that token, so
// a later heal can try again instead of leaving a live token nobody holds.
// Error is the daemon's reason, never the token.
type SessionTokenResult struct {
	Type      string `json:"type"` // "session_token_result"
	SessionID string `json:"session_id"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
}

// InjectNoteReply delivers a note reply as agent input.
type InjectNoteReply struct {
	Type      string `json:"type"` // "inject_note_reply"
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
}

// ResizeSession asks the daemon to resize a session's pseudo-terminal.
type ResizeSession struct {
	Type      string `json:"type"` // "resize_session"
	SessionID string `json:"session_id"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
}

// Engine status values (EngineStatus.Status).
const (
	EngineAvailable    = "available"
	EngineNotInstalled = "not_installed" // the CLI is not on the daemon's PATH
	EngineNotLoggedIn  = "not_logged_in" // the CLI is there, its login is not
	EngineMisconfigure = "misconfigured" // logged in or installed, but not set up to run (no provider, not onboarded)
	EngineOutdated     = "outdated"      // the CLI is older than this daemon supports
)

// EngineStatus is one engine's state on a daemon's host, re-detected on
// every heartbeat and on demand (EngineCheck). The daemon sends facts only —
// a status, where the CLI was found, the PATH it searched — with every path
// under the home folder written as "~/..." and nothing read from a login or
// config file. The server writes the person-facing Reason and Fix from these
// facts (enginestatus.go) and overwrites whatever a daemon put there.
type EngineStatus struct {
	Engine string `json:"engine"`
	Status string `json:"status"`
	// Detail narrows a status: "keychain" (macOS Claude: login not readable,
	// so not claimed missing), "no_provider" (Hermes), "not_onboarded"
	// (OpenClaw), "found_elsewhere" (not_installed, but FoundAt has it).
	Detail string `json:"detail,omitempty"`
	// FoundAt is where the CLI is: on the daemon's PATH when installed, or a
	// well-known install folder off it when not_installed.
	FoundAt string `json:"found_at,omitempty"`
	// SearchedPath is the daemon's PATH, bounded, when the CLI was not found.
	SearchedPath []string `json:"searched_path,omitempty"`
	Version      string   `json:"version,omitempty"`
	MinVersion   string   `json:"min_version,omitempty"`
	// Reason and Fix are written by the server for the browser.
	Reason string `json:"reason,omitempty"`
	Fix    string `json:"fix,omitempty"`
	// Action is the one-click fix the browser offers: "check_again",
	// "redetect_path" or "settings". Written by the server.
	Action string `json:"action,omitempty"`
}

// EngineCheck asks a daemon to re-detect its engines now instead of at the
// next heartbeat (server → daemon; the browser's "Check again"). With
// RedetectPath the daemon first reads its owner's login-shell PATH, merges it
// into its own and saves it so a restart keeps it ("Re-detect PATH").
type EngineCheck struct {
	Type         string `json:"type"` // "engine_check"
	RequestID    string `json:"request_id"`
	RedetectPath bool   `json:"redetect_path,omitempty"`
}

// EngineCheckResult answers an EngineCheck (daemon → server).
type EngineCheckResult struct {
	Type      string         `json:"type"` // "engine_check_result"
	RequestID string         `json:"request_id"`
	Statuses  []EngineStatus `json:"statuses"`
	// AvailableEngines is the same detection as a heartbeat's.
	AvailableEngines []string `json:"available_engines"`
	// PathAdded lists the folders Re-detect PATH added (home as "~").
	PathAdded []string `json:"path_added,omitempty"`
	// PathError says why the login-shell PATH could not be read.
	PathError string `json:"path_error,omitempty"`
	// PathSaveError: the PATH was read and applied, but saving it for the
	// next start failed (a restart loses it).
	PathSaveError string `json:"path_save_error,omitempty"`
	// Busy: another check is running on the daemon; this one did nothing.
	Busy bool `json:"busy,omitempty"`
}

// SetReposRoot asks a daemon to move its repos root — where new sessions'
// checkouts live — to ReposRoot (server → daemon; the browser asks via
// PUT /api/daemons/{id}/repos-root). The daemon validates it (it is the one
// that can see the filesystem), saves it so it survives a restart, and
// answers with a ReposRootResult carrying the same RequestID. Sessions
// already running keep the paths they started in.
type SetReposRoot struct {
	Type      string `json:"type"` // "set_repos_root"
	RequestID string `json:"request_id"`
	ReposRoot string `json:"repos_root"`
}

// ─── Server → Browser (/ws/browser) ──────────────────────────────────────────

// InitialState is the first message delivered to a newly connected browser.
type InitialState struct {
	Type          string        `json:"type"` // "initial_state"
	Daemons       []DaemonInfo  `json:"daemons"`
	Sessions      []SessionInfo `json:"sessions"`
	Messages      []MessageInfo `json:"messages"`
	ServerVersion string        `json:"server_version"`
	// ServerRelease is the release version (the VERSION file) and ServerCommit the short git
	// commit the server was built from; either is empty when the build was not stamped.
	ServerRelease string `json:"server_release,omitempty"`
	ServerCommit  string `json:"server_commit,omitempty"`
	// LatestVersion and LatestURL name a newer public release (the version without a leading v,
	// and its github.com page) when one is known; both are absent otherwise.
	LatestVersion string `json:"latest_version,omitempty"`
	LatestURL     string `json:"latest_url,omitempty"`
	// Limits is what a session's files may weigh on this server; absent from an older one
	// (a client then assumes 25 MiB per file).
	Limits *FileLimits `json:"limits,omitempty"`
}

// FileLimits is what the runner takes in files, in bytes: one file (an agent's or a person's),
// a session's attachments together, and the files a session's agent published together.
type FileLimits struct {
	MaxFileBytes            int64 `json:"max_file_bytes"`
	MaxSessionUploadBytes   int64 `json:"max_session_upload_bytes"`
	MaxSessionArtifactBytes int64 `json:"max_session_artifact_bytes"`
}

// DaemonConnected notifies the browser that a daemon came online.
type DaemonConnected struct {
	Type   string     `json:"type"` // "daemon_connected"
	Daemon DaemonInfo `json:"daemon"`
}

// DaemonLimitsChanged tells browsers a daemon's usage limits changed: its
// full current set, one entry per provider (empty when none reports).
type DaemonLimitsChanged struct {
	OwnershipRevision    int64         `json:"ownership_revision,omitempty"`
	ConnectionGeneration string        `json:"connection_generation,omitempty"`
	Type                 string        `json:"type"` // "daemon_limits_changed"
	DaemonID             string        `json:"daemon_id"`
	UsageLimits          []UsageLimits `json:"usage_limits"`
}

// DaemonDisconnected notifies the browser that a daemon went offline.
type DaemonDisconnected struct {
	OwnershipRevision    int64    `json:"ownership_revision,omitempty"`
	ConnectionGeneration string   `json:"connection_generation,omitempty"`
	Type                 string   `json:"type"` // "daemon_disconnected"
	DaemonID             string   `json:"daemon_id"`
	AffectedSessionIDs   []string `json:"affected_session_ids"`
}

// BrowserSessionStarted notifies the browser that a session was created.
type BrowserSessionStarted struct {
	Type    string      `json:"type"` // "session_started"
	Session SessionInfo `json:"session"`
}

// BrowserSessionOutput carries terminal output to the browser.
// (Shares the same wire type as SessionOutput; aliased for clarity.)
type BrowserSessionOutput = SessionOutput

// BrowserSessionStateChanged carries a state change notification to the browser.
// (Shares the same wire type as SessionStateChanged.)
type BrowserSessionStateChanged = SessionStateChanged

// BrowserSessionEnded carries a session-ended notification to the browser.
// (Shares the same wire type as SessionEnded.)
type BrowserSessionEnded = SessionEnded

// HistoryDone marks the end of saved output replay. Cols preserves its recorded width.
type HistoryDone struct {
	Type      string `json:"type"` // "history_done"
	SessionID string `json:"session_id"`
	Cols      int    `json:"cols,omitempty"`
}

// FocusStolen tells a browser that another device took over this session.
type FocusStolen struct {
	Type      string `json:"type"` // "focus_stolen"
	SessionID string `json:"session_id"`
}

// FocusGranted tells a browser it is now the active device for this session
// (e.g. auto-promoted after the previous active device left).
type FocusGranted struct {
	Type      string `json:"type"` // "focus_granted"
	SessionID string `json:"session_id"`
}

// SessionScrollback carries the session's tmux scrollback (the lines that have
// scrolled above the visible screen) so the browser can render real, scrollable
// history. Sourced authoritatively from `tmux capture-pane` on the daemon —
// unlike replaying the raw PTY byte stream, this works even for full-screen /
// alt-screen TUIs that redraw via absolute positioning. Data is base64-encoded
// text WITH SGR escape sequences (captured via `capture-pane -e`).
// Flows daemon → server → browser.
type SessionScrollback struct {
	Type      string `json:"type"` // "session_scrollback"
	SessionID string `json:"session_id"`
	Data      string `json:"data"` // base64-encoded ANSI text; "" means no scrollback
	// ModePrefix is base64-encoded escape sequences reflecting the pane's
	// current modes (application-cursor-keys, cursor visibility) at capture
	// time. The client writes it into the live terminal before applying Data,
	// so the terminal's mode state matches the pane's even though replaying
	// history doesn't naturally re-derive it. "" means no mode-sync needed
	// (e.g. an alt-screen pane, which repaints fully on its own).
	ModePrefix string `json:"mode_prefix,omitempty"`
}

// SessionReadChanged notifies all browsers that a session's unread flag was
// cleared (a browser called mark_session_read). Unread is implicitly false.
type SessionReadChanged struct {
	Type      string `json:"type"` // "session_read_changed"
	SessionID string `json:"session_id"`
}

// ─── Browser → Server (/ws/browser) ──────────────────────────────────────────

// SubscribeSession asks the server to start streaming output for a session.
type SubscribeSession struct {
	Type      string `json:"type"` // "subscribe_session"
	SessionID string `json:"session_id"`
}

// UnsubscribeSession asks the server to stop streaming output for a session.
type UnsubscribeSession struct {
	Type      string `json:"type"` // "unsubscribe_session"
	SessionID string `json:"session_id"`
}

// BrowserSendInput forwards user keystrokes from the browser.
// (Same wire shape as SendInput; aliased for clarity.)
type BrowserSendInput = SendInput

// BrowserResizeSession asks the server to resize a session.
// (Same wire shape as ResizeSession; aliased for clarity.)
type BrowserResizeSession = ResizeSession

// RequestScrollback asks for the session's current tmux scrollback. The server
// forwards it to the owning daemon, which replies with a SessionScrollback.
// The browser sends this after history replay and to refresh history as the
// session produces more output. Flows browser → server → daemon.
type RequestScrollback struct {
	Type      string `json:"type"` // "request_scrollback"
	SessionID string `json:"session_id"`
	// MaxLines bounds the tmux capture to the last MaxLines lines of history
	// (0 means "no bound", the old full-history behavior). Set by the browser
	// for a cheap incremental refresh instead of re-pulling everything.
	MaxLines int `json:"max_lines,omitempty"`
}

// MarkSessionRead asks the server to clear the unread flag for a session and
// broadcast a session_read_changed event to all browsers.
type MarkSessionRead struct {
	Type      string `json:"type"` // "mark_session_read"
	SessionID string `json:"session_id"`
}

// SetSessionStar asks the server to set or clear the starred flag for a session.
type SetSessionStar struct {
	Type      string `json:"type"` // "set_session_star"
	SessionID string `json:"session_id"`
	Starred   bool   `json:"starred"`
}

// SessionStarChanged notifies all browsers that a session's starred flag changed.
type SessionStarChanged struct {
	Type      string `json:"type"` // "session_star_changed"
	SessionID string `json:"session_id"`
	Starred   bool   `json:"starred"`
}

// ─── Board subscription (Browser → Server) ───────────────────────────────────

// SubscribeBoard asks the server to start delivering board-change events for
// the given board. The browser will receive events (board_created,
// column_changed, ticket_created, etc.) for as long as it is subscribed.
type SubscribeBoard struct {
	Type    string `json:"type"` // "subscribe_board"
	BoardID string `json:"board_id"`
}

// UnsubscribeBoard asks the server to stop delivering board-change events.
type UnsubscribeBoard struct {
	Type    string `json:"type"` // "unsubscribe_board"
	BoardID string `json:"board_id"`
}

// MessageInfo is a session→user message as seen by the UI. Answer/AnsweredAt are
// pointers because answer is overloaded: nil (an update), "" (closed/expired/ended),
// or real text (a reply).
type MessageInfo struct {
	QuestionTurn     string `json:"question_turn,omitempty"`
	QuestionRevision int64  `json:"question_revision"`
	// Decision marks a server-bound approval, independent of transcript loading.
	Decision   bool    `json:"decision,omitempty"`
	ID         string  `json:"id"`
	SessionID  string  `json:"session_id"`
	Kind       string  `json:"kind"` // "update" | "ask" | "note"
	Body       string  `json:"body"`
	Status     string  `json:"status"` // "open" | "answered" | "withdrawn"
	Answer     *string `json:"answer,omitempty"`
	CreatedAt  string  `json:"created_at"`
	AnsweredAt *string `json:"answered_at,omitempty"`
	// NoWait: a question the agent does not wait on (`blerg-runner ask --no-wait`).
	NoWait bool `json:"no_wait,omitempty"`
	// WaiterEnded: the child stopped waiting; the question stays with the person.
	WaiterEnded bool `json:"waiter_ended,omitempty"`
	// OwnerOnly distinguishes command approvals (without NoWait) from dismissible questions.
	OwnerOnly bool `json:"owner_only,omitempty"`
	// Answerable (child and no_wait questions): set per viewer, true for the session's owner signed in
	// as themselves, who alone answers it. Only they are notified (bell, toast); everyone else
	// who can see the session sees it there, read-only.
	Answerable bool `json:"answerable,omitempty"`
	// Dismissed: closed by the person from Needs you without an answer.
	Dismissed bool `json:"dismissed,omitempty"`
	// DismissedBy: the account that dismissed it, so the chat says "by you" only to that person.
	DismissedBy string `json:"dismissed_by,omitempty"`
}

// ─── Agent sessions ──────────────────────────────────────────────────────────

// StartStageKind is the agent_event kind that reports how far a session has
// got on its way to ready (see StartStagePayload). It is persisted like every
// other agent event, so a browser that reloads mid-start replays it.
const StartStageKind = "start_stage"

// Start stage states. A stage is pending until something starts it, active
// while it is in progress, then done or failed. failed is not necessarily
// final: a pod that could not be scheduled may still schedule later, and a
// later update moves the stage on.
const (
	StageStatePending = "pending"
	StageStateActive  = "active"
	StageStateDone    = "done"
	StageStateFailed  = "failed"
	// StageStateWarning is a stage that is over but not as asked — an optional
	// step skipped or only partly done (always-on plugins). It never fails the
	// start and is not folded to done when later stages progress.
	StageStateWarning = "warning"
)

// Start stage ids. They are data, not UI branches: a runtime's plan is just
// an ordered list of these, and a viewer renders whatever list it is given.
const (
	StageRepo     = "repo"     // cluster, new repository: the repository being created on the provider
	StageQueued   = "queued"   // session row + (cluster) Job being created
	StageSchedule = "schedule" // cluster: waiting for a node
	StageImage    = "image"    // cluster: pulling the image / creating the container
	StageDaemon   = "daemon"   // daemon: the daemon picking the spawn up
	StageSandbox  = "sandbox"  // daemon, Docker runtime: the sandbox container
	StageConnect  = "connect"  // cluster: the pod dialling the server
	StageClone    = "clone"    // cluster: config bundle + git clone
	StagePlugins  = "plugins"  // cluster, claude: the always-on plugins being installed
	StageEngine   = "engine"   // the agent engine starting
	StageReady    = "ready"    // the session is live
)

// StartStage is one step of a session's start. Label, Detail and Hint are
// human text written by whoever knows the stage (server or pod); Hint is the
// next step to take when the stage has failed or is stuck.
type StartStage struct {
	At     string `json:"at,omitempty"` // UTC transition time: active starts a stage, terminal states end it.
	ID     string `json:"id"`
	Label  string `json:"label,omitempty"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	Hint   string `json:"hint,omitempty"`
}

// StartStagePayload is the payload of a start_stage event. Plan=true opens a
// new start attempt (a fresh start or a resume) and Stages is then the whole
// ordered plan; otherwise Stages are updates merged by id into the current
// attempt. A viewer applies them in seq order, and treats every stage before
// the furthest active/done one as done.
type StartStagePayload struct {
	Plan    bool         `json:"plan,omitempty"`
	Runtime string       `json:"runtime,omitempty"`
	Stages  []StartStage `json:"stages"`
}

// AgentEvent carries one structured transcript event from a daemon-hosted
// agent loop. Seq is 0 from the daemon; the SERVER assigns it on append and
// echoes it in AgentEventAck and in the browser broadcast.
type AgentEvent struct {
	Replayed      bool            `json:"replayed,omitempty"` // history reads, never a live navigation request
	Type          string          `json:"type"`               // "agent_event"
	SessionID     string          `json:"session_id"`
	ClientEventID string          `json:"client_event_id"`
	Seq           int64           `json:"seq,omitempty"`
	Ts            string          `json:"ts"`
	Kind          string          `json:"kind"`
	Payload       json.RawMessage `json:"payload"`
	Transient     bool            `json:"transient,omitempty"` // deltas: not persisted/acked
}

// AgentEventAck confirms persistence of an agent event (server → daemon).
type AgentEventAck struct {
	Type          string `json:"type"` // "agent_event_ack"
	SessionID     string `json:"session_id"`
	ClientEventID string `json:"client_event_id"`
	Seq           int64  `json:"seq"`
}

// AgentUserMessage delivers a user message to an agent session
// (browser → server → daemon).
type AgentUserMessage struct {
	PersonTime     *persontime.Account `json:"person_time,omitempty"`
	PlanNudge      string              `json:"plan_nudge,omitempty"`
	ExpectedTurnID string              `json:"expected_turn_id,omitempty"`
	Type           string              `json:"type"` // "agent_user_message"
	SessionID      string              `json:"session_id"`
	Text           string              `json:"text"`
	Source         string              `json:"source,omitempty"` // "" → "chat"
	// ClientID is the sender's id for the message (a browser's queued bubble). The daemon echoes it
	// as client_id on the message's user_message event, and on the error of a message it dropped.
	ClientID string `json:"client_id,omitempty"`
	// AnswerMessageID makes the message the answer to that open ask (an ask card's reply box): the
	// server answers the ask with Text instead of forwarding it to the engine. Without it, a chat
	// message answers the session's newest open `blerg-runner ask`, when there is one. Browser →
	// server only.
	AnswerMessageID string `json:"answer_message_id,omitempty"`
}

// SetSessionModel changes an agent session's model/effort
// (browser → server → daemon).
type SetSessionModel struct {
	Type      string `json:"type"` // "set_session_model"
	SessionID string `json:"session_id"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
}

// RefreshSessionTools asks the daemon to have the agent list its MCP tools again (server →
// daemon): a grant's tool definitions changed (docs/design/mcp-tool-changes.md §5.3). The Claude
// Code driver recycles its long-lived process at the next idle point. Other adapters
// may require a new native session, reported as capabilities.tool_schema_refresh.
type RefreshSessionTools struct {
	Type      string `json:"type"` // "refresh_session_tools"
	SessionID string `json:"session_id"`
}

// InterruptSession cancels an agent session's in-flight turn
// (browser → server → daemon).
type InterruptSession struct {
	TargetEventID string `json:"target_event_id,omitempty"` // deprecated compatibility field; ignored by current-work Stop
	Type          string `json:"type"`                      // "interrupt_session"
	SessionID     string `json:"session_id"`
}

// SubscribeAgentEvents requests replay + live stream of an agent session's
// transcript (browser → server). Replay returns events with seq > AfterSeq,
// capped at Limit (server default 200, max 500).
type SubscribeAgentEvents struct {
	Type      string `json:"type"` // "subscribe_agent_events"
	SessionID string `json:"session_id"`
	AfterSeq  int64  `json:"after_seq"`
	Limit     int    `json:"limit,omitempty"`
	// Tail asks for the newest Tail events instead of the oldest after
	// AfterSeq, so a long transcript can be shown at once; the older part
	// follows in pages via BeforeSeq.
	Tail int `json:"tail,omitempty"`
	// BeforeSeq asks for the Limit events just before this seq (oldest first),
	// the next page of a transcript that was loaded from its end.
	BeforeSeq int64 `json:"before_seq,omitempty"`
}

// AgentEventsReplayDone marks the end of a replay batch (server → browser).
type AgentEventsReplayDone struct {
	Type      string `json:"type"` // "agent_events_replay_done"
	SessionID string `json:"session_id"`
	LastSeq   int64  `json:"last_seq"`
	HasMore   bool   `json:"has_more"`
	// Older marks the answer to a Tail or BeforeSeq request, which reads
	// backwards from the end of the transcript: FirstSeq is the oldest event it
	// carried and HasOlder says whether earlier ones remain. HasMore and
	// LastSeq describe a forward replay and mean nothing for these.
	Older    bool  `json:"older,omitempty"`
	HasOlder bool  `json:"has_older,omitempty"`
	FirstSeq int64 `json:"first_seq,omitempty"`
	// ServerTime is the server's clock when the replay finished (RFC 3339,
	// ms). Event ts values are server time; a browser measures "how long
	// ago" against this, not its own possibly-skewed clock.
	ServerTime string `json:"server_time,omitempty"`
}

// AgentEventsGap tells a browser that live agent events of a session were dropped for it (its
// buffer was full): the first one missed has seq FromSeq. The browser fetches the transcript from
// there (subscribe_agent_events with after_seq FromSeq-1), deduplicating on client_event_id, as
// events after the gap may already have reached it (server → browser).
type AgentEventsGap struct {
	Type      string `json:"type"` // "agent_events_gap"
	SessionID string `json:"session_id"`
	FromSeq   int64  `json:"from_seq"`
}

// MessageCreated notifies all browsers of a new session→user message.
type MessageCreated struct {
	Type    string      `json:"type"` // "message_created"
	Message MessageInfo `json:"message"`
	// Quiet: the message is listed but not toasted — an ask from a session nobody attends
	// (server/notices.go: headlessSession).
	Quiet bool `json:"quiet,omitempty"`
}

// MessageAnswered notifies all browsers that a message was answered/closed.
type MessageAnswered struct {
	Type    string      `json:"type"` // "message_answered"
	Message MessageInfo `json:"message"`
}

// DaemonRecoveryReady follows recovery kills and policy snapshots on the same link.
// It authorizes no other connection and contains no credential data.
type DaemonRecoveryReady struct {
	Type string `json:"type"` // "daemon_recovery_ready"
	// SessionID routes the frame through a session pod's scoped write pump.
	SessionID string `json:"session_id,omitempty"`
}

// PlanInputRequest asks for drift metadata immediately before an initial/resume input is queued.
// Only the daemon owning SessionID can request it; it never creates a model input itself.
type PlanInputRequest struct {
	ClockOnly bool   `json:"clock_only,omitempty"`
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	RequestID string `json:"request_id"`
	ClientID  string `json:"client_id,omitempty"`
	Source    string `json:"source,omitempty"`
}
type PlanInputResult struct {
	PersonTime *persontime.Account `json:"person_time,omitempty"`
	Type       string              `json:"type"`
	SessionID  string              `json:"session_id"`
	RequestID  string              `json:"request_id"`
	PlanNudge  string              `json:"plan_nudge,omitempty"`
}

// DesktopOwnershipChanged removes previously delivered inventory for its exact recipient.
type DesktopOwnershipChanged struct {
	Type              string `json:"type"`
	DesktopID         string `json:"desktop_id"`
	OwnershipRevision int64  `json:"ownership_revision"`
}

// SessionEmojiChanged syncs a session's optional channel emoji.
type SessionEmojiChanged struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Emoji     string `json:"emoji"`
}

// WorkerPriorityRequest reads or changes the owner's desktop scheduling policy.
// An absent Enabled is a read. Cluster connections never handle this message.
type WorkerPriorityRequest struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Enabled   *bool  `json:"enabled,omitempty"`
}
type WorkerPriorityResult struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	OK        bool   `json:"ok"`
	Enabled   bool   `json:"enabled"`
	Backend   string `json:"backend"`
	Error     string `json:"error,omitempty"`
}
