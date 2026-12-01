package daemon

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestSandboxRefreshWorkspaceCleanupOwnership(t *testing.T) {
	oldRun, oldOut := dockerRun, dockerOutput
	defer func() { dockerRun, dockerOutput = oldRun, oldOut }()
	id := strings.Repeat("a", 64)
	var removed []string
	dockerRun = func(args ...string) error { removed = append(removed, strings.Join(args, " ")); return nil }
	for _, tc := range []struct {
		label string
		want  int
	}{{"other", 0}, {"token", 1}} {
		dockerOutput = func(args ...string) ([]byte, error) { return []byte(id + " " + tc.label), nil }
		removed = nil
		removeHalfCreatedContainer("fixture", &LocalWorkspace{}, "token")
		if len(removed) != tc.want {
			t.Fatalf("label=%s removed=%v", tc.label, removed)
		}
	}
}

func TestSandboxRefreshSweepOwned(t *testing.T) {
	t.Setenv(DaemonStateDirEnv, t.TempDir())
	oldRun, oldOut := dockerRun, dockerOutput
	defer func() { dockerRun, dockerOutput = oldRun, oldOut }()
	own := sandboxOwner()
	name := "blerg-refresh-" + strings.Repeat("a", 32)
	foreign := "blerg-refresh-" + strings.Repeat("b", 32)
	active := "blerg-refresh-" + strings.Repeat("e", 32)
	sandboxRefreshActive.Lock()
	sandboxRefreshActive.names[active] = true
	sandboxRefreshActive.Unlock()
	defer func() {
		sandboxRefreshActive.Lock()
		delete(sandboxRefreshActive.names, active)
		sandboxRefreshActive.Unlock()
	}()
	dockerOutput = func(args ...string) ([]byte, error) {
		return []byte(strings.Repeat("c", 64) + "\t" + name + "\t" + own + "\tctx\n" + strings.Repeat("d", 64) + "\t" + foreign + "\tforeign\tctx\n" + strings.Repeat("f", 64) + "\t" + active + "\t" + own + "\tctx\n"), nil
	}
	var calls []string
	dockerRun = func(args ...string) error { calls = append(calls, strings.Join(args, " ")); return nil }
	sweepOrphanSandboxContainers(nil, nil)
	joined := strings.Join(calls, "\n")
	if !strings.Contains(joined, "--context ctx rm -f "+strings.Repeat("c", 64)) || strings.Contains(joined, strings.Repeat("d", 64)) || strings.Contains(joined, strings.Repeat("f", 64)) {
		t.Fatalf("removed=%q", joined)
	}
}

func TestSandboxNoAutomaticRefresh(t *testing.T) {
	oldRun, oldOut, oldOS := dockerRun, dockerOutput, sandboxOperatingSystem
	defer func() {
		dockerRun, dockerOutput, sandboxOperatingSystem = oldRun, oldOut, oldOS
		unregisterSandbox("no-refresh")
	}()
	sandboxOperatingSystem = "darwin"
	clone := sandboxTestClone(t, "no-refresh")
	dockerOutput = func(...string) ([]byte, error) { return nil, nil }
	attempts := 0
	dockerRun = func(args ...string) error {
		if len(args) > 0 && args[0] == "run" {
			attempts++
			var e *exec.ExitError
			if !errors.As(exec.Command("false").Run(), &e) {
				t.Fatal("expected exit error")
			}
			e.Stderr = []byte("docker: Error response from daemon: invalid mount config for type \"bind\": bind source path does not exist: /host_mnt" + clone + "\n\nRun 'docker run --help' for more information")
			return e
		}
		return nil
	}
	_, err := startSandboxContainer("no-refresh", clone, nil, sandboxCredential{}, SandboxOptions{})
	if attempts != 1 || err == nil || !strings.Contains(err.Error(), "restart Docker Desktop") {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
}

func TestSandboxMissingBindSourceFormat(t *testing.T) {
	const actual = "docker: Error response from daemon: invalid mount config for type \"bind\": bind source path does not exist: /host_mnt/example path"
	for _, tc := range []struct {
		text string
		want bool
	}{
		{actual, true},
		{actual + "\n\nRun 'docker run --help' for more information", true},
		{actual + "\nother error", false},
		{"permission denied: /host_mnt/example path", false},
		{"docker: Error response from daemon: invalid mount config for type \"bind\": bind source path does not exist: ", false},
	} {
		if got := sandboxMissingBindSource(tc.text); got != tc.want {
			t.Errorf("got %v want %v", got, tc.want)
		}
	}
}

func TestSandboxMissingBindHintIsMacOnly(t *testing.T) {
	oldRun, oldOut, oldOS := dockerRun, dockerOutput, sandboxOperatingSystem
	defer func() { dockerRun, dockerOutput, sandboxOperatingSystem = oldRun, oldOut, oldOS }()
	for _, tc := range []struct {
		platform, text string
		hint           bool
	}{
		{"linux", "docker: Error response from daemon: invalid mount config for type \"bind\": bind source path does not exist: /private/CANARY", false},
		{"darwin", "docker: Error response from daemon: permission denied", false},
		{"darwin", "docker: Error response from daemon: invalid mount config for type \"bind\": bind source path does not exist: /private/CANARY", true},
	} {
		t.Run(tc.platform+tc.text[:6], func(t *testing.T) {
			sandboxOperatingSystem = tc.platform
			clone := sandboxTestClone(t, "missing-hint")
			dockerOutput = func(...string) ([]byte, error) { return nil, nil }
			dockerRun = func(args ...string) error {
				if len(args) > 0 && args[0] == "run" {
					var e *exec.ExitError
					if !errors.As(exec.Command("false").Run(), &e) {
						t.Fatal("expected exit error")
					}
					e.Stderr = []byte(tc.text)
					return e
				}
				return nil
			}
			_, err := startSandboxContainer("missing-hint", clone, nil, sandboxCredential{}, SandboxOptions{})
			unregisterSandbox("missing-hint")
			if err == nil || strings.Contains(err.Error(), "restart Docker Desktop") != tc.hint || strings.Contains(err.Error(), "CANARY") {
				t.Fatalf("err=%v hint=%v", err, tc.hint)
			}
		})
	}
}
