#!/usr/bin/env bash
# install/desktop/daemon/install.sh — install, remove, or check the blerg-runner
# daemon as a host service. The daemon is NOT containerized: it drives your
# local engine CLI directly, so it has to run on the host, as you.
#
# Supported: systemd --user (Linux), launchd (macOS). Anything else: see
# ../DAEMON.md for the manual (run-it-in-a-terminal) fallback.
#
# Usage:
#   install.sh install     build the daemon binary, install + start the service
#                          (over a running daemon with agent work in progress it
#                          lists that work and asks first; --yes skips the question)
#                          --enroll CODE adds this machine as a new desktop of the
#                          person who made CODE (Settings → Account → Your desktops
#                          → Add a desktop); the code is used once, never printed
#   install.sh uninstall   stop and remove the service (binary is left in place)
#   install.sh status      show whether it's running and its connection state
#   install.sh refresh-path
#                          read your login shell's PATH again, write it into the
#                          installed service and restart it (no rebuild)
#   install.sh preflight   check only (used by blerg-up.sh before doing anything
#                           else); tries to self-heal a missing systemd --user
#                           session via sudo. Exit codes: 0 fine, 3 needs a
#                           privileged fix that sudo escalation couldn't do,
#                           1 any other failure.
#
# Engines: install auto-detects which of claude/codex/hermes/openclaw are
# already set up on this machine (see discover_engines) and reports them —
# purely informational, the launch sheet's Engine picker is what actually
# selects one per session. Only Claude gets an interactive setup prompt here
# (it's the default engine, and the one with no equivalent of "just works if
# the CLI is installed and logged in" ambiguity to worry about): if
# CLAUDE_CODE_OAUTH_TOKEN is set in your shell when you run `install`, it's
# baked into the service and saved to .env for future installs; if it's not
# set anywhere AND no other engine was detected either, the service is
# installed without it and only works once you get `claude` logged in (not
# guaranteed on macOS, where logins can live in a locked keychain) or set up
# any other engine — see DAEMON.md's Engines section.

set -euo pipefail
umask 077

cd "$(dirname "${BASH_SOURCE[0]}")"            # install/desktop/daemon
. ../brand.sh
. ../hostcheck.sh

usage() {
  cat <<EOF
Usage: $0 {install [--yes] [--wsl-startup] [--enroll CODE]|refresh-path [--yes]|import-credential FILE|uninstall|status|preflight|wsl-startup {enable|disable|status}}

  install     build the daemon binary, install and start the service. A
              reinstall over a running daemon that has agent work in
              progress lists it and asks first; --yes reinstalls anyway.
              With no terminal to ask, it stops with exit code 5. A daemon
              token the server refuses stops it with exit code 6.
              --wsl-startup opts in to Windows sign-in startup (WSL2).
              --enroll CODE adds this machine as one of your desktops, with
              a one-time code from Settings → Account → Your desktops → Add a
              desktop. Set BLERG_RUNNER_SERVER_URL for a remote server; no
              install/desktop/.env is needed (one is created).
  refresh-path
              read your login shell's PATH again and give it to the
              installed service, then restart it (no rebuild). Use it after
              installing an engine CLI (Codex, Claude Code, Hermes, OpenClaw)
              in a folder the daemon did not search. The app's Re-detect PATH
              does the same without a restart. --yes skips the question
              about agent work in progress.
  import-credential FILE
              import a private person-issued credential, then run install.
  wsl-startup {enable|disable|status}
              manage Windows sign-in startup without restarting the daemon.
              enable creates a Windows logon task that keeps this distro
              running while signed in (including on battery), with retries
  uninstall   stop and remove the service (the binary is left in place)
  status      show whether it is running, and its connection to the server
  preflight   check only (used by blerg-up.sh); tries to start a missing
              systemd --user session via sudo. Exit codes: 0 fine, 3 needs a
              privileged fix, 4 session up but its bus is not, 1 other failure
  -h, --help  show this help
EOF
}

CMD="${1:-}"
case "$CMD" in
  install|uninstall|status|preflight|wsl-startup|import-credential|refresh-path) ;;
  -h|--help|help) usage; exit 0 ;;
  *)
    [ -n "$CMD" ] && echo "install.sh: unknown subcommand: $CMD" >&2
    echo >&2
    usage >&2
    exit 1 ;;
esac
# Hold one operation lock through service bootstrap; status and the daemon never lock.
if { [ "$CMD" = install ] || [ "$CMD" = uninstall ] || [ "$CMD" = import-credential ] || [ "$CMD" = refresh-path ]; } && [ "$(uname -s)" = Darwin ]; then
  require_desktop_python
  STATE_LOCK_HELPER="$PWD/../state_symlink.py"
  inherited_owner="${BLERG_STATE_OPERATION_OWNER:-${BLERG_STATE_UNINSTALL_OWNER:-}}"
  inherited_kind="${BLERG_STATE_OPERATION_KIND:-uninstall}"
  if [ -z "$inherited_owner" ] || ! python3 "$STATE_LOCK_HELPER" --lock-owned "$HOME" "$inherited_owner" "$inherited_kind"; then
    python3 "$STATE_LOCK_HELPER" --lock-acquire "$HOME" "$$" "$CMD" || exit 1
    STATE_LOCK_ACQUIRED=1
    trap 'python3 "$STATE_LOCK_HELPER" --lock-release "$HOME" "$$" || true' EXIT
    trap 'exit 1' HUP INT TERM
  fi
fi
shift
case "$CMD" in
  install|preflight|import-credential) require_desktop_python ;;
esac
if [ "$CMD" = import-credential ]; then
  [ "$#" -eq 1 ] || { usage >&2; exit 1; }
  import_state="${BLERG_RUNNER_DAEMON_STATE_DIR:-$HOME/.blerg-runner-daemon}"
  if [ -z "${BLERG_RUNNER_DAEMON_STATE_DIR:-}" ] && [ "$(uname -s)" = Darwin ]; then
    import_state="$(python3 "$PWD/../state_symlink.py" "$HOME")" || exit 1
  fi
  python3 "$PWD/enroll.py" --import "$1" "$import_state"
  exit $?
fi
ASSUME_YES=0
WSL_STARTUP=0
STARTUP_ACTION=""
if [ "$CMD" = wsl-startup ]; then
  STARTUP_ACTION="${1:-}"
  case "$STARTUP_ACTION" in
    enable|disable|status) shift ;;
    *) usage >&2; exit 1 ;;
  esac
fi
# ENROLL_CODE: a one-time desktop enrollment code (--enroll). Never echoed or logged, and it
# reaches enroll.py on stdin, not on a command line.
ENROLL_CODE=""
while [ "$#" -gt 0 ]; do
  arg="$1"; shift
  case "$arg" in
    --yes|-y) { [ "$CMD" = install ] || [ "$CMD" = refresh-path ]; } && ASSUME_YES=1 && continue ;;
    --wsl-startup) [ "$CMD" = install ] && WSL_STARTUP=1 && continue ;;
    --enroll) [ "$CMD" = install ] && [ "$#" -gt 0 ] && ENROLL_CODE="$1" && shift && continue ;;
    --enroll=*) [ "$CMD" = install ] && ENROLL_CODE="${arg#--enroll=}" && continue ;;
  esac
  case "$arg" in --enroll*) arg="--enroll" ;; esac  # never echo a code
  echo "install.sh: unknown option: $arg" >&2
  echo >&2
  usage >&2
  exit 1
done
if [ -n "$ENROLL_CODE" ] && ! [[ "$ENROLL_CODE" =~ ^bec_[0-9a-f]{40}$ ]]; then
  echo "install.sh: that enrollment code is not complete. Copy the whole command again from Settings → Account → Your desktops." >&2
  exit 1
fi

if [ "$(id -u)" -eq 0 ]; then
  # This script always runs as you; it escalates only two specific commands
  # internally (via sudo) when it needs to. If the whole script runs as root
  # instead — 'sudo ./install.sh' or 'sudo ./blerg-up.sh' — 'systemctl --user'
  # installs and runs the daemon under ROOT's own session instead of yours:
  # agent sessions would then execute as root, and it wouldn't see your real
  # ~/.claude login or ~/repositories. Never do this.
  blerg_box "hold on" <<'EOF'
Do not run this as root ('sudo ./install.sh' / 'sudo ./blerg-up.sh').
It escalates specific commands internally when it actually needs to.
EOF
  exit 1
fi

DESKTOP_DIR="$(cd .. && pwd)"                  # install/desktop
REPO_ROOT="$(cd ../../.. && pwd)"
RUNNER_DIR="$REPO_ROOT/runner"
BIN_DIR="$REPO_ROOT/bin"
BIN_PATH="$BIN_DIR/blerg-runner-daemon"
# install's exit code when it stopped because agent work is running and there
# was no terminal to ask (blerg-up.sh says so instead of "didn't work").
EXIT_WORK_RUNNING=5
# install's exit code when the server refused the daemon token: before anything
# was replaced (the running daemon left as it was), or by the daemon it started.
EXIT_TOKEN_REFUSED=6
# The build lands here first, and replaces BIN_PATH only once the reinstall goes
# ahead (put_binary_in_place): a "no" leaves the running daemon's binary alone.
NEW_BIN_PATH="$BIN_PATH.new"
ENV_FILE="$DESKTOP_DIR/.env"
SERVICE_NAME="blerg-runner-daemon"
OS="$(uname -s)"

# A .env / unit / plist written before this umask+chmod hygiene was added may
# still be group/world-readable — the common case on an upgrade, since that's
# exactly the machine that already has one. Tighten whatever exists in place
# on every invocation (install, status, uninstall, preflight): idempotent,
# best-effort, never fatal. The rewrite paths in install_systemd/install_launchd
# additionally chmod right after they render a fresh unit/plist; this covers
# everything else (an existing file this run never rewrites, or a command
# that never reaches those functions at all).
tighten_existing_secrets() {
  # Every chmod below ends in `|| true`, not just a trailing `true` after the
  # whole function: under `set -euo pipefail`, errexit fires on the final
  # command of an `&&` list too (`[ -f f ] && false` aborts the script even
  # though it's followed by more lines) — so a genuine chmod failure (a
  # read-only home, NFS, a file owned by someone else) must be swallowed at
  # each individual site, not just at the end, or it takes down the whole
  # install/upgrade instead of being skipped.
  [ -f "$ENV_FILE" ] && chmod 600 "$ENV_FILE" 2>/dev/null || true
  [ -f "$HOME/.config/systemd/user/$SERVICE_NAME.service" ] && chmod 600 "$HOME/.config/systemd/user/$SERVICE_NAME.service" 2>/dev/null || true
  [ -f "$HOME/Library/LaunchAgents/dev.blerg.runner-daemon.plist" ] && chmod 600 "$HOME/Library/LaunchAgents/dev.blerg.runner-daemon.plist" 2>/dev/null || true
  true
}
[ "$CMD" = wsl-startup ] || tighten_existing_secrets

