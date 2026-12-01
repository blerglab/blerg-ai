package daemon

import (
	"os/exec"
	"strings"
	"testing"
)

// TestDockerSupportsBlkioWeight (BLG-824): the probe reads `docker info`
// once per daemon run and caches the answer; Docker Desktop for Mac warns
// that its cgroup has no io.weight controller, a Linux host with it says
// nothing of the sort, and a `docker info` the daemon cannot even run
// (no docker, daemon down) assumes support rather than silently dropping
// the yield cgroup limit everywhere — the safety net in
// startSandboxContainer corrects a wrong guess from there.
func TestDockerSupportsBlkioWeight(t *testing.T) {
	for _, tc := range []struct {
		name string
		info string
		err  error
		want bool
	}{
		{"linux host, full cgroup support", "Server Version: 27.0.3\nCgroup Driver: systemd\nCgroup Version: 2\n", nil, true},
		{"docker desktop for mac, no io.weight", "Server Version: 27.0.3\nWARNING: No blkio weight support\nWARNING: No blkio weight_device support\n", nil, false},
		{"docker info unreachable", "", exec.ErrNotFound, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetBlkioWeightSupportCache()
			t.Cleanup(resetBlkioWeightSupportCache)
			origOut := dockerOutput
			t.Cleanup(func() { dockerOutput = origOut })
			calls := 0
			dockerOutput = func(args ...string) ([]byte, error) {
				calls++
				return []byte(tc.info), tc.err
			}
			if got := dockerSupportsBlkioWeight(); got != tc.want {
				t.Fatalf("dockerSupportsBlkioWeight() = %v, want %v", got, tc.want)
			}
			// Cached: a second call must not probe docker again.
			dockerSupportsBlkioWeight()
			if calls != 1 {
				t.Fatalf("docker info probed %d times, want 1 (not cached)", calls)
			}
		})
	}
}

// TestSandboxRunArgsOmitsBlkioWeightWhenUnsupported is the pure-function half
// of BLG-824: --cpu-shares is unconditional, --blkio-weight only when the
// caller says this Docker engine honors it.
func TestSandboxRunArgsOmitsBlkioWeightWhenUnsupported(t *testing.T) {
	supported := strings.Join(sandboxRunArgs("c", "/p", "", nil, sandboxRunExtras{yieldToPerson: true, ioWeightSupported: true}), " ")
	if !strings.Contains(supported, "--cpu-shares 128 --blkio-weight 100") {
		t.Fatalf("supported engine missing both flags: %s", supported)
	}
	unsupported := strings.Join(sandboxRunArgs("c", "/p", "", nil, sandboxRunExtras{yieldToPerson: true, ioWeightSupported: false}), " ")
	if !strings.Contains(unsupported, "--cpu-shares 128") {
		t.Fatalf("unsupported engine lost --cpu-shares too: %s", unsupported)
	}
	if strings.Contains(unsupported, "--blkio-weight") {
		t.Fatalf("unsupported engine still got --blkio-weight: %s", unsupported)
	}
}

// TestStartSandboxContainerRetriesWithoutBlkioWeightOnIOWeightFailure is the
// safety net: the probe said this engine supports --blkio-weight (or could
// not tell), but the actual `docker run` rejects it as unsupported — the
// exact shape of BLG-784's Mac failure. The start must retry once without
// the flag, succeed, and remember not to offer it again this daemon run.
func TestStartSandboxContainerRetriesWithoutBlkioWeightOnIOWeightFailure(t *testing.T) {
	resetBlkioWeightSupportCache()
	t.Cleanup(resetBlkioWeightSupportCache)
	t.Cleanup(func() { unregisterSandbox("s-ioweight") })

	origRun, origOut := dockerRun, dockerOutput
	t.Cleanup(func() { dockerRun, dockerOutput = origRun, origOut })

	dockerOutput = func(args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "info" {
			// Looks fully supported: the probe alone would say yes.
			return []byte("Server Version: 27.0.3\n"), nil
		}
		return nil, nil
	}
	_, ioWeightErr := exec.Command("sh", "-c",
		"echo 'docker: Error response from daemon: failed to set io.weight: operation not permitted' >&2; exit 1").Output()

	var runCalls [][]string
	dockerRun = func(args ...string) error {
		if len(args) > 0 && args[0] == "run" {
			runCalls = append(runCalls, append([]string(nil), args...))
			if len(runCalls) == 1 {
				return ioWeightErr
			}
			return nil
		}
		return nil
	}

	container, err := startSandboxContainer("s-ioweight", sandboxTestClone(t, "s-ioweight"), hostSessionEnv(), sandboxCredential{},
		SandboxOptions{YieldToPerson: true})
	if err != nil {
		t.Fatalf("startSandboxContainer: %v", err)
	}
	if container == "" {
		t.Fatal("no container name returned")
	}
	if len(runCalls) != 2 {
		t.Fatalf("want 2 `docker run` attempts (fail then retry), got %d: %v", len(runCalls), runCalls)
	}
	first, second := strings.Join(runCalls[0], " "), strings.Join(runCalls[1], " ")
	if !strings.Contains(first, "--blkio-weight") {
		t.Errorf("first attempt should have offered --blkio-weight: %s", first)
	}
	if strings.Contains(second, "--blkio-weight") {
		t.Errorf("retry still sent --blkio-weight: %s", second)
	}
	if !strings.Contains(second, "--cpu-shares 128") {
		t.Errorf("retry dropped --cpu-shares too: %s", second)
	}
	if dockerSupportsBlkioWeight() {
		t.Error("confirmed io.weight failure did not update the cache for later starts")
	}
}

