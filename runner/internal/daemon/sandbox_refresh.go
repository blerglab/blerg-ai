package daemon

import (
	"context"
	"encoding/hex"
	"errors"
	"log"
	"strings"
	"sync"
)

func sandboxRefreshReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "Docker call timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "Docker call canceled"
	}
	return workspaceDockerReason(dockerErrorText(err, "docker"))
}

var sandboxRefreshActive = struct {
	sync.Mutex
	names map[string]bool
}{names: make(map[string]bool)}

func sweepOrphanSandboxRefreshContainers() {
	owner := sandboxOwner()
	if owner == "" {
		return
	}
	sandboxRefreshActive.Lock()
	defer sandboxRefreshActive.Unlock()
	out, err := dockerOutput("ps", "-a", "--no-trunc", "--filter", "name=^/blerg-refresh-", "--filter", "label="+sandboxOwnerLabel+"="+owner, "--format", "{{.ID}}\t{{.Names}}\t{{.Label \""+sandboxOwnerLabel+"\"}}\t{{.Label \""+sandboxContextLabel+"\"}}")
	if err != nil {
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 4 || fields[2] != owner || sandboxRefreshActive.names[fields[1]] {
			continue
		}
		if len(fields[0]) != 64 || len(fields[1]) != len("blerg-refresh-")+32 || !strings.HasPrefix(fields[1], "blerg-refresh-") {
			continue
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			continue
		}
		if _, err := hex.DecodeString(strings.TrimPrefix(fields[1], "blerg-refresh-")); err != nil {
			continue
		}
		pinSandboxContext(fields[1], fields[3])
		if err := dockerRun(pinnedDockerArgs(fields[1], "rm", "-f", fields[0])...); err != nil {
			log.Printf("sandbox: %s: refresh cleanup failed: %s", fields[1], sandboxRefreshReason(err))
		}
	}
}