env_val() {
  # Strips one pair of surrounding quotes, if present — systemd already does
  # this for a unit's Environment= line, but launchd's plist keeps a quoted
  # value's quotes verbatim, so BLERG_RUNNER_PROVISION_CLAUDE_MD="true" would
  # silently fail its `== "true"` check on macOS unless we strip it here too,
  # once, for every platform, at the source.
  local v
  v="$(grep "^$1=" "$ENV_FILE" 2>/dev/null | head -1 | cut -d= -f2-)" || true
  case "$v" in
    \"*\") v="${v%\"}"; v="${v#\"}" ;;
    \'*\') v="${v%\'}"; v="${v#\'}" ;;
  esac
  printf '%s' "$v"
}

# Select a fresh macOS default before any daemon state consumer runs. Explicit
# paths retain their existing meaning and never touch the default alias.
DAEMON_RESOLVED_STATE=""
if [ "$OS" = Darwin ] && [ -z "${BLERG_RUNNER_DAEMON_STATE_DIR:-}" ] && [ -z "$(env_val BLERG_RUNNER_DAEMON_STATE_DIR)" ]; then
  case "$CMD" in
    install) DAEMON_RESOLVED_STATE="$(python3 "$DESKTOP_DIR/state_symlink.py" --prepare "$HOME")" || exit 1 ;;
    refresh-path|status) DAEMON_RESOLVED_STATE="$(python3 "$DESKTOP_DIR/state_symlink.py" "$HOME")" || exit 1 ;;
  esac
fi

# A new desktop added with --enroll needs no desktop stack here: start a private .env for its
# settings, and keep the server it was pointed at so a later reinstall dials the same one.
if [ "$CMD" = install ] && [ -n "$ENROLL_CODE" ]; then
  if [ ! -f "$ENV_FILE" ]; then
    : > "$ENV_FILE"
    blerg_step "Created $ENV_FILE for this desktop's settings."
  fi
  for k in BLERG_RUNNER_SERVER_URL BLERG_RUNNER_REPOS_ROOT BLERG_RUNNER_DAEMON_NAME; do
    if [ -n "${!k:-}" ] && [ -z "$(env_val "$k")" ]; then
      echo "$k=${!k}" >> "$ENV_FILE"
    fi
  done
fi

go_arch() {
  case "$(uname -m)" in
    x86_64|amd64) echo amd64 ;;
    arm64|aarch64) echo arm64 ;;
    *) echo amd64 ;;
  esac
}

go_os() {
  case "$OS" in
    Darwin) echo darwin ;;
    Linux) echo linux ;;
    *) blerg_fail "$OS: unsupported for service install — see ../DAEMON.md"; exit 1 ;;
  esac
}

# The Go release go.mod asks for (runner/go.mod). A host go that is older would have to fetch it
# first, which needs network access the installer cannot rely on, so it is not used.
GO_MIN_VERSION=1.26.9

# version_ge A B: succeeds when dotted version A >= B (numbers only; a missing part is 0).
version_ge() {
  local IFS=. a b i
  read -ra a <<<"$1"
  read -ra b <<<"$2"
  for i in 0 1 2; do
    if [ "${a[i]:-0}" -gt "${b[i]:-0}" ]; then return 0; fi
    if [ "${a[i]:-0}" -lt "${b[i]:-0}" ]; then return 1; fi
  done
  return 0
}

find_host_go() {
  # Mirrors runner/Makefile's own toolchain selection: a pinned go at ~/go/bin/go
  # if present (hosts often lag), else whatever `go` is on PATH. Either must be at
  # least GO_MIN_VERSION, the release runner/go.mod names.
  local candidate have
  for candidate in "$HOME/go/bin/go" "$(command -v go 2>/dev/null || true)"; do
    [ -n "$candidate" ] && [ -x "$candidate" ] || continue
    have="$("$candidate" version 2>/dev/null | sed -n 's/.* go\([0-9][0-9]*\.[0-9][0-9]*\(\.[0-9][0-9]*\)\{0,1\}\).*/\1/p')"
    [ -n "$have" ] || continue
    version_ge "$have" "$GO_MIN_VERSION" && { echo "$candidate"; return 0; }
  done
  return 1
}

build_binary() {
  # An earlier build inside a container ran as root and left a root-owned
  # bin/ (or binary) behind; building as you then fails with an obscure
  # "permission denied". Say what to run instead.
  if { [ -e "$BIN_DIR" ] && [ ! -w "$BIN_DIR" ]; } || { [ -e "$BIN_PATH" ] && [ ! -w "$BIN_PATH" ]; }; then
    blerg_box "can't write the daemon binary" <<EOF
$BIN_DIR (or the binary in it) isn't writable by you - most likely an
earlier build left it owned by root. Give it back, then re-run:

  sudo chown -R $(id -un):$(id -gn) $BIN_DIR
EOF
    exit 1
  fi
  mkdir -p "$BIN_DIR"
  blerg_step "Building blerg-runner-daemon ($(go_os)/$(go_arch))..."
  local build_commit; build_commit="$(git -C "$REPO_ROOT" rev-parse HEAD 2>/dev/null || echo dev)"
  # GOWORK=off: the repo-root go.work only lists ./contracts and ./core, which
  # puts any build under the repo tree into workspace mode and rejects
  # ./runner as a non-member module.
  if HOST_GO="$(find_host_go)"; then
    ( cd "$RUNNER_DIR" && GOOS="$(go_os)" GOARCH="$(go_arch)" GOWORK=off "$HOST_GO" build -ldflags "-X main.commit=$build_commit" -o "$NEW_BIN_PATH" ./cmd/daemon )
  elif command -v docker >/dev/null 2>&1; then
    # No suitable host go — build inside a matching container instead. Only
    # the BUILD is containerized; the resulting binary runs directly on the
    # host (it needs host engine login and network). It runs as you (--user), like
    # scripts/go.sh, so bin/ stays yours: that needs a writable HOME and
    # module/build caches, which the image doesn't give a non-root uid.
    mkdir -p "$HOME/.cache/blerg-go" "$HOME/.cache/blerg-gocache"
    docker run --rm \
      --user "$(id -u):$(id -g)" \
      -e HOME=/tmp -e GOPATH=/gopath -e GOCACHE=/gocache \
      -e GOOS="$(go_os)" -e GOARCH="$(go_arch)" -e GOWORK=off -e GOFLAGS=-buildvcs=false \
      -v "$HOME/.cache/blerg-go":/gopath \
      -v "$HOME/.cache/blerg-gocache":/gocache \
      -v "$REPO_ROOT":/src -w /src/runner \
      golang:1.26.9@sha256:37cfcca63222ec499bec5e8ad7aad52dbf7529db36d5812b8eae2f0621aa92d6 go build -ldflags "-X main.commit=$build_commit" -o "/src/bin/blerg-runner-daemon.new" ./cmd/daemon
  else
    blerg_fail "Need either go >= $GO_MIN_VERSION or docker on PATH to build the daemon."
    exit 1
  fi
}

# The host daemon may be Mach-O. Its trusted Git/quota helper is always a
# Linux executable in Docker Desktop's VM; install the matching protocol image.
build_workspace_worker_image_if_missing() {
  local protocol
  protocol="$(docker image inspect --format '{{index .Config.Labels "org.blerg.workspace-worker-protocol"}}' blerg-workspace-worker:latest 2>/dev/null || true)"
  # The worker decoder rejects unknown request fields; protocol-3 images may
  # predate QuotaKey and PackStream and cannot be reused by this daemon.
  [ "$protocol" = 4 ] && return 0
  blerg_step "Building the contained workspace worker image..."
  if docker build -f "$RUNNER_DIR/Dockerfile.workspace-worker" -t blerg-workspace-worker:latest "$REPO_ROOT"; then
    return 0
  fi
  blerg_fail "Workspace worker image build failed; the daemon was not installed. Re-run after fixing the build."
  return 1
}

build_sandbox_image_if_missing() {
  # "Local sandbox" is the default runtime for terminal sessions (see
  # DAEMON.md). No docker on PATH is a structural absence, not a failure —
  # blerg-up.sh's own preflight already hard-stops on that earlier, so
  # skip quietly here. But a first build that's ATTEMPTED and doesn't finish
  # (network blip, disk space, Ctrl-C) stops the whole install rather than
  # going on to start a daemon whose default runtime silently doesn't work —
  # a half-working install is worse than an install that refuses to start.
  #
  # The image carries trusted helpers built from this checkout (the shell
  # supervisor, the workspace explorer), so an update must refresh it, not
  # only a first install: the image is labeled with the commit it was built
  # from and rebuilt when that differs. Docker's layer cache keeps an update
  # quick (the helpers are the last layers). A failed update keeps the
  # existing image and says so; sandbox shells then run the previous helper.
  command -v docker >/dev/null 2>&1 || return 0
  local want have
  want="$(git -C "$REPO_ROOT" rev-parse HEAD 2>/dev/null || true)"
  if docker image inspect blerg-runner-sandbox:latest >/dev/null 2>&1; then
    have="$(docker image inspect --format '{{index .Config.Labels "org.blerg.build-commit"}}' blerg-runner-sandbox:latest 2>/dev/null || true)"
    if [ -n "$want" ] && [ "$have" != "$want" ]; then
      blerg_step "Updating the local-sandbox session image to this build..."
      if ! docker build -f "$RUNNER_DIR/sandbox/Dockerfile" --build-arg UID="$(id -u)" --label "org.blerg.build-commit=$want" -t blerg-runner-sandbox:latest "$RUNNER_DIR/.."; then
        blerg_fail "The sandbox image update didn't finish; keeping the existing image. Sandbox shells use its older helpers until the next install succeeds."
      fi
    fi
    build_workspace_worker_image_if_missing || return 1
    return 0
  fi
  blerg_step "Building the local-sandbox session image (one-time, a minute or two)..."
  # Deliberately not silenced: this pulls a base image, apt-get's a dev
  # toolchain, and npm-installs the claude CLI — real progress output here
  # beats a silent multi-minute pause that looks hung.
  if docker build -f "$RUNNER_DIR/sandbox/Dockerfile" --build-arg UID="$(id -u)" ${want:+--label "org.blerg.build-commit=$want"} -t blerg-runner-sandbox:latest "$RUNNER_DIR/.."; then
    build_workspace_worker_image_if_missing || return 1
    return 0
  fi

  blerg_box "sandbox image build didn't finish" <<EOF
'Local sandbox' is the default runtime for terminal sessions, so the
daemon isn't being installed or started until this builds cleanly --
otherwise the first session launch would fail on a broken default.

Fix whatever stopped it (network, disk space, or you canceled it),
then re-run. Or build it by hand first to see the full error:

  docker build -f $RUNNER_DIR/sandbox/Dockerfile --build-arg UID=$(id -u) -t blerg-runner-sandbox:latest $RUNNER_DIR/..
EOF
  exit 1
}

