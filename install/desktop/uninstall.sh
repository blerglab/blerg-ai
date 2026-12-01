#!/usr/bin/env bash
# Remove the desktop stack this folder's blerg-up.sh installed, so a fresh
# ./blerg-up.sh starts from nothing.
#
# Usage: ./uninstall.sh [--purge] [--yes] [--keep-images]
#
#   default   stop and remove the containers, the database and runner-data
#             volumes and the images this stack built; remove the daemon's
#             service and the links it made; remove the built daemon binary.
#             Accounts, sessions and settings in the database are gone.
#   --purge   also remove the daemon's own state folder (its token and saved
#             repos-folder setting), this stack's .env (the only copy of
#             BLERG_CORE_LOCAL_KEY and the stack's secrets) and the sandbox
#             image. State can contain engine sign-ins and worktrees with
#             unsaved work. Your repositories and host engine logins stay.
#   --yes     do not ask before removing.
#   --keep-images  leave all Docker images in place.
#
# Left for you on purpose (see README.md, "Uninstall"): the base images the
# builds pulled, Docker's build cache, and the repositories you cloned.
set -euo pipefail

cd "$(dirname "$0")"
PURGE=0
YES=0
KEEP_IMAGES=0
for arg in "$@"; do
  case "$arg" in
    --purge) PURGE=1 ;;
    --keep-images) KEEP_IMAGES=1 ;;
    --yes|-y) YES=1 ;;
    -h|--help)
      sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'
      exit 0 ;;
    *) echo "unknown option: $arg (try --help)" >&2; exit 2 ;;
  esac
done

OS="$(uname -s)"
# Preserve the original non-macOS uninstall behavior.
if [ "$OS" != Darwin ]; then
echo "This removes the Blerg desktop stack in $(pwd):"
if [ "$KEEP_IMAGES" = 1 ]; then
  echo "  - containers, the database and runner-data volumes (images stay)"
else
  echo "  - containers, the database and runner-data volumes, the images it built"
fi
echo "  - the runner daemon service and the links it made"
echo "  - the built daemon binary (../../bin)"
if [ "$PURGE" = 1 ]; then
  if [ "$KEEP_IMAGES" = 1 ]; then
    echo "  - the daemon's state folder (~/.blerg-runner-daemon) and this stack's .env (images stay)"
  else
    echo "  - the daemon's state folder (~/.blerg-runner-daemon), this stack's .env, the sandbox image"
  fi
fi
echo "Your repos folder and your engine logins are not touched."
if [ "$YES" != 1 ]; then
  printf 'Continue? [y/N] '
  read -r answer
  case "$answer" in y|Y|yes|YES) ;; *) echo "nothing removed"; exit 1 ;; esac
fi

if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
  if [ "$KEEP_IMAGES" = 1 ]; then
    echo "==> Stopping the stack and removing its volumes (images stay)"
    docker compose down -v --remove-orphans || true
  else
    echo "==> Stopping the stack and removing its volumes and images"
    docker compose down -v --rmi local --remove-orphans || true
  fi
else
  echo "==> docker compose not available; skipping the stack (remove its containers and volumes by hand)"
fi

if [ -x ./daemon/install.sh ]; then
  echo "==> Removing the runner daemon service"
  ./daemon/install.sh uninstall || true
fi

echo "==> Removing the built daemon binary"
rm -rf ../../bin

if [ "$PURGE" = 1 ]; then
  if [ "$KEEP_IMAGES" = 1 ]; then
    echo "==> Removing the daemon's state folder and this stack's .env (images stay)"
  else
    echo "==> Removing the daemon's state folder, this stack's .env and the sandbox image"
  fi
  rm -rf "$HOME/.blerg-runner-daemon"
  rm -f .env
  if command -v docker >/dev/null 2>&1; then
    docker volume rm desktop_blerg-desktop-runner-data >/dev/null 2>&1 || true
  fi
  if [ "$KEEP_IMAGES" != 1 ] && command -v docker >/dev/null 2>&1; then
    docker rmi blerg-runner-sandbox:latest >/dev/null 2>&1 || true
    docker rmi blerg-workspace-worker:latest >/dev/null 2>&1 || true
  fi
