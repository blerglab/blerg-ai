#!/usr/bin/env python3
"""Validate the desktop daemon's default macOS state alias."""
import json
import datetime
import fcntl
import os
import plistlib
import shutil
import re
import secrets
import shlex
import stat
import subprocess
import sys
import time
import tempfile



def operation_lock(home, pid, kind):
    home = os.path.realpath(home)
    info = os.stat(home)
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
        raise ValueError("home is not a directory owned by this user: " + home + "; inspect it with: ls -ld " + shlex.quote(home))
    path = os.path.join(home, ".blerg-runner-daemon.lock")
    try:
        os.mkdir(path, 0o700)
    except FileExistsError:
        info = os.lstat(path)
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
            raise ValueError("operation lock is not an owned directory: " + path)
        try:
            with open(os.path.join(path, "owner"), encoding="utf-8") as f:
                owner = json.load(f)
            holder = "pid " + str(int(owner["pid"])) + ", kind " + str(owner["kind"]) + ", started " + str(owner.get("started", "unknown"))
        except (OSError, ValueError, KeyError, TypeError):
            holder = "owner information incomplete"
        raise ValueError("operation lock " + path + " (" + holder + "). Check that no Blerg operation or its children are running:\n  ps -u \"$(id -u)\" -o pid,ppid,command\nThen remove the lock manually:\n  rm -r -- " + shlex.quote(path))
    try:
        with open(os.path.join(path, "owner"), "x", encoding="utf-8") as f:
            json.dump({"pid": int(pid), "kind": kind, "started": datetime.datetime.now(datetime.timezone.utc).isoformat()}, f)
    except BaseException:
        try:
            os.unlink(os.path.join(path, "owner"))
        except FileNotFoundError:
            pass
        os.rmdir(path)
        raise


def release_operation_lock(home, pid):
    path = os.path.join(os.path.realpath(home), ".blerg-runner-daemon.lock")
    info = os.lstat(path)
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
        raise ValueError("operation lock is not an owned directory")
    with open(os.path.join(path, "owner"), encoding="utf-8") as f:
        owner = json.load(f)
    if not isinstance(owner, dict):
        raise ValueError("invalid operation lock owner at " + path + "; inspect the lock before removing it")
    current = os.lstat(path)
    if int(owner["pid"]) != int(pid) or (info.st_dev, info.st_ino) != (current.st_dev, current.st_ino):
        raise ValueError("operation lock changed; refusing to release it")
    os.unlink(os.path.join(path, "owner"))
    os.rmdir(path)


def resolve(home):
    home = os.path.realpath(home)
    info = os.stat(home)
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
        raise ValueError("home is not a directory owned by this user: " + home + "; inspect it with: ls -ld " + shlex.quote(home))
    alias = os.path.join(home, ".blerg-runner-daemon")
    try:
        info = os.lstat(alias)
    except FileNotFoundError:
        return alias
    if not stat.S_ISLNK(info.st_mode):
        if not stat.S_ISDIR(info.st_mode):
            raise ValueError("daemon state is not a directory: " + alias + "; inspect it with: ls -ld " + shlex.quote(alias))
        return alias
    if info.st_uid != os.getuid():
        raise ValueError("state link belongs to another user: " + alias + "; inspect it with: ls -ld " + shlex.quote(alias))
    name = os.readlink(alias)
    if not re.fullmatch(r"\.blerg-runner-daemon-[0-9a-f]{32}", name):
        raise ValueError("state link has an unrecognized target: " + alias + "; inspect it with: ls -ld " + shlex.quote(alias))
    target = os.path.join(home, name)
    info = os.lstat(target)
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise ValueError("state link target is not a private directory owned by this user: " + target + "; inspect it with: ls -ld " + shlex.quote(target))
    return target


def orphan_size_hint(path):
    total = 0
    incomplete = False
    def failed(_error):
        nonlocal incomplete
        incomplete = True
    for directory, dirs, files in os.walk(path, followlinks=False, onerror=failed):
        for name in dirs + files:
            item = os.path.join(directory, name)
            try:
                total += os.lstat(item).st_size
            except OSError:
                incomplete = True
        kept = []
        for name in dirs:
            item = os.path.join(directory, name)
            if not os.path.islink(item) and os.path.ismount(item):
                incomplete = True
            else:
                kept.append(name)
        dirs[:] = kept
    return str(total) + ("+" if incomplete else "") + " bytes apparent size"