# put_binary_in_place RUNNING: the last step before the service is (re)started.
# RUNNING=1 when the daemon is running now: the new build is asked which agent
# sessions the restart would cut off, and when there are some the person
# decides (confirm_reinstall_over_work, hostcheck.sh). A "no" ends the install
# here with nothing changed; otherwise the new build replaces the binary, and
# RESTART_REASON says what the restart is for: "update" when the build differs
# from the running one, "reinstall" when it is the same (note_planned_restart).
RESTART_REASON=""
put_binary_in_place() {
  if [ "$1" = 1 ]; then
    RESTART_REASON=update
    cmp -s "$NEW_BIN_PATH" "$BIN_PATH" 2>/dev/null && RESTART_REASON=reinstall
    local rc=0
    confirm_reinstall_over_work "$NEW_BIN_PATH" "$ASSUME_YES" || rc=$?
    if [ "$rc" -ne 0 ]; then
      rm -f "$NEW_BIN_PATH"
      if [ "$rc" -eq 1 ]; then
        blerg_ok "Not reinstalled: the daemon was left running as it was."
        exit 0
      fi
      exit "$EXIT_WORK_RUNNING"
    fi
  fi
  if personal_desktop_install; then
    local enrollment_rc=0
    ( enroll_desktop ) || enrollment_rc=$?
    if [ "$enrollment_rc" -ne 0 ]; then
      rm -f "$NEW_BIN_PATH"
      exit "$enrollment_rc"
    fi
    # Service rendering reads the file; it never embeds this personal bearer.
    DAEMON_TOKEN=""
  fi
  if [ "$1" = 1 ]; then
    BLERG_RUNNER_DAEMON_STATE_DIR="$(daemon_state_dir)" "$NEW_BIN_PATH" prepare-update || true
  fi
  # Replacing the pathname leaves a running keeper's executable inode usable.
  # Keeper authentication, custody and replacement are background maintenance.
  mv -f "$NEW_BIN_PATH" "$BIN_PATH"
}

# note_planned_restart: right before the service restarts a running daemon,
# leave it a marker in its state directory saying the restart is planned and
# why (RESTART_REASON). The next daemon reads and removes it
# (runner/internal/daemon/restartcause.go) and tells the agent sessions the
# restart cut off why it happened; without it they are told
# the daemon stopped unexpectedly. Nothing when no daemon was running. Never
# fatal: a marker that cannot be written only changes those words.
daemon_state_dir() { local configured; configured="${BLERG_RUNNER_DAEMON_STATE_DIR:-$(env_val BLERG_RUNNER_DAEMON_STATE_DIR)}"; printf '%s' "${configured:-${DAEMON_RESOLVED_STATE:-$HOME/.blerg-runner-daemon}}"; }
INSTALL_FINISHED=0
install_exit() {
  local rc=$?
  if declare -F remove_token_check_files >/dev/null; then remove_token_check_files; fi
  if [ "$CMD" = install ] && [ "$INSTALL_FINISHED" = 0 ]; then
    if [ -x "$BIN_PATH" ]; then
      BLERG_RUNNER_DAEMON_STATE_DIR="$(daemon_state_dir)" "$BIN_PATH" cancel-update >/dev/null 2>&1 || true
    fi
    if [ "$rc" -ne 0 ]; then
      blerg_step "Daemon install failed (exit $rc); update handoff canceled. Check the preceding build, file operation, or daemon service error and retry. Keeper setup warnings do not prevent daemon installation."
    fi
  fi
  if [ "${STATE_LOCK_ACQUIRED:-0}" = 1 ]; then
    python3 "$STATE_LOCK_HELPER" --lock-release "$HOME" "$$" || true
  fi
  return 0
}
trap install_exit EXIT
# Bind the original live tool call before a long build or a detached launch can
# outlive it. The running daemon observes the helper's actual process ancestry.
if [ "$CMD" = install ] && [ -x "$BIN_PATH" ]; then
  BLERG_RUNNER_DAEMON_STATE_DIR="$(daemon_state_dir)" "$BIN_PATH" begin-update >/dev/null 2>&1 || true
fi

note_planned_restart() {
  [ -n "$RESTART_REASON" ] || return 0
  local dir
  dir="$(daemon_state_dir)"
  if mkdir -p "$dir" 2>/dev/null &&
     printf '%s\n' "$RESTART_REASON" 2>/dev/null > "$dir/restart-planned.tmp" &&
     mv -f "$dir/restart-planned.tmp" "$dir/restart-planned" 2>/dev/null; then
    return 0
  fi
  blerg_step "Warning: couldn't note the planned restart in $dir; the sessions it cuts off will be told the daemon stopped unexpectedly."
  return 0
}

# --- Does the server accept the daemon token? -------------------------------
# Before the running daemon is replaced, the token about to be installed is
# shown to the server's GET /api/daemon/whoami (check_daemon_token); after the
# service (re)starts, the new daemon's connection.json says how its link went
# (wait_for_connection). The token travels only in a 0600 header file curl reads
# (-H @file), never on a command line, and is never printed.

# daemon_http_base: the server's HTTP base from SERVER_URL (ws -> http,
# wss -> https, without /ws/daemon), e.g. ws://localhost:8083/ws/daemon ->
# http://localhost:8083.
daemon_http_base() {
  local u="$SERVER_URL"
  case "$u" in
    wss://*) u="https://${u#wss://}" ;;
    ws://*)  u="http://${u#ws://}" ;;
  esac
  u="${u%%\?*}"; u="${u%%#*}"; u="${u%/}"; u="${u%/ws/daemon}"; u="${u%/}"
  printf '%s' "$u"
}

# url_display URL: the URL as messages show it, without user:password@ (a
# credential someone put into BLERG_RUNNER_SERVER_URL is never printed).
url_display() {
  local scheme="" rest="$1"
  case "$rest" in
    *://*) scheme="${rest%%://*}://"; rest="${rest#*://}" ;;
  esac
  local auth="${rest%%/*}" path=""
  [ "$auth" = "$rest" ] || path="/${rest#*/}"
  printf '%s%s%s' "$scheme" "${auth##*@}" "$path"
}

# with_timeout SECONDS CMD...: CMD, cut off after SECONDS where timeout(1)
# exists (a sick user bus can block a systemctl call for many seconds).
with_timeout() {
  local secs="$1"; shift
  if command -v timeout >/dev/null 2>&1; then timeout "$secs" "$@"
  elif command -v perl >/dev/null 2>&1; then perl -e 'alarm shift; exec @ARGV or exit 127' "$secs" "$@"  # stock macOS
  else "$@"; fi
}

# run_bounded SECS OUT CMD...: CMD with stdin closed and stdout in the file OUT,
# stopped after SECS. It needs no timeout(1), which stock macOS lacks, and the
# output goes to a file rather than a pipe. CMD runs in a process group of its
# own (bash job control, the same on Linux and macOS), and when CMD ends or is
# stopped the whole group is killed: nothing a profile started in the
# foreground or background outlives the capture. Returns CMD's status, or 124
# when it was stopped.
run_bounded() {
  local secs="$1" out="$2"; shift 2
  (
    set -m  # each background job gets its own process group (pgid = its pid)
    "$@" </dev/null >"$out" 2>/dev/null &
    pid=$!
    ticks=0 rc=0
    while kill -0 "$pid" 2>/dev/null; do
      if [ "$ticks" -ge $((secs * 10)) ]; then
        kill -TERM -- "-$pid" 2>/dev/null || true
        sleep 0.2
        rc=124
        break
      fi
      sleep 0.1
      ticks=$((ticks + 1))
    done
    kill -KILL -- "-$pid" 2>/dev/null || true
    if [ "$rc" = 0 ]; then wait "$pid" || rc=$?; else wait "$pid" 2>/dev/null || true; fi
    exit "$rc"
  ) 2>/dev/null
}

# url_is_loopback URL: the URL's host is this machine, so a proxy from the
# shell (a corporate http_proxy) must not be asked for it.
url_is_loopback() {
  local h="${1#*://}"
  h="${h%%/*}"; h="${h##*@}"
  case "$h" in
    \[*\]*) h="${h%%]*}"; h="${h#[}" ;;
    *) h="${h%%:*}" ;;
  esac
  case "$h" in
    localhost|localhost.|127.*|::1) return 0 ;;
  esac
  return 1
}

# The temp files of the token check, removed however the script ends.
TOKEN_CHECK_HDR=""
TOKEN_CHECK_BODY=""
RESTART_MARK=""
remove_token_check_files() {
  rm -f "${TOKEN_CHECK_HDR:-}" "${TOKEN_CHECK_BODY:-}" "${TOKEN_CHECK_BODY:+$TOKEN_CHECK_BODY.err}" "${RESTART_MARK:-}"
}

token_refused_box() { # what was refused, where the token comes from, how to fix it
  blerg_box "daemon token refused" <<EOF
$1

Open Settings → Account → Your desktops and select Enroll for this desktop,
or Add a desktop and run the command it shows here (install --enroll CODE).
An operator can also give you a person-issued credential file for
./daemon/install.sh import-credential /path/to/credential.json, then run
./daemon/install.sh install. The credential stays in private daemon state.
See DAEMON.md, "The server refused the daemon token".
EOF
}

