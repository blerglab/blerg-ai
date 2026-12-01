package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Only fixed classifications leave this boundary; Docker output may contain secrets.
type workspaceDockerFailure struct {
	reason string
	cause  error
}

func (e *workspaceDockerFailure) Error() string { return e.reason }
func (e *workspaceDockerFailure) Unwrap() error { return e.cause }

func runWorkspaceDockerCommand(ctx context.Context, cmd *exec.Cmd) error {
	err := runDockerCommand(cmd)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		reason := "Docker call canceled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = "Docker call timed out"
		}
		return &workspaceDockerFailure{reason: reason, cause: ctx.Err()}
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	args := cmd.Args[1:]
	if len(args) >= 2 && args[0] == "--context" {
		args = args[2:]
	}
	verb, interactive, attached := "", false, false
	if len(args) > 0 {
		verb = args[0]
		for _, arg := range args[1:] {
			if !strings.HasPrefix(arg, "-") {
				break
			}
			if arg == "-i" {
				interactive = true
			}
			if arg == "-a" {
				attached = true
			}
		}
	}
	worker := interactive && (verb == "exec" || verb == "start" && attached)
	reason := workspaceDockerReasonForWorker(string(exit.Stderr), worker)
	exit.Stderr = nil
	return &workspaceDockerFailure{reason: reason, cause: err}
}

func workspaceDockerReason(stderr string) string {
	return workspaceDockerReasonForWorker(stderr, false)
}
func workspaceDockerReasonForWorker(stderr string, worker bool) string {
	first := ""
	for _, raw := range strings.Split(stderr, "\n") {
		line := strings.TrimSpace(raw)
		lower := strings.ToLower(line)
		if line == "" || strings.HasPrefix(lower, "warning:") || strings.HasPrefix(lower, "unable to find image") {
			continue
		}
		if first == "" {
			first = lower
		}
		if worker && !strings.HasPrefix(lower, "error response from daemon:") && !strings.HasPrefix(lower, "docker:") && !strings.HasPrefix(lower, "error:") && !strings.HasPrefix(lower, "cannot connect") {
			continue
		}
		if strings.Contains(lower, "no such file or directory") && (strings.Contains(lower, "failed to mount local volume") || strings.Contains(lower, "error while mounting volume") || strings.Contains(lower, "error while creating mount source path")) {
			return "Docker bind source missing"
		}
		for _, item := range []struct{ match, reason string }{
			{"bind source path does not exist", "Docker bind source missing"},
			{"no space left", "Docker disk space exhausted"},
			{"disk quota exceeded", "Docker disk space exhausted"},
			{"permission denied", "Docker permission denied"},
			{"volume is in use", "Docker volume in use"},
			{"volume in use", "Docker volume in use"},
			{"no such volume", "Docker volume not found"},
			{"image not found", "Docker image not found"},
			{"no such image", "Docker image not found"},
			{"cannot connect to the docker daemon", "Docker daemon unreachable"},
			{"is the docker daemon running", "Docker daemon unreachable"},
			{"error during connect", "Docker daemon unreachable"},
			{"is already in use by container", "Docker container name conflict"},
			{"conflict. the container name", "Docker container name conflict"},
			{"failed to create volume", "Docker volume allocation failed"},
			{"quota", "Docker quota allocation failed"},
		} {
			if strings.Contains(lower, item.match) {
				return item.reason
			}
		}
	}
	lower := first

	// Only structural punctuation and word boundaries survive sanitization; arbitrary words,
	// paths, values and credentials do not become a guessable secret hash.
	var sanitized strings.Builder
	inWord := false
	for _, r := range lower {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '/' || r == '-' || r == '.' {
			if !inWord {
				sanitized.WriteByte('*')
				inWord = true
			}
		} else {
			inWord = false
			if r == ' ' || r == ':' || r == ',' {
				sanitized.WriteRune(r)
			}
		}
	}
	sum := sha256.Sum256([]byte(sanitized.String()))
	label := "Docker failed"
	if worker {
		label = "workspace worker failed"
	}
	return fmt.Sprintf("%s (diagnostic redacted; %x)", label, sum[:4])
}