def prepare(home):
    home = os.path.realpath(home)
    info = os.stat(home)
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
        raise ValueError("home is not a directory owned by this user: " + home + "; inspect it with: ls -ld " + shlex.quote(home))
    alias = os.path.join(home, ".blerg-runner-daemon")
    old_text = None
    try:
        info = os.lstat(alias)
    except FileNotFoundError:
        info = None
    if info is not None:
        try:
            return resolve(home)
        except FileNotFoundError:
            if not stat.S_ISLNK(info.st_mode) or info.st_uid != os.getuid():
                raise
            old_text = os.readlink(alias)
            if not re.fullmatch(r"\.blerg-runner-daemon-[0-9a-f]{32}", old_text):
                raise ValueError("state link has an unrecognized target: " + alias + "; inspect it with: ls -ld " + shlex.quote(alias))
    else:
        for name in sorted(os.listdir(home)):
            if not re.fullmatch(r"\.blerg-runner-daemon-[0-9a-f]{32}", name):
                continue
            candidate = os.path.join(home, name)
            found = os.lstat(candidate)
            if not stat.S_ISDIR(found.st_mode) or found.st_uid != os.getuid():
                continue
            print("Unused possible prior state: " + candidate, file=sys.stderr)
            print('Stop the daemon: launchctl bootout "gui/$(id -u)/dev.blerg.runner-daemon"', file=sys.stderr)
            print("To adopt it, replace the new link (its target remains unused): ln -sfn " + shlex.quote(name) + " " + shlex.quote(alias), file=sys.stderr)
            print("Unused state: " + orphan_size_hint(candidate) + "; inspect contents with: ls -la " + shlex.quote(candidate), file=sys.stderr)
    name = ".blerg-runner-daemon-" + secrets.token_hex(16)
    target = os.path.join(home, name)
    print("Creating daemon state: " + target, file=sys.stderr)
    try:
        os.mkdir(target, 0o700)
        os.chmod(target, 0o700)
    except OSError:
        if old_text is not None and os.path.islink(alias) and os.readlink(alias) == old_text:
            print("Could not repair daemon state; the old link was left in place.", file=sys.stderr)
        raise
    if old_text is None:
        os.symlink(name, alias)
    else:
        temporary = os.path.join(home, ".blerg-state-link-" + secrets.token_hex(16))
        try:
            os.symlink(name, temporary)
            if not os.path.islink(alias) or os.readlink(alias) != old_text:
                raise ValueError("state link changed; old link was not replaced")
            os.rename(temporary, alias)
        except OSError:
            if os.path.islink(alias) and os.readlink(alias) == old_text:
                print("Could not repair daemon state; the old link was left in place.", file=sys.stderr)
            raise
        finally:
            if os.path.islink(temporary):
                os.unlink(temporary)
    return target