# check_daemon_token: ask the server whether it accepts DAEMON_TOKEN. Only a
# 401 stops the install (exit EXIT_TOKEN_REFUSED, nothing replaced). A server
# older than 0.2.1 has no such route: it answers its web page (200 text/html)
# or a 404, and the check is skipped. A server that cannot be reached may
# simply be down: say so and go on.
check_daemon_token() {
  local base url out code ctype err shown
  base="$(daemon_http_base)"
  url="$base/api/daemon/whoami?name=$(python3 -c 'import os,socket,sys,urllib.parse; print(urllib.parse.quote(os.environ.get("BLERG_RUNNER_DAEMON_NAME") or sys.argv[1] or socket.gethostname().lower(), safe=""))' "$(env_val BLERG_RUNNER_DAEMON_NAME)")"
  shown="$(url_display "$base")"
  if ! command -v curl >/dev/null 2>&1; then
    blerg_step "Couldn't check the daemon token with the server first (curl isn't installed); going on."
    return 0
  fi
  # 0600: umask 077 above.
  if ! TOKEN_CHECK_HDR="$(mktemp 2>/dev/null)" || ! TOKEN_CHECK_BODY="$(mktemp 2>/dev/null)"; then
    blerg_step "Couldn't check the daemon token with the server first (no temporary file); going on."
    return 0
  fi
  printf 'Authorization: Bearer %s\n' "$DAEMON_TOKEN" > "$TOKEN_CHECK_HDR"
  err="$TOKEN_CHECK_BODY.err"
  # -q first: no ~/.curlrc (a --fail there would hide the 401, a --trace would write the header
  # to disk). --noproxy for this machine: a corporate proxy in the shell must not get the
  # localhost check.
  if url_is_loopback "$base"; then
    out="$(curl -q -sS --proto =http,https --noproxy '*' --max-time 10 -H "@$TOKEN_CHECK_HDR" -o "$TOKEN_CHECK_BODY" -w '%{http_code} %{content_type}' "$url" 2>"$err")" || out="fail $?"
  else
    out="$(curl -q -sS --proto =http,https --max-time 10 -H "@$TOKEN_CHECK_HDR" -o "$TOKEN_CHECK_BODY" -w '%{http_code} %{content_type}' "$url" 2>"$err")" || out="fail $?"
  fi
  rm -f "$TOKEN_CHECK_HDR"
  code="${out%% *}"
  ctype="${out#* }"
  case "$code" in
    fail)
      blerg_step "Couldn't reach the server at $shown to check the daemon token first ($(head -1 "$err" 2>/dev/null | sed 's/^curl: ([0-9]*) //')); going on - it may simply be down."
      ;;
    200)
      if case "$ctype" in application/json*) true ;; *) false ;; esac &&
         grep -q '"ok"[[:space:]]*:[[:space:]]*true' "$TOKEN_CHECK_BODY" 2>/dev/null; then
        blerg_ok "The server at $shown accepts this daemon token."
      else
        blerg_step "The server at $shown is older than 0.2.1 and can't check a daemon token first; skipped."
      fi
      ;;
    404)
      blerg_step "The server at $shown is older than 0.2.1 and can't check a daemon token first; skipped."
      ;;
    401)
      rm -f "$TOKEN_CHECK_BODY" "$err"
      token_refused_box "The server at $shown refused this daemon token, so nothing
was installed or restarted: a daemon running now was left as it was."
      exit "$EXIT_TOKEN_REFUSED"
      ;;
    *)
      blerg_step "The server at $shown answered $code to the daemon token check; going on without it."
      ;;
  esac
  rm -f "$TOKEN_CHECK_BODY" "$err"
  return 0
}

# conn_field NAME FILE: a string field of connection.json (one line of JSON the
# daemon writes), with \" unescaped; conn_pid FILE: its pid.
conn_field() {
  sed -nE 's/.*"'"$1"'":"(([^"\\]|\\.)*)".*/\1/p' "$2" 2>/dev/null | sed -e 's/\\"/"/g' | head -1
}
conn_pid() { sed -nE 's/.*"pid":([0-9]+).*/\1/p' "$1" 2>/dev/null | head -1; }
connection_file() { printf '%s/connection.json' "$(daemon_state_dir)"; }

# mark_restart: right before the service (re)starts. A connection.json from
# before this point (the daemon that is being replaced) is never taken as the
# new daemon's answer.
mark_restart() {
  RESTART_MARK="$(mktemp 2>/dev/null)" || RESTART_MARK=""   # removed on exit (remove_token_check_files)
}

# conn_file_is_new FILE PID: written by the daemon just started. With its pid
# known (the service manager says), only that pid's file counts; otherwise one
# written since mark_restart (not older than the mark: file times can be as
# coarse as a clock tick, so "the same time" counts).
conn_file_is_new() {
  [ -f "$1" ] || return 1
  if [ -n "$2" ]; then
    [ "$(conn_pid "$1")" = "$2" ]
  else
    [ -n "$RESTART_MARK" ] && [ -f "$RESTART_MARK" ] && ! [ "$RESTART_MARK" -nt "$1" ]
  fi
}

# wait_for_connection PID_FN LOG_HINT: up to BLERG_DAEMON_CONNECT_WAIT seconds
# (default 30) for the new daemon to say how its connection went. connected or
# unconfirmed: fine. refused: loud, and returns 1. No answer in time: a
# warning only, never a failure, and it never waits on input.
wait_for_connection() {
  local file pid state="" max="${BLERG_DAEMON_CONNECT_WAIT:-30}" deadline
  case "$max" in ''|*[!0-9]*) max=30 ;; esac
  # Wall-clock, not a count of tries: on a sick user bus one pid query can block for seconds.
  deadline=$((SECONDS + max))
  file="$(connection_file)"
  blerg_step "Waiting up to ${max}s for the daemon to connect to the server..."
  while :; do
    pid="$("$1" 2>/dev/null || true)"
    case "$pid" in ''|0|*[!0-9]*) pid="" ;; esac
    if conn_file_is_new "$file" "$pid"; then
      state="$(conn_field state "$file")"
      case "$state" in
        connected)
          blerg_ok "The daemon is connected: the server accepted its token."
          return 0 ;;
        unconfirmed)
          blerg_ok "The daemon is connected (the server is older than 0.2.1 and does not confirm it)."
          return 0 ;;
        refused)
          token_refused_box "The daemon was installed and started, but the server
refused its token. It keeps retrying, more and more slowly, until
the token is fixed. Its log: $2"
          return 1 ;;
      esac
    fi
    [ "$SECONDS" -ge "$deadline" ] && break
    sleep 1
  done
  blerg_step "Warning: the daemon has not reported a connection after ${max}s (${state:-no report yet})."
  blerg_step "  It may still be starting. Check: ./daemon/install.sh status, and its log: $2"
  return 0
}

# print_connection_state: connection.json in plain words, for `status`.
print_connection_state() {
  local file pid state
  file="$(connection_file)"
  if [ ! -f "$file" ]; then
    echo "Connection: no record in $file (a daemon older than 0.2.1 keeps none)."
    return 0
  fi
  state="$(conn_field state "$file")"
  pid="$(conn_pid "$file")"
  if [ -n "$pid" ] && ! kill -0 "$pid" 2>/dev/null; then
    echo "Connection: the daemon is not running (process $pid has ended); its last state was:"
    echo "  ${state:-unknown} - $(conn_field server "$file"), since $(conn_field since "$file")"
  else
    echo "Connection: ${state:-unknown} - $(conn_field server "$file"), since $(conn_field since "$file")"
  fi
  echo "  $(conn_field detail "$file")"
  return 0
}

require_env_file() {
  [ -f "$ENV_FILE" ] || {
    blerg_fail "No $ENV_FILE — run install/desktop/blerg-up.sh first."
    exit 1
  }
}

render_placeholders() {
  local service_token="$DAEMON_TOKEN"
  local keeper_cgroup="${BLERG_HOST_SHELL_CGROUP:-$(env_val BLERG_HOST_SHELL_CGROUP)}"
  [ "$keeper_cgroup" = 1 ] || keeper_cgroup=0
  # Person credentials are loaded only from the private state file.
  case "$service_token" in bdt_*) service_token="" ;; esac
  # Reads a template on stdin, writes the substituted result to stdout.
  # '#' delimiter because values here are paths/URLs, never '#'.
  sed -e "s#__BIN_PATH__#$BIN_PATH#g" \
      -e "s#__SERVER_URL__#$SERVER_URL#g" \
      -e "s#__DAEMON_TOKEN__#$service_token#g" \
      -e "s#__REPOS_ROOT__#$REPOS_ROOT#g" \
      -e "s#__DAEMON_STATE_DIR__#$(daemon_state_dir)#g" \
      -e "s#__HOST_SHELL_CGROUP__#$keeper_cgroup#g" \
      -e "s#__LOG_DIR__#$LOG_DIR#g"
}

# Optional daemon env vars beyond the template's fixed ones, as KEY=VALUE
# lines. Each is taken from your shell if set there, else from $ENV_FILE, so
# putting one in install/desktop/.env and re-running `install.sh install`
# (or blerg-up.sh) bakes it into the unit/plist. The daemon itself never
# reads .env — only its service environment.
OPTIONAL_DAEMON_ENV="BLERG_RUNNER_DAEMON_STATE_DIR BLERG_RUNNER_DAEMON_NAME BLERG_RUNNER_PROVISION_CLAUDE_MD BLERG_RUNNER_ALLOW_HOST_CREDENTIAL_CLONE BLERG_RUNNER_CLAUDE_USAGE BLERG_HOST_SHELL_CGROUP"
daemon_extra_env() {
  local k v
  if [ -n "${OAUTH_TOKEN:-}" ]; then printf 'CLAUDE_CODE_OAUTH_TOKEN=%s\n' "$OAUTH_TOKEN"; fi
  for k in $OPTIONAL_DAEMON_ENV; do
    v="${!k:-}"
    [ -n "$v" ] || v="$(env_val "$k")"
    if [ -n "$v" ]; then printf '%s=%s\n' "$k" "$v"; fi
  done
}

# replace_marker_line MARKER BLOCK — copy stdin to stdout with the line that is
# exactly MARKER replaced by BLOCK (which may span several lines; an empty
# BLOCK just drops the line). Not sed: an s/// replacement cannot hold a raw
# newline (GNU and BSD sed both reject it as an unterminated `s' command), and
# a token value could contain sed metacharacters. BLOCK travels through awk's
# ENVIRON (POSIX; GNU awk, mawk and macOS's BSD awk all have it), which unlike
# `awk -v` does no backslash-escape processing on the value.
replace_marker_line() {
  BLERG_MARKER_BLOCK="$2" awk -v marker="$1" '
    $0 == marker { if (ENVIRON["BLERG_MARKER_BLOCK"] != "") print ENVIRON["BLERG_MARKER_BLOCK"]; next }
    { print }
  '
}

