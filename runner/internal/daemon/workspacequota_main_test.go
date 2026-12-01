package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuotaKeeperDoesNotMountCloneRoot(t *testing.T) {
	args := quotaKeeperArgs(workspaceRemoteRecord{Token: "test", Context: "test"}, "label", "policy")
	for _, arg := range args {
		if strings.Contains(arg, "type=bind") {
			t.Fatalf("quota keeper has unnecessary host bind: %q", arg)
		}
	}
}

func TestDockerCommandBoundedStderr(t *testing.T) {
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\nhead -c 100000 /dev/zero >&2\nexit \"${DOCKER_EXIT:-0}\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, withEnv := range []bool{false, true} {
		t.Setenv("DOCKER_EXIT", "0")
		run := func() error {
			if withEnv {
				return dockerRunEnv([]string{"TEST_DOCKER=yes"}, "run")
			}
			return dockerRun("run")
		}
		if err := run(); err != nil {
			t.Fatalf("successful Docker command with excess stderr: %v", err)
		}
		t.Setenv("DOCKER_EXIT", "125")
		err := run()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 125 {
			t.Fatalf("Docker exit lost: %v", err)
		}
		if len(exit.Stderr) != 64<<10 {
			t.Fatalf("captured %d stderr bytes, want 65536", len(exit.Stderr))
		}
	}
}
