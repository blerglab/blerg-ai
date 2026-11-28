package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/blerglab/blerg-ai/runner/internal/protocol"
)

// Claude's usage limits, read the way the CLI's own usage view reads them:
// GET https://api.anthropic.com/api/oauth/usage with the CLI's OAuth sign-in
// (Authorization: Bearer <accessToken>, anthropic-beta: oauth-2025-04-20). The
// answer holds, among much else, five_hour, seven_day and model weekly windows, each
// {"utilization": 0–100, "resets_at": RFC 3339}, and extra_usage, the monthly spend limit of a work
// or enterprise account (for which five_hour and seven_day are null); only those are decoded, and
// only shares and reset times are kept of them (see claudeUsageWindows).
//
// The sign-in is the CLI's claudeAiOauth credential, in the macOS login
// Keychain or a protected credential file. This source takes the access token
// and expiry, never the refresh token; it never refreshes or writes the login.
// The token goes to Anthropic in that one header and nowhere else: it is not
// kept between reads, logged or sent to the Blerg server.
//
// Neither the endpoint nor the file is a documented API: both are the CLI's
// internals and may change. When they do, reads fail, the tracker logs it
// once and the meter is withdrawn.
//
//   - Not installed (no `claude` on PATH), or no claudeAiOauth block (an API
//     key, another provider): nothing, quietly.
//   - No credential file or Keychain item: nothing, logged once.
//   - A locked or inaccessible Keychain: nothing, logged once until restart.
//   - The file readable by anyone but its owner: not read (logged once).
//   - The token past its expiry: no call until the file changes (the CLI
//     refreshes it as it runs). Logged once.
//   - 401/403: no call until the file changes. Logged once.
//   - 429 or 5xx: no call for a while, doubling from 5 minutes to an hour.
//
// While it holds back (the last three), the meter keeps its last answer for
// up to an hour (errUsageUnchanged), then is withdrawn.

const (
	claudeUsageURL       = "https://api.anthropic.com/api/oauth/usage"
	claudeUsageBeta      = "oauth-2025-04-20"
	claudeUsageUA        = "blerg-runner-usage-meter" // + "/<daemon version>"
	claudeUsageTimeout   = 10 * time.Second
	claudeUsageMinGap    = 30 * time.Second // reads closer than this reuse the last answer
	claudeUsageBackoff   = 5 * time.Minute
	claudeUsageMaxWait   = time.Hour
	claudeUsageMaxBody   = 1 << 20
	claudeCredentialsMax = 1 << 20
)

// claudeUsageSource reads Claude's windows. Safe for concurrent use.
type claudeUsageSource struct {
	credPath           func() string // "" when the home directory is unknown
	credentialReader   func(context.Context, string) (claudeCredential, error)
	platform           string
	securityCommand    string
	keychainDisabled   bool
	keychainAccess     *keychainAccess
	keychainIdentity   func() (string, string, error)
	loggedCustomConfig bool
	url                string
	userAgent          string
	// allowPlainHTTP lets tests use an http:// fake endpoint; the daemon only ever calls https.
	allowPlainHTTP bool
	client         *http.Client
	installed      func() bool
	now            func() time.Time
	logf           func(format string, args ...any)

	mu        sync.Mutex
	blockedOn string    // the credential file's fingerprint when a read was refused for it; "" = not blocked
	waitUntil time.Time // 429/5xx: no call before this
	backoff   time.Duration
	last      []protocol.UsageWindow
	lastAt    time.Time
	logged    string // the last state logged, so each is logged once
}