# sed, not ${s//&/&amp;}: bash 5.2's patsub_replacement makes & in that
# replacement mean "the match", while macOS's bash 3.2 treats it literally.
xml_escape() { printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'; }

# --- The service's PATH --------------------------------------------------------
# A service starts with the service manager's minimal PATH, so an engine CLI
# installed with nvm, a custom npm prefix or Homebrew is invisible to the
# daemon even after you log in to it. install and refresh-path give the service
# your login shell's PATH instead, merged with the usual defaults: only
# absolute folders made of plain path characters (no quotes, spaces, %, $ or
# ..), each once, at most 64. Interior repeated slashes are normalized before
# filtering. A PATH holds folder names, never secrets.

# login_shell: your login shell ($SHELL, else your passwd entry), else /bin/sh.
login_shell() {
  local s="${SHELL:-}"
  if [ -z "$s" ] || [ ! -x "$s" ]; then
    s=""
    if [ "$OS" = Darwin ] && command -v dscl >/dev/null 2>&1; then
      s="$(dscl . -read "/Users/$(id -un)" UserShell 2>/dev/null | sed -n 's/^UserShell: //p')"
    elif command -v getent >/dev/null 2>&1; then
      s="$(getent passwd "$(id -u)" 2>/dev/null | cut -d: -f7)"
    fi
    [ -n "$s" ] && [ -x "$s" ] || s=/bin/sh
  fi
  printf '%s' "$s"
}

# login_shell_path: the PATH your login shell sets up, or nothing. An
# interactive login shell first (nvm usually loads from the rc file), then a
# plain one; each is cut off after 10s, reads nothing, and starts with only
# HOME, USER, LOGNAME, SHELL and TERM=dumb: never this script's tokens.
LOGIN_PATH_MARK=__BLERG_LOGIN_PATH__
login_shell_path() {
  local shell flags out tmp secs="${BLERG_LOGIN_SHELL_TIMEOUT:-10}"
  case "$secs" in ''|*[!0-9]*) secs=10 ;; esac
  shell="$(login_shell)"
  tmp="$(mktemp "${TMPDIR:-/tmp}/blerg-login-path.XXXXXX")" || return 1
  for flags in -ilc -lc; do
    run_bounded "$secs" "$tmp" env -i HOME="$HOME" USER="$(id -un)" LOGNAME="$(id -un)" SHELL="$shell" TERM=dumb \
      PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin \
      "$shell" "$flags" "printf '\\n$LOGIN_PATH_MARK%s$LOGIN_PATH_MARK\\n' \"\$PATH\"" || true
    out="$(sed -n "s/.*$LOGIN_PATH_MARK\(.*\)$LOGIN_PATH_MARK.*/\1/p" "$tmp" | tail -1)"
    if [ -n "$out" ]; then rm -f "$tmp"; printf '%s' "$out"; return 0; fi
  done
  rm -f "$tmp"
  return 1
}

# merge_service_path PATH...: the colon lists, in order, as one clean PATH.
merge_service_path() {
  printf '%s\n' "$@" | tr ':' '\n' | awk '
    # Leading // has implementation-defined meaning; keep rejecting it.
    /^\/\// { next }
    { gsub(/\/+/, "/"); sub(/\/$/, "") }
    /^\/[A-Za-z0-9\/._+@,~-]*$/ && $0 !~ /\/\.\.(\/|$)/ && !seen[$0]++ && n < 64 { out = out (n++ ? ":" : "") $0 }
    END { print out }'
}

# compute_service_path: the PATH the service gets, into SERVICE_PATH, and where
# it came from into SERVICE_PATH_SOURCE (for the message). Not in a subshell.
SERVICE_PATH=""
SERVICE_PATH_SOURCE=""
compute_service_path() {
  local captured defaults="$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
  [ "$OS" = Darwin ] && defaults="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
  if captured="$(login_shell_path)"; then
    SERVICE_PATH_SOURCE="your login shell ($(basename "$(login_shell)"))"
  else
    captured=""
    SERVICE_PATH_SOURCE="the defaults (your login shell's PATH could not be read)"
  fi
  SERVICE_PATH="$(merge_service_path "$captured" "$defaults")"
  [ -z "$captured" ] || save_login_path "$SERVICE_PATH"
}

# save_login_path PATH: one precedence for the two ways a PATH is captured. The
# daemon puts the PATH saved in its state folder (login-path.json, written by
# the app's Re-detect PATH) ahead of its service PATH at every start, so the
# installer rewrites that file with what it just captured: the latest capture
# wins, whether it came from the app or from install / refresh-path. When the
# login shell could not be read, the file is left as it was.
save_login_path() {
  local dir file json
  dir="$(daemon_state_dir)"
  file="$dir/login-path.json"
  json="$(printf '%s' "$1" | awk -F: '{ for (i = 1; i <= NF; i++) printf "%s\"%s\"", (i > 1 ? "," : ""), $i }')"
  if mkdir -p "$dir" 2>/dev/null && chmod 700 "$dir" 2>/dev/null &&
     printf '{"path":[%s]}\n' "$json" > "$file.tmp" 2>/dev/null && chmod 600 "$file.tmp" && mv -f "$file.tmp" "$file"; then
    return 0
  fi
  rm -f "$file.tmp" 2>/dev/null || true
  blerg_step "Warning: couldn't save the PATH in $dir; a PATH saved earlier from the app may still go first."
}

claude_already_logged_in() {
  # On macOS, hostcheck uses Keychain metadata without reading its password.
  # On Linux, the CLI's credential file is an internal format. A failed check
  # means only "can't tell" and falls through to asking.
  if [ "$OS" = "Darwin" ]; then
    [ "$(claude_login_state)" = ready ]; return
  fi
  [ "$OS" = "Linux" ] || return 1
  local cred="$HOME/.claude/.credentials.json"
  [ -s "$cred" ] || return 1
  if command -v jq >/dev/null 2>&1; then
    [ -n "$(jq -r '.claudeAiOauth.accessToken // empty' "$cred" 2>/dev/null)" ]
  else
    grep -q '"accessToken"[[:space:]]*:[[:space:]]*"[^"]' "$cred" 2>/dev/null
  fi
}

codex_already_logged_in() {
  command -v codex >/dev/null 2>&1 || return 1
  [ -s "$(codex_login_home)/auth.json" ]
}

hermes_already_configured() {
  command -v hermes >/dev/null 2>&1 || return 1
  # Two independent ways hermes ends up configured, checked separately since
  # either alone is sufficient: a real provider key in .env (OpenRouter,
  # Anthropic, etc.), or a custom/local base_url in config.yaml (e.g. a
  # keyless local Ollama backend — confirmed a real, working setup by
  # testing, not assumed). Best-effort like claude_already_logged_in above —
  # a miss here just means "can't tell", not "definitely not configured".
  local env="$HOME/.hermes/.env" cfg="$HOME/.hermes/config.yaml"
  if [ -s "$env" ] && grep -qE '^[A-Z_]+(_API_KEY|_TOKEN)=.+' "$env" 2>/dev/null; then
    return 0
  fi
  [ -s "$cfg" ] && grep -qE '^\s*base_url:\s*\S' "$cfg" 2>/dev/null
}

openclaw_already_configured() {
  command -v openclaw >/dev/null 2>&1 || return 1
  [ -s "$HOME/.openclaw/state/openclaw.sqlite" ]
}

# discover_engines is informational, not authoritative — the launch sheet's
# Engine picker at session-launch time is the real source of truth. It exists
# so install doesn't nag about Claude specifically when another engine is
# already usable, and so a person (or an LLM configuring this on their
# behalf) sees what's actually available without hunting through DAEMON.md.
discover_engines() {
  ENGINES_FOUND=""
  if claude_already_logged_in; then ENGINES_FOUND="$ENGINES_FOUND claude"; fi
  if codex_already_logged_in; then ENGINES_FOUND="$ENGINES_FOUND codex"; fi
  if hermes_already_configured; then ENGINES_FOUND="$ENGINES_FOUND hermes"; fi
  if openclaw_already_configured; then ENGINES_FOUND="$ENGINES_FOUND openclaw"; fi
  ENGINES_FOUND="$(echo "$ENGINES_FOUND" | sed -e 's/^ *//' -e 's/ *$//')"
}

# has_non_claude_engine: true if discover_engines found anything besides
# claude — used to decide whether the Claude-specific prompts below are worth
# bothering someone with right now (they can always add Claude auth later).
has_non_claude_engine() {
  local e
  for e in $ENGINES_FOUND; do
    [ "$e" = "claude" ] || return 0
  done
  return 1
}

# remember_skip_claude_token_prompt records an explicit "no token" answer in
# .env so a re-run doesn't ask again while no engine is configured.
remember_skip_claude_token_prompt() {
  [ "$(env_val BLERG_SKIP_CLAUDE_TOKEN_PROMPT)" = "1" ] && return 0
  echo "BLERG_SKIP_CLAUDE_TOKEN_PROMPT=1" >> "$ENV_FILE"
  blerg_step "Won't ask again (saved BLERG_SKIP_CLAUDE_TOKEN_PROMPT=1 to .env; delete that line to be asked)."
}

# Enrollment may fence a legacy socket. Wait until the existing active-work
# confirmation has allowed replacement, before changing its persisted owner.
personal_desktop_install() {
  [ -n "$ENROLL_CODE" ] || [ -n "$(env_val BLERG_CORE_INTERNAL_KEY)" ] || [ -f "$(daemon_state_dir)/desktop-credential.json" ] || [[ "$(env_val BLERG_RUNNER_DAEMON_TOKEN)" = bdt_* ]]
}
enroll_desktop() {
  if [ -n "$ENROLL_CODE" ]; then
    printf '%s\n' "$ENROLL_CODE" | python3 "$DESKTOP_DIR/daemon/enroll.py" --redeem "$ENV_FILE" "$(daemon_state_dir)" "$SERVER_URL" || return 7
  else
    python3 "$DESKTOP_DIR/daemon/enroll.py" "$ENV_FILE" "$(daemon_state_dir)" "$SERVER_URL" || return 7
  fi
  DAEMON_TOKEN="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["token"])' "$(daemon_state_dir)/desktop-credential.json")"
  check_daemon_token
}

