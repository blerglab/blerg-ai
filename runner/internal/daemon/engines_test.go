package daemon

import (
	"github.com/blerglab/blerg-ai/runner/internal/protocol"
	"os"
	"path/filepath"
	"testing"
)

func TestEngineDisplayNames(t *testing.T) {
	got := engineDisplayNames()
	want := "Claude, Codex, Hermes, or OpenClaw"
	if got != want {
		t.Errorf("engineDisplayNames() = %q, want %q", got, want)
	}
}

func TestEngineRegistryLookup(t *testing.T) {
	for _, id := range engineOrder {
		spec, ok := engineRegistry[id]
		if !ok {
			t.Fatalf("engineOrder lists %q but engineRegistry has no entry for it", id)
		}
		if spec.ID != id {
			t.Errorf("engineRegistry[%q].ID = %q, want %q", id, spec.ID, id)
		}
		if spec.Binary == "" || spec.NewAgentDriver == nil {
			t.Errorf("engineRegistry[%q] missing Binary or NewAgentDriver", id)
		}
	}
	if _, ok := engineRegistry[""]; ok {
		t.Error(`engineRegistry must not have an entry for "" — that's the Claude fallback, handled outside the registry`)
	}
}

func TestCodexAvailabilityUsesConfiguredHome(t *testing.T) {
	home, custom, bin := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	mustWrite(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "codex"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("CODEX_HOME", custom)
	mustWrite(t, filepath.Join(custom, "auth.json"), "{}")
	if !codexAlreadyLoggedIn() {
		t.Fatal("custom Codex login was reported unavailable")
	}
	if err := os.Remove(filepath.Join(custom, "auth.json")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(home, ".codex", "auth.json"), "{}")
	if codexAlreadyLoggedIn() {
		t.Fatal("configured empty Codex home borrowed the default login")
	}
	t.Setenv("CODEX_HOME", "")
	if !codexAlreadyLoggedIn() {
		t.Fatal("empty override did not use the default Codex home")
	}
}

// TestAvailableEngineDetection exercises the config-file half of each
// *AlreadyConfigured/*AlreadyLoggedIn check by pointing HOME at a scratch
// directory. The binary-presence half only looks the CLI up on PATH, so a
// scratch PATH of empty stubs stands in for all four; the result then does
// not depend on which engines the machine running the test has installed.
func TestAvailableEngineDetection(t *testing.T) {
	if _, err := os.Stat("/usr/bin/env"); err != nil {
		t.Skip("needs a real filesystem for HOME redirection")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex", "hermes", "openclaw"} {
		mustWrite(t, filepath.Join(bin, name), "#!/bin/sh\n")
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)

	if claudeAvailable() {
		t.Error("claudeAvailable() = true with no ~/.claude/.credentials.json")
	}
	if codexAlreadyLoggedIn() {
		t.Error("codexAlreadyLoggedIn() = true with no ~/.codex/auth.json")
	}
	if hermesAlreadyConfigured() {
		t.Error("hermesAlreadyConfigured() = true with no ~/.hermes config")
	}
	if openclawAlreadyConfigured() {
		t.Error("openclawAlreadyConfigured() = true with no ~/.openclaw state")
	}

	mustWrite(t, filepath.Join(home, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"tok"}}`)
	if !claudeAvailable() {
		t.Error("claudeAvailable() = false with a populated credentials file")
	}

	mustWrite(t, filepath.Join(home, ".codex", "auth.json"), `{"token":"x"}`)
	if !codexAlreadyLoggedIn() {
		t.Error("codexAlreadyLoggedIn() = false with a non-empty auth.json")
	}

	// Provider key alone is sufficient.
	mustWrite(t, filepath.Join(home, ".hermes", ".env"), "OPENROUTER_API_KEY=sk-test\n")
	if !hermesAlreadyConfigured() {
		t.Error("hermesAlreadyConfigured() = false with a provider key in .env")
	}

	// A config.yaml base_url alone is also sufficient, even with no key.
	os.Remove(filepath.Join(home, ".hermes", ".env"))
	mustWrite(t, filepath.Join(home, ".hermes", "config.yaml"), "base_url: http://localhost:11434/v1\n")
	if !hermesAlreadyConfigured() {
		t.Error("hermesAlreadyConfigured() = false with a base_url in config.yaml and no key")
	}

	mustWrite(t, filepath.Join(home, ".openclaw", "state", "openclaw.sqlite"), "not-really-sqlite-but-non-empty")
	if !openclawAlreadyConfigured() {
		t.Error("openclawAlreadyConfigured() = false with a non-empty openclaw.sqlite")
	}

	got := availableEngines()
	want := map[string]bool{"claude": true, "codex": true, "hermes": true, "openclaw": true}
	if len(got) != len(want) {
		t.Fatalf("availableEngines() = %v, want all four engines", got)
	}
	for _, id := range got {
		if !want[id] {
			t.Errorf("availableEngines() returned unexpected id %q", id)
		}
	}
	if got[0] != "claude" {
		t.Errorf("availableEngines()[0] = %q, want claude first", got[0])
	}
}

func mustWrite(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeAvailableMacCustomConfigDoesNotBorrowDefault(t *testing.T) {
	home := t.TempDir()
	custom := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", custom)
	mustWrite(t, filepath.Join(home, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"fixture"}}`)
	called := false
	got := claudeAvailableAt(home, "darwin", func(string) error { called = true; return nil })
	if called || got {
		t.Fatal("custom configuration borrowed the default login")
	}
	available, unverified := claudeLoginStateAt(home, "darwin", func(string) error { t.Fatal("custom config queried Keychain"); return nil })
	if !available || !unverified {
		t.Fatal("custom config without a file must be unverified")
	}
}

func TestClaudeAvailableMacMetadataAndFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	mustWrite(t, filepath.Join(home, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"fixture"}}`)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"present", nil, true}, {"missing", errKeychainMissing, true}, {"unavailable", errKeychainUnavailable, true}, {"timeout", errKeychainTimeout, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := claudeAvailableAt(home, "darwin", func(string) error { return tc.err }); got != tc.want {
				t.Fatalf("available = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaudeAvailableMacMissingItemAndFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if claudeAvailableAt(home, "darwin", func(string) error { return errKeychainMissing }) {
		t.Fatal("missing Keychain item and file counted as a login")
	}
}

func TestClaudeLoginStateDistinguishesMissingAndUnverified(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	available, unverified := claudeLoginStateAt(home, "darwin", func(string) error { return errKeychainUnavailable })
	if !available || !unverified {
		t.Fatal("inaccessible Keychain was not marked unverified")
	}
	available, unverified = claudeLoginStateAt(home, "darwin", func(string) error { return errKeychainMissing })
	if available || unverified {
		t.Fatal("missing item and file were not marked logged out")
	}
}

func TestClaudeStatusMacMissingAndUnavailable(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("PATH", bin)
	mustWrite(t, filepath.Join(bin, "claude"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(bin, "claude"), 0755); err != nil {
		t.Fatal(err)
	}
	missing := claudeStatusFor(home, "darwin", func(string) error { return errKeychainMissing })
	if missing.Status != protocol.EngineNotLoggedIn {
		t.Fatalf("missing login status = %s", missing.Status)
	}
	unavailable := claudeStatusFor(home, "darwin", func(string) error { return errKeychainUnavailable })
	if unavailable.Status != protocol.EngineAvailable || unavailable.Detail != "keychain" {
		t.Fatalf("unverified status = %s/%s", unavailable.Status, unavailable.Detail)
	}
}