func newClaudeUsageSource(version string) *claudeUsageSource {
	if version == "" {
		version = "dev"
	}
	return &claudeUsageSource{
		credPath: func() string {
			h := homeDir()
			if runtime.GOOS == "darwin" {
				if systemHome, _, err := systemKeychainIdentity(); err == nil {
					h = systemHome
				}
			}
			if h != "" {
				return filepath.Join(claudeUserConfigDir(nil, h), ".credentials.json")
			}
			return ""
		},
		credentialReader: func(_ context.Context, path string) (claudeCredential, error) { return readClaudeCredential(path) },
		platform:         runtime.GOOS, securityCommand: "/usr/bin/security", keychainAccess: defaultKeychainAccess, keychainIdentity: systemKeychainIdentity,
		url:       claudeUsageURL,
		userAgent: claudeUsageUA + "/" + version,
		client: &http.Client{
			Timeout: claudeUsageTimeout,
			// A redirect is not followed: the token is for this one endpoint.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		installed: claudeOnPath,
		now:       time.Now,
		logf:      log.Printf,
	}
}

// quiet is an error the tracker does not log: the source logged why itself, or there is nothing
// to say.
func quiet(why string) error { return fmt.Errorf("%w: %s", errNoUsageLimits, why) }

// logOnce logs msg unless it is what was logged last. Callers hold s.mu.
func (s *claudeUsageSource) logOnce(msg string) {
	if s.logged == msg {
		return
	}
	s.logged = msg
	s.logf("claude usage meter: %s", msg)
}

// claudeOAuthFile is the part of the credential file this source decodes: the access token and
// its expiry. The refresh token is never decoded.
type claudeOAuthFile struct {
	ClaudeAiOauth *struct {
		AccessToken string `json:"accessToken"`
		ExpiresAt   int64  `json:"expiresAt"` // ms since the epoch
	} `json:"claudeAiOauth"`
}

// fingerprint names a version of the credential file: a refused sign-in waits for a new one.
func fingerprint(fi os.FileInfo) string {
	return fi.ModTime().UTC().Format(time.RFC3339Nano) + "/" + strconv.FormatInt(fi.Size(), 10)
}

// skip is a read this source chose not to make (backing off, or waiting for a new sign-in): the
// meter keeps what it shows (errUsageUnchanged) while the last answer is under an hour old, and is
// withdrawn after that like any failed read. Callers hold s.mu.
func (s *claudeUsageSource) skip(now time.Time, why string) ([]protocol.UsageWindow, error) {
	if s.last != nil && now.Sub(s.lastAt) < claudeUsageMaxWait {
		return nil, errUsageUnchanged
	}
	return nil, quiet(why)
}

func (s *claudeUsageSource) read(ctx context.Context) ([]protocol.UsageWindow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.last != nil && now.Sub(s.lastAt) < claudeUsageMinGap {
		return s.last, nil
	}
	if !s.installed() {
		return nil, quiet("claude is not installed")
	}
	path := s.credPath()
	if path == "" {
		return nil, quiet("no home directory")
	}
	var cred claudeCredential
	var err error
	keychainHome, account := "", ""
	useKeychain := s.platform == "darwin" && !s.keychainDisabled
	if useKeychain {
		keychainHome, account, err = s.keychainIdentity()
		if err != nil {
			return nil, quiet("keychain identity unavailable")
		}
	}
	useKeychain = useKeychain && defaultClaudeConfig(keychainHome)
	if useKeychain {
		cred, err = s.keychainAccess.credential(ctx, s.securityCommand, keychainHome, account)
		if errors.Is(err, errKeychainMissing) {
			cred, err = s.credentialReader(ctx, path)
		}
	} else {
		if s.platform == "darwin" && !s.keychainDisabled {
			if !s.loggedCustomConfig {
				s.loggedCustomConfig = true
				s.logf("claude usage meter: custom Claude config directory; Keychain lookup disabled")
			}
		}
		cred, err = s.credentialReader(ctx, path)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, quiet("keychain lookup canceled")
	}
	if errors.Is(err, errKeychainTimeout) || errors.Is(err, errKeychainUnavailable) || errors.Is(err, errKeychainInvalid) {
		if errors.Is(err, errKeychainInvalid) {
			s.logOnce("Keychain credential is invalid")
		}
		return nil, quiet("keychain unavailable")
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		if useKeychain {
			s.logOnce("Keychain item and credential file not found; meter unavailable")
		} else {
			s.logOnce("no ~/.claude/.credentials.json; no Claude OAuth credential to read")
		}
		return nil, quiet("no credential file")
	case errors.Is(err, errCredentialMode):
		s.logOnce(fmt.Sprintf("~/.claude/.credentials.json is readable by other users (%v); not reading it", err))
		return nil, quiet("credential file mode")
	case err != nil:
		return nil, quiet("the credential file cannot be read")
	}
	if s.blockedOn != "" && s.blockedOn == cred.fingerprint {
		return s.skip(now, "waiting for a new sign-in")
	}
	s.blockedOn = ""
	if now.Before(s.waitUntil) {
		return s.skip(now, "backing off")
	}
	if cred.token == "" {
		return nil, quiet("no Claude sign-in in the credential file")
	}
	if cred.expiresAt > 0 && now.After(time.UnixMilli(cred.expiresAt)) {
		s.blockedOn = cred.fingerprint
		s.logOnce("the CLI's sign-in has expired; no read until the CLI refreshes it")
		return s.skip(now, "sign-in expired")
	}

	status, windows, retryAfter, err := s.fetch(ctx, cred.token)
	switch {
	case err != nil:
		return nil, err // logged once by the tracker; the token is never in it
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		s.blockedOn = cred.fingerprint
		s.logOnce(fmt.Sprintf("the usage endpoint refused the CLI's sign-in (%d); no read until it changes", status))
		return s.skip(now, "refused")
	case status == http.StatusTooManyRequests || status >= 500:
		s.backoff = min(max(2*s.backoff, claudeUsageBackoff), claudeUsageMaxWait)
		wait := max(s.backoff, min(retryAfter, claudeUsageMaxWait))
		s.waitUntil = now.Add(wait)
		s.logOnce(fmt.Sprintf("the usage endpoint answered %d; next read in %s at the earliest", status, wait.Round(time.Second)))
		return s.skip(now, "backing off")
	case status != http.StatusOK:
		return nil, fmt.Errorf("claude usage endpoint: status %d", status)
	}
	s.backoff, s.waitUntil, s.logged = 0, time.Time{}, ""
	s.last, s.lastAt = windows, now
	return windows, nil
}

// errCredentialMode: the credential file is readable by someone other than its owner.
var errCredentialMode = errors.New("credential file mode")

// claudeCredential is what one read of the CLI's credential file yields: its access token
// ("" when it holds no Claude sign-in), the token's expiry and the file's fingerprint.
type claudeCredential struct {
	token       string
	expiresAt   int64
	fingerprint string
}

// readClaudeCredential opens the CLI's credential file once and checks, on that open file, that it
// is a regular file of sane size that only its owner can read, before reading it. The file buffer
// is cleared once decoded; the decoded token is a local that lives until the request returns and
// the garbage collector reclaims it.
func readClaudeCredential(path string) (claudeCredential, error) {
	f, err := os.Open(path) //nolint:gosec // the CLI's own credential file under the user's home
	if err != nil {
		return claudeCredential{}, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return claudeCredential{}, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > claudeCredentialsMax {
		return claudeCredential{}, errors.New("not a regular file")
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return claudeCredential{}, fmt.Errorf("%w %04o", errCredentialMode, perm)
	}
	b, err := io.ReadAll(io.LimitReader(f, claudeCredentialsMax))
	if err != nil {
		return claudeCredential{}, err
	}
	defer clear(b)
	c := claudeCredential{fingerprint: fingerprint(fi)}
	var file claudeOAuthFile
	if json.Unmarshal(b, &file) == nil && file.ClaudeAiOauth != nil {
		c.token, c.expiresAt = file.ClaudeAiOauth.AccessToken, file.ClaudeAiOauth.ExpiresAt
	}
	return c, nil
}

type claudeUsageWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    *string  `json:"resets_at"`
}

// claudeExtraUsage is the answer's extra_usage object: the monthly spend limit of a work or
// enterprise account (or the extra usage a subscription has switched on). Its money fields
// (currency, decimal_places, credits_ever_enabled) are never decoded, and the amounts are used
// only to work out a share when the answer gives none: no amount leaves this file.
type claudeExtraUsage struct {
	Enabled      bool     // is_enabled was true
	MonthlyLimit *float64 // in the currency's minor units; only its sign and the ratio are used
	UsedCredits  *float64
	Utilization  *float64 // percent, 0–100
	Reached      bool     // spend_limit_reached was true
	Daily        *float64 // utilization of a daily / weekly spend limit, when the answer has one
	Weekly       *float64
}

// claudeUsageAnswer is what this source decodes of the usage answer. Every field is read on its
// own and a field in a shape this code does not know is left out: one odd field never costs the
// others (see lenient).
type claudeUsageAnswer struct {
	FiveHour       *claudeUsageWindow
	SevenDay       *claudeUsageWindow
	SevenDayOpus   *claudeUsageWindow
	SevenDaySonnet *claudeUsageWindow
	SevenDayFable  *claudeUsageWindow
	Extra          *claudeExtraUsage
}

// lenient decodes raw as a T, or returns nil when it is absent, null or not shaped like a T.
func lenient[T any](raw json.RawMessage) *T {
	var v *T
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

func (a *claudeUsageAnswer) UnmarshalJSON(b []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	a.FiveHour = lenient[claudeUsageWindow](m["five_hour"])
	a.SevenDay = lenient[claudeUsageWindow](m["seven_day"])
	a.SevenDayOpus = lenient[claudeUsageWindow](m["seven_day_opus"])
	a.SevenDaySonnet = lenient[claudeUsageWindow](m["seven_day_sonnet"])
	a.SevenDayFable = lenient[claudeUsageWindow](m["seven_day_fable"])
	a.Extra = lenient[claudeExtraUsage](m["extra_usage"])
	return nil
}

func (e *claudeExtraUsage) UnmarshalJSON(b []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	flag := func(key string) bool { v := lenient[bool](m[key]); return v != nil && *v }
	spendUtilization := func(key string) *float64 {
		if w := lenient[claudeUsageWindow](m[key]); w != nil {
			return w.Utilization
		}
		return nil
	}
	e.Enabled, e.Reached = flag("is_enabled"), flag("spend_limit_reached")
	e.MonthlyLimit = lenient[float64](m["monthly_limit"])
	e.UsedCredits = lenient[float64](m["used_credits"])
	e.Utilization = lenient[float64](m["utilization"])
	e.Daily, e.Weekly = spendUtilization("daily"), spendUtilization("weekly")
	return nil
}

// fetch calls the endpoint once. A non-200 status comes back with no error; err is a failure to
// ask or an answer that cannot be read.
func (s *claudeUsageSource) fetch(ctx context.Context, token string) (status int, windows []protocol.UsageWindow, retryAfter time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, claudeUsageTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return 0, nil, 0, errors.New("claude usage endpoint: bad request")
	}
	if req.URL.Scheme != "https" && !s.allowPlainHTTP {
		return 0, nil, 0, errors.New("claude usage endpoint: not https; the token is not sent")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", claudeUsageBeta)
	req.Header.Set("User-Agent", s.userAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		// A *url.Error names the URL (never the header); unwrap it to keep the line short.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, nil, 0, fmt.Errorf("claude usage endpoint: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, claudeUsageMaxBody))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
			retryAfter = time.Duration(secs) * time.Second
		}
		return resp.StatusCode, nil, retryAfter, nil
	}
	var a claudeUsageAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, claudeUsageMaxBody)).Decode(&a); err != nil {
		return 0, nil, 0, errors.New("claude usage endpoint: unreadable answer")
	}
	windows = claudeUsageWindows(a)
	if len(windows) == 0 {
		return 0, nil, 0, errors.New("claude usage endpoint: no limit window in the answer")
	}
	return http.StatusOK, windows, 0, nil
}