fi

echo "==> Done. ./blerg-up.sh installs again from nothing."
  exit 0
fi
if [ "$OS" = Darwin ]; then
  STATE_LOCK_HELPER="$PWD/state_symlink.py"
  python3 "$STATE_LOCK_HELPER" --lock-acquire "$HOME" "$$" uninstall || exit 1
  trap 'python3 "$STATE_LOCK_HELPER" --lock-release "$HOME" "$$" || true' EXIT
  trap 'exit 1' HUP INT TERM
  BLERG_STATE_UNINSTALL_OWNER=$$
  export BLERG_STATE_UNINSTALL_OWNER
fi
PURGE_PLAN=""
if [ "$OS" = Darwin ]; then
  PURGE_PLAN="$(python3 ./state_symlink.py --purge-plan "$HOME" "${BLERG_RUNNER_DAEMON_STATE_DIR:-}" .env)" || exit 1
  PROOF_STATE="$(python3 -c 'import json,os,sys; p=json.loads(sys.argv[1]); path=p.get("target",p["alias"]); print(os.path.abspath(path) if p["kind"] == "override" and p.get("target_missing") else os.path.realpath(path))' "$PURGE_PLAN")" || exit 1
  PROOF_MISSING="$(python3 -c 'import json,sys; p=json.loads(sys.argv[1]); print(int(p["kind"] == "missing" or bool(p.get("target_missing"))))' "$PURGE_PLAN")" || exit 1
  PROOF_OVERRIDE="$(python3 -c 'import json,sys; print(int(json.loads(sys.argv[1])["kind"] == "override"))' "$PURGE_PLAN")" || exit 1
fi

echo "This removes the Blerg desktop stack in $(pwd):"
if [ "$KEEP_IMAGES" = 1 ]; then
  echo "  - containers, the database and runner-data volumes (images stay)"
else
  echo "  - containers, the database and runner-data volumes, the images it built"
fi
echo "  - the runner daemon service and the links it made"
echo "  - the built daemon binary (../../bin)"
if [ "$PURGE" = 1 ]; then
  if [ "$OS" = Darwin ]; then
    python3 ./state_symlink.py --describe "$PURGE_PLAN"
    echo "  - this stack's .env (including its local key)"
    [ "$KEEP_IMAGES" = 1 ] || echo "  - the sandbox image"
    if python3 -c 'import json,sys; sys.exit(0 if json.loads(sys.argv[1])["kind"] in ("directory", "link") else 1)' "$PURGE_PLAN"; then
      echo "  - engine sign-ins and worktrees in removed state; worktrees may hold unsaved work"
    fi
  elif [ "$KEEP_IMAGES" = 1 ]; then
    echo "  - the daemon's state folder (~/.blerg-runner-daemon) and this stack's .env (images stay)"
  else
    echo "  - the daemon's state folder (~/.blerg-runner-daemon), this stack's .env, the sandbox image"
  fi
fi
echo "Your repositories and the host's own engine logins stay."
if [ "$YES" != 1 ]; then
  printf 'Continue? [y/N] '
  read -r answer
  case "$answer" in y|Y|yes|YES) ;; *) echo "nothing removed"; exit 1 ;; esac
fi

if [ "$PURGE" = 1 ] && [ "$OS" = Darwin ]; then
  python3 ./state_symlink.py --verify "$PURGE_PLAN" "$HOME" "${BLERG_RUNNER_DAEMON_STATE_DIR:-}" .env || exit 1
fi
if [ "$OS" = Darwin ]; then
  python3 ./state_symlink.py --persist-plist-override "$PURGE_PLAN" "$HOME" .env "${BLERG_RUNNER_DAEMON_STATE_DIR:-}" || exit 1
fi

if [ "$OS" = Darwin ] && [ -x ./daemon/install.sh ]; then
  echo "==> Stopping and removing the runner daemon service"
  if ! ./daemon/install.sh uninstall; then
    echo "Cannot confirm the daemon stopped; nothing else was removed." >&2
    exit 1
  fi
