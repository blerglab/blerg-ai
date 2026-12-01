#!/usr/bin/env python3
"""Isolated installer state-path checks; these tests never run uninstall."""
import os
import pathlib
import shutil
import subprocess
import tempfile
import unittest


class CredentialImportStateTest(unittest.TestCase):
    def test_import_receives_physical_default_on_macos(self):
        self.check_import(".blerg-runner-daemon-" + "a" * 32, True)

    def test_import_refuses_foreign_link_before_credential_reader(self):
        self.check_import("unrelated", False)

    def test_explicit_override_is_passed_unchanged(self):
        self.check_import("unrelated", True, override="/custom path/state")

    def test_linux_keeps_lexical_default(self):
        self.check_import("unrelated", True, platform="Linux")

    def test_import_refuses_existing_operation_lock(self):
        self.check_import(".blerg-runner-daemon-" + "a" * 32, False, locked=True)

    def test_import_can_share_owning_installer_lock(self):
        self.check_import(".blerg-runner-daemon-" + "a" * 32, True, inherited=True)

    def check_import(self, target_name, accepted, override="", platform="Darwin", locked=False, inherited=False):
        with tempfile.TemporaryDirectory(prefix="blerg-state-test-") as tmp:
            root = pathlib.Path(tmp)
            home = root / "home with spaces"
            home.mkdir()
            if locked:
                lock = home / ".blerg-runner-daemon.lock"; lock.mkdir()
                (lock / "owner").write_text('{"pid": 2147483647, "kind": "purge"}')
            target = home / target_name
            target.mkdir(mode=0o700)
            (home / ".blerg-runner-daemon").symlink_to(target.name)
            fixture = root / "desktop"
            (fixture / "daemon").mkdir(parents=True)
            source = pathlib.Path(__file__).parent
            for name in ("brand.sh", "hostcheck.sh"):
                shutil.copyfile(source / name, fixture / name)
            shutil.copyfile(source / "daemon/install.sh", fixture / "daemon/install.sh")
            helper = source / "state_symlink.py"
            if helper.exists():
                shutil.copyfile(helper, fixture / "state_symlink.py")
            fakebin = root / "fakebin"
            fakebin.mkdir()
            for name, body in {
                "dirname": 'p=${1%/*}; printf "%s\\n" "${p:-.}"',
                "uname": 'printf "%s\\n" "$TEST_PLATFORM"',
                "python3": 'case "$1" in */state_symlink.py) exec /usr/bin/python3 "$@";; esac; if [ "$TEST_PLATFORM" = Darwin ]; then [ -f "$HOME/.blerg-runner-daemon.lock/owner" ] || exit 91; helper="${1%/*}/../state_symlink.py"; if /usr/bin/python3 "$helper" --lock-acquire "$HOME" "$$" purge >/dev/null 2>&1; then exit 92; fi; fi; printf "%s\\n" "$@" > "$CALL_LOG"',
            }.items():
                path = fakebin / name
                path.write_text("#!/bin/sh\n" + body + "\n")
                path.chmod(0o700)
            log = root / "python-calls"
            env = {"HOME": str(home), "PATH": str(fakebin), "CALL_LOG": str(log), "TMPDIR": str(root), "TEST_PLATFORM": platform}
            if inherited:
                import sys
                acquired = subprocess.run([sys.executable, str(fixture / 'state_symlink.py'), '--lock-acquire', str(home), str(os.getpid()), 'install'], env=env, capture_output=True, text=True)
                self.assertEqual(acquired.returncode, 0, acquired.stderr)
                env['BLERG_STATE_OPERATION_OWNER'] = str(os.getpid())
                env['BLERG_STATE_OPERATION_KIND'] = 'install'
            if override:
                env["BLERG_RUNNER_DAEMON_STATE_DIR"] = override
            result = subprocess.run(["/bin/bash", str(fixture / "daemon/install.sh"), "import-credential", str(root / "credential")],
                                    cwd=root, env=env, capture_output=True, text=True)
            if accepted:
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertTrue(log.exists(), "credential reader fake was not called")
                expected = override or (str(target) if platform == "Darwin" else str(home / ".blerg-runner-daemon"))
                self.assertEqual(log.read_text().splitlines()[-1], expected)
                if inherited:
                    self.assertTrue((home / '.blerg-runner-daemon.lock/owner').is_file())
            else:
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(log.exists(), "credential reader ran for an invalid link")


