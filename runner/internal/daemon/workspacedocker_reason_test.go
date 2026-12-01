package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blerglab/blerg-ai/contracts/failurelog"
)

func TestWorkspaceDockerFailureReason(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\necho 'permission denied CANARY_SECRET /home/private' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var logs bytes.Buffer
	previous := failurelog.Default
	failurelog.Default = failurelog.New(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { failurelog.Default = previous })
	_, err := workspaceDockerOutput(context.Background(), "volume", "create")
	if err == nil {
		t.Fatal("expected failure")
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || len(exit.Stderr) != 0 {
		t.Fatal("Docker stderr retained")
	}
	logDaemonFailure("workspace quota allocation", err)
	for _, value := range []string{err.Error(), logs.String()} {
		if !strings.Contains(value, "Docker permission denied") || strings.Contains(value, "CANARY_SECRET") || strings.Contains(value, "/home/private") {
			t.Errorf("unsafe or missing diagnostic: %s", value)
		}
	}
}

func TestWorkspaceDockerReasonClassification(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"bind source path does not exist: /secret", "Docker bind source missing"},
		{"no space left on device", "Docker disk space exhausted"},
		{"permission denied", "Docker permission denied"},
		{"quota failure", "Docker quota allocation failed"},
		{"failed to create volume", "Docker volume allocation failed"},
		{"volume is in use", "Docker volume in use"},
		{"No such volume: private", "Docker volume not found"},
		{"No such image: secret", "Docker image not found"},
		{"Cannot connect to the Docker daemon", "Docker daemon unreachable"},
		{"Conflict. The container name is already in use by container", "Docker container name conflict"},
		{"WARNING: secret\nUnable to find image locally\nError response from daemon: no space left", "Docker disk space exhausted"},
		{"disk quota exceeded", "Docker disk space exhausted"},
		{"failed to mount local volume: no such file or directory", "Docker bind source missing"},
		{"error while mounting volume: no such file or directory", "Docker bind source missing"},
		{"error while creating mount source path: no such file or directory", "Docker bind source missing"},
		{"error during connect", "Docker daemon unreachable"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			if got := workspaceDockerReason(tc.input); got != tc.want {
				t.Fatalf("got %q", got)
			}
		})
	}
	if got := workspaceDockerReason("container name recorded"); !strings.Contains(got, "Docker failed") {
		t.Fatalf("unrecognized diagnostic was classified: %q", got)
	}
	first := workspaceDockerReason("unknown CANARY_SECRET /home/private")
	if !strings.HasPrefix(first, "Docker failed (diagnostic redacted; ") || first != workspaceDockerReason("unknown CANARY_SECRET /home/private") || strings.Contains(first, "CANARY_SECRET") || strings.Contains(first, "/home/private") {
		t.Fatal(first)
	}
}

func TestWorkspaceDockerRequestDoesNotClassifyWorkerStderr(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\necho 'permission denied CANARY_SECRET' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, err := workspaceDockerRequest(context.Background(), []string{"--context", "start", "exec", "-i", "container"}, nil)
	if err == nil || !strings.Contains(err.Error(), "workspace worker failed") || strings.Contains(err.Error(), "CANARY_SECRET") {
		t.Fatalf("unexpected error: %v", err)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || len(exit.Stderr) != 0 {
		t.Fatalf("stderr retained: %v", err)
	}
}
func TestWorkspaceDockerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := workspaceDockerOutput(ctx, "volume", "create")
	if err == nil || !strings.Contains(err.Error(), "Docker call canceled") {
		t.Fatalf("unexpected cancellation: %v", err)
	}
}

func TestWorkspaceDockerWorkerDiagnosticBoundaries(t *testing.T) {
	for _, tc := range []struct{ stderr, want string }{
		{"warning: permission denied\nError response from daemon: no such image: secret", "Docker image not found"},
		{"worker permission denied\nworker no space left", "workspace worker failed"},
		{"Error: volume is in use", "Docker volume in use"},
		{"container name recorded", "workspace worker failed"},
	} {
		got := workspaceDockerReasonForWorker(tc.stderr, true)
		if !strings.Contains(got, tc.want) || strings.Contains(got, "secret") {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
	a := workspaceDockerReason("WARNING: ignored\nUnable to find image locally\nunknown thing")
	b := workspaceDockerReason("unknown thing")
	if a != b {
		t.Fatalf("first meaningful line differs: %q %q", a, b)
	}
}

func TestWorkspaceDockerDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err := workspaceDockerOutput(ctx, "volume", "create")
	if err == nil || err.Error() != "Docker call timed out" {
		t.Fatalf("unexpected deadline: %v", err)
	}
}

func TestWorkspaceDockerWorkerRunRedactsWorkerStderr(t *testing.T) {
	w, _, _, _ := localWorkspaceFixture(t)
	dir := t.TempDir()
	script := "#!/bin/sh\nshift 2\ncase \"$1\" in\ncreate) printf '%064d\\n' 0;;\nstart) echo 'permission denied CANARY_SECRET' >&2; exit 1;;\ninspect) echo worker-test;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BLERG_WORKSPACE_WORKER_IMAGE", "worker-test")
	w.state.ActiveWorker = "worker-test"
	w.state.WorkerContext = "test-context"
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := (dockerWorkspaceWorker{}).Run(ctx, workspaceWorkerRequest{Action: "membership-check", State: w.state})
	if err == nil || !strings.Contains(err.Error(), "workspace worker failed") || strings.Contains(err.Error(), "CANARY_SECRET") {
		t.Fatalf("unexpected error: %v", err)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || len(exit.Stderr) != 0 {
		t.Fatal("Docker stderr retained")
	}
}
