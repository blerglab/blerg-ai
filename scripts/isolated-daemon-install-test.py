#!/usr/bin/env python3
"""Run the fake desktop daemon installer tests in a disposable namespace."""
import os
import pathlib
import re
import shutil
import subprocess
import tempfile
import sys

import safe_test_isolation as isolation

ROOT = pathlib.Path(__file__).resolve().parent.parent
SCRIPTS = ROOT / "scripts"


def main():
    if not sys.platform.startswith("linux"):
        raise SystemExit("not run here: Linux namespace isolation is required")
    if sys.argv[1:]:
        raise SystemExit("unknown isolated test suite")
    isolation.check_sources(SCRIPTS / name for name in ("../install/desktop/daemon/install.sh", "../install/desktop/blerg-up.sh"))
    with tempfile.TemporaryDirectory(prefix="blerg-safe-lane-") as temp:
        base = pathlib.Path(temp)
        jail, work = base / "jail", base / "work"
        jail.mkdir(); work.mkdir()
        for name in ("usr", "lib", "lib64", "work", "tmp", "dev", "proc"):
            (jail / name).mkdir()
        (jail / "bin").symlink_to("usr/bin")
        (jail / "dev/null").touch()
        scripts = work / "repo/scripts"
        scripts.mkdir(parents=True)
        desktop = work / "repo/install/desktop"
        desktop.mkdir(parents=True)
        for name in ("daemon_install_test.sh", "brand.sh", "hostcheck.sh", "blerg-up.sh", "state_symlink.py"):
            shutil.copy2(ROOT / "install/desktop" / name, desktop / name)
        shutil.copytree(ROOT / "install/desktop/daemon", desktop / "daemon", ignore=shutil.ignore_patterns("__pycache__", "*.pyc"))
        runner = work / "repo/runner"; runner.mkdir()
        shutil.copyfile(ROOT / "runner/Makefile", runner / "Makefile")
        for name in ("home", "tmp", "fakebin", "logs"):
            (work / name).mkdir()
        wrapper = work / "wrapper.py"
        wrapper.write_text('''import os,pathlib,subprocess,sys
name=sys.argv[1]; args=sys.argv[2:]
root=pathlib.Path('/work')
def allowed(value):
 if not value or value.startswith('-'): return
 p=pathlib.Path(value)
 parent=p.parent.resolve()
 if parent != root and root not in parent.parents: raise SystemExit(name+': path outside fixture: '+value)
if name in ('rm','mkdir','rmdir','touch'):
 for value in args: allowed(value)
elif name == 'chmod':
 for value in args[1:]: allowed(value)
elif name in ('cp','mv','ln'):
 if args: allowed(args[-1])
if name=='mktemp':
 out=subprocess.check_output(['/usr/bin/mktemp',*args],text=True)
 allowed(out.strip()); sys.stdout.write(out); sys.exit(0)
binary='/usr/bin/gawk' if name=='awk' else '/usr/bin/'+name
os.execv(binary, [binary,*args])
''')
        fakebin = work / "fakebin"
        utilities = ("awk", "base64", "basename", "cat", "chmod", "cmp", "cp", "cut", "date", "dirname", "env", "find", "grep", "head", "iconv", "kill", "ln", "ls", "make", "mkdir", "mktemp", "mv", "openssl", "printf", "ps", "readlink", "rm", "rmdir", "sed", "seq", "sleep", "sort", "stat", "tail", "tar", "timeout", "touch", "tr", "wc", "xargs")
        for name in utilities:
            f = fakebin / name
            if name in {"rm", "mkdir", "rmdir", "touch", "chmod", "cp", "mv", "ln", "mktemp"}:
                f.write_text('#!/bin/sh\nexec /usr/bin/python3 /work/wrapper.py ' + name + ' "$@"\n')
            else:
                binary = "/usr/bin/gawk" if name == "awk" else "/usr/bin/" + name
                f.write_text('#!/bin/sh\nexec ' + binary + ' "$@"\n')
            f.chmod(0o700)
        for name, body in {
            "id": 'case "$1" in -u) echo 501;; -g) echo 20;; -un) echo fixture;; *) exit 98;; esac',
            "bash": 'exec /bin/bash "$@"', "sh": 'exec /bin/sh "$@"',
            "python3": 'exec /usr/bin/python3 "$@"',
            "docker": 'printf "%s\\n" "$*" >> /work/logs/unexpected-docker; exit 98',
            "launchctl": 'printf "%s\\n" "$*" >> /work/logs/unexpected-launchctl; exit 98',
            "systemctl": 'printf "%s\\n" "$*" >> /work/logs/unexpected-systemctl; exit 98',
            "sudo": 'exit 98', "curl": 'printf "%s\\n" "$*" >> /work/logs/unexpected-curl; exit 98',
            "git": 'case "$*" in *"show v0.5.4:runner/internal/daemon/provision.go") exec /usr/bin/cat /work/stable-provision.go;; *) exit 98;; esac',
            "go-verdict": 'exit 98',
        }.items():
            f = fakebin / name; f.write_text("#!/bin/sh\n" + body + "\n"); f.chmod(0o700)
        (work / "host-pidns").write_text(os.readlink("/proc/self/ns/pid"))
        (work / "host-netns").write_text(os.readlink("/proc/self/ns/net"))
        (work / "canary.sh").write_text('''#!/bin/sh
set -eu
[ "$PATH" = /work/fakebin ] && [ "$HOME" = /work/home ]
[ ! -S /run/docker.sock ]
[ -z "${DOCKER_HOST+x}${DOCKER_CONFIG+x}${COMPOSE_FILE+x}${BASH_ENV+x}${ENV+x}" ]
/work/fakebin/python3 -c 'import os,pathlib; assert os.readlink("/proc/self/ns/pid") != pathlib.Path("/work/host-pidns").read_text(); assert os.readlink("/proc/self/ns/net") != pathlib.Path("/work/host-netns").read_text()'
if [ -x /usr/bin/docker ]; then /usr/bin/docker absolute-canary >/dev/null 2>&1 || [ "$?" = 98 ]; p=/usr/bin; "$p/docker" constructed-canary >/dev/null 2>&1 || [ "$?" = 98 ]; fi
if [ -x /usr/bin/docker ]; then /work/fakebin/python3 -c 'import pathlib; t=pathlib.Path("/work/logs/unexpected-docker").read_text(); assert "absolute-canary" in t and "constructed-canary" in t'; fi
if [ -x /usr/bin/docker ]; then /usr/bin/ln -sf /usr/bin/docker /work/alternate-docker; /work/alternate-docker symlink-canary >/dev/null 2>&1 || [ "$?" = 98 ]; /work/fakebin/python3 -c 'import pathlib; assert "symlink-canary" in pathlib.Path("/work/logs/unexpected-docker").read_text()'; fi
/usr/share/doc/alternate hardlink-canary >/dev/null 2>&1 || [ "$?" = 98 ]
/usr/share/doc/linked alternate-symlink-canary >/dev/null 2>&1 || [ "$?" = 98 ]
/work/fakebin/python3 -c 'import pathlib; t=pathlib.Path("/work/logs/unexpected-docker").read_text(); assert "hardlink-canary" in t and "alternate-symlink-canary" in t'
if [ -x /usr/bin/systemctl ]; then /usr/bin/systemctl absolute-canary >/dev/null 2>&1 || [ "$?" = 98 ]; /work/fakebin/python3 -c 'import pathlib; assert "absolute-canary" in pathlib.Path("/work/logs/unexpected-systemctl").read_text()'; fi
if [ -x /usr/bin/launchctl ]; then /usr/bin/launchctl absolute-canary >/dev/null 2>&1 || [ "$?" = 98 ]; /work/fakebin/python3 -c 'import pathlib; assert "absolute-canary" in pathlib.Path("/work/logs/unexpected-launchctl").read_text()'; fi
if [ -x /usr/bin/curl ]; then /usr/bin/curl absolute-canary >/dev/null 2>&1 || [ "$?" = 98 ]; /work/fakebin/python3 -c 'import pathlib; assert "absolute-canary" in pathlib.Path("/work/logs/unexpected-curl").read_text()'; fi
/work/fakebin/python3 -c 'import socket; s=socket.socket(); s.settimeout(.5); assert s.connect_ex(("203.0.113.1",80)) != 0; s.close()'
if command -v blerg_missing_fake >/dev/null 2>&1; then exit 80; fi
if /usr/bin/touch /usr/blerg-isolation-canary 2>/dev/null; then exit 81; fi
if /usr/bin/touch /blerg-isolation-canary 2>/dev/null; then exit 82; fi
docker canary || [ "$?" = 98 ]
''')
        launcher = base / "launch.sh"
        isolation.write_launcher(launcher)
        env = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin"}
        suite = "/work/repo/install/desktop/daemon_install_test.sh"
        result = subprocess.run(isolation.namespace_command(launcher, jail, work, "", "/bin/bash", suite), env=env, cwd=base)
        raise SystemExit(result.returncode)


if __name__ == "__main__":
    main()