// claudeUsageWindows maps the answer to the meter's windows: five_hour → "5h", seven_day → "7d",
// model-specific seven_day_* → "7d_*", the share used floored to a whole percent as the CLI shows it, the reset in UTC. A window with no
// utilization is left out; an unreadable reset is left zero.
//
// A monthly spend limit (extra_usage enabled with a limit above zero) is "month": the share used,
// with no reset time, because the answer gives none. A share under 1 % keeps its fraction, so the
// meter can say "<1%" instead of 0 %. A spend limit that is reached also reports "capped" (no
// reset). A daily or weekly spend limit with a numeric utilization is "day" / "spend-week".
// Only the share leaves this function: never an amount, the currency or the limit.
func claudeUsageWindows(a claudeUsageAnswer) []protocol.UsageWindow {
	var out []protocol.UsageWindow
	for _, w := range []struct {
		id  string
		win *claudeUsageWindow
	}{{"5h", a.FiveHour}, {"7d", a.SevenDay}, {"7d_opus", a.SevenDayOpus}, {"7d_sonnet", a.SevenDaySonnet}, {"7d_fable", a.SevenDayFable}} {
		if w.win == nil || w.win.Utilization == nil {
			continue
		}
		uw := protocol.UsageWindow{ID: w.id, UsedPercent: math.Floor(usedPercent(*w.win.Utilization))}
		if w.win.ResetsAt != nil {
			if t, err := time.Parse(time.RFC3339Nano, *w.win.ResetsAt); err == nil {
				uw.ResetsAt = t.UTC()
			}
		}
		out = append(out, uw)
	}
	return append(out, spendWindows(a.Extra)...)
}

