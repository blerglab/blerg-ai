#!/usr/bin/env python3
"""Uninstall integration in a disposable mount, user, and network namespace."""
import importlib.util
import os
import pathlib
import re
import shutil
import subprocess
import tempfile
import sys
import unittest

SOURCE = pathlib.Path(__file__).parent
spec = importlib.util.spec_from_file_location("safe_test_isolation", SOURCE.parents[1] / "scripts/safe_test_isolation.py")
isolation = importlib.util.module_from_spec(spec)
spec.loader.exec_module(isolation)


@unittest.skipUnless(sys.platform.startswith("linux"), "not run here: Linux namespace isolation is required")
class UninstallIsolationTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="blerg-uninstall-isolated-")
        self.addCleanup(self.temp.cleanup)
        self.base = pathlib.Path(self.temp.name)
        self.jail = self.base / "jail"
        self.work = self.base / "work"
        self.jail.mkdir()
        self.work.mkdir()
        for name in ("usr", "lib", "lib64", "work", "tmp", "dev", "proc"):
            (self.jail / name).mkdir()
        (self.jail / "bin").symlink_to("usr/bin")
        (self.jail / "dev/null").touch()
        desktop = self.work / "repo/install/desktop"
        (desktop / "daemon").mkdir(parents=True)
        shutil.copyfile(SOURCE / "uninstall.sh", desktop / "uninstall.sh")
        shutil.copyfile(SOURCE / "state_symlink.py", desktop / "state_symlink.py")
        (self.work / "home").mkdir()
        (self.work / "tmp").mkdir()
        (self.work / "logs").mkdir()
        fakebin = self.work / "fakebin"
        fakebin.mkdir()
        self.fake(fakebin / "bash", 'exec /bin/bash "$@"')
        self.fake(fakebin / "dirname", 'exec /usr/bin/dirname "$@"')
        self.fake(fakebin / "docker", 'printf "%s\\n" "$*" >> /work/logs/docker; case "$*" in "compose down "*) [ ! -f /work/compose-fail ] || exit 7;; esac; exit 0')
        self.fake(fakebin / "python3", 'if [ "${2:-}" = --wait-launchd ]; then exec /usr/bin/python3 /work/wait-clock.py "$@"; fi; exec /usr/bin/python3 "$@"')
        (self.work / 'wait-clock.py').write_text('''import importlib.util, sys
spec=importlib.util.spec_from_file_location('state_symlink',sys.argv[1])
module=importlib.util.module_from_spec(spec); spec.loader.exec_module(module)
class Clock:
 def __init__(self): self.value=0
 def monotonic(self): self.value+=1; return self.value
 def sleep(self, _seconds): pass
module.time=Clock()
try: module.wait_for_launchd_stop(sys.argv[3],sys.argv[4])
except (OSError,ValueError,IndexError,KeyError,TypeError) as error:
 print('Cannot use daemon state: '+str(error),file=sys.stderr); sys.exit(1)
''')
        self.fake(fakebin / "id", 'case "$1" in -u) printf "501\\n";; -g) printf "20\\n";; *) exit 1;; esac')
        self.fake(fakebin / "grep", 'exec /usr/bin/grep "$@"')
        self.fake(fakebin / "head", 'exec /usr/bin/head "$@"')
        self.fake(fakebin / "cut", 'exec /usr/bin/cut "$@"')
        self.fake(fakebin / "uname", 'printf "Darwin\\n"')
        self.fake(fakebin / "launchctl", 'printf "%s\\n" "$*" >> /work/logs/launchctl; case "$1:$2" in bootout:*) if [ -f /work/bootout-absent ]; then exit 113; fi;; print:gui/501) exit 0;; print:gui/501/*) if [ -f /work/still-running ]; then exit 0; fi; if [ -f /work/indeterminate ]; then exit 1; fi; if [ -f /work/timed-out ]; then exit 124; fi; exit 113;; esac; exit 0')
        self.fake(fakebin / "systemctl", 'printf "%s\\n" "$*" >> /work/logs/systemctl; exit 98')
        self.fake(fakebin / "curl", 'printf "%s\\n" "$*" >> /work/logs/curl; exit 98')
        self.fake(fakebin / "ps", 'if [ -f /work/running-daemon ]; then printf "123 /fixture/blerg-runner-daemon\\n"; fi; if [ -f /work/running-source ]; then printf "124 go run ./cmd/daemon\\n"; fi; if [ -f /work/running-go-binary ]; then printf "125 /tmp/go-build123/b001/exe/daemon\\n"; fi')
        self.fake(fakebin / "rm", 'exec /usr/bin/python3 /work/rm.py "$@"')
        self.fake(desktop / "daemon/install.sh", 'printf "%s\\n" "$*" >> /work/logs/daemon; [ ! -f /work/stop-fail ]')
        (self.work / "rm.py").write_text('''import os, pathlib, shutil, sys
for arg in sys.argv[1:]:
 if not arg or arg.startswith('-'): continue
 with open('/work/logs/rm', 'a') as log: log.write(arg+'\\n')
 p=pathlib.Path(arg)
 if arg in ('.', '..', '/'): raise SystemExit('unsafe rm argument')
 # Resolve the parent, not a symlink leaf: unlink only within the fixture.
 parent=p.parent.resolve()
 if parent != pathlib.Path('/work') and pathlib.Path('/work') not in parent.parents: raise SystemExit('rm outside fixture')
 if p.is_symlink() or p.is_file(): p.unlink(missing_ok=True)
 elif p.is_dir(): shutil.rmtree(p)
''')
        (self.work / "host-pidns").write_text(os.readlink("/proc/self/ns/pid"))
        (self.work / "host-netns").write_text(os.readlink("/proc/self/ns/net"))
        (self.work / "canary.sh").write_text('''#!/bin/sh
set -eu
[ "$PATH" = /work/fakebin ]
[ "$HOME" = /work/home ]
[ ! -S /run/docker.sock ]
[ -z "${DOCKER_HOST+x}${COMPOSE_FILE+x}${BASH_ENV+x}${ENV+x}" ]
/work/fakebin/python3 -c 'import os,pathlib; assert os.readlink("/proc/self/ns/pid") != pathlib.Path("/work/host-pidns").read_text(); assert os.readlink("/proc/self/ns/net") != pathlib.Path("/work/host-netns").read_text()'
if [ -x /usr/bin/docker ]; then /usr/bin/docker absolute-canary >/dev/null 2>&1 || [ "$?" = 98 ]; p=/usr/bin; "$p/docker" constructed-canary >/dev/null 2>&1 || [ "$?" = 98 ]; fi
if [ -x /usr/bin/docker ]; then /work/fakebin/python3 -c 'import pathlib; t=pathlib.Path("/work/logs/docker").read_text(); assert "absolute-canary" in t and "constructed-canary" in t'; fi
if [ -x /usr/bin/docker ]; then /usr/bin/ln -sf /usr/bin/docker /work/alternate-docker; /work/alternate-docker symlink-canary >/dev/null 2>&1 || [ "$?" = 98 ]; /work/fakebin/python3 -c 'import pathlib; assert "symlink-canary" in pathlib.Path("/work/logs/docker").read_text()'; fi
/usr/share/doc/alternate hardlink-canary >/dev/null 2>&1 || [ "$?" = 98 ]
/usr/share/doc/linked alternate-symlink-canary >/dev/null 2>&1 || [ "$?" = 98 ]
/work/fakebin/python3 -c 'import pathlib; t=pathlib.Path("/work/logs/docker").read_text(); assert "hardlink-canary" in t and "alternate-symlink-canary" in t'
if [ -x /usr/bin/systemctl ]; then /usr/bin/systemctl absolute-canary >/dev/null 2>&1 || [ "$?" = 98 ]; /work/fakebin/python3 -c 'import pathlib; assert "absolute-canary" in pathlib.Path("/work/logs/systemctl").read_text()'; fi
if [ -x /usr/bin/launchctl ]; then /usr/bin/launchctl absolute-canary >/dev/null 2>&1 || [ "$?" = 98 ]; /work/fakebin/python3 -c 'import pathlib; assert "absolute-canary" in pathlib.Path("/work/logs/launchctl").read_text()'; fi
if [ -x /usr/bin/curl ]; then /usr/bin/curl absolute-canary >/dev/null 2>&1 || [ "$?" = 98 ]; /work/fakebin/python3 -c 'import pathlib; assert "absolute-canary" in pathlib.Path("/work/logs/curl").read_text()'; fi
/work/fakebin/python3 -c 'import socket; s=socket.socket(); s.settimeout(.5); assert s.connect_ex(("203.0.113.1",80)) != 0; s.close()'
if command -v blerg_missing_fake >/dev/null 2>&1; then exit 80; fi
if /usr/bin/touch /usr/blerg-isolation-canary 2>/dev/null; then exit 81; fi
if /usr/bin/touch /blerg-isolation-canary 2>/dev/null; then exit 82; fi
 : > /work/logs/docker
docker isolation-canary
''')
        launcher = self.base / "launch.sh"
        isolation.write_launcher(launcher)
        self.launcher = launcher

    @staticmethod
    def fake(path, body):
        path.write_text("#!/bin/sh\nset -eu\n" + body + "\n")
        path.chmod(0o700)

    def run_uninstall(self, override="", extra=(), purge=True):
        isolation.check_sources((self.work / "repo/install/desktop/uninstall.sh", self.work / "repo/install/desktop/daemon/install.sh", self.work / "repo/install/desktop/state_symlink.py"))
        env = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin"}
        return subprocess.run(isolation.namespace_command(self.launcher, self.jail, self.work, override, "/bin/bash", "/work/repo/install/desktop/uninstall.sh", *(["--purge"] if purge else []), "--yes", *extra), env=env, cwd=self.base, text=True, capture_output=True)

    def run_helper(self, code):
        (self.work / "check.py").write_text("import sys\nsys.path.insert(0, '/work/repo/install/desktop')\n" + code)
        env = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin"}
        result = subprocess.run(isolation.namespace_command(self.launcher, self.jail, self.work, "", "/work/fakebin/python3", "/work/check.py"), env=env, cwd=self.base, text=True, capture_output=True)
        self.assertEqual((self.work / "logs/docker").read_text().splitlines(), ["isolation-canary"])
        self.assertFalse((self.work / "logs/rm").exists())
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_uninstall_uses_only_fake_docker(self):
        state = self.work / "home/.blerg-runner-daemon"
        state.mkdir()
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(state.exists())
        calls = (self.work / "logs/docker").read_text().splitlines()
        self.assertIn("isolation-canary", calls)
        self.assertIn("compose version", calls)
        self.assertTrue(any(call.startswith("compose down ") for call in calls))
        self.assertTrue((self.work / "logs/daemon").exists())

    def test_purge_removes_owned_extra_resources(self):
        logs = self.work / "home/Library/Logs/blerg"
        logs.mkdir(parents=True)
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = (self.work / "logs/docker").read_text().splitlines()
        self.assertIn("volume rm desktop_blerg-desktop-runner-data", calls)
        self.assertIn("rmi blerg-workspace-worker:latest", calls)
        self.assertFalse(logs.exists())

    def test_missing_mask_fails_canary_before_test_body(self):
        launcher = self.launcher.read_text()
        original = "    subprocess.run(['/usr/bin/mount', '--bind', str(work / 'fakebin' / fake), str(jail / path.lstrip('/'))], check=True)"
        self.assertEqual(launcher.count(original), 1)
        self.launcher.write_text(launcher.replace(original, "    if path != '/usr/share/doc/alternate':\n    " + original))
        env = {'PATH': '/usr/sbin:/usr/bin:/sbin:/bin'}
        result = subprocess.run(isolation.namespace_command(self.launcher, self.jail, self.work, '', '/work/fakebin/python3', '-c', "open('/work/body-ran','w').close()"), env=env, cwd=self.base, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((self.work / 'body-ran').exists())
        self.assertIn('AssertionError', result.stderr, 'stdout=' + result.stdout + ' stderr=' + result.stderr)
        self.assertNotIn('hardlink-canary', (self.work / 'logs/docker').read_text())

    def test_changed_mask_identity_refuses_before_test_body(self):
        target = self.work / 'mask-canaries/alternate'
        target.unlink(); target.write_text('replacement')
        env = {'PATH': '/usr/sbin:/usr/bin:/sbin:/bin'}
        result = subprocess.run(isolation.namespace_command(self.launcher, self.jail, self.work, '', '/work/fakebin/python3', '-c', "open('/work/body-ran','w').close()"), env=env, cwd=self.base, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('mask target changed', result.stderr)
        self.assertFalse((self.work / 'body-ran').exists())

    def test_missing_required_mask_refuses_before_test_body(self):
        import hashlib, json
        manifest_path = self.work / 'mask-manifest.json'
        raw = manifest_path.read_bytes(); manifest = json.loads(raw)
        if not manifest['required']:
            self.skipTest('not run here: no host service executable found')
        resolved = manifest['required'][0][3]
        manifest['masks'] = [entry for entry in manifest['masks'] if entry[0] != resolved]
        changed = json.dumps(manifest, separators=(',', ':')).encode()
        manifest_path.write_bytes(changed)
        launcher = self.launcher.read_text().replace(hashlib.sha256(raw).hexdigest(), hashlib.sha256(changed).hexdigest())
        self.launcher.write_text(launcher)
        env = {'PATH': '/usr/sbin:/usr/bin:/sbin:/bin'}
        result = subprocess.run(isolation.namespace_command(self.launcher, self.jail, self.work, '', '/work/fakebin/python3', '-c', "open('/work/body-ran','w').close()"), env=env, cwd=self.base, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('required service executable changed or is unmasked', result.stderr)
        self.assertFalse((self.work / 'body-ran').exists())

    def test_changed_inventory_directory_refuses_before_test_body(self):
        import hashlib, json
        manifest_path = self.work / 'mask-manifest.json'
        raw = manifest_path.read_bytes(); manifest = json.loads(raw)
        manifest['directories'][0][3] += 1
        changed = json.dumps(manifest, separators=(',', ':')).encode()
        manifest_path.write_bytes(changed)
        launcher = self.launcher.read_text().replace(hashlib.sha256(raw).hexdigest(), hashlib.sha256(changed).hexdigest())
        self.launcher.write_text(launcher)
        env = {'PATH': '/usr/sbin:/usr/bin:/sbin:/bin'}
        result = subprocess.run(isolation.namespace_command(self.launcher, self.jail, self.work, '', '/work/fakebin/python3', '-c', "open('/work/body-ran','w').close()"), env=env, cwd=self.base, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('service inventory directory changed', result.stderr)
        self.assertFalse((self.work / 'body-ran').exists())

    def test_changed_service_mounts_refuses_before_test_body(self):
        import hashlib, json
        manifest_path = self.work / 'mask-manifest.json'
        raw = manifest_path.read_bytes(); manifest = json.loads(raw)
        manifest['mounts'].append(['0:0', '/', '/usr/fixture-mount', 'fixture', 'fixture'])
        changed = json.dumps(manifest, separators=(',', ':')).encode()
        manifest_path.write_bytes(changed)
        launcher = self.launcher.read_text().replace(hashlib.sha256(raw).hexdigest(), hashlib.sha256(changed).hexdigest())
        self.launcher.write_text(launcher)
        env = {'PATH': '/usr/sbin:/usr/bin:/sbin:/bin'}
        result = subprocess.run(isolation.namespace_command(self.launcher, self.jail, self.work, '', '/work/fakebin/python3', '-c', "open('/work/body-ran','w').close()"), env=env, cwd=self.base, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('service mounts changed', result.stderr)
        self.assertFalse((self.work / 'body-ran').exists())

    def test_missing_state_never_enrolled_and_nonpurge(self):
        self.use_real_daemon_installer()
        result = self.run_uninstall(purge=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('compose down', (self.work / 'logs/docker').read_text())

    def test_missing_state_interrupted_after_unlink_removes_env(self):
        self.use_real_daemon_installer()
        env = self.work / 'repo/install/desktop/.env'; env.write_text('fixture=1\n')
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(env.exists())
        self.assertIn('rmi blerg-runner-sandbox:latest', (self.work / 'logs/docker').read_text())

    def test_missing_custom_state_is_preserved(self):
        self.use_real_daemon_installer()
        result = self.run_uninstall(override='/work/home/custom state')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse((self.work / 'home/custom state').exists())
        self.assertFalse((self.work / 'home/.blerg-runner-daemon').exists())

    def test_r6_matching_explicit_plist_survives_purge_and_nonpurge_reruns(self):
        import plistlib
        self.use_real_daemon_installer()
        home=self.work/'home'; default=home/'.blerg-runner-daemon'; default.mkdir()
        custom=home/'custom state'; custom.mkdir()
        plist=home/'Library/LaunchAgents/dev.blerg.runner-daemon.plist'; plist.parent.mkdir(parents=True)
        env=self.work/'repo/install/desktop/.env'
        for purge in (True, False):
            plist.write_bytes(plistlib.dumps({'Label':'dev.blerg.runner-daemon','EnvironmentVariables':{'BLERG_RUNNER_DAEMON_STATE_DIR':'/work/home/custom state'}}))
            if purge: (self.work/'compose-fail').touch()
            first=self.run_uninstall(override='/work/home/custom state',purge=purge)
            self.assertEqual(first.returncode != 0, purge, first.stderr)
            self.assertTrue(env.exists(), 'matching explicit plist state was not recorded')
            self.assertIn("BLERG_RUNNER_DAEMON_STATE_DIR='/work/home/custom state'",env.read_text())
            if purge: (self.work/'compose-fail').unlink()
            retry=self.run_uninstall(); self.assertEqual(retry.returncode,0,retry.stderr)
            self.assertTrue(default.is_dir()); self.assertTrue(custom.is_dir())

    def test_r6_missing_custom_ancestors_allow_purge_and_nonpurge_reruns(self):
        self.use_real_daemon_installer()
        default=self.work/'home/.blerg-runner-daemon'; default.mkdir()
        env=self.work/'repo/install/desktop/.env'
        for purge in (True, False):
            env.write_text("BLERG_RUNNER_DAEMON_STATE_DIR='/work/home/missing/volume/state'\n")
            if purge: (self.work/'compose-fail').touch()
            first=self.run_uninstall(purge=purge)
            self.assertEqual(first.returncode != 0, purge, first.stderr)
            if purge: (self.work/'compose-fail').unlink()
            retry=self.run_uninstall(); self.assertEqual(retry.returncode,0,retry.stderr)
            self.assertTrue(default.is_dir())

    def test_r6_unsafe_explicit_and_conflict_for_purge_and_nonpurge(self):
        import plistlib
        self.use_real_daemon_installer()
        home=self.work/'home'; default=home/'.blerg-runner-daemon'; default.mkdir()
        name="custom'\"$ state"; (home/name).mkdir(); value='/work/home/'+name
        plist=home/'Library/LaunchAgents/dev.blerg.runner-daemon.plist'; plist.parent.mkdir(parents=True)
        for purge in (True, False):
            plist.write_bytes(plistlib.dumps({'Label':'dev.blerg.runner-daemon','EnvironmentVariables':{'BLERG_RUNNER_DAEMON_STATE_DIR':value}}))
            unquoted=self.run_uninstall(purge=purge)
            self.assertNotEqual(unquoted.returncode,0); self.assertIn('cannot safely record',unquoted.stderr)
            self.assertTrue(plist.exists()); self.assertTrue(default.is_dir())
            refused=self.run_uninstall(override='/work/home/different',purge=purge)
            self.assertNotEqual(refused.returncode,0)
            self.assertIn('/work/home/different',refused.stderr); self.assertIn(value,refused.stderr)
            self.assertTrue(plist.exists()); self.assertTrue(default.is_dir())
            first=self.run_uninstall(override=value,purge=purge)
            self.assertEqual(first.returncode,0,first.stderr); self.assertIn('again on a rerun',first.stderr)
            retry=self.run_uninstall(override=value,purge=purge)
            self.assertEqual(retry.returncode,0,retry.stderr); self.assertTrue(default.is_dir())

    def test_missing_state_appearing_after_compose_refuses(self):
        self.use_real_daemon_installer()
        env = self.work / 'repo/install/desktop/.env'; env.write_text('fixture=1\n')
        self.fake(self.work / 'fakebin/docker', 'printf "%s\\n" "$*" >> /work/logs/docker; case "$*" in "compose down "*) python3 -c "import os; os.mkdir(\x27/work/home/.blerg-runner-daemon\x27)";; esac; exit 0')
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(env.exists())
        self.assertTrue((self.work / 'home/.blerg-runner-daemon').is_dir())
        self.assertNotIn('rmi blerg-runner-sandbox:latest', (self.work / 'logs/docker').read_text())

    def test_missing_state_proof_refuses_a_reappeared_directory(self):
        self.run_helper('''import pathlib, state_symlink
state=pathlib.Path('/work/home/.blerg-runner-daemon')
state.mkdir()
try: state_symlink.prove_daemon_stopped(str(state), '501', True)
except ValueError: pass
else: raise AssertionError('reappeared state was accepted')
''')

    def test_plist_only_override_survives_failed_compose_and_rerun(self):
        import plistlib
        self.use_real_daemon_installer()
        home=self.work/'home'; default=home/'.blerg-runner-daemon'; default.mkdir()
        custom=home/'custom = state'; custom.mkdir()
        env=self.work/'repo/install/desktop/.env'; env.write_text('KEEP=first\nOTHER=second\n')
        plist=home/'Library/LaunchAgents/dev.blerg.runner-daemon.plist'; plist.parent.mkdir(parents=True)
        plist.write_bytes(plistlib.dumps({'Label':'dev.blerg.runner-daemon', 'EnvironmentVariables':{'BLERG_RUNNER_DAEMON_STATE_DIR':'/work/home/custom = state'}}))
        (self.work/'compose-fail').touch()
        first=self.run_uninstall(); self.assertNotEqual(first.returncode,0)
        self.assertIn('KEEP=first\nOTHER=second\n', env.read_text())
        self.assertIn("BLERG_RUNNER_DAEMON_STATE_DIR='/work/home/custom = state'", env.read_text())
        self.assertFalse(plist.exists()); (self.work/'compose-fail').unlink()
        second=self.run_uninstall(); self.assertEqual(second.returncode,0,second.stderr)
        self.assertTrue(default.is_dir()); self.assertTrue(custom.is_dir())

    def test_plist_only_override_survives_nonpurge_uninstall(self):
        import plistlib
        self.use_real_daemon_installer()
        home=self.work/'home'; (home/'.blerg-runner-daemon').mkdir(); (home/'custom = state').mkdir()
        plist=home/'Library/LaunchAgents/dev.blerg.runner-daemon.plist'; plist.parent.mkdir(parents=True)
        plist.write_bytes(plistlib.dumps({'Label':'dev.blerg.runner-daemon', 'EnvironmentVariables':{'BLERG_RUNNER_DAEMON_STATE_DIR':'/work/home/custom = state'}}))
        first=self.run_uninstall(purge=False); self.assertEqual(first.returncode,0,first.stderr)
        self.assertIn("BLERG_RUNNER_DAEMON_STATE_DIR='/work/home/custom = state'", (self.work/'repo/install/desktop/.env').read_text())

    def test_linux_purge_continues_when_compose_fails_or_is_absent(self):
        self.fake(self.work/'fakebin/uname', 'printf "Linux\\n"')
        for mode in ('failure', 'absent'):
            state=self.work/'home/.blerg-runner-daemon'; state.mkdir()
            env=self.work/'repo/install/desktop/.env'; env.write_text('fixture=1\n')
            if mode=='failure': (self.work/'compose-fail').touch()
            else:
                (self.work/'compose-fail').unlink()
                self.fake(self.work/'fakebin/docker', 'printf "%s\\n" "$*" >> /work/logs/docker; case "$*" in "compose version") exit 1;; esac; exit 0')
            result=self.run_uninstall(); self.assertEqual(result.returncode,0,result.stderr)
            self.assertFalse(state.exists()); self.assertFalse(env.exists())
            self.assertIn('Your repos folder and your engine logins are not touched.',result.stdout)

    def test_purge_preserves_state_and_env_when_compose_down_fails(self):
        state = self.work / "home/.blerg-runner-daemon"; state.mkdir()
        env_file = self.work / "repo/install/desktop/.env"; env_file.write_text("fixture=1\n")
        (self.work / "compose-fail").touch()
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(state.is_dir())
        self.assertTrue(env_file.is_file())
        self.assertIn("compose down", (self.work / "logs/docker").read_text())

    def test_stop_proof_requires_launchd_lock_and_process_clear(self):
        self.run_helper('''import fcntl, os, pathlib, state_symlink
home=pathlib.Path('/work/home'); state=home/'state'; lock=state/'agents/.lock'
state.mkdir(); state_symlink.prove_daemon_stopped(str(state), '501')
assert not lock.parent.exists(), 'probe created records directory'
lock.parent.mkdir(); state_symlink.prove_daemon_stopped(str(state), '501')
assert not lock.exists(), 'probe created lock file'
lock.touch(mode=0o600)
state_symlink.prove_daemon_stopped(str(state), '501')
def must_refuse(reason):
 try: state_symlink.prove_daemon_stopped(str(state), '501')
 except (ValueError,OSError): return
 raise AssertionError(reason + ' was accepted')
lock.unlink(); lock.symlink_to('/work/no-such-lock'); must_refuse('symlink lock'); lock.unlink()
lock.mkdir(); must_refuse('non-file lock'); lock.rmdir(); lock.touch(mode=0o600)
real_open=state_symlink.os.open
def denied(path, *args, **kwargs):
 if str(path)==str(state): raise PermissionError('fixture unreadable state')
 return real_open(path, *args, **kwargs)
state_symlink.os.open=denied; must_refuse('unreadable state'); state_symlink.os.open=real_open
pathlib.Path('/work/still-running').touch(); must_refuse('launchd service'); pathlib.Path('/work/still-running').unlink()
fd=os.open(lock,os.O_RDONLY); fcntl.flock(fd,fcntl.LOCK_EX|fcntl.LOCK_NB)
must_refuse('held records lock'); fcntl.flock(fd,fcntl.LOCK_UN); os.close(fd)
pathlib.Path('/work/running-daemon').touch(); must_refuse('daemon process'); pathlib.Path('/work/running-daemon').unlink()
pathlib.Path('/work/running-source').touch(); must_refuse('source daemon'); pathlib.Path('/work/running-source').unlink()
pathlib.Path('/work/running-go-binary').touch(); must_refuse('compiled go-run daemon'); pathlib.Path('/work/running-go-binary').unlink()
''')

    def test_changed_scripts_run_with_bash_32_if_installed(self):
        candidates = ("/bin/bash", "/usr/bin/bash", "/usr/bin/bash3", "/usr/bin/bash32", "/usr/local/bin/bash3", "/usr/local/bin/bash32")
        bash = next((p for p in candidates if os.path.isfile(p) and subprocess.run([p, "-c", 'case "$BASH_VERSION" in 3.2*) exit 0;; *) exit 1;; esac'], capture_output=True).returncode == 0), None)
        if bash is None:
            self.skipTest("not run here: Bash 3.2 is not installed")
        env = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin"}
        for script in ("/work/repo/install/desktop/uninstall.sh", "/work/repo/install/desktop/daemon/install.sh"):
            result = subprocess.run(isolation.namespace_command(self.launcher, self.jail, self.work, "", bash, script, "--help"), env=env, cwd=self.base, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("isolation-canary", (self.work / "logs/docker").read_text())

    def test_keep_images_omits_every_image_removal(self):
        (self.work / "home/.blerg-runner-daemon").mkdir()
        result = self.run_uninstall(extra=("--keep-images",))
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = (self.work / "logs/docker").read_text().splitlines()
        self.assertIn("isolation-canary", calls)
        downs = [call for call in calls if call.startswith("compose down ")]
        self.assertEqual(len(downs), 1)
        self.assertNotIn("--rmi", downs[0])
        self.assertFalse(any(call.startswith("rmi ") for call in calls))

    def test_purge_removes_matching_target_before_link(self):
        target = self.work / ("home/.blerg-runner-daemon-" + "a" * 32)
        target.mkdir(mode=0o700)
        alias = self.work / "home/.blerg-runner-daemon"
        alias.symlink_to(target.name)
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(target.exists())
        self.assertFalse(alias.is_symlink())
        self.assertIn("isolation-canary", (self.work / "logs/docker").read_text())

    def test_purge_preserves_other_matching_roots(self):
        target = self.work / ("home/.blerg-runner-daemon-" + "3" * 32); target.mkdir(mode=0o700)
        other = self.work / ("home/.blerg-runner-daemon-" + "4" * 32); other.mkdir(mode=0o700)
        alias = self.work / "home/.blerg-runner-daemon"; alias.symlink_to(target.name)
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(target.exists()); self.assertTrue(other.is_dir())
        self.assertIn("isolation-canary", (self.work / "logs/docker").read_text())

    def test_purge_refuses_foreign_link_without_destructive_calls(self):
        target = self.work / "home/unrelated"
        target.mkdir(mode=0o700)
        alias = self.work / "home/.blerg-runner-daemon"
        alias.symlink_to(target.name)
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(alias.is_symlink())
        self.assertTrue(target.is_dir())
        self.assertEqual((self.work / "logs/docker").read_text().splitlines(), ["isolation-canary"])
        self.assertFalse((self.work / "logs/rm").exists())

    def test_uninstall_refuses_when_daemon_cannot_stop(self):
        (self.work / "stop-fail").touch()
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual((self.work / "logs/docker").read_text().splitlines(), ["isolation-canary"])
        self.assertFalse((self.work / "logs/rm").exists())

    def test_nonpurge_uninstall_preserves_link_and_target(self):
        target = self.work / ("home/.blerg-runner-daemon-" + "1" * 32)
        target.mkdir(mode=0o700)
        alias = self.work / "home/.blerg-runner-daemon"; alias.symlink_to(target.name)
        result = self.run_uninstall(purge=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(alias.is_symlink()); self.assertTrue(target.is_dir())
        self.assertIn("isolation-canary", (self.work / "logs/docker").read_text())

    def test_dotenv_override_preserves_custom_and_default_state(self):
        custom = self.work / "home/custom"; custom.mkdir()
        default = self.work / "home/.blerg-runner-daemon"; default.mkdir()
        (self.work / "repo/install/desktop/.env").write_text('BLERG_RUNNER_DAEMON_STATE_DIR="/work/home/custom"\n')
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(custom.is_dir()); self.assertTrue(default.is_dir())
        self.assertIn("/work/home/custom", result.stdout)
        self.assertIn("isolation-canary", (self.work / "logs/docker").read_text())

    def test_explicit_override_preserves_both_state_paths(self):
        custom = self.work / "home/custom"
        default = self.work / "home/.blerg-runner-daemon"
        custom.mkdir(); default.mkdir()
        result = self.run_uninstall("/work/home/custom")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(custom.is_dir()); self.assertTrue(default.is_dir())
        self.assertIn("/work/home/custom", result.stdout)
        self.assertIn("isolation-canary", (self.work / "logs/docker").read_text())

    def test_dangling_matching_link_can_be_removed(self):
        alias = self.work / "home/.blerg-runner-daemon"
        alias.symlink_to(".blerg-runner-daemon-" + "b" * 32)
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(alias.is_symlink())
        self.assertIn("isolation-canary", (self.work / "logs/docker").read_text())

    def test_interrupted_purge_rerun_finishes_with_real_stop_proof(self):
        self.use_real_daemon_installer()
        alias = self.work / "home/.blerg-runner-daemon"
        alias.symlink_to(".blerg-runner-daemon-" + "b" * 32)
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(alias.is_symlink())

    def test_interrupted_purge_refuses_visible_manual_daemon(self):
        self.use_real_daemon_installer()
        alias = self.work / "home/.blerg-runner-daemon"
        alias.symlink_to(".blerg-runner-daemon-" + "b" * 32)
        (self.work / "running-daemon").touch()
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(alias.is_symlink())
        self.assertEqual((self.work / "logs/docker").read_text().splitlines(), ["isolation-canary"])

    def test_interrupted_purge_refuses_target_after_final_proof(self):
        self.run_helper('''import pathlib, state_symlink
home=pathlib.Path('/work/home'); target=home/('.blerg-runner-daemon-'+'7'*32)
alias=home/'.blerg-runner-daemon'; alias.symlink_to(target.name)
plan=state_symlink.purge_plan(str(home))
def proof(path, uid): target.mkdir(mode=0o700); (target/'keep').touch()
state_symlink.prove_daemon_stopped=proof
try: state_symlink.purge(plan, '501')
except (ValueError, OSError): pass
else: raise AssertionError('reappeared target accepted')
assert alias.is_symlink() and (target/'keep').exists()
''')

    def test_purge_refuses_nonprivate_target(self):
        target = self.work / ("home/.blerg-runner-daemon-" + "c" * 32)
        target.mkdir(mode=0o755); target.chmod(0o755)
        alias = self.work / "home/.blerg-runner-daemon"
        alias.symlink_to(target.name)
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(target.is_dir()); self.assertTrue(alias.is_symlink())
        self.assertEqual((self.work / "logs/docker").read_text().splitlines(), ["isolation-canary"])
        self.assertFalse((self.work / "logs/rm").exists())

    def test_purge_refuses_matching_name_that_is_itself_a_link(self):
        other = self.work / "home/other"
        other.mkdir()
        target = self.work / ("home/.blerg-runner-daemon-" + "d" * 32)
        target.symlink_to(other.name)
        alias = self.work / "home/.blerg-runner-daemon"
        alias.symlink_to(target.name)
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(other.is_dir()); self.assertTrue(alias.is_symlink())
        self.assertEqual((self.work / "logs/docker").read_text().splitlines(), ["isolation-canary"])
        self.assertFalse((self.work / "logs/rm").exists())

    def use_real_daemon_installer(self):
        desktop = self.work / "repo/install/desktop"
        shutil.copyfile(SOURCE / "daemon/install.sh", desktop / "daemon/install.sh")
        (desktop / "daemon/install.sh").chmod(0o700)
        for name in ("brand.sh", "hostcheck.sh"):
            shutil.copyfile(SOURCE / name, desktop / name)

    def test_uninstall_really_checks_launchd_before_docker(self):
        self.use_real_daemon_installer()
        (self.work / "home/.blerg-runner-daemon").mkdir()
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("print gui/501/dev.blerg.runner-daemon", (self.work / "logs/launchctl").read_text())
        self.assertIn("compose version", (self.work / "logs/docker").read_text())

    def test_uninstall_refuses_when_records_lock_is_held(self):
        import fcntl
        self.use_real_daemon_installer()
        state = self.work / "home/.blerg-runner-daemon"
        lock = state / "agents/.lock"; lock.parent.mkdir(parents=True); lock.touch()
        with lock.open("rb") as held:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(state.is_dir())
        self.assertEqual((self.work / "logs/docker").read_text().splitlines(), ["isolation-canary"])

    def test_purge_rechecks_daemon_after_compose(self):
        self.use_real_daemon_installer()
        state = self.work / "home/.blerg-runner-daemon"; state.mkdir()
        env_file = self.work / "repo/install/desktop/.env"; env_file.write_text("fixture=1\n")
        self.fake(self.work / "fakebin/docker", 'printf "%s\\n" "$*" >> /work/logs/docker; case "$*" in "compose down "*) : > /work/running-daemon;; esac; exit 0')
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue(state.is_dir())
        self.assertTrue(env_file.is_file())
        self.assertIn("compose down", (self.work / "logs/docker").read_text())

    def test_uninstall_holds_operation_lock_during_launchd_stop(self):
        self.use_real_daemon_installer()
        (self.work / "home/.blerg-runner-daemon").mkdir()
        self.fake(self.work / "fakebin/launchctl", '''
if [ "$1" = bootout ]; then
  [ -d /work/home/.blerg-runner-daemon.lock ]
  if python3 /work/repo/install/desktop/state_symlink.py --lock-acquire /work/home "$$" install 2>/work/logs/competitor; then exit 90; fi
  grep uninstall /work/logs/competitor >/dev/null
fi
case "$1:$2" in print:gui/501) exit 0;; print:gui/501/*) exit 113;; *) exit 0;; esac''')
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("uninstall", (self.work / "logs/competitor").read_text())
        self.assertFalse((self.work / "home/.blerg-runner-daemon.lock").exists())
        self.assertIn("isolation-canary", (self.work / "logs/docker").read_text())

    def test_running_daemon_refuses_before_destructive_calls(self):
        self.use_real_daemon_installer()
        (self.work / "still-running").touch()
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("print gui/501/dev.blerg.runner-daemon", (self.work / "logs/launchctl").read_text())
        self.assertEqual((self.work / "logs/docker").read_text().splitlines(), ["isolation-canary"])
        self.assertFalse((self.work / "logs/rm").exists())

    def test_indeterminate_launchd_refuses_before_destructive_calls(self):
        self.use_real_daemon_installer()
        (self.work / "home/.blerg-runner-daemon").mkdir()
        (self.work / "indeterminate").touch()
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue((self.work / "home/.blerg-runner-daemon").is_dir())
        self.assertGreaterEqual((self.work / "logs/launchctl").read_text().count('print gui/501/dev.blerg.runner-daemon'), 3)
        self.assertEqual((self.work / "logs/docker").read_text().splitlines(), ["isolation-canary"])
        self.assertFalse((self.work / "logs/rm").exists())

    def test_timed_out_launchd_refuses_before_destructive_calls(self):
        self.use_real_daemon_installer()
        (self.work / "home/.blerg-runner-daemon").mkdir()
        (self.work / "timed-out").touch()
        result = self.run_uninstall()
        self.assertNotEqual(result.returncode, 0)
        self.assertTrue((self.work / "home/.blerg-runner-daemon").is_dir())
        self.assertEqual((self.work / "logs/docker").read_text().splitlines(), ["isolation-canary"])

    def test_launchd_bootout_not_found_confirms_stop(self):
        self.use_real_daemon_installer()
        (self.work / "home/.blerg-runner-daemon").mkdir()
        (self.work / "bootout-absent").touch()
        result = self.run_uninstall()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse((self.work / "home/.blerg-runner-daemon").exists())
        self.assertIn("isolation-canary", (self.work / "logs/docker").read_text())
        self.assertIn("print gui/501/dev.blerg.runner-daemon", (self.work / "logs/launchctl").read_text())

    def test_purge_refuses_changed_link_identity(self):
        self.run_helper('''import os, pathlib, state_symlink
home = pathlib.Path('/work/home')
target = home / ('.blerg-runner-daemon-' + 'e'*32)
target.mkdir(mode=0o700)
alias = home / '.blerg-runner-daemon'
alias.symlink_to(target.name)
plan = state_symlink.purge_plan(str(home))
alias.rename(home / ".old-link"); alias.symlink_to(target.name)
try: state_symlink.purge(plan)
except ValueError: pass
else: raise AssertionError('changed link accepted')
assert target.is_dir() and alias.is_symlink()
''')

    def test_purge_refuses_changed_link_text(self):
        self.run_helper('''import os, pathlib, state_symlink
home=pathlib.Path('/work/home'); target=home/('.blerg-runner-daemon-'+'5'*32); target.mkdir(mode=0o700)
alias=home/'.blerg-runner-daemon'; alias.symlink_to(target.name)
plan=state_symlink.purge_plan(str(home)); real=state_symlink.os.readlink
def changed(path,*args,**kwargs):
 return '.blerg-runner-daemon-'+'4'*32 if str(path)==str(alias) else real(path,*args,**kwargs)
state_symlink.os.readlink=changed
try: state_symlink.purge(plan)
except ValueError: pass
else: raise AssertionError('changed link text accepted')
assert target.is_dir() and alias.is_symlink()
''')

    def test_purge_refuses_foreign_owned_target(self):
        self.run_helper('''import os, pathlib, state_symlink, types
home = pathlib.Path('/work/home')
target = home / ('.blerg-runner-daemon-' + 'f'*32)
target.mkdir(mode=0o700)
alias = home / '.blerg-runner-daemon'; alias.symlink_to(target.name)
real_lstat = os.lstat
def fake_lstat(path, *args, **kwargs):
 info = real_lstat(path, *args, **kwargs)
 if str(path) == str(target): return types.SimpleNamespace(st_mode=info.st_mode, st_uid=os.getuid()+1)
 return info
state_symlink.os.lstat = fake_lstat
try: state_symlink.purge_plan(str(home))
except ValueError: pass
else: raise AssertionError('foreign target accepted')
assert target.is_dir() and alias.is_symlink()
''')

    def test_purge_refuses_target_replaced_after_confirmation(self):
        self.run_helper('''import os, pathlib, state_symlink
home = pathlib.Path('/work/home')
target = home / ('.blerg-runner-daemon-' + '2'*32); target.mkdir(mode=0o700)
alias = home / '.blerg-runner-daemon'; alias.symlink_to(target.name)
plan = state_symlink.purge_plan(str(home))
target.rename(home / 'old-target'); target.mkdir(mode=0o700)
try: state_symlink.purge(plan)
except ValueError: pass
else: raise AssertionError('replacement target accepted')
assert target.is_dir() and alias.is_symlink()
''')

    def test_purge_preserves_link_if_target_reappears(self):
        self.run_helper('''import pathlib, state_symlink
home = pathlib.Path('/work/home')
target = home / ('.blerg-runner-daemon-' + '6'*32); target.mkdir(mode=0o700)
alias = home / '.blerg-runner-daemon'; alias.symlink_to(target.name)
plan = state_symlink.purge_plan(str(home))
real_rmtree = state_symlink.shutil.rmtree
def replace(path):
 real_rmtree(path); target.mkdir(mode=0o700); (target / 'keep').touch()
state_symlink.shutil.rmtree = replace
try: state_symlink.purge(plan)
except (ValueError, OSError): pass
else: raise AssertionError('replacement target accepted')
assert alias.is_symlink() and (target / 'keep').exists()
''')

    def test_purge_refuses_mount_inside_state(self):
        self.run_helper('''import pathlib, state_symlink
home=pathlib.Path('/work/home'); target=home/('.blerg-runner-daemon-'+'b'*32); target.mkdir(mode=0o700)
mount=target/'mounted'; mount.mkdir(); (mount/'keep').touch()
alias=home/'.blerg-runner-daemon'; alias.symlink_to(target.name)
plan=state_symlink.purge_plan(str(home)); real=state_symlink.os.path.ismount
state_symlink.os.path.ismount=lambda path: str(path)==str(mount) or real(path)
try: state_symlink.purge(plan)
except (ValueError,OSError): pass
else: raise AssertionError('nested mount accepted')
assert alias.is_symlink() and (mount/'keep').exists()
''')

    def test_purge_refuses_unverifiable_missing_target(self):
        self.run_helper('''import pathlib, state_symlink
home=pathlib.Path('/work/home'); target=home/('.blerg-runner-daemon-'+'0'*32)
alias=home/'.blerg-runner-daemon'; alias.symlink_to(target.name)
plan=state_symlink.purge_plan(str(home)); real=state_symlink.os.lstat
def denied(path, *args, **kwargs):
 if str(path)==str(target): raise PermissionError('fixture')
 return real(path,*args,**kwargs)
state_symlink.os.lstat=denied
try: state_symlink.purge(plan)
except OSError as error: assert str(target) in str(error) and 'rerun' in str(error)
else: raise AssertionError('unverifiable target accepted')
assert alias.is_symlink()
''')

    def test_purge_preserves_link_when_post_delete_check_errors(self):
        self.run_helper('''import pathlib, state_symlink
home=pathlib.Path('/work/home'); target=home/('.blerg-runner-daemon-'+'1'*32); target.mkdir(mode=0o700)
alias=home/'.blerg-runner-daemon'; alias.symlink_to(target.name)
plan=state_symlink.purge_plan(str(home)); real_rmtree=state_symlink.shutil.rmtree; real_lstat=state_symlink.os.lstat
def remove_and_deny(path):
 real_rmtree(path)
 def denied(name,*args,**kwargs):
  if str(name)==str(target): raise PermissionError('fixture')
  return real_lstat(name,*args,**kwargs)
 state_symlink.os.lstat=denied
state_symlink.shutil.rmtree=remove_and_deny
try: state_symlink.purge(plan)
except OSError as error: assert str(target) in str(error) and 'rerun' in str(error)
else: raise AssertionError('failed target verification accepted')
assert alias.is_symlink()
''')

    def test_partial_purge_leaves_target_and_link_for_retry(self):
        self.run_helper('''import pathlib, state_symlink
home = pathlib.Path('/work/home')
target = home / ('.blerg-runner-daemon-' + '7'*32); target.mkdir(mode=0o700)
alias = home / '.blerg-runner-daemon'; alias.symlink_to(target.name)
(target / 'first').touch(); (target / 'second').touch()
inode = target.stat().st_ino
plan = state_symlink.purge_plan(str(home))
real = state_symlink.shutil.rmtree
def interrupted(path):
 (target / 'first').unlink()
 raise PermissionError('fixture error')
state_symlink.shutil.rmtree = interrupted
try: state_symlink.purge(plan)
except OSError as error:
 assert str(target) in str(error) and 'rerun' in str(error)
else: raise AssertionError('partial removal reported success')
assert alias.is_symlink() and target.stat().st_ino == inode and (target / 'second').exists()
state_symlink.shutil.rmtree = real
state_symlink.purge(state_symlink.purge_plan(str(home)))
assert not alias.is_symlink() and not target.exists()
''')

    def test_killed_purge_leaves_target_and_link_for_retry(self):
        self.run_helper('''import pathlib, state_symlink, subprocess, sys
home = pathlib.Path('/work/home')
target = home / ('.blerg-runner-daemon-' + '8'*32); target.mkdir(mode=0o700)
alias = home / '.blerg-runner-daemon'; alias.symlink_to(target.name)
(target / 'first').touch(); (target / 'second').touch()
inode = target.stat().st_ino
script = """import os,pathlib,signal,state_symlink
home=pathlib.Path('/work/home'); target=home/('.blerg-runner-daemon-'+'8'*32)
real_unlink=os.unlink
def killed(path,*args,**kwargs):
 real_unlink(path,*args,**kwargs); os.kill(os.getpid(), signal.SIGKILL)
state_symlink.os.unlink=killed
state_symlink.purge(state_symlink.purge_plan(str(home)))
"""
result=subprocess.run([sys.executable, '-c', script], env={'PYTHONPATH':'/work/repo/install/desktop'})
assert result.returncode != 0 and alias.is_symlink() and target.stat().st_ino == inode and len(list(target.iterdir())) == 1
state_symlink.purge(state_symlink.purge_plan(str(home)))
assert not alias.is_symlink() and not target.exists()
''')

    def test_unreadable_subdirectory_leaves_link_for_retry(self):
        self.run_helper('''import os, pathlib, state_symlink, subprocess, sys
home = pathlib.Path('/work/home')
target = home / ('.blerg-runner-daemon-' + '9'*32); target.mkdir(mode=0o700)
alias = home / '.blerg-runner-daemon'; alias.symlink_to(target.name)
blocked=target/'blocked'; blocked.mkdir(); (blocked/'file').touch(); blocked.chmod(0)
inode=target.stat().st_ino
script="import state_symlink; state_symlink.purge(state_symlink.purge_plan('/work/home'))"
result=subprocess.run(['/usr/bin/setpriv','--bounding-set=-dac_override,-dac_read_search',sys.executable,'-c',script], env={'PYTHONPATH':'/work/repo/install/desktop'}, capture_output=True, text=True)
assert result.returncode != 0, result.stderr
assert str(target) in result.stderr and 'rerun' in result.stderr
assert alias.is_symlink() and target.stat().st_ino == inode
blocked.chmod(0o700)
state_symlink.purge(state_symlink.purge_plan(str(home)))
assert not alias.is_symlink() and not target.exists()
''')

    def test_purge_refuses_foreign_owned_home(self):
        self.run_helper('''import os, pathlib, state_symlink, types
home = pathlib.Path('/work/home')
real_stat = os.stat
def fake_stat(path, *args, **kwargs):
 info = real_stat(path, *args, **kwargs)
 if str(path) == str(home): return types.SimpleNamespace(st_mode=info.st_mode, st_uid=os.getuid()+1)
 return info
state_symlink.os.stat = fake_stat
try: state_symlink.purge_plan(str(home))
except ValueError: pass
else: raise AssertionError('foreign home accepted')
''')
