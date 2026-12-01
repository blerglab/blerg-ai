package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/blerglab/blerg-ai/contracts/desktopupgrade"
)

func TestStateAliasUpgradePinsDefault(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, ".blerg-runner-daemon-"+strings.Repeat("d", 32))
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(home, ".blerg-runner-daemon")
	if err := os.Symlink(filepath.Base(target), alias); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "install/desktop"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv(DaemonStateDirEnv, alias)
	t.Setenv("BLERG_TEST_UPGRADE_CHILD", "1")
	t.Setenv("BLERG_TEST_EXPECTED_STATE", target)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if output, err := desktopupgrade.Executor(root, alias)(context.Background(), binary, "-test.run=^TestStateAliasUpgradePinsDefault$"); err != nil {
		detail, _ := os.ReadFile(filepath.Join(home, "child-result"))
		t.Fatalf("upgrade daemon did not pin its state: %v: %s: %s", err, output, detail)
	}
}

func TestStateAliasPinning(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, ".blerg-runner-daemon-"+strings.Repeat("a", 32))
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(home, ".blerg-runner-daemon")
	if err := os.Symlink(filepath.Base(target), alias); err != nil {
		t.Fatal(err)
	}
	got, err := resolveDefaultStateAlias(home)
	if err != nil || got != target {
		t.Fatalf("resolved state = %q, %v; want %q", got, err, target)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if got != target {
		t.Fatal("resolved state changed after unlink")
	}
}
func TestStateAliasRejectsForeignLink(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "other"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", filepath.Join(home, ".blerg-runner-daemon")); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveDefaultStateAlias(home); err == nil {
		t.Fatal("foreign state link accepted")
	}
}

func TestStateAliasChildEnvironment(t *testing.T) {
	const path = "/private/test-state"
	t.Setenv(DaemonStateDirEnv, path)
	host := strings.Join(sanitizedEnviron(), "\n")
	if !strings.Contains(host, DaemonStateDirEnv+"="+path) {
		t.Fatal("host child lost the state directory")
	}
	container := strings.Join(sandboxEnvArgs([]string{DaemonStateDirEnv + "=" + path}), " ")
	if strings.Contains(container, path) {
		t.Fatal("host state directory reached container")
	}
}

func TestStateAliasRejectsAccessibleTarget(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, ".blerg-runner-daemon-"+strings.Repeat("b", 32))
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(target), filepath.Join(home, ".blerg-runner-daemon")); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveDefaultStateAlias(home); err == nil {
		t.Fatal("non-private target accepted")
	}
}

func TestStateAliasRejectsNonDirectoryDefault(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".blerg-runner-daemon"), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveDefaultStateAlias(home); err == nil {
		t.Fatal("non-directory state accepted")
	}
}

func TestStateAliasSkillHomeSelection(t *testing.T) {
	home := "/Users/example"
	state := "/Users/example/.blerg-runner-daemon-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if got := agentSkillStateDir(home, home, state, false, "darwin"); got != state {
		t.Fatalf("desktop skill state = %q; want pinned %q", got, state)
	}
	custom := "/other/home"
	if got := agentSkillStateDir(custom, home, state, false, "darwin"); got != filepath.Join(custom, ".blerg-runner-daemon") {
		t.Fatalf("custom home redirected: %q", got)
	}
	if got := agentSkillStateDir(home, home, state, false, "linux"); got != filepath.Join(home, ".blerg-runner-daemon") {
		t.Fatalf("Linux home changed: %q", got)
	}
	if got := agentSkillStateDir(home, home, state, true, "darwin"); got != PodSkillStateDir(home) {
		t.Fatalf("pod skill home changed: %q", got)
	}
}

func TestStateAliasMissingRefused(t *testing.T) {
	if _, err := resolveDefaultStateAlias(t.TempDir()); err == nil {
		t.Fatal("missing alias accepted")
	}
}

func TestStateAliasPinnedSourcesSurviveLinkChange(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, ".blerg-runner-daemon-"+strings.Repeat("a", 32))
	other := filepath.Join(home, ".blerg-runner-daemon-"+strings.Repeat("b", 32))
	for _, p := range []string{target, other} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(home, ".blerg-runner-daemon")
	if err := os.Symlink(filepath.Base(target), alias); err != nil {
		t.Fatal(err)
	}
	pinned, err := resolveDefaultStateAlias(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(DaemonStateDirEnv, pinned)
	owner := sandboxOwner()
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(other), alias); err != nil {
		t.Fatal(err)
	}
	if got := sandboxCloneRoot(); got != filepath.Join(target, sandboxCloneDirName) {
		t.Fatalf("clone root changed: %q", got)
	}
	got, ok := sandboxHomePath("session")
	if !ok || !strings.HasPrefix(got, target+string(os.PathSeparator)) {
		t.Fatalf("sandbox home changed: %q", got)
	}
	if got := sandboxOwner(); got != owner {
		t.Fatal("sandbox owner changed after alias swap")
	}
}

func TestStateAliasLinuxDoesNotPin(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux behavior")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(DaemonStateDirEnv, "")
	if err := PinDesktopStateDir(); err != nil {
		t.Fatal(err)
	}
	if got := DaemonStateDir(); got != filepath.Join(home, ".blerg-runner-daemon") {
		t.Fatalf("Linux state changed: %q", got)
	}
	if got := os.Getenv(DaemonStateDirEnv); got != "" {
		t.Fatalf("Linux override set: %q", got)
	}
}
