#!/usr/bin/env bash
# Small entry point; release validation, backup, locking and recovery are Go.
set -euo pipefail
umask 077
root=$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --show-toplevel)
build_dir=""
STATE_LOCK_HELPER=""
upgrade_cleanup() {
  if [ -n "$STATE_LOCK_HELPER" ]; then python3 "$STATE_LOCK_HELPER" --lock-release "$HOME" "$$" || true; fi
  if [ -n "$build_dir" ]; then rm -r "$build_dir" || true; fi
}
trap upgrade_cleanup EXIT
trap 'exit 1' HUP INT TERM
if [ "$(uname -s)" = Darwin ]; then
  STATE_LOCK_HELPER="$root/install/desktop/state_symlink.py"
  python3 "$STATE_LOCK_HELPER" --lock-acquire "$HOME" "$$" upgrade || { STATE_LOCK_HELPER=""; exit 1; }
  BLERG_STATE_OPERATION_OWNER=$$
  BLERG_STATE_OPERATION_KIND=upgrade
  export BLERG_STATE_OPERATION_OWNER BLERG_STATE_OPERATION_KIND
fi
build_dir=$(mktemp -d)
if [ -n "$STATE_LOCK_HELPER" ]; then
  cp "$STATE_LOCK_HELPER" "$build_dir/state_symlink.py"
  STATE_LOCK_HELPER="$build_dir/state_symlink.py"
fi
if command -v go >/dev/null 2>&1; then
  (cd "$root/contracts" && GOWORK=off go build -o "$build_dir/upgrade" ./cmd/blerg-upgrade)
elif command -v docker >/dev/null 2>&1; then
  case "$(uname -s)" in Linux) host_os=linux ;; Darwin) host_os=darwin ;; *) echo 'Upgrade supports Linux and macOS.' >&2; exit 1 ;; esac
  case "$(uname -m)" in x86_64) host_arch=amd64 ;; arm64|aarch64) host_arch=arm64 ;; *) echo 'Unsupported host architecture.' >&2; exit 1 ;; esac
  docker run --rm --user "$(id -u):$(id -g)" \
    -e HOME=/tmp -e GOCACHE=/tmp/go-cache -e GOWORK=off -e GOFLAGS=-buildvcs=false \
    -e GOOS="$host_os" -e GOARCH="$host_arch" \
    -v "$root":/src:ro -v "$build_dir":/out -w /src/contracts \
    golang:1.26.9@sha256:37cfcca63222ec499bec5e8ad7aad52dbf7529db36d5812b8eae2f0621aa92d6 \
    go build -o /out/upgrade ./cmd/blerg-upgrade
else
  echo 'Upgrade needs Go 1.26 or newer or Docker on PATH. Install one, then retry.' >&2
  exit 1
fi
cd "$root"
"$build_dir/upgrade" "$@"