class StatePreparationTest(unittest.TestCase):
    def setUp(self):
        import importlib.util
        self.tmp = tempfile.TemporaryDirectory(prefix="blerg-state-prepare-")
        self.addCleanup(self.tmp.cleanup)
        self.home = pathlib.Path(self.tmp.name) / "home with spaces"
        self.home.mkdir()
        spec = importlib.util.spec_from_file_location("state_symlink", pathlib.Path(__file__).parent / "state_symlink.py")
        self.module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.module)
        self.alias = self.home / ".blerg-runner-daemon"

    def test_fresh_creates_private_target_and_relative_link(self):
        target = pathlib.Path(self.module.prepare(str(self.home)))
        self.assertTrue(self.alias.is_symlink())
        self.assertEqual(os.readlink(self.alias), target.name)
        self.assertEqual(target.parent, self.home)
        self.assertRegex(target.name, r"^\.blerg-runner-daemon-[0-9a-f]{32}$")
        self.assertEqual(target.stat().st_mode & 0o777, 0o700)

    def test_invalid_alias_error_names_path_and_inspection_command(self):
        self.alias.write_text('invalid')
        with self.assertRaises(ValueError) as error:
            self.module.resolve(str(self.home))
        self.assertIn(str(self.alias), str(error.exception))
        self.assertIn('ls -ld', str(error.exception))

    def test_purge_respects_explicit_launchd_state(self):
        import plistlib
        self.alias.mkdir()
        plist = self.home / 'Library/LaunchAgents/dev.blerg.runner-daemon.plist'
        plist.parent.mkdir(parents=True)
        plist.write_bytes(plistlib.dumps({'Label': 'dev.blerg.runner-daemon', 'EnvironmentVariables': {'BLERG_RUNNER_DAEMON_STATE_DIR': '/explicit state'}}))
        plan = self.module.purge_plan(str(self.home))
        self.assertEqual(plan['kind'], 'override')
        self.assertEqual(plan['target'], '/explicit state')

    def test_r6_plist_explicit_conflict_and_unquotable_value(self):
        import contextlib, io, plistlib
        plist=self.home/'Library/LaunchAgents/dev.blerg.runner-daemon.plist'; plist.parent.mkdir(parents=True)
        value="/a'\"$b"
        plist.write_bytes(plistlib.dumps({'Label':'dev.blerg.runner-daemon','EnvironmentVariables':{'BLERG_RUNNER_DAEMON_STATE_DIR':value}}))
        env=self.home/'.env'; plan=self.module.purge_plan(str(self.home))
        with self.assertRaisesRegex(ValueError, 'different') as error:
            self.module.persist_plist_override(plan,str(self.home),str(env),'/different')
        self.assertIn(value,str(error.exception)); self.assertIn('/different',str(error.exception))
        with self.assertRaises(ValueError):
            self.module.persist_plist_override(plan,str(self.home),str(env),'')
        warning=io.StringIO()
        with contextlib.redirect_stderr(warning):
            self.module.persist_plist_override(plan,str(self.home),str(env),value)
        self.assertIn('rerun',warning.getvalue()); self.assertFalse(env.exists())

    def test_r6_missing_override_walk_refuses_symlink_and_permission(self):
        from unittest import mock
        link=self.home/'link'; link.symlink_to(self.home, target_is_directory=True)
        with self.assertRaises((ValueError,OSError)):
            self.module.verify_missing_state(str(link/'missing'/'state'), True)
        real_open=self.module.os.open
        def denied(path,*args,**kwargs):
            if path == self.home.name: raise PermissionError('fixture')
            return real_open(path,*args,**kwargs)
        with mock.patch.object(self.module.os,'open',side_effect=denied):
            with self.assertRaises(PermissionError):
                self.module.verify_missing_state(str(self.home/'missing'/'state'), True)

    def test_r6_override_inspection_error_is_actionable(self):
        from unittest import mock
        state=str(self.home/'volume'/'state'); real=self.module.os.lstat
        def denied(path,*args,**kwargs):
            if str(path)==state: raise PermissionError('fixture denied')
            return real(path,*args,**kwargs)
        with mock.patch.object(self.module.os,'lstat',side_effect=denied):
            with self.assertRaises(ValueError) as error:
                self.module.purge_plan(str(self.home),state)
        self.assertIn(state,str(error.exception)); self.assertIn('reconnect',str(error.exception))
        self.assertIn('.env',str(error.exception)); self.assertNotIn('close the daemon',str(error.exception))

    def test_r6_override_proof_permission_message_is_actionable(self):
        from types import SimpleNamespace
        from unittest import mock
        state=str(self.home/'volume'/'state')
        with mock.patch.object(self.module.subprocess,'run',return_value=SimpleNamespace(returncode=113)), \
             mock.patch.object(self.module.os,'open',side_effect=PermissionError('fixture denied')):
            with self.assertRaises(ValueError) as error:
                self.module.prove_daemon_stopped(state,'501',True,True)
        self.assertIn(state,str(error.exception)); self.assertIn('reconnect',str(error.exception))
        self.assertIn('.env',str(error.exception)); self.assertNotIn('close the daemon',str(error.exception))

    def test_purge_rejects_dangling_env_link(self):
        env = self.home / '.env'; env.symlink_to('missing')
        with self.assertRaisesRegex(ValueError, 'env'):
            self.module.purge_plan(str(self.home), env_file=str(env))

    def test_missing_override_does_not_follow_dangling_link(self):
        custom = self.home / 'custom'; custom.symlink_to('missing')
        with self.assertRaises(ValueError) as error:
            self.module.purge_plan(str(self.home), str(custom))
        self.assertIn('reconnect',str(error.exception)); self.assertIn('.env',str(error.exception))

    def test_quoted_env_override_preserves_trailing_quote_character(self):
        env=self.home/'.env'; env.write_text('BLERG_RUNNER_DAEMON_STATE_DIR="/some/path\x27"\n')
        self.assertEqual(self.module.purge_plan(str(self.home), env_file=str(env))['target'], "/some/path'")

    def test_purge_treats_default_launchd_value_as_default(self):
        import plistlib
        self.alias.mkdir()
        plist = self.home / 'Library/LaunchAgents/dev.blerg.runner-daemon.plist'
        plist.parent.mkdir(parents=True)
        plist.write_bytes(plistlib.dumps({'Label': 'dev.blerg.runner-daemon', 'EnvironmentVariables': {'BLERG_RUNNER_DAEMON_STATE_DIR': str(self.alias)}}))
        self.assertEqual(self.module.purge_plan(str(self.home))['kind'], 'directory')

    def test_launchd_wait_polls_until_label_is_absent(self):
        from types import SimpleNamespace
        from unittest import mock
        outcomes = iter([0, 0, 113])
        with mock.patch.object(self.module.subprocess, 'run', side_effect=lambda *a, **kw: SimpleNamespace(returncode=next(outcomes))) as run, \
             mock.patch.object(self.module.time, 'sleep'), \
             mock.patch.object(self.module.time, 'monotonic', side_effect=[0, 1, 2]):
            self.module.wait_for_launchd_stop('501', str(self.home / 'missing.plist'))
        self.assertEqual(run.call_count, 3)

    def test_launchd_wait_requires_at_least_twenty_seconds(self):
        import plistlib
        from types import SimpleNamespace
        from unittest import mock
        plist = self.home / 'service.plist'; plist.write_bytes(plistlib.dumps({'Label': 'dev.blerg.runner-daemon', 'ExitTimeOut': 1}))
        with mock.patch.object(self.module.subprocess, 'run', return_value=SimpleNamespace(returncode=1)) as run, \
             mock.patch.object(self.module.time, 'sleep'), \
             mock.patch.object(self.module.time, 'monotonic', side_effect=[0, 5, 15, 20]):
            with self.assertRaisesRegex(ValueError, 'told to stop'):
                self.module.wait_for_launchd_stop('501', str(plist))
        self.assertEqual(run.call_count, 3)

    def test_launchd_wait_refuses_a_different_label(self):
        import plistlib
        from types import SimpleNamespace
        from unittest import mock
        plist = self.home / 'service.plist'; plist.write_bytes(plistlib.dumps({'Label': 'another.service'}))
        with mock.patch.object(self.module.subprocess, 'run', return_value=SimpleNamespace(returncode=113)) as run:
            with self.assertRaisesRegex(ValueError, 'label'):
                self.module.wait_for_launchd_stop('501', str(plist))
        self.assertEqual(run.call_args.args[0], ['launchctl', 'print', 'gui/501/dev.blerg.runner-daemon'])

    def test_home_with_symlinked_ancestor(self):
        parent = self.home.parent / "alias-parent"
        parent.symlink_to(self.home.parent, target_is_directory=True)
        through_link = parent / self.home.name
        target = pathlib.Path(self.module.prepare(str(through_link)))
        self.assertEqual(target.parent, self.home)
        self.assertEqual(os.readlink(self.alias), target.name)

    def test_existing_directory_is_unchanged(self):
        self.alias.mkdir()
        self.assertEqual(self.module.prepare(str(self.home)), str(self.alias))
        self.assertFalse(self.alias.is_symlink())

    def test_matching_link_is_reused(self):
        target = self.home / (".blerg-runner-daemon-" + "1" * 32)
        target.mkdir(mode=0o700)
        self.alias.symlink_to(target.name)
        self.assertEqual(self.module.prepare(str(self.home)), str(target))

    def test_failed_dangling_repair_preserves_old_link(self):
        from unittest import mock
        old = ".blerg-runner-daemon-" + "4" * 32
        self.alias.symlink_to(old)
        with mock.patch.object(self.module.os, "rename", side_effect=OSError("fixture failure")):
            with self.assertRaises(OSError):
                self.module.prepare(str(self.home))
        self.assertEqual(os.readlink(self.alias), old)

    def test_matching_dangling_link_is_replaced(self):
        old = ".blerg-runner-daemon-" + "2" * 32
        self.alias.symlink_to(old)
        target = pathlib.Path(self.module.prepare(str(self.home)))
        self.assertNotEqual(target.name, old)
        self.assertEqual(os.readlink(self.alias), target.name)
        self.assertTrue(target.is_dir())

    def test_random_name_collision_refuses_existing_directory(self):
        from unittest import mock
        existing = self.home / (".blerg-runner-daemon-" + "5" * 32)
        existing.mkdir(mode=0o700)
        sentinel = existing / "sentinel"
        sentinel.write_text("keep")
        with mock.patch.object(self.module.secrets, "token_hex", return_value="5" * 32):
            with self.assertRaises(FileExistsError):
                self.module.prepare(str(self.home))
        self.assertEqual(sentinel.read_text(), "keep")
        self.assertFalse(self.alias.is_symlink())

    def test_existing_file_is_refused(self):
        self.alias.write_text("not a directory")
        with self.assertRaises(ValueError):
            self.module.prepare(str(self.home))
        self.assertEqual(self.alias.read_text(), "not a directory")

    def test_foreign_link_is_refused_without_modification(self):
        self.alias.symlink_to("elsewhere")
        with self.assertRaises(ValueError):
            self.module.prepare(str(self.home))
        self.assertEqual(os.readlink(self.alias), "elsewhere")

    def test_orphans_are_reported_and_left_in_place(self):
        import contextlib
        import io
        orphan = self.home / (".blerg-runner-daemon-" + "3" * 32)
        orphan.mkdir(mode=0o700)
        output = io.StringIO()
        with contextlib.redirect_stderr(output):
            self.module.prepare(str(self.home))
        self.assertTrue(orphan.is_dir())
        self.assertIn(orphan.name, output.getvalue())
        self.assertIn("ln -s", output.getvalue())

