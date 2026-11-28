#!/usr/bin/env bash
set -euo pipefail
if [ "$(uname -s)" != Linux ]; then
  echo 'not run here: desktop deletion tests require Linux namespace isolation'
  exit 0
fi
if ! unshare --user --map-root-user --mount --net --pid --fork true 2>/dev/null; then
  echo 'not run here: desktop deletion tests require available Linux namespace isolation'
  exit 0
fi
bash install/desktop/daemon_install_test.sh
python3 -m unittest discover -s install/desktop -p symlink_uninstall_test.py