def purge_plan(home, override="", env_file=""):
    home = os.path.realpath(home)
    info = os.stat(home)
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
        raise ValueError("home is not a directory owned by this user: " + home + "; inspect it with: ls -ld " + shlex.quote(home))
    alias = os.path.join(home, ".blerg-runner-daemon")
    plist = os.path.join(home, "Library", "LaunchAgents", "dev.blerg.runner-daemon.plist")
    try:
        plist_info = os.lstat(plist)
    except FileNotFoundError:
        plist_info = None
    if plist_info is not None:
        if not stat.S_ISREG(plist_info.st_mode) or plist_info.st_uid != os.getuid():
            raise ValueError("cannot trust launchd settings at " + plist)
        with open(plist, "rb") as f:
            settings = plistlib.load(f)
        if not isinstance(settings, dict) or not isinstance(settings.get("EnvironmentVariables", {}), dict):
            raise ValueError("invalid launchd settings at " + plist)
        if settings.get("Label") != "dev.blerg.runner-daemon":
            raise ValueError("unexpected launchd label in " + plist + "; inspect it with: plutil -p " + shlex.quote(plist))
        value = settings.get("EnvironmentVariables", {}).get("BLERG_RUNNER_DAEMON_STATE_DIR", "")
        if not isinstance(value, str):
            raise ValueError("invalid daemon state in " + plist)
        if value and os.path.normpath(value) != alias:
            override = value
    if env_file and os.path.islink(env_file) and not os.path.exists(env_file):
        raise ValueError("desktop .env link is dangling: " + env_file)
    if not override and env_file and os.path.isfile(env_file):
        with open(env_file, encoding="utf-8") as f:
            for line in f:
                if line.startswith("BLERG_RUNNER_DAEMON_STATE_DIR="):
                    override = line.partition("=")[2].strip()
                    if len(override) >= 2 and override[0] in "\"'" and override[-1] == override[0]:
                        override = override[1:-1]
                    break
    if override:
        plan = {"kind": "override", "alias": alias, "target": override}
        try:
            info = os.lstat(override)
        except FileNotFoundError:
            plan["target_missing"] = True
        except OSError as error:
            raise ValueError('Cannot inspect configured daemon state ' + override + ': ' + str(error) + '; reconnect the volume or correct BLERG_RUNNER_DAEMON_STATE_DIR in .env, then rerun') from error
        else:
            if stat.S_ISLNK(info.st_mode):
                try:
                    os.stat(override)
                except OSError as error:
                    raise ValueError('Cannot inspect configured daemon state ' + override + ': ' + str(error) + '; reconnect the volume or correct BLERG_RUNNER_DAEMON_STATE_DIR in .env, then rerun') from error
        return plan
    try:
        info = os.lstat(alias)
    except FileNotFoundError:
        return {"kind": "missing", "alias": alias}
    if info.st_uid != os.getuid():
        raise ValueError("daemon state belongs to another user: " + alias + "; inspect it with: ls -ld " + shlex.quote(alias))
    plan = {"alias": alias, "alias_dev": info.st_dev, "alias_ino": info.st_ino}
    if stat.S_ISDIR(info.st_mode):
        plan.update(kind="directory", target=alias)
        return plan
    if not stat.S_ISLNK(info.st_mode):
        raise ValueError("daemon state is not a directory or valid link: " + alias + "; inspect it with: ls -ld " + shlex.quote(alias))
    name = os.readlink(alias)
    if not re.fullmatch(r"\.blerg-runner-daemon-[0-9a-f]{32}", name):
        raise ValueError("daemon state link " + alias + " has an unrecognized target: " + name + "; inspect it with: ls -ld " + shlex.quote(alias))
    target = os.path.join(home, name)
    plan.update(kind="link", text=name, target=target)
    try:
        target_info = os.lstat(target)
    except FileNotFoundError:
        plan["target_missing"] = True
        return plan
    if not stat.S_ISDIR(target_info.st_mode) or target_info.st_uid != os.getuid() or target_info.st_mode & 0o077:
        raise ValueError("daemon state link target is not a private directory owned by this user: " + target + "; inspect it with: ls -ld " + shlex.quote(target))
    plan.update(target_dev=target_info.st_dev, target_ino=target_info.st_ino)
    return plan