resolve_config() {
  require_env_file
  # The daemon dials the runner SERVER, which is not necessarily the desktop
  # stack on this machine: an explicit BLERG_RUNNER_SERVER_URL (exported, or in
  # .env) points it at a hosted runner instead — e.g. the k8s install's
  # wss://runner.<DOMAIN>/ws/daemon (see install/k8s/README.md, "Connecting the
  # workstation daemon"). Otherwise it's the local compose stack's port.
  PORT_RUNNER="$(env_val BLERG_PORT_RUNNER)"
  SERVER_URL="${BLERG_RUNNER_SERVER_URL:-$(env_val BLERG_RUNNER_SERVER_URL)}"
  [ -n "$SERVER_URL" ] || SERVER_URL="ws://localhost:${PORT_RUNNER:-8083}/ws/daemon"
  DAEMON_TOKEN="$(env_val BLERG_RUNNER_DAEMON_TOKEN)"
  if ! personal_desktop_install; then
    blerg_step "This desktop needs to be enrolled to you. Open Settings → Account → Your desktops → Enroll before 0.6."
  fi


  REPOS_ROOT="$(env_val BLERG_RUNNER_REPOS_ROOT)"
  if [ -z "$REPOS_ROOT" ]; then
    local default_root="$HOME/repositories"
    if [ -t 0 ]; then
      read -r -p "  Where do your repos live? [$default_root] " REPOS_ROOT
      REPOS_ROOT="${REPOS_ROOT:-$default_root}"
      case "$REPOS_ROOT" in
        "~"|"~/"*) REPOS_ROOT="$HOME${REPOS_ROOT#\~}" ;;  # read doesn't expand ~
      esac
    else
      # Not interactive (piped/scripted) — can't ask, and silently guessing
      # ~/repositories previously meant a wrong repos root went unnoticed
      # until session launch failed. Fail loudly and actionably instead.
      blerg_fail "BLERG_RUNNER_REPOS_ROOT is not set and there is no terminal to ask — export it, or add BLERG_RUNNER_REPOS_ROOT=/path to install/desktop/.env"
      exit 1
    fi
    echo "BLERG_RUNNER_REPOS_ROOT=$REPOS_ROOT" >> "$ENV_FILE"
    blerg_ok "Using $REPOS_ROOT as your repos root (saved to .env; change it there anytime)."
  fi
  mkdir -p "$REPOS_ROOT"

  discover_engines
  if [ -n "$ENGINES_FOUND" ]; then
    blerg_ok "Engines detected and ready to use: $ENGINES_FOUND"
  else
    blerg_step "No engine detected as ready yet (checked claude/codex/hermes/openclaw)."
  fi
  if command -v openclaw >/dev/null 2>&1 && ! openclaw_already_configured; then
    # openclaw is installed but has no working provider yet — most likely
    # someone who wants a self-hosted endpoint (on-prem GPU box) and hasn't
    # registered one, since that's the one setup step no auto-detection can
    # do for them (see configure-openclaw-endpoint.sh's own doc comment).
    blerg_step "openclaw is installed but has no provider configured yet."
    blerg_step "Got a self-hosted inference box (vLLM, an on-prem GPU)? Run:"
    blerg_step "  ./configure-openclaw-endpoint.sh"
  fi

  OAUTH_TOKEN="${CLAUDE_CODE_OAUTH_TOKEN:-$(env_val CLAUDE_CODE_OAUTH_TOKEN)}"
  if [ -n "${CLAUDE_CODE_OAUTH_TOKEN:-}" ] && [ -z "$(env_val CLAUDE_CODE_OAUTH_TOKEN)" ]; then
    echo "CLAUDE_CODE_OAUTH_TOKEN=$CLAUDE_CODE_OAUTH_TOKEN" >> "$ENV_FILE"
  fi

  CONFIRMED_LOGGED_IN=0
  if [ -z "$OAUTH_TOKEN" ] && claude_already_logged_in; then
    blerg_ok "Detected an existing 'claude' login at \$HOME/.claude — no token needed."
    CONFIRMED_LOGGED_IN=1
  elif [ -z "$OAUTH_TOKEN" ] && has_non_claude_engine; then
    # Claude isn't the only option anymore — don't nag about it specifically
    # when something else (Codex/Hermes/OpenClaw) is already usable. Pick it
    # in the launch sheet's Engine picker; Claude auth can be added later.
    blerg_ok "Claude auth not detected, but this engine is already usable: $ENGINES_FOUND — skipping Claude setup."
    blerg_ok "(To also enable Claude: run 'claude setup-token', then re-run this install.)"
  elif [ -z "$OAUTH_TOKEN" ] && [ "$(env_val BLERG_SKIP_CLAUDE_TOKEN_PROMPT)" = "1" ]; then
    # An earlier run got an explicit "no" — don't ask again on every re-run.
    # Delete the line from .env (or export CLAUDE_CODE_OAUTH_TOKEN) to change it.
    blerg_step "Not asking about a Claude token (BLERG_SKIP_CLAUDE_TOKEN_PROMPT=1 in .env)."
  elif [ -z "$OAUTH_TOKEN" ] && [ -t 0 ]; then
    blerg_box "no engine auth detected" <<EOF
Checked \$CLAUDE_CODE_OAUTH_TOKEN, $ENV_FILE, \$HOME/.claude, \$HOME/.codex,
\$HOME/.hermes, and \$HOME/.openclaw and found no ready engine. Claude needs
one of:
  (a) 'claude' already logged in as you on this machine, or
  (b) a token from 'claude setup-token'
(Codex/Hermes/OpenClaw are alternatives — see DAEMON.md's Engines section
for their own setup; this prompt only covers Claude.)
EOF
    read -r -p "  Already logged in and want to skip this? [y/N] " already_logged_in
    if [ "$already_logged_in" = "y" ] || [ "$already_logged_in" = "Y" ]; then
      CONFIRMED_LOGGED_IN=1
      remember_skip_claude_token_prompt
    else
      echo
      echo "  Run 'claude setup-token' now (in another terminal — it needs its"
      echo "  own browser/prompt flow), then paste the token it prints here:"
      read -r -s -p "  CLAUDE_CODE_OAUTH_TOKEN (blank to skip): " pasted_token
      echo
      if [ -n "$pasted_token" ]; then
        OAUTH_TOKEN="$pasted_token"
        echo "CLAUDE_CODE_OAUTH_TOKEN=$OAUTH_TOKEN" >> "$ENV_FILE"
      else
        remember_skip_claude_token_prompt
      fi
    fi
  fi

  if [ -z "$OAUTH_TOKEN" ] && [ "$CONFIRMED_LOGGED_IN" -ne 1 ] && [ -z "$ENGINES_FOUND" ] \
     && [ -z "${BLERG_ENGINE_PREFLIGHT_DONE:-}" ]; then
    blerg_fail "No engine auth found at all — installing anyway. The service will only"
    blerg_fail "work once at least one engine is set up (see DAEMON.md's Engines"
    blerg_fail "section). For Claude specifically: run 'claude setup-token', then:"
    blerg_fail "  CLAUDE_CODE_OAUTH_TOKEN=<token> $0 install"
  fi
}

# Windows sign-in and distro boot are separate startup layers. Lingering starts
# the user manager at distro boot; the Windows task boots and keeps WSL alive.
wsl_startup() {
  local action="$1" linux_user ps_path encoded
  if [ "$OS" != Linux ] || ! is_wsl || [ -z "${WSL_DISTRO_NAME:-}" ]; then
    blerg_fail "Windows sign-in startup requires WSL2. Run this inside the registered distro as its Linux account (WSL_DISTRO_NAME must be set)."
    return 1
  fi
  linux_user="$(id -un)"
  # These values are later passed through a Windows task command line. Reject
  # shell/PowerShell metacharacters rather than trusting cross-shell quoting.
  if [[ ! "$WSL_DISTRO_NAME" =~ ^[a-zA-Z0-9][a-zA-Z0-9._\ -]*$ ]] ||
     [[ ! "$linux_user" =~ ^[a-zA-Z_][a-zA-Z0-9_.-]*\$?$ ]]; then
    blerg_fail "Unsupported distro or Linux account name for Windows startup; use letters, numbers, spaces (distro only), dots, underscores, or hyphens. See DAEMON.md."
    return 1
  fi
  if [ "$action" = enable ]; then
    if wsl_without_systemd || ! systemctl --user is-enabled --quiet "$SERVICE_NAME.service"; then
      blerg_fail "Install the enabled systemd daemon first: ./daemon/install.sh install (see DAEMON.md for WSL2 systemd prerequisites)."
      return 1
    fi
    if [ "$(loginctl show-user "$(id -u)" -p Linger --value 2>/dev/null)" != yes ]; then
      blerg_fail "Distro boot requires lingering: run sudo loginctl enable-linger $linux_user, then retry."
      return 1
    fi
    blerg_step "Opting in: a Windows Task Scheduler logon task will start this distro and keep it running while you are signed in, including on battery. No elevation or Windows password is used."
  fi
  if ! command -v powershell.exe >/dev/null 2>&1 || ! command -v wslpath >/dev/null 2>&1; then
    blerg_fail "Windows interop (powershell.exe and wslpath) is required. Enable WSL interop and Windows PATH, or see DAEMON.md for manual Windows setup."
    return 1
  fi
  ps_path="$(wslpath -w "$DESKTOP_DIR/daemon/wsl-startup.ps1")" || return 1
  # Transport the path as data: PowerShell recognizes Unicode quote delimiters
  # too. Encoding an interpolated expression alone would preserve an injection.
  # The other arguments have already passed the action/name allowlists.
  ps_path="$(printf '%s' "$ps_path" | base64 -w0)" || return 1
  encoded="$(printf "& ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s'))) -Action '%s' -Distro '%s' -LinuxUser '%s'" \
    "$ps_path" "$action" "$WSL_DISTRO_NAME" "$linux_user" | iconv -f UTF-8 -t UTF-16LE | base64 -w0)" || return 1
  if ! powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand "$encoded"; then
    blerg_fail "Windows Task Scheduler startup $action failed. Check Task Scheduler permissions and Windows PowerShell policy; retry ./daemon/install.sh wsl-startup $action. See DAEMON.md."
    return 1
  fi
}

offer_wsl_startup() {
  is_wsl || return 0
  local answer=""
  if [ "$WSL_STARTUP" = 1 ]; then
    wsl_startup enable
    return
  fi
  # Ask once: a reinstall keeps the task (only uninstall removes it), so skip the
  # question when it is already registered. Checked only where we would ask (a
  # terminal); a failed check falls back to asking.
  if [ -t 0 ] && [[ "$(wsl_startup status 2>/dev/null)" == *"Task Scheduler: "*"; state: "* ]]; then
    blerg_step "Windows sign-in startup: already enabled (./daemon/install.sh wsl-startup status|disable)."
    return 0
  fi
  blerg_step "WSL does not start this distro after Windows sign-in by itself."
  blerg_step "Optional: ./daemon/install.sh wsl-startup enable creates a Windows logon task that starts and keeps this distro running while signed in, including on battery."
  if [ -t 0 ]; then
    read -r -p "  Enable that Windows sign-in task? [y/N] " answer
    case "$answer" in y|Y) wsl_startup enable ;; esac
  fi
  return 0
}

install_systemd() {
  resolve_config
  if ! personal_desktop_install; then check_daemon_token; fi
  build_binary
  build_sandbox_image_if_missing
  UNIT_DIR="$HOME/.config/systemd/user"
  UNIT_PATH="$UNIT_DIR/$SERVICE_NAME.service"
  mkdir -p "$UNIT_DIR"

  local extra_lines="" kv
  while IFS= read -r kv; do
    [ -n "$kv" ] || continue
    extra_lines="${extra_lines:+$extra_lines
}Environment=$kv"
  done <<EOF
