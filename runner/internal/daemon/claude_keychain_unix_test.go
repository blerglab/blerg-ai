//go:build unix

package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestClaudeKeychainCancelsRunningCommand(t *testing.T) {
	dir := t.TempDir()
	ready, blocked := filepath.Join(dir, "ready"), filepath.Join(dir, "blocked")
	for _, path := range []string{ready, blocked} {
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	security := filepath.Join(dir, "security")
	script := "#!/bin/sh\ncat < '" + blocked + "' &\nchild=$!\nprintf '%s\\n' \"$child\" > '" + ready + "'\nwait \"$child\"\n"
	if err := os.WriteFile(security, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	started := make(chan int, 1)
	go func() {
		f, err := os.Open(ready)
		if err != nil {
			started <- 0
			return
		}
		defer func() { _ = f.Close() }()
		line, _ := bufio.NewReader(f).ReadString('\n')
		pid, _ := strconv.Atoi(strings.TrimSpace(line))
		started <- pid
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := keychainLookup(ctx, security, dir, "fixture", true); done <- err }()
	var child int
	select {
	case child = <-started:
		if child <= 0 {
			t.Fatal("fake security child did not start")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fake security did not start")
	}
	defer func() { _ = syscall.Kill(child, syscall.SIGKILL) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled lookup: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled command did not exit")
	}
	deadline := time.After(5 * time.Second)
	for !keychainTestProcessDead(child) {
		select {
		case <-deadline:
			t.Fatal("security grandchild survived cancellation")
		default:
			runtime.Gosched()
		}
	}
}

func keychainTestProcessDead(pid int) bool {
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if os.IsNotExist(err) {
			return true
		}
		fields := strings.Fields(string(b))
		if len(fields) > 2 && fields[2] == "Z" {
			return true
		}
	}
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