def persist_plist_override(plan, home, env_file, explicit):
    if plan['kind'] != 'override':
        return
    plist = os.path.join(os.path.realpath(home), 'Library', 'LaunchAgents', 'dev.blerg.runner-daemon.plist')
    try:
        with open(plist, 'rb') as f:
            value = plistlib.load(f).get('EnvironmentVariables', {}).get('BLERG_RUNNER_DAEMON_STATE_DIR')
    except FileNotFoundError:
        return
    if value != plan['target']:
        return
    if explicit and explicit != value:
        raise ValueError('explicit daemon state ' + explicit + ' is different from plist state ' + value + '; choose one before rerunning')
    try:
        info = os.lstat(env_file)
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid():
            raise ValueError('cannot safely update ' + env_file)
        with open(env_file, 'r', encoding='utf-8') as f:
            content = f.read()
        mode = stat.S_IMODE(info.st_mode)
    except FileNotFoundError:
        content, mode = '', 0o600
    key = 'BLERG_RUNNER_DAEMON_STATE_DIR='
    lines = content.splitlines(keepends=True)
    if any(line.startswith(key) and line.partition('=')[2].strip().strip("\"'") for line in lines):
        return
    if '\n' in value or '\r' in value or ("'" in value and any(c in value for c in '"$\\')):
        if explicit == value:
            print('Cannot record daemon state path in ' + env_file + '; give BLERG_RUNNER_DAEMON_STATE_DIR again on a rerun: ' + value, file=sys.stderr)
            return
        raise ValueError('cannot safely record daemon state path in ' + env_file + '; set BLERG_RUNNER_DAEMON_STATE_DIR explicitly and rerun')
    quote = '"' if "'" in value else "'"
    lines = [line for line in lines if not line.startswith(key)]
    content = ''.join(lines)
    if content and not content.endswith('\n'):
        content += '\n'
    content += key + quote + value + quote + '\n'
    fd, tmp = tempfile.mkstemp(prefix='.blerg-state-env-', dir=os.path.dirname(os.path.abspath(env_file)))
    try:
        os.fchmod(fd, mode)
        with os.fdopen(fd, 'w', encoding='utf-8') as f:
            f.write(content)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, env_file)
    finally:
        if os.path.exists(tmp):
            os.unlink(tmp)