$(daemon_extra_env)
EOF
  local svc_path
  compute_service_path; svc_path="$SERVICE_PATH"
  extra_lines="${extra_lines:+$extra_lines
}Environment=PATH=$svc_path"
  blerg_step "Service PATH from $SERVICE_PATH_SOURCE (refresh it later with ./daemon/install.sh refresh-path)."
  LOG_DIR=""  # unused by the systemd template; journald captures stdout/stderr

  local running=0
  systemctl --user is-active --quiet "$SERVICE_NAME.service" 2>/dev/null && running=1
  put_binary_in_place "$running"

  render_placeholders < "$SERVICE_NAME.service.tmpl" | replace_marker_line __EXTRA_ENV__ "$extra_lines" > "$UNIT_PATH"
  chmod 600 "$UNIT_PATH"

  # The keeper is a mode of the same atomic-installed binary. Init preserves
  # existing identities and refuses partial/corrupt state instead of rotating.
  if ! BLERG_RUNNER_DAEMON_STATE_DIR="$(daemon_state_dir)" "$BIN_PATH" shell-keeper init; then
    blerg_step "Warning: host shells are unavailable because keeper initialization failed. The daemon and agents will still start. Preserve keeper keys and live custody; follow the repair instructions above, then retry keeper setup."
  fi
  render_placeholders < blerg-shell-keeper.service.tmpl > "$UNIT_DIR/blerg-shell-keeper.service"
  chmod 600 "$UNIT_DIR/blerg-shell-keeper.service"

  systemctl --user daemon-reload
  # Queue keeper startup independently; daemon restart never waits for readiness.
  if ! systemctl --user enable --now --no-block blerg-shell-keeper.service; then
    blerg_step "Warning: host shells are unavailable because the keeper could not start. The daemon and agents will still start. Preserve keeper keys and live custody; repair the keeper service and retry."
  fi
  systemctl --user enable "$SERVICE_NAME.service"
  note_planned_restart
  mark_restart
  local restart_rc=0
  systemctl --user restart "$SERVICE_NAME.service" || restart_rc=$?
  if [ "$restart_rc" -ne 0 ]; then
    BLERG_RUNNER_DAEMON_STATE_DIR="$(daemon_state_dir)" "$BIN_PATH" cancel-update || true
    exit "$restart_rc"
  fi
  if ! loginctl enable-linger "$(id -un)" 2>/dev/null; then
    # Usually harmless and only a warning: the daemon is running now, it just
    # isn't allowed to outlive your last login session.
    blerg_step "Warning: couldn't enable 'lingering' for $(id -un) (it needs polkit or root)."
    blerg_step "  The daemon is running now, but it will stop when you log out of this machine."
    blerg_step "  To start at distro boot and keep it running after logout: sudo loginctl enable-linger $(id -un)"
  fi

  offer_wsl_startup

  blerg_ok "Installed and started. Logs: journalctl --user -u $SERVICE_NAME -f"
  wait_for_connection systemd_daemon_pid "journalctl --user -u $SERVICE_NAME -f" || exit "$EXIT_TOKEN_REFUSED"
}

systemd_daemon_pid() { with_timeout 3 systemctl --user show -p MainPID --value "$SERVICE_NAME.service"; }

# The daemon links these two into your home on every start
# (runner/internal/daemon/provision.go). Uninstall removes each one only while
# it is still a symlink into this checkout — never a real file, never a link
# someone pointed somewhere else — then drops ~/.claude/skills if that left it
# empty. ~/.claude itself is left alone: it is also where Claude Code keeps
# your login and settings.
remove_provisioned_links() {
  # The daemon derives the checkout from its own executable path, which Linux
  # reports with symlinks resolved, so accept this checkout's physical path too.
  local pair link rel got dir
  for pair in \
    "$HOME/.local/bin/blerg-runner|.claude/skills/session-messaging/blerg-runner" \
    "$HOME/.claude/skills/managing-tickets|skills/managing-tickets" \
    "$HOME/.codex/skills/managing-tickets|skills/managing-tickets" \
    "$HOME/.agents/skills/managing-tickets|skills/managing-tickets" \
    "$HOME/.hermes/skills/managing-tickets|skills/managing-tickets" \
    "$HOME/.claude/skills/coordinating|skills/coordinating" \
    "$HOME/.codex/skills/coordinating|skills/coordinating" \
    "$HOME/.agents/skills/coordinating|skills/coordinating" \
    "$HOME/.hermes/skills/coordinating|skills/coordinating" \
    "$HOME/.claude/skills/test-driven-development|skills/test-driven-development" \
    "$HOME/.codex/skills/test-driven-development|skills/test-driven-development" \
    "$HOME/.agents/skills/test-driven-development|skills/test-driven-development" \
    "$HOME/.hermes/skills/test-driven-development|skills/test-driven-development" \
    "$HOME/.claude/skills/ux-design|skills/ux-design" \
    "$HOME/.claude/skills/planning|skills/planning" \
    "$HOME/.codex/skills/ux-design|skills/ux-design" \
    "$HOME/.codex/skills/planning|skills/planning" \
    "$HOME/.agents/skills/ux-design|skills/ux-design" \
    "$HOME/.agents/skills/planning|skills/planning" \
    "$HOME/.hermes/skills/ux-design|skills/ux-design" \
    "$HOME/.hermes/skills/planning|skills/planning" \
    "$HOME/.claude/skills/test-timing|skills/test-timing" \
    "$HOME/.codex/skills/test-timing|skills/test-timing" \
    "$HOME/.agents/skills/test-timing|skills/test-timing" \
    "$HOME/.hermes/skills/test-timing|skills/test-timing" \
    "$HOME/.claude/skills/product-phase|skills/product-phase" \
    "$HOME/.codex/skills/product-phase|skills/product-phase" \
    "$HOME/.agents/skills/product-phase|skills/product-phase" \
    "$HOME/.hermes/skills/product-phase|skills/product-phase"; do
    link="${pair%%|*}"; rel="${pair#*|}"
    [ -L "$link" ] || continue
    got="$(readlink "$link")"
    for dir in "$RUNNER_DIR" "$(cd "$RUNNER_DIR" && pwd -P)"; do
      if [ "$got" = "$dir/$rel" ]; then
        rm -f "$link" && blerg_ok "Removed the $link link."
        break
      fi
    done
  done
  rmdir "$HOME/.claude/skills" 2>/dev/null || true
}

uninstall_systemd() {
  # Remove only this distro/account's opt-in task, before removing its service.
  # If Windows is inaccessible, leave the service installed and explain repair.
  if is_wsl; then wsl_startup disable || return 1; fi
  systemctl --user disable --now "$SERVICE_NAME.service" 2>/dev/null || true
  systemctl --user disable --now blerg-shell-keeper.service 2>/dev/null || true
  rm -f "$HOME/.config/systemd/user/$SERVICE_NAME.service"
  rm -f "$HOME/.config/systemd/user/blerg-shell-keeper.service"
  systemctl --user daemon-reload
  remove_provisioned_links
  blerg_ok "Removed."
}

# redact_secrets reads status/print output on stdin and blots out secret
# values before they reach the terminal or a log. Two passes, deliberately
# in this order:
#   (a) cosmetic — a key=value/key => value/key: value rewrite that covers
#       the renderings we know about (systemd's `Environment=K=V` inside
#       `status -l`, launchd's `K => V`), so a human skimming the output
#       still sees the key name.
#   (b) the actual guarantee — whatever the real token values are (read
#       fresh from $ENV_FILE / the resolved OAuth token, when available),
#       replace every literal occurrence of them, regardless of what
#       surrounds them. This is what makes redaction format-agnostic: even
#       a renderer we didn't anticipate (e.g. the plist's `<key>...</key>`
#       + `<string>...</string>` pair, which has no `=` at all) can't leak
#       the value through, because the value itself is gone.
redact_secrets() {
  local out
  out="$(sed -E 's/(DAEMON_TOKEN|OAUTH_TOKEN|API_KEY)[[:space:]]*(=>|=|:)[[:space:]]*[^[:space:]]+/\1\2 <redacted>/g')"

  local daemon_token oauth_token
  daemon_token="$(env_val BLERG_RUNNER_DAEMON_TOKEN)"
  oauth_token="${OAUTH_TOKEN:-$(env_val CLAUDE_CODE_OAUTH_TOKEN)}"

  # sed-escape a literal value for use as a BRE pattern (., *, [, ], ^, $)
  # plus the | delimiter used below — tokens are hex/base64/opaque strings
  # and essentially never contain a literal '|'.
  local esc
  esc() { printf '%s' "$1" | sed -e 's/[][\.*^$|]/\\&/g'; }

  if [ -n "$daemon_token" ]; then
    out="$(printf '%s' "$out" | sed -e "s|$(esc "$daemon_token")|<redacted>|g")"
  fi
  if [ -n "$oauth_token" ]; then
    out="$(printf '%s' "$out" | sed -e "s|$(esc "$oauth_token")|<redacted>|g")"
  fi
  printf '%s\n' "$out"
}

status_systemd() {
  systemctl --user status "$SERVICE_NAME.service" --no-pager -l 2>&1 | redact_secrets || true
  print_connection_state
}

install_launchd() {
  resolve_config
  if ! personal_desktop_install; then check_daemon_token; fi
  build_binary
  build_sandbox_image_if_missing
  LABEL="dev.blerg.runner-daemon"
  PLIST_DIR="$HOME/Library/LaunchAgents"
  PLIST_PATH="$PLIST_DIR/$LABEL.plist"
  LOG_DIR="$HOME/Library/Logs/blerg"
  mkdir -p "$PLIST_DIR" "$LOG_DIR"

  local extra_entries="" kv
  while IFS= read -r kv; do
    [ -n "$kv" ] || continue
    extra_entries="${extra_entries:+$extra_entries
}    <key>$(xml_escape "${kv%%=*}")</key>
    <string>$(xml_escape "${kv#*=}")</string>"
  done <<EOF
$(daemon_extra_env)
EOF
  local svc_path
  compute_service_path; svc_path="$SERVICE_PATH"
  extra_entries="${extra_entries:+$extra_entries
}$(plist_path_entry "$svc_path")"
  blerg_step "Service PATH from $SERVICE_PATH_SOURCE (refresh it later with ./daemon/install.sh refresh-path)."

  local running=0
  launchctl print "gui/$(id -u)/$LABEL" >/dev/null 2>&1 && running=1
  put_binary_in_place "$running"

  render_placeholders < dev.blerg.runner-daemon.plist.tmpl | replace_marker_line __EXTRA_ENV__ "$extra_entries" > "$PLIST_PATH"
  chmod 600 "$PLIST_PATH"

  note_planned_restart
  mark_restart
  launchctl bootout "gui/$(id -u)" "$PLIST_PATH" 2>/dev/null || true
  local restart_rc=0
  launchctl bootstrap "gui/$(id -u)" "$PLIST_PATH" || restart_rc=$?
  if [ "$restart_rc" -ne 0 ]; then
    BLERG_RUNNER_DAEMON_STATE_DIR="$(daemon_state_dir)" "$BIN_PATH" cancel-update || true
    exit "$restart_rc"
  fi
  launchctl enable "gui/$(id -u)/$LABEL"

  blerg_ok "Installed and started. Logs: $LOG_DIR/blerg-runner-daemon.log"
  wait_for_connection launchd_daemon_pid "$LOG_DIR/blerg-runner-daemon.log" || exit "$EXIT_TOKEN_REFUSED"
}

plist_path_entry() { printf '    <key>PATH</key>\n    <string>%s</string>' "$(xml_escape "$1")"; }

