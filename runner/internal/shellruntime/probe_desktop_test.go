package shellruntime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSandboxProbePreservesDockerTransport(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///example/docker.sock")
	t.Setenv("DOCKER_CONFIG", "/example/docker-config")
	t.Setenv("BLERG_PRIVATE_CANARY", "private")
	path := filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
[ "$DOCKER_HOST" = 'unix:///example/docker.sock' ] || exit 1
[ "$DOCKER_CONFIG" = '/example/docker-config' ] || exit 2
[ -z "$BLERG_PRIVATE_CANARY" ] || exit 3
printf 'owner-shell-v1\n'
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ProbeCommand(t.Context(), Command{Executable: path, Container: "container"}); err != nil {
		t.Fatalf("sandbox probe lost Docker transport: %v", err)
	}
}