def verify_missing_state(state, allow_missing_ancestors=False):
    parent, name = os.path.split(state)
    if not name or name in ('.', '..'):
        raise ValueError('invalid missing state path: ' + state)
    if allow_missing_ancestors:
        if not os.path.isabs(state) or '..' in state.split(os.sep):
            raise ValueError('invalid configured state path: ' + state)
        parts = [part for part in state.split(os.sep) if part]
        fd = os.open(os.sep, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            for part in parts[:-1]:
                os.listdir(fd)
                try:
                    child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
                except FileNotFoundError:
                    return
                os.close(fd)
                fd = child
            os.listdir(fd)
            try:
                os.stat(parts[-1], dir_fd=fd, follow_symlinks=False)
            except FileNotFoundError:
                return
            raise ValueError('daemon state appeared at ' + state + '; inspect it and rerun purge')
        finally:
            os.close(fd)
    fd = os.open(parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info = os.fstat(fd)
        if parent == os.path.realpath(os.environ['HOME']) and info.st_uid != os.getuid():
            raise ValueError('home is not owned: ' + parent)
        os.listdir(fd)
        try:
            os.stat(name, dir_fd=fd, follow_symlinks=False)
        except FileNotFoundError:
            return
        raise ValueError('daemon state appeared at ' + state + '; inspect it and rerun purge')
    finally:
        os.close(fd)


def prove_daemon_stopped(state, uid, expected_missing=False, override=False):
    label = "gui/" + str(uid) + "/dev.blerg.runner-daemon"
    try:
        result = subprocess.run(["launchctl", "print", label], capture_output=True, text=True, timeout=3)
    except (OSError, subprocess.TimeoutExpired) as error:
        raise ValueError("Cannot confirm " + label + " stopped: " + str(error) + "; close the daemon and rerun purge") from error
    if result.returncode != 113:
        raise ValueError("Cannot confirm " + label + " stopped (launchctl exit " + str(result.returncode) + "); close the daemon and rerun purge")
    lock = os.path.join(state, "agents", ".lock")
    try:
        try:
            state_fd = os.open(state, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        except FileNotFoundError:
            verify_missing_state(state, override)
            state_fd = None
        if expected_missing and state_fd is not None:
            os.close(state_fd)
            raise ValueError('daemon state appeared at ' + state + '; inspect it and rerun purge')
        if state_fd is None:
            # ENOENT was established relative to owned HOME without following links.
            pass
        else:
            probe_existing_state(state_fd, state, lock)
    except (OSError, ValueError) as error:
        if override:
            raise ValueError('Cannot inspect configured daemon state ' + state + ': ' + str(error) + '; reconnect the volume or correct BLERG_RUNNER_DAEMON_STATE_DIR in .env, then rerun') from error
        raise ValueError("Cannot probe records lock " + lock + ": " + str(error) + "; close the daemon and rerun purge") from error
    try:
        processes = subprocess.run(["ps", "-u", str(uid), "-o", "pid=", "-o", "command="], capture_output=True, text=True, timeout=3)
    except (OSError, subprocess.TimeoutExpired) as error:
        raise ValueError("Cannot inspect daemon processes: " + str(error) + "; close the daemon and rerun purge") from error
    if processes.returncode != 0:
        raise ValueError("Cannot inspect daemon processes (ps exit " + str(processes.returncode) + "); close the daemon and rerun purge")
    for line in processes.stdout.splitlines():
        parts = line.strip().split(None, 1)
        if len(parts) != 2 or not parts[0].isdigit():
            raise ValueError("Cannot interpret process list; close the daemon and rerun purge")
        command = parts[1]
        if (re.search(r"(?:^|[/\s])blerg-runner-daemon(?:\s|$)", command)
                or re.search(r"(?:^|[/\s])cmd/daemon(?:\s|$)", command)
                or re.search(r"/go-build[^/]*/[^/]+/exe/daemon(?:\s|$)", command)):
            raise ValueError("Daemon process " + parts[0] + " is still running; close the daemon and rerun purge")


def probe_existing_state(state_fd, state, lock):
    try:
        info = os.fstat(state_fd)
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
            raise ValueError("daemon state is not an owned directory: " + state)
        os.listdir(state_fd)
        try:
            agents_fd = os.open("agents", os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=state_fd)
        except FileNotFoundError:
            agents_fd = None
        if agents_fd is not None:
            try:
                info = os.fstat(agents_fd)
                if info.st_uid != os.getuid():
                    raise ValueError("records directory is not owned: " + os.path.dirname(lock))
                os.listdir(agents_fd)
                try:
                    fd = os.open(".lock", os.O_RDONLY | os.O_NOFOLLOW, dir_fd=agents_fd)
                except FileNotFoundError:
                    fd = None
                # A verified absence under readable directories means no existing lock can be held.
                if fd is not None:
                    try:
                        info = os.fstat(fd)
                        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid():
                            raise ValueError("records lock is not an owned file: " + lock)
                        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                        fcntl.flock(fd, fcntl.LOCK_UN)
                    finally:
                        os.close(fd)
            finally:
                os.close(agents_fd)
    finally:
        os.close(state_fd)


def wait_for_launchd_stop(uid, plist):
    label = "gui/" + str(uid) + "/dev.blerg.runner-daemon"
    try:
        first = subprocess.run(["launchctl", "print", label], capture_output=True, text=True, timeout=3)
        initial = "exit " + str(first.returncode)
    except (OSError, subprocess.TimeoutExpired) as error:
        first = None
        initial = type(error).__name__
    seconds = 20
    try:
        info = os.lstat(plist)
    except FileNotFoundError:
        info = None
    if info is not None:
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid():
            raise ValueError("cannot trust launchd settings at " + plist)
        with open(plist, "rb") as f:
            settings = plistlib.load(f)
        if not isinstance(settings, dict):
            raise ValueError("invalid launchd settings at " + plist)
        if settings.get("Label") != "dev.blerg.runner-daemon":
            raise ValueError("unexpected launchd label in " + plist + "; inspect it with: plutil -p " + shlex.quote(plist))
        value = settings.get("ExitTimeOut", 20)
        if isinstance(value, bool) or not isinstance(value, int):
            raise ValueError("invalid ExitTimeOut in " + plist)
        seconds = max(20, value)
    deadline = time.monotonic() + seconds
    last = initial
    while True:
        try:
            if first is not None:
                result, first = first, None
            else:
                result = subprocess.run(["launchctl", "print", label], capture_output=True, text=True, timeout=3)
            last = "exit " + str(result.returncode)
            if result.returncode == 113:
                return
        except (OSError, subprocess.TimeoutExpired) as error:
            last = type(error).__name__
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise ValueError("Daemon " + label + " was told to stop but is not confirmed stopped (" + last + "); close it and rerun uninstall to finish")
        time.sleep(min(1, remaining))


def refuse_nested_mounts(root):
    root = os.path.realpath(root)
    if sys.platform == "darwin":
        try:
            result = subprocess.run(["mount"], capture_output=True, text=True, timeout=5)
        except (OSError, subprocess.TimeoutExpired) as error:
            raise ValueError("Cannot list mounts for " + root + ": " + str(error) + "; rerun purge after fixing mount access") from error
        if result.returncode != 0:
            raise ValueError("Cannot list mounts for " + root + " (exit " + str(result.returncode) + "); rerun purge after fixing mount access")
        mounts = []
        for line in result.stdout.splitlines():
            if line.count(" on ") != 1 or " (" not in line:
                raise ValueError("Cannot interpret mount list for " + root + "; inspect mounts and rerun purge")
            mounts.append(line.split(" on ", 1)[1].rsplit(" (", 1)[0])
    else:
        try:
            with open("/proc/self/mountinfo", encoding="utf-8") as f:
                mounts = [re.sub(r"\\([0-7]{3})", lambda m: chr(int(m.group(1), 8)), line.split()[4]) for line in f]
        except (OSError, IndexError) as error:
            raise ValueError("Cannot inspect mounts for " + root + ": " + str(error) + "; rerun purge") from error
    for mount in mounts:
        mount = os.path.realpath(mount)
        if mount == root or mount.startswith(root + os.sep):
            raise ValueError("daemon state contains a mount: " + mount + "; unmount it and rerun purge")
    def walk_error(error):
        raise OSError("Cannot inspect daemon state " + root + ": " + str(error) + "; rerun purge after fixing access") from error
    if os.path.ismount(root):
        raise ValueError("daemon state is a mount: " + root)
    for directory, dirs, _ in os.walk(root, followlinks=False, onerror=walk_error):
        for name in dirs:
            path = os.path.join(directory, name)
            if not os.path.islink(path) and os.path.ismount(path):
                raise ValueError("daemon state contains a mount: " + path)


def purge(plan, uid=None):
    kind = plan["kind"]
    if kind in ("override", "missing"):
        return
    alias = plan["alias"]
    info = os.lstat(alias)
    if (info.st_dev, info.st_ino) != (plan["alias_dev"], plan["alias_ino"]):
        raise ValueError("daemon state changed since confirmation: " + alias + "; inspect it and rerun purge")
    if kind == "directory":
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
            raise ValueError("daemon state changed since confirmation: " + alias + "; inspect it and rerun purge")
        refuse_nested_mounts(alias)
        try:
            shutil.rmtree(alias)
        except OSError as error:
            raise OSError("Could not remove daemon state " + alias + ": " + str(error) + "; rerun purge to finish it") from error
        return
    if not stat.S_ISLNK(info.st_mode) or os.readlink(alias) != plan["text"]:
        raise ValueError("daemon state link changed since confirmation: " + alias + "; inspect it and rerun purge")
    target = plan["target"]
    if not plan.get("target_missing"):
        info = os.lstat(target)
        if (info.st_dev, info.st_ino) != (plan["target_dev"], plan["target_ino"]) or not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise ValueError("daemon state target changed since confirmation: " + target + "; inspect it and rerun purge")
        refuse_nested_mounts(target)
        try:
            shutil.rmtree(target)
        except OSError as error:
            raise OSError("Could not remove daemon state " + target + ": " + str(error) + "; rerun purge to finish it") from error
        try:
            os.lstat(target)
        except FileNotFoundError:
            pass
        except OSError as error:
            raise OSError("Could not verify daemon state " + target + ": " + str(error) + "; rerun purge to finish it") from error
        else:
            raise ValueError("Daemon state still exists at " + target + "; rerun purge to finish it")
    else:
        try:
            os.lstat(target)
        except FileNotFoundError:
            pass
        except OSError as error:
            raise OSError("Could not verify daemon state " + target + ": " + str(error) + "; rerun purge to finish it") from error
        else:
            raise ValueError("Daemon state appeared at " + target + "; rerun purge to finish it")
    if uid is not None:
        # Check the service, records lock and processes again immediately before unlink.
        prove_daemon_stopped(target, uid)
        try:
            os.lstat(target)
        except FileNotFoundError:
            pass
        except OSError as error:
            raise OSError("Could not verify daemon state " + target + ": " + str(error) + "; rerun purge to finish it") from error
        else:
            raise ValueError("Daemon state appeared at " + target + "; inspect it and rerun purge")
    info = os.lstat(alias)
    if (info.st_dev, info.st_ino) != (plan["alias_dev"], plan["alias_ino"]) or not stat.S_ISLNK(info.st_mode) or os.readlink(alias) != plan["text"]:
        raise ValueError("daemon state link changed during purge: " + alias + "; inspect it and rerun purge")
    os.unlink(alias)


if __name__ == "__main__":
    try:
        if sys.argv[1] == "--lock-acquire":
            operation_lock(sys.argv[2], sys.argv[3], sys.argv[4])
        elif sys.argv[1] == "--lock-release":
            release_operation_lock(sys.argv[2], sys.argv[3])
        elif sys.argv[1] == "--lock-owned":
            path = os.path.join(os.path.realpath(sys.argv[2]), ".blerg-runner-daemon.lock", "owner")
            with open(path, encoding="utf-8") as f:
                owner = json.load(f)
            if not isinstance(owner, dict):
                raise ValueError("invalid operation lock owner at " + path + "; inspect the lock before removing it")
            expected = sys.argv[4] if len(sys.argv) > 4 else "uninstall"
            if int(owner["pid"]) != int(sys.argv[3]) or owner["kind"] != expected:
                raise ValueError("operation lock does not belong to " + expected)
        elif sys.argv[1] == "--purge-plan":
            print(json.dumps(purge_plan(sys.argv[2], sys.argv[3], sys.argv[4])))
        elif sys.argv[1] == "--persist-plist-override":
            persist_plist_override(json.loads(sys.argv[2]), sys.argv[3], sys.argv[4], sys.argv[5])
        elif sys.argv[1] == "--proof-state":
            plan = purge_plan(sys.argv[2], sys.argv[3], sys.argv[4])
            print(os.path.realpath(plan.get("target", plan["alias"])))
        elif sys.argv[1] == "--prove-stopped":
            prove_daemon_stopped(sys.argv[2], sys.argv[3], len(sys.argv) > 4 and sys.argv[4] == '1', len(sys.argv) > 5 and sys.argv[5] == '1')
        elif sys.argv[1] == "--wait-launchd":
            wait_for_launchd_stop(sys.argv[2], sys.argv[3])
        elif sys.argv[1] == "--verify":
            if json.loads(sys.argv[2]) != purge_plan(sys.argv[3], sys.argv[4], sys.argv[5]):
                raise ValueError("daemon state changed since confirmation")
        elif sys.argv[1] == "--purge":
            purge(json.loads(sys.argv[2]), sys.argv[3])
        elif sys.argv[1] == "--describe":
            plan = json.loads(sys.argv[2])
            if plan["kind"] == "override":
                print("Explicit daemon state " + plan["target"] + " and default " + plan["alias"] + " will be kept.")
            else:
                print("Daemon state shared by all checkouts will be removed: " + plan.get("target", plan["alias"]))
        elif sys.argv[1] == "--manual-enroll":
            operation_lock(sys.argv[2], os.getpid(), "enrollment")
            try:
                state = sys.argv[6] if len(sys.argv) > 6 and sys.argv[6] else prepare(sys.argv[2])
                rc = subprocess.call([sys.executable, sys.argv[3], sys.argv[4], state, sys.argv[5]])
            finally:
                release_operation_lock(sys.argv[2], os.getpid())
            sys.exit(rc)
        elif sys.argv[1] == "--prepare":
            print(prepare(sys.argv[2]))
        else:
            print(resolve(sys.argv[1]))
    except (OSError, ValueError, IndexError, KeyError, TypeError) as error:
        print("Cannot use daemon state: " + str(error), file=sys.stderr)
        sys.exit(1)