# --- refresh-path ---------------------------------------------------------------
# Rewrite only the PATH of the installed unit/plist and restart it the same
# planned way install does (the sessions it interrupts are continued after it).
# refresh_handoff STEP: the #235 planned-update handoff for refresh-path, the
# same steps install takes: begin-update binds the agent tool call that runs
# this command before anything changes, prepare-update right before the
# restart, cancel-update when the restart fails. The running daemon's binary
# is the one that answers (refresh-path builds nothing). A daemon older than
# the handoff refuses the unknown step; that never stops the refresh.
refresh_handoff() {
  [ -x "$BIN_PATH" ] || return 0
  BLERG_RUNNER_DAEMON_STATE_DIR="$(daemon_state_dir)" "$BIN_PATH" "$1" >/dev/null 2>&1 || true
}

confirm_refresh_restart() {
  RESTART_REASON=reinstall
  local rc=0
  confirm_reinstall_over_work "$BIN_PATH" "$ASSUME_YES" || rc=$?
  if [ "$rc" -eq 1 ]; then blerg_ok "Not refreshed: the daemon was left running as it was."; exit 0; fi
  [ "$rc" -eq 0 ] || exit "$EXIT_WORK_RUNNING"
}

refresh_path_systemd() {
  local unit="$HOME/.config/systemd/user/$SERVICE_NAME.service" svc_path tmp
  [ -f "$unit" ] || { blerg_fail "The daemon service is not installed: run ./daemon/install.sh install."; exit 1; }
  refresh_handoff begin-update
  confirm_refresh_restart
  compute_service_path; svc_path="$SERVICE_PATH"
  tmp="$unit.tmp"
  awk -v line="Environment=PATH=$svc_path" '
    /^Environment=PATH=/ { next }
    { print }
    /^ExecStart=/ && !done { print line; done = 1 }' "$unit" > "$tmp" && chmod 600 "$tmp" && mv -f "$tmp" "$unit"
  blerg_step "Service PATH from $SERVICE_PATH_SOURCE."
  systemctl --user daemon-reload
  note_planned_restart
  mark_restart
  refresh_handoff prepare-update
  local restart_rc=0
  systemctl --user restart "$SERVICE_NAME.service" || restart_rc=$?
  if [ "$restart_rc" -ne 0 ]; then refresh_handoff cancel-update; exit "$restart_rc"; fi
  blerg_ok "PATH refreshed and the daemon restarted."
  wait_for_connection systemd_daemon_pid "journalctl --user -u $SERVICE_NAME -f" || exit "$EXIT_TOKEN_REFUSED"
}

refresh_path_launchd() {
  local label="dev.blerg.runner-daemon" plist svc_path tmp
  plist="$HOME/Library/LaunchAgents/$label.plist"
  [ -f "$plist" ] || { blerg_fail "The daemon service is not installed: run ./daemon/install.sh install."; exit 1; }
  refresh_handoff begin-update
  confirm_refresh_restart
  compute_service_path; svc_path="$SERVICE_PATH"
  tmp="$plist.tmp"
  BLERG_PATH_ENTRY="$(plist_path_entry "$svc_path")" awk '
    skip { skip = 0; next }
    env && $0 ~ /^[[:space:]]*<key>PATH<\/key>[[:space:]]*$/ { skip = 1; next }
    { print }
    /<key>EnvironmentVariables<\/key>/ { env = 1; next }
    env && !done && /^[[:space:]]*<dict>[[:space:]]*$/ { print ENVIRON["BLERG_PATH_ENTRY"]; done = 1; next }
    env && /<\/dict>/ { env = 0 }' "$plist" > "$tmp" && chmod 600 "$tmp" && mv -f "$tmp" "$plist"
  blerg_step "Service PATH from $SERVICE_PATH_SOURCE."
  LOG_DIR="$HOME/Library/Logs/blerg"
  note_planned_restart
  mark_restart
  refresh_handoff prepare-update
  launchctl bootout "gui/$(id -u)" "$plist" 2>/dev/null || true
  local restart_rc=0
  launchctl bootstrap "gui/$(id -u)" "$plist" || restart_rc=$?
  if [ "$restart_rc" -ne 0 ]; then refresh_handoff cancel-update; exit "$restart_rc"; fi
  launchctl enable "gui/$(id -u)/$label"
  blerg_ok "PATH refreshed and the daemon restarted."
  wait_for_connection launchd_daemon_pid "$LOG_DIR/blerg-runner-daemon.log" || exit "$EXIT_TOKEN_REFUSED"
}

launchd_daemon_pid() { with_timeout 3 launchctl print "gui/$(id -u)/dev.blerg.runner-daemon" | awk '$1 == "pid" && $2 == "=" { print $3; exit }'; }

uninstall_launchd() {
  LABEL="dev.blerg.runner-daemon"
  local uid domain proof_state proof_plan proof_missing proof_override
  uid="$(id -u)"
  domain="gui/$uid"
  proof_plan="$(python3 "$DESKTOP_DIR/state_symlink.py" --purge-plan "$HOME" "${BLERG_RUNNER_DAEMON_STATE_DIR:-}" "$ENV_FILE")" || return 1
  proof_state="$(python3 -c 'import json,os,sys; p=json.loads(sys.argv[1]); path=p.get("target",p["alias"]); print(os.path.abspath(path) if p["kind"] == "override" and p.get("target_missing") else os.path.realpath(path))' "$proof_plan")" || return 1
  proof_missing="$(python3 -c 'import json,sys; p=json.loads(sys.argv[1]); print(int(p["kind"] == "missing" or bool(p.get("target_missing"))))' "$proof_plan")" || return 1
  proof_override="$(python3 -c 'import json,sys; print(int(json.loads(sys.argv[1])["kind"] == "override"))' "$proof_plan")" || return 1
  if ! with_timeout 3 launchctl print "$domain" >/dev/null 2>&1; then
    blerg_fail "Cannot confirm the daemon stopped: launchd domain $domain is unavailable. Close the daemon, check 'launchctl print $domain', then rerun ./uninstall.sh --purge."
    return 1
  fi
  with_timeout 3 launchctl bootout "$domain" "$HOME/Library/LaunchAgents/$LABEL.plist" >/dev/null 2>&1 || true
  python3 "$DESKTOP_DIR/state_symlink.py" --wait-launchd "$uid" "$HOME/Library/LaunchAgents/$LABEL.plist" || return 1
  python3 "$DESKTOP_DIR/state_symlink.py" --prove-stopped "$proof_state" "$uid" "$proof_missing" "$proof_override" || return 1
  rm -f "$HOME/Library/LaunchAgents/$LABEL.plist"
  remove_provisioned_links
  blerg_ok "Removed."
}

status_launchd() {
  launchctl print "gui/$(id -u)/dev.blerg.runner-daemon" 2>&1 | redact_secrets | head -20
  print_connection_state
}

ensure_systemd_user_session() {
  # "Failed to connect to bus" has two very different causes, and only one is
  # safe to fix automatically:
  #  - the per-user systemd instance was never started (XDG_RUNTIME_DIR unset,
  #    or user@<uid>.service genuinely inactive) — 'systemctl start' fixes
  #    this for free, nothing else is running under it yet, so it's safe.
  #  - user@<uid>.service is ALREADY active but its D-Bus session socket never
  #    came up (a known WSL2 quirk even with dbus-user-session installed) —
  #    the only fix is 'systemctl restart', which tears down and respawns the
  #    whole user manager, killing every OTHER process it's supervising (other
  #    tmux sessions, background daemons, an in-progress Claude Code session).
  #    Never do that without the human explicitly asking for it.
  # Returns: 0 fixed/fine, 1 tried the safe fix and it didn't help, 2 the
  # session is active-but-broken and needs a human-approved restart.
  export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
  systemctl --user show-environment >/dev/null 2>&1 && return 0

  # WSL with systemd switched off can never have a user session; sudo won't
  # help, so don't prompt for a password just to fail.
  wsl_without_systemd && return 1

  if systemctl is-active --quiet "user@$(id -u).service" 2>/dev/null; then
    return 2
  fi

  if command -v sudo >/dev/null 2>&1; then
    blerg_step "No systemd --user session for this account — starting one (needs sudo)..."
    sudo systemctl start "user@$(id -u).service" >/dev/null 2>&1 || true
    sudo loginctl enable-linger "$(id -un)" >/dev/null 2>&1 || true
  fi

  systemctl --user show-environment >/dev/null 2>&1 && return 0
  # It's possible 'start' above raced with the unit becoming active without
  # fixing the bus — re-check which failure mode we're actually in now.
  systemctl is-active --quiet "user@$(id -u).service" 2>/dev/null && return 2
  return 1
}

# Startup management never starts/restarts a user manager or the daemon.
if [ "$CMD" = wsl-startup ]; then
  wsl_startup "$STARTUP_ACTION"
  exit $?
fi
if [ "$WSL_STARTUP" = 1 ] && { [ "$OS" != Linux ] || ! is_wsl; }; then
  blerg_fail "--wsl-startup is only supported inside WSL2."
  exit 1
fi

case "$OS" in
  Linux)
    if wsl_without_systemd; then
      [ "$CMD" = "preflight" ] && exit 3
      wsl_systemd_box
      exit 1
    fi
    if ! command -v systemctl >/dev/null 2>&1; then
      [ "$CMD" = "preflight" ] && exit 0
      blerg_fail "systemd not available — see ../DAEMON.md for the manual path."
      exit 1
    fi
    SESSION_RC=0
    ensure_systemd_user_session || SESSION_RC=$?
    if [ "$SESSION_RC" -ne 0 ]; then
      if [ "$CMD" = "preflight" ]; then
        [ "$SESSION_RC" -eq 2 ] && exit 4 || exit 3
      fi
      if [ "$SESSION_RC" -eq 2 ]; then
        blerg_box "can't reach your systemd session" <<'EOF'
It's active but its D-Bus socket never came up (a known WSL2 quirk) -
see install/desktop/DAEMON.md#failed-to-connect-to-bus for the fix. It
requires restarting your session, which kills everything else running
under it, so it's not done automatically.
EOF
      else
        blerg_box "can't reach your systemd session" <<'EOF'
No reachable systemd --user session, even after trying to start one
with sudo - see install/desktop/DAEMON.md#failed-to-connect-to-bus
EOF
      fi
      exit 1
    fi
    [ "$CMD" = "preflight" ] && exit 0
    case "$CMD" in
      install) install_systemd ;;
      uninstall) uninstall_systemd ;;
      refresh-path) refresh_path_systemd ;;
      status) status_systemd ;;
    esac
    ;;
  Darwin)
    [ "$CMD" = "preflight" ] && exit 0
    case "$CMD" in
      install) install_launchd ;;
      refresh-path) refresh_path_launchd ;;
      uninstall) uninstall_launchd ;;
      status) status_launchd ;;
    esac
    ;;
  *)
    [ "$CMD" = "preflight" ] && exit 0
    blerg_fail "$OS: no automated service install — see ../DAEMON.md for the manual path."
    exit 1
    ;;
esac
INSTALL_FINISHED=1