// spendWindows maps extra_usage to its windows, none for a shape it does not know.
func spendWindows(e *claudeExtraUsage) []protocol.UsageWindow {
	if e == nil {
		return nil
	}
	var out []protocol.UsageWindow
	if e.Enabled && e.MonthlyLimit != nil && *e.MonthlyLimit > 0 {
		switch {
		case e.Utilization != nil:
			out = append(out, protocol.UsageWindow{ID: "month", UsedPercent: spendPercent(*e.Utilization)})
		case e.UsedCredits != nil:
			out = append(out, protocol.UsageWindow{ID: "month", UsedPercent: spendPercent(*e.UsedCredits / *e.MonthlyLimit * 100)})
		case e.Reached:
			out = append(out, protocol.UsageWindow{ID: "month", UsedPercent: 100})
		}
	}
	for _, w := range []struct {
		id  string
		pct *float64
	}{{"day", e.Daily}, {"spend-week", e.Weekly}} {
		if w.pct != nil {
			out = append(out, protocol.UsageWindow{ID: w.id, UsedPercent: spendPercent(*w.pct)})
		}
	}
	if e.Reached {
		out = append(out, protocol.UsageWindow{ID: "capped", UsedPercent: 100})
	}
	return out
}

// spendPercent clamps a share to 0–100 and floors it to a whole percent, except under 1 %, where
// the fraction stays (a real 0.7 % is not 0 %).
func spendPercent(v float64) float64 {
	p := usedPercent(v)
	if p < 1 {
		return p
	}
	return math.Floor(p)
}