elif [ "$OS" = Darwin ]; then
  echo "Cannot confirm the daemon stopped: ./daemon/install.sh is missing or not executable. Restore it, run chmod +x ./daemon/install.sh, and rerun ./uninstall.sh --purge." >&2
  exit 1
fi

if [ "$PURGE" = 1 ] && [ "$OS" = Darwin ]; then
  if ! python3 ./state_symlink.py --verify "$PURGE_PLAN" "$HOME" "${BLERG_RUNNER_DAEMON_STATE_DIR:-}" .env; then
    echo "The daemon service was removed; state remains. Inspect $HOME/.blerg-runner-daemon and rerun ./uninstall.sh --purge." >&2
    exit 1
  fi
fi

if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
  if [ "$KEEP_IMAGES" = 1 ]; then
    echo "==> Stopping the stack and removing its volumes (images stay)"
    if docker compose down -v --remove-orphans; then :; else
      rc=$?
      if [ "$PURGE" = 1 ]; then echo "Docker Compose teardown failed (exit $rc); state $HOME/.blerg-runner-daemon and $PWD/.env remain. Rerun ./uninstall.sh --purge after fixing Docker." >&2; exit 1; fi
    fi
  else
    echo "==> Stopping the stack and removing its volumes and images"
    if docker compose down -v --rmi local --remove-orphans; then :; else
      rc=$?
      if [ "$PURGE" = 1 ]; then echo "Docker Compose teardown failed (exit $rc); state $HOME/.blerg-runner-daemon and $PWD/.env remain. Rerun ./uninstall.sh --purge after fixing Docker." >&2; exit 1; fi
    fi
  fi
else
  if [ "$PURGE" = 1 ]; then echo "Docker Compose is unavailable; state and .env remain. Start Docker and rerun ./uninstall.sh --purge." >&2; exit 1; fi
  echo "==> docker compose not available; skipping the stack (remove its containers and volumes by hand)"
fi

if [ "$OS" != Darwin ] && [ -x ./daemon/install.sh ]; then
  echo "==> Removing the runner daemon service"
  ./daemon/install.sh uninstall || true
fi

echo "==> Removing the built daemon binary"
rm -rf ../../bin

if [ "$PURGE" = 1 ]; then
  if [ "$KEEP_IMAGES" = 1 ]; then
    echo "==> Removing the daemon's state folder and this stack's .env (images stay)"
  else
    echo "==> Removing the daemon's state folder, this stack's .env and the sandbox image"
  fi
  if [ "$OS" = Darwin ]; then
    if ! python3 ./state_symlink.py --verify "$PURGE_PLAN" "$HOME" "${BLERG_RUNNER_DAEMON_STATE_DIR:-}" .env; then
      echo "Daemon state changed; inspect it and rerun ./uninstall.sh --purge." >&2
      exit 1
    fi
    if ! python3 ./state_symlink.py --prove-stopped "$PROOF_STATE" "$(id -u)" "$PROOF_MISSING" "$PROOF_OVERRIDE"; then
      if [ "$PROOF_OVERRIDE" = 1 ]; then
        echo "The daemon service has already been removed; follow the diagnostic above and rerun ./uninstall.sh --purge." >&2
      else
        echo "The daemon service has already been removed; close any remaining daemon and rerun ./uninstall.sh --purge." >&2
      fi
      exit 1
    fi
    python3 ./state_symlink.py --purge "$PURGE_PLAN" "$(id -u)" || exit 1
    rm -rf "$HOME/Library/Logs/blerg"
  else
    rm -rf "$HOME/.blerg-runner-daemon"
  fi
  rm -f .env
  if command -v docker >/dev/null 2>&1; then
    docker volume rm desktop_blerg-desktop-runner-data >/dev/null 2>&1 || true
  fi
  if [ "$KEEP_IMAGES" != 1 ] && command -v docker >/dev/null 2>&1; then
    docker rmi blerg-runner-sandbox:latest >/dev/null 2>&1 || true
    docker rmi blerg-workspace-worker:latest >/dev/null 2>&1 || true
  fi
fi

echo "==> Done. ./blerg-up.sh installs again from nothing."