// TestStartSandboxContainerRemovesHalfCreatedContainerBeforeRetry: the
// io.weight rejection is an OCI runtime create failure — Docker has already
// registered the container under its name before runc refused to start it
// (confirmed against a real Docker Desktop for Mac engine: `docker run`
// prints a container ID, then fails). A same-name retry that skips removing
// that half-created container collides with it ("name already in use")
// instead of fixing anything; the fake docker here keeps the name taken
// after the first failure until an explicit `rm -f` frees it, so the test
// fails red without that removal and passes once the retry removes it first.
func TestStartSandboxContainerRemovesHalfCreatedContainerBeforeRetry(t *testing.T) {
	resetBlkioWeightSupportCache()
	t.Cleanup(resetBlkioWeightSupportCache)
	t.Cleanup(func() { unregisterSandbox("s-ioweight-conflict") })

	origRun, origOut := dockerRun, dockerOutput
	t.Cleanup(func() { dockerRun, dockerOutput = origRun, origOut })

	dockerOutput = func(args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "info" {
			return []byte("Server Version: 27.0.3\n"), nil
		}
		return nil, nil
	}
	_, ioWeightErr := exec.Command("sh", "-c",
		"echo 'docker: Error response from daemon: OCI runtime create failed: ... io.weight: no such file or directory' >&2; exit 1").Output()
	_, nameConflictErr := exec.Command("sh", "-c",
		"echo 'docker: Error response from daemon: Conflict. The container name is already in use' >&2; exit 1").Output()

	nameTaken := false
	runAttempts := 0
	dockerRun = func(args ...string) error {
		switch {
		case len(args) > 0 && args[0] == "run":
			runAttempts++
			if nameTaken {
				return nameConflictErr
			}
			if runAttempts == 1 {
				nameTaken = true // docker registered the container before runc refused to start it
				return ioWeightErr
			}
			return nil
		case len(args) >= 2 && args[0] == "rm" && args[1] == "-f":
			nameTaken = false
			return nil
		default:
			return nil
		}
	}

	if _, err := startSandboxContainer("s-ioweight-conflict", sandboxTestClone(t, "s-ioweight-conflict"), hostSessionEnv(), sandboxCredential{},
		SandboxOptions{YieldToPerson: true}); err != nil {
		t.Fatalf("startSandboxContainer: %v (the half-created container from the first attempt was never removed before the retry)", err)
	}
	if runAttempts != 2 {
		t.Fatalf("want 2 `docker run` attempts, got %d", runAttempts)
	}
}

// TestLooksLikeIOWeightUnsupported pins the match down: narrow enough that
// an unrelated docker run failure is never mistaken for this one.
func TestLooksLikeIOWeightUnsupported(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"failed to set io.weight: operation not permitted", true},
		{"WARNING: No blkio weight support", true},
		{"Error response from daemon: unable to apply cgroup configuration: blkio-weight: write /sys/fs/cgroup/.../io.weight: invalid argument", true},
		{"Cannot connect to the Docker daemon at unix:///var/run/docker.sock", false},
		{`exec: "docker": executable file not found in $PATH`, false},
		{"Error: No such network: blerg-sandbox", false},
	} {
		if got := looksLikeIOWeightUnsupported(tc.text); got != tc.want {
			t.Errorf("looksLikeIOWeightUnsupported(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}
