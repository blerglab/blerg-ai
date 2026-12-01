package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"
)

const keychainTimeout = 3 * time.Second

var errKeychainMissing = errors.New("keychain item missing")
var errKeychainUnavailable = errors.New("keychain unavailable")
var errKeychainTimeout = errors.New("keychain timed out")
var errKeychainInvalid = errors.New("keychain credential invalid")

func claudeKeychainIdentity(lookup func() (*user.User, error)) (string, string, error) {
	u, err := lookup()
	if err != nil || u == nil || u.HomeDir == "" || u.Username == "" {
		return "", "", errKeychainUnavailable
	}
	return u.HomeDir, u.Username, nil
}

var keychainIdentityLogOnce sync.Once

func systemKeychainIdentity() (string, string, error) {
	home, account, err := claudeKeychainIdentity(user.Current)
	if err == nil {
		keychainIdentityLogOnce.Do(func() {
			log.Printf("claude Keychain: launch USER matches system account=%t; HOME matches system home=%t", os.Getenv("USER") == account, os.Getenv("HOME") == home)
		})
	}
	return home, account, err
}

type limitedKeychainOutput struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *limitedKeychainOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := claudeCredentialsMax - b.buf.Len()
	if len(p) > remaining {
		b.overflow = true
		p = p[:max(remaining, 0)]
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

// keychainLookup never returns command diagnostics, which may contain secrets.
func keychainLookup(ctx context.Context, command, home, account string, secret bool) ([]byte, error) {
	return keychainLookupWithTimeout(ctx, command, home, account, secret, context.WithTimeout)
}

func keychainLookupWithTimeout(ctx context.Context, command, home, account string, secret bool, timeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)) ([]byte, error) {
	if home == "" || account == "" {
		return nil, errKeychainUnavailable
	}
	parent := ctx
	ctx, cancel := timeout(parent, keychainTimeout)
	defer cancel()
	args := []string{"find-generic-password", "-s", "Claude Code-credentials", "-a", account}
	if secret {
		args = append(args, "-w")
	}
	args = append(args, filepath.Join(home, "Library", "Keychains", "login.keychain-db"))
	cmd := exec.CommandContext(ctx, command, args...) //nolint:gosec // fixed command and arguments
	cmd.Env = []string{"HOME=" + home, "USER=" + account, "PATH=/usr/bin:/bin"}
	configureKeychainProcess(cmd)
	var out limitedKeychainOutput
	if secret {
		// Avoid retaining abandoned copies of sensitive output during buffer growth.
		out.buf.Grow(claudeCredentialsMax)
		cmd.Stdout = &out
	} else {
		cmd.Stdout = io.Discard
	}
	cmd.Stderr = nil
	err := cmd.Run()
	if err != nil {
		clear(out.buf.Bytes())
		if parent.Err() != nil {
			return nil, parent.Err()
		}
		if ctx.Err() != nil {
			return nil, errKeychainTimeout
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 44 {
			return nil, errKeychainMissing
		}
		return nil, errKeychainUnavailable
	}
	if out.overflow {
		clear(out.buf.Bytes())
		return nil, errKeychainInvalid
	}
	return out.buf.Bytes(), nil
}

func keychainCredential(ctx context.Context, command, home, account string) (credential claudeCredential, resultErr error) {
	defer func() {
		if recover() != nil {
			credential = claudeCredential{}
			resultErr = errKeychainInvalid
		}
	}()
	b, err := keychainLookup(ctx, command, home, account, true)
	if err != nil {
		return claudeCredential{}, err
	}
	defer clear(b)
	var file claudeOAuthFile
	if json.Unmarshal(b, &file) != nil || file.ClaudeAiOauth == nil || file.ClaudeAiOauth.AccessToken == "" {
		return claudeCredential{}, errKeychainInvalid
	}
	token := file.ClaudeAiOauth.AccessToken
	tokenBytes := []byte(token)
	digest := sha256.Sum256(tokenBytes)
	clear(tokenBytes)
	return claudeCredential{token: token, expiresAt: file.ClaudeAiOauth.ExpiresAt, fingerprint: fmt.Sprintf("%x/%s", digest, strconv.FormatInt(file.ClaudeAiOauth.ExpiresAt, 10))}, nil
}

func defaultClaudeConfig(home string) bool {
	return filepath.Clean(claudeUserConfigDir(nil, home)) == filepath.Join(home, ".claude")
}

// keychainAccess coordinates the metadata and credential paths for one daemon.
type keychainAccess struct {
	mu        sync.Mutex
	stopped   bool
	cached    bool
	cachedAt  time.Time
	cachedKey string
	cachedErr error
	now       func() time.Time
}

var defaultKeychainAccess = &keychainAccess{now: time.Now}

func (a *keychainAccess) stopIfUnavailable(err error) {
	if errors.Is(err, errKeychainTimeout) || errors.Is(err, errKeychainUnavailable) {
		a.stopped = true
		if errors.Is(err, errKeychainTimeout) {
			log.Print("claude Keychain: lookup timed out")
		} else {
			log.Print("claude Keychain: unavailable")
		}
	}
}

func (a *keychainAccess) metadata(ctx context.Context, command, home, account string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.stopped {
		return errKeychainUnavailable
	}
	now := a.now()
	key := command + "\x00" + home + "\x00" + account
	if a.cached && a.cachedKey == key && now.Sub(a.cachedAt) >= 0 && now.Sub(a.cachedAt) < usageLimitsInterval {
		return a.cachedErr
	}
	b, err := keychainLookup(ctx, command, home, account, false)
	clear(b)
	a.stopIfUnavailable(err)
	if err == nil || errors.Is(err, errKeychainMissing) {
		a.cached, a.cachedAt, a.cachedKey, a.cachedErr = true, now, key, err
	}
	return err
}

func (a *keychainAccess) credential(ctx context.Context, command, home, account string) (claudeCredential, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return claudeCredential{}, err
	}
	if a.stopped {
		return claudeCredential{}, errKeychainUnavailable
	}
	cred, err := keychainCredential(ctx, command, home, account)
	a.stopIfUnavailable(err)
	if err == nil || errors.Is(err, errKeychainMissing) {
		a.cached, a.cachedAt, a.cachedKey, a.cachedErr = true, a.now(), command+"\x00"+home+"\x00"+account, err
	}
	return cred, err
}

func claudeKeychainMetadata(_ string) error {
	if runtime.GOOS != "darwin" {
		return errKeychainMissing
	}
	home, account, err := systemKeychainIdentity()
	if err != nil {
		return err
	}
	if !defaultClaudeConfig(home) {
		return errKeychainMissing
	}
	return defaultKeychainAccess.metadata(context.Background(), "/usr/bin/security", home, account)
}