class OperationLockTest(unittest.TestCase):
    def test_incomplete_lock_names_manual_recovery(self):
        import sys
        with tempfile.TemporaryDirectory(prefix="blerg-incomplete-lock-") as tmp:
            home = pathlib.Path(tmp); lock = home / ".blerg-runner-daemon.lock"; lock.mkdir()
            helper = pathlib.Path(__file__).parent / "state_symlink.py"
            result = subprocess.run([sys.executable, str(helper), "--lock-acquire", str(home), str(os.getpid()), "install"], text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(str(lock), result.stderr)
            self.assertIn('ps -u', result.stderr)
            self.assertIn('rm -r --', result.stderr)
            self.assertTrue(lock.is_dir())
    def test_dead_owner_is_not_taken_over(self):
        import sys
        with tempfile.TemporaryDirectory(prefix="blerg-stale-lock-") as tmp:
            home = pathlib.Path(tmp); lock = home / ".blerg-runner-daemon.lock"; lock.mkdir()
            (lock / "owner").write_text('{"pid": 2147483647, "kind": "purge"}')
            helper = pathlib.Path(__file__).parent / "state_symlink.py"
            result = subprocess.run([sys.executable, str(helper), "--lock-acquire", str(home), str(os.getpid()), "install"], text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("2147483647", result.stderr)
            self.assertIn("purge", result.stderr)
            self.assertIn(str(lock), result.stderr)
            self.assertIn("2147483647", (lock / "owner").read_text())

    def test_second_operation_refuses_with_owner(self):
        import sys
        with tempfile.TemporaryDirectory(prefix="blerg-operation-") as tmp:
            home = pathlib.Path(tmp); helper = pathlib.Path(__file__).parent / "state_symlink.py"
            args = [sys.executable, str(helper), "--lock-acquire", str(home), str(os.getpid()), "install"]
            first = subprocess.run(args, text=True, capture_output=True)
            self.assertEqual(first.returncode, 0, first.stderr)
            second = subprocess.run(args, text=True, capture_output=True)
            self.assertNotEqual(second.returncode, 0)
            self.assertIn("install", second.stderr)
            self.assertIn(str(os.getpid()), second.stderr)
            self.assertIn("started", second.stderr)
            self.assertNotIn("started unknown", second.stderr)
            release = subprocess.run([sys.executable, str(helper), "--lock-release", str(home), str(os.getpid())], text=True, capture_output=True)
            self.assertEqual(release.returncode, 0, release.stderr)


class ManualEnrollmentTest(unittest.TestCase):
    def test_enrollment_keeps_lock_while_child_is_running(self):
        import select
        import sys
        with tempfile.TemporaryDirectory(prefix="blerg-enroll-barrier-") as tmp:
            root = pathlib.Path(tmp); home = root / "home"; home.mkdir()
            fake = root / "enroll.py"; fake.write_text("import sys\nprint('ready',flush=True)\nsys.stdin.read(1)\n")
            helper = pathlib.Path(__file__).parent / "state_symlink.py"
            env = {"HOME": str(home), "PATH": ""}
            child = subprocess.Popen([sys.executable, str(helper), "--manual-enroll", str(home), str(fake), str(root / "env"), "ws://fixture"], env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            try:
                ready, _, _ = select.select([child.stdout], [], [], 10)
                self.assertTrue(ready, "enrollment child did not reach its barrier")
                self.assertEqual(child.stdout.readline().strip(), "ready")
                other = subprocess.run([sys.executable, str(helper), "--lock-acquire", str(home), str(os.getpid()), "purge"], env=env, text=True, capture_output=True)
                self.assertNotEqual(other.returncode, 0)
                self.assertIn("enrollment", other.stderr)
                child.stdin.write("x"); child.stdin.flush()
                self.assertEqual(child.wait(timeout=10), 0)
                self.assertFalse((home / ".blerg-runner-daemon.lock").exists())
            finally:
                if child.poll() is None:
                    child.kill(); child.wait()
                child.stdin.close(); child.stdout.close(); child.stderr.close()

    def test_manual_enrollment_honors_explicit_state(self):
        import sys
        with tempfile.TemporaryDirectory(prefix="blerg-enroll-explicit-") as tmp:
            root = pathlib.Path(tmp); home = root / "home"; home.mkdir()
            fake = root / "enroll.py"; log = root / "call"; state = root / "explicit state"
            fake.write_text("import os,pathlib,sys\nassert (pathlib.Path(os.environ['HOME']) / '.blerg-runner-daemon.lock/owner').is_file()\npathlib.Path(sys.argv[1]).write_text(sys.argv[2])\n")
            helper = pathlib.Path(__file__).parent / "state_symlink.py"
            result = subprocess.run([sys.executable, str(helper), "--manual-enroll", str(home), str(fake), str(log), "ws://fixture", str(state)], env={"HOME": str(home), "PATH": ""}, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(log.read_text(), str(state))
            self.assertFalse((home / ".blerg-runner-daemon").exists())
            self.assertFalse((home / ".blerg-runner-daemon.lock").exists())
    def test_manual_enrollment_refuses_existing_lock(self):
        import sys
        with tempfile.TemporaryDirectory(prefix="blerg-enroll-locked-") as tmp:
            root = pathlib.Path(tmp); home = root / "home"; home.mkdir()
            lock = home / ".blerg-runner-daemon.lock"; lock.mkdir()
            (lock / "owner").write_text('{"pid": 2147483647, "kind": "purge"}')
            fake = root / "enroll.py"; log = root / "call"
            fake.write_text("import pathlib,sys\npathlib.Path(sys.argv[1]).touch()\n")
            helper = pathlib.Path(__file__).parent / "state_symlink.py"
            result = subprocess.run([sys.executable, str(helper), "--manual-enroll", str(home), str(fake), str(log), "ws://fixture"], env={"HOME": str(home), "PATH": ""}, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(log.exists())
    def test_manual_enrollment_uses_prepared_physical_state(self):
        import sys
        with tempfile.TemporaryDirectory(prefix="blerg-manual-enroll-") as tmp:
            root = pathlib.Path(tmp); home = root / "home"; home.mkdir()
            fake = root / "enroll.py"
            log = root / "call"
            fake.write_text("import pathlib,sys\npathlib.Path(sys.argv[1]).write_text(sys.argv[2])\n")
            helper = pathlib.Path(__file__).parent / "state_symlink.py"
            result = subprocess.run([sys.executable, str(helper), "--manual-enroll", str(home), str(fake), str(log), "ws://fixture"], env={"HOME": str(home), "PATH": ""}, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            alias = home / ".blerg-runner-daemon"
            self.assertTrue(alias.is_symlink())
            self.assertEqual(pathlib.Path(log.read_text()), alias.resolve())

    def test_invalid_link_stops_before_manual_enrollment(self):
        import sys
        with tempfile.TemporaryDirectory(prefix="blerg-manual-refuse-") as tmp:
            root = pathlib.Path(tmp); home = root / "home"; home.mkdir()
            (home / ".blerg-runner-daemon").symlink_to("elsewhere")
            log = root / "call"; fake = root / "enroll.py"
            fake.write_text("import pathlib,sys\npathlib.Path(sys.argv[1]).touch()\n")
            helper = pathlib.Path(__file__).parent / "state_symlink.py"
            result = subprocess.run([sys.executable, str(helper), "--manual-enroll", str(home), str(fake), str(log), "ws://fixture"], env={"HOME": str(home), "PATH": ""}, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(log.exists())


class FreshInstallerTest(unittest.TestCase):
    def test_upgrade_refuses_existing_operation_lock(self):
        with tempfile.TemporaryDirectory(prefix="blerg-upgrade-locked-") as tmp:
            root = pathlib.Path(tmp); home = root / "home"; home.mkdir()
            lock = home / ".blerg-runner-daemon.lock"; lock.mkdir()
            (lock / "owner").write_text('{"pid": 2147483647, "kind": "purge"}')
            desktop = root / "repo/install/desktop"; desktop.mkdir(parents=True)
            source = pathlib.Path(__file__).parent
            for name in ("state_symlink.py", "upgrade.sh"):
                shutil.copyfile(source / name, desktop / name)
            fakebin = root / "fakebin"; fakebin.mkdir()
            for name, body in {"dirname": 'p=${1%/*}; printf "%s\\n" "${p:-.}"', "uname": 'printf "Darwin\\n"', "python3": 'exec /usr/bin/python3 "$@"', "git": 'printf "%s\\n" "$FIXTURE_ROOT"'}.items():
                f = fakebin / name; f.write_text("#!/bin/sh\n" + body + "\n"); f.chmod(0o700)
            result = subprocess.run(["/bin/bash", str(desktop / "upgrade.sh")], env={"HOME": str(home), "PATH": str(fakebin), "FIXTURE_ROOT": str(root / "repo")}, cwd=root, text=True, capture_output=True, timeout=10)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("operation lock", result.stderr)

    def test_desktop_install_refuses_lock_before_changing_env(self):
        with tempfile.TemporaryDirectory(prefix="blerg-up-locked-") as tmp:
            root = pathlib.Path(tmp); home = root / "home"; home.mkdir()
            lock = home / ".blerg-runner-daemon.lock"; lock.mkdir()
            (lock / "owner").write_text('{"pid": 2147483647, "kind": "purge"}')
            desktop = root / "desktop"; desktop.mkdir()
            source = pathlib.Path(__file__).parent
            for name in ("brand.sh", "hostcheck.sh", "state_symlink.py", "blerg-up.sh"):
                shutil.copyfile(source / name, desktop / name)
            env_file = desktop / ".env"; env_file.write_text("fixture=1\n"); env_file.chmod(0o644)
            fakebin = root / "fakebin"; fakebin.mkdir()
            for name, body in {"dirname": 'p=${1%/*}; printf "%s\\n" "${p:-.}"', "uname": 'printf "Darwin\\n"', "id": 'printf "501\\n"', "python3": 'exec /usr/bin/python3 "$@"', "chmod": 'exec /usr/bin/chmod "$@"'}.items():
                f = fakebin / name; f.write_text("#!/bin/sh\n" + body + "\n"); f.chmod(0o700)
            result = subprocess.run(["/bin/bash", str(desktop / "blerg-up.sh"), "--no-open", "--no-daemon"], env={"HOME": str(home), "PATH": str(fakebin)}, cwd=root, text=True, capture_output=True, timeout=10)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("operation lock", result.stderr)
            self.assertEqual(env_file.stat().st_mode & 0o777, 0o644)

    def test_refresh_refuses_existing_operation_lock(self):
        with tempfile.TemporaryDirectory(prefix="blerg-refresh-locked-") as tmp:
            root = pathlib.Path(tmp); home = root / "home"; home.mkdir()
            lock = home / ".blerg-runner-daemon.lock"; lock.mkdir()
            (lock / "owner").write_text('{"pid": 2147483647, "kind": "purge"}')
            desktop = root / "repo/install/desktop"; (desktop / "daemon").mkdir(parents=True)
            source = pathlib.Path(__file__).parent
            for name in ("brand.sh", "hostcheck.sh", "state_symlink.py"):
                shutil.copyfile(source / name, desktop / name)
            shutil.copyfile(source / "daemon/install.sh", desktop / "daemon/install.sh")
            fakebin = root / "fakebin"; fakebin.mkdir()
            for name, body in {"dirname": 'p=${1%/*}; printf "%s\\n" "${p:-.}"', "uname": 'printf "Darwin\\n"', "python3": 'exec /usr/bin/python3 "$@"'}.items():
                f = fakebin / name; f.write_text("#!/bin/sh\n" + body + "\n"); f.chmod(0o700)
            result = subprocess.run(["/bin/bash", str(desktop / "daemon/install.sh"), "refresh-path"], env={"HOME": str(home), "PATH": str(fakebin)}, cwd=root, text=True, capture_output=True, timeout=10)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("operation lock", result.stderr)

    def run_installer(self, platform, override=""):
        with tempfile.TemporaryDirectory(prefix="blerg-install-start-") as tmp:
            root = pathlib.Path(tmp); home = root / "home"; home.mkdir()
            desktop = root / "repo/install/desktop"; (desktop / "daemon").mkdir(parents=True)
            source = pathlib.Path(__file__).parent
            for name in ("brand.sh", "hostcheck.sh", "state_symlink.py"):
                shutil.copyfile(source / name, desktop / name)
            shutil.copyfile(source / "daemon/install.sh", desktop / "daemon/install.sh")
            fakebin = root / "fakebin"; fakebin.mkdir()
            for name, body in {
                "dirname": 'p=${1%/*}; printf "%s\\n" "${p:-.}"',
                "uname": 'printf "%s\\n" "$TEST_PLATFORM"',
                "id": 'printf "501\\n"',
                "grep": 'exec /usr/bin/grep "$@"',
                "head": 'exec /usr/bin/head "$@"',
                "cut": 'exec /usr/bin/cut "$@"',
                "python3": 'exec /usr/bin/python3 "$@"',
            }.items():
                f = fakebin / name; f.write_text("#!/bin/sh\n" + body + "\n"); f.chmod(0o700)
            env = {"HOME": str(home), "PATH": str(fakebin), "TEST_PLATFORM": platform, "TMPDIR": str(root)}
            if override: env["BLERG_RUNNER_DAEMON_STATE_DIR"] = override
            result = subprocess.run(["/bin/bash", str(desktop / "daemon/install.sh"), "install", "--yes"],
                                    env=env, cwd=root, text=True, capture_output=True, timeout=10)
            alias = home / ".blerg-runner-daemon"
            return alias.is_symlink(), alias.exists(), result

    def test_fresh_macos_selects_alias_before_later_setup(self):
        is_link, exists, result = self.run_installer("Darwin")
        self.assertTrue(is_link and exists, result.stderr)

    def test_explicit_override_does_not_touch_default(self):
        is_link, exists, result = self.run_installer("Darwin", "/custom/state")
        self.assertFalse(is_link or exists, result.stderr)

    def test_linux_does_not_create_default_alias(self):
        is_link, _, result = self.run_installer("Linux")
        self.assertFalse(is_link, result.stderr)


class ManualEnrollmentInstructionsTest(unittest.TestCase):
    def test_manual_enrollment_prepares_and_uses_resolved_state(self):
        source = (pathlib.Path(__file__).parent / "blerg-up.sh").read_text()
        manual = source.split('# Enrollment stores a private person credential;', 1)[1]
        manual = manual.split("STEP\n", 1)[0]
        self.assertIn('state_symlink.py', manual)
        self.assertIn('--manual-enroll', manual)
        self.assertIn('BLERG_RUNNER_DAEMON_STATE_DIR', manual)


if __name__ == "__main__":
    unittest.main()
