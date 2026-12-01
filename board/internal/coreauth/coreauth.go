// Package coreauth makes blerg-board a consumer of blerg-core as the
// identity/discovery authority (§ control-plane integration): it fetches and
// caches core's JWKS and revocation list, verifies core-issued bearer tokens
// against the shared identity contract (contracts/identity), and registers
// blerg-board itself into core's component directory.
//
// Everything here is additive and degrades to absent: a nil/unconfigured
// Client means blerg-board keeps working exactly as it did standalone (see
// board/internal/auth's native token/session/service-key paths, which are
// tried first).
package coreauth

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/blerglab/blerg-ai/contracts/failurelog"
	"github.com/blerglab/blerg-ai/contracts/identity"
	"github.com/blerglab/blerg-ai/contracts/theme"
)

const (
	jwksRefreshInterval = 5 * time.Minute
	jwksRetryInterval   = 3 * time.Second
	revRefreshInterval  = 60 * time.Second
	// revStaleCeiling bounds how long a stale (unrefreshed) revocation view is
	// tolerated before identity.Verify fails closed on sensitive capabilities
	// (§4.1). Also the value returned as "stale" when we have never once
	// managed to fetch the revocation list at all.
	revStaleCeiling = 5 * time.Minute
)

// SensitiveCaps reports whether a capability must fail closed when core's
// revocation view is stale beyond the ceiling. Kept in sync by hand with the
// capabilities blerg-core treats as sensitive; board only needs to recognise
// the ones it can itself be asked to honor.
func SensitiveCaps(capability string) bool {
	// The one-card and one-board approval capabilities act with a person's authority (a new board
	// with an administrator's): refused while the revocation view is stale, like board.admin.
	if strings.HasPrefix(capability, "card.create_once:") || strings.HasPrefix(capability, "board.create_once:") {
		return true
	}
	switch capability {
	case "secrets.read", "session.start", "merge", "membership.write", "board.admin", "gate.bypass":
		return true
	default:
		return false
	}
}

// Synthesized is the board-agnostic shape a verified core Principal is
// reduced to. board/internal/auth maps this into its own Principal/db.Token
// types (kept here to avoid an import cycle: auth needs this package, so this
// package must not need auth's types).
type Synthesized struct {
	PersonBehind bool
	Sub          string
	Kind         string // "human" | "service" | "agent" (identity.PrincipalKind values)
	Caps         []string
	Lineage      string
	OnBehalfOf   string
	// Project is the token's project claim. For a core-issued AGENT token
	// aimed at blerg-board it is a board id (see auth.corePrincipal);
	// "" means the token is not narrowed to any board.
	Project string
}

// Synthesize reduces a verified identity.Principal to the fields callers need
// to build a board-local principal.
func Synthesize(p identity.Principal) Synthesized {
	return Synthesized{
		PersonBehind: p.PersonBehind,
		Sub:          p.Sub,
		Kind:         p.Kind,
		Caps:         append([]string(nil), p.Caps...),
		Lineage:      p.Lineage,
		OnBehalfOf:   p.OnBehalfOf,
		Project:      p.Project,
	}
}

// Client caches blerg-core's JWKS and revocation list and verifies bearer
// tokens against them. It implements identity.RevocationChecker directly.
type Client struct {
	baseURL    string
	httpClient *http.Client

	keysMu   sync.RWMutex
	keys     identity.KeySet
	jwksMu   sync.Mutex
	jwksLast time.Time

	revMu   sync.RWMutex
	revoked identity.RevocationSet
	revAt   time.Time // zero until the first successful fetch
}

// NewClient builds a Client against coreURL (e.g. "http://blerg-core:8080").
// Nothing is fetched until Start is called.
func NewClient(coreURL string) *Client {
	return &Client{
		baseURL:    strings.TrimRight(coreURL, "/"),
		httpClient: &http.Client{Timeout: 10 * time.Second, Transport: failurelog.Default.Transport("board", "core", nil)},
		keys:       identity.KeySet{},
		revoked:    identity.RevocationSet{},
	}
}

// Start performs an initial fetch of both JWKS and revocations, then keeps
// them refreshed in the background until ctx is done.
func (c *Client) Start(ctx context.Context) {
	c.tryRefreshJWKS(ctx)
	c.refreshRevocations(ctx)
	go c.jwksLoop(ctx)
	go c.revocationsLoop(ctx)
}

// Retry initial failures promptly; after the first success retain the normal cadence.
func (c *Client) revocationsLoop(ctx context.Context) {
	for {
		c.revMu.RLock()
		missing := c.revAt.IsZero()
		c.revMu.RUnlock()
		interval := revRefreshInterval
		if missing {
			interval = jwksRetryInterval
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			c.refreshRevocations(ctx)
		}
	}
}

// All refresh paths share one rate limit, including concurrent unknown-key requests.
func (c *Client) tryRefreshJWKS(ctx context.Context) {
	c.jwksMu.Lock()
	defer c.jwksMu.Unlock()
	if time.Since(c.jwksLast) < jwksRetryInterval {
		return
	}
	c.jwksLast = time.Now()
	c.refreshJWKS(ctx)
}

func (c *Client) jwksLoop(ctx context.Context) {
	for {
		interval := jwksRefreshInterval
		if len(c.KeySet()) == 0 {
			interval = jwksRetryInterval
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			c.tryRefreshJWKS(ctx)
		}
	}
}

func (c *Client) verify(raw, audience string) (identity.Principal, error) {
	p, err := identity.Verify(raw, audience, c.KeySet(), c, SensitiveCaps)
	if errors.Is(err, identity.ErrUnknownKid) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c.tryRefreshJWKS(ctx)
		return identity.Verify(raw, audience, c.KeySet(), c, SensitiveCaps)
	}
	return p, err
}

func (c *Client) refreshJWKS(ctx context.Context) {
	raw, err := c.get(ctx, "/.well-known/jwks")
	if err != nil {
		failurelog.Default.Event("board:core-jwks-fetch", slog.LevelError, "component", "board", "upstream", "core", "stage", "JWKS fetch", "cause", failurelog.Cause(err))
		return
	}
	var enc map[string]string
	if err := json.Unmarshal(raw, &enc); err != nil {
		failurelog.Default.Event("board:core-jwks-decode", slog.LevelError, "component", "board", "upstream", "core", "stage", "JWKS decode", "cause", failurelog.Cause(err))
		return
	}
	keys := make(identity.KeySet, len(enc))
	for kid, b64 := range enc {
		pub, err := base64.RawURLEncoding.DecodeString(b64)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			failurelog.Default.Event("board:core-jwks-key", slog.LevelError, "component", "board", "upstream", "core", "stage", "JWKS invalid key", "cause", failurelog.Cause(err))
			continue
		}
		keys[kid] = ed25519.PublicKey(pub)
	}
	c.keysMu.Lock()
	c.keys = keys
	c.keysMu.Unlock()
	log.Printf("coreauth: refreshed jwks (%d key(s))", len(keys))
}

// revocation mirrors core/internal/identity.Revocation's JSON shape. RevokedAt
// (RFC3339) scopes sub/lineage entries to tokens issued at or before it; a
// core that omits it (or sends null) leaves the zero time, which
// identity.RevocationSet treats as "revoke everything" — backward-safe.
type revocation struct {
	Kind      string    `json:"kind"`
	Value     string    `json:"value"`
	RevokedAt time.Time `json:"revoked_at"`
}

func (c *Client) refreshRevocations(ctx context.Context) {
	raw, err := c.get(ctx, "/revocations")
	if err != nil {
		failurelog.Default.Event("board:core-revocations-fetch", slog.LevelError, "component", "board", "upstream", "core", "stage", "revocations fetch", "cause", failurelog.Cause(err))
		return
	}
	var list []revocation
	if err := json.Unmarshal(raw, &list); err != nil {
		failurelog.Default.Event("board:core-revocations-decode", slog.LevelError, "component", "board", "upstream", "core", "stage", "revocations decode", "cause", failurelog.Cause(err))
		return
	}
	m := make(identity.RevocationSet, len(list))
	for _, r := range list {
		m.Add(r.Kind, r.Value, r.RevokedAt)
	}
	c.revMu.Lock()
	c.revoked = m
	c.revAt = time.Now()
	c.revMu.Unlock()
	log.Printf("coreauth: refreshed revocations (%d entr(y/ies))", len(list))
}

func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	buf, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, httpStatusError(resp.StatusCode)
	}
	return buf, nil
}

type httpStatusError int

func (e httpStatusError) Error() string {
	return "unexpected status from blerg-core: " + http.StatusText(int(e))
}

// KeySet returns the currently cached JWKS snapshot.
func (c *Client) KeySet() identity.KeySet {
	c.keysMu.RLock()
	defer c.keysMu.RUnlock()
	return c.keys
}

// Revoked implements identity.RevocationChecker (unconditional; identity.Verify
// prefers RevokedFor below).
func (c *Client) Revoked(kid, lineage, sub, sid string) bool {
	c.revMu.RLock()
	defer c.revMu.RUnlock()
	return c.revoked.Revoked(kid, lineage, sub, sid)
}

// RevokedFor implements identity.IssuedAtRevocationChecker: a sub/lineage
// entry applies only to tokens issued at or before its revoked_at, so a token
// minted by a re-login after a password change / logout-all verifies here
// even before the next 60 s revocation poll drops the entry. kid entries stay
// unconditional.
func (c *Client) RevokedFor(kid, lineage, sub, sid string, issuedAt int64) bool {
	c.revMu.RLock()
	defer c.revMu.RUnlock()
	return c.revoked.RevokedFor(kid, lineage, sub, sid, issuedAt)
}

// StaleBeyondCeiling implements identity.RevocationChecker. Never having
// fetched successfully counts as stale, so sensitive capabilities fail closed
// until the first fetch lands.
func (c *Client) StaleBeyondCeiling() bool {
	c.revMu.RLock()
	defer c.revMu.RUnlock()
	if c.revAt.IsZero() {
		return true
	}
	return time.Since(c.revAt) > revStaleCeiling
}

// AgentToken is a verified blerg-core AGENT token, reduced to what board
// needs to act as its owner: which token it is (core's agent_tokens id, the
// JWT's sub) and whose (on_behalf_of). Never carries the raw token.
type AgentToken struct {
	TokenID   string
	AccountID string
	Aud       string
	Caps      []string
	ExpiresAt time.Time
}

// Has reports whether the token carries capability c.
func (t AgentToken) Has(c string) bool {
	for _, have := range t.Caps {
		if have == c {
			return true
		}
	}
	return false
}

// ErrNotAgentToken: the token verified but is not a blerg-core agent token
// acting for an account (a human's access token, a service token, or an
// agent token with no owner) — the only kind a person mints for a tool.
var ErrNotAgentToken = errors.New("coreauth: not an agent token minted by a person")

// VerifyAgentToken verifies raw as a blerg-core-issued agent token for
// audience aud: signature, expiry and revocation against the JWKS and
// revocation list, exactly like Verify. Unknown keys trigger a bounded refresh. Used for tokens board
// HOLDS rather than receives — a board's automation token (aud blerg-runner),
// the gate's account token — to learn whose they are and whether they are
// still live.
func (c *Client) VerifyAgentToken(raw, aud string) (AgentToken, error) {
	p, err := c.verify(raw, aud)
	if err != nil {
		return AgentToken{}, err
	}
	if p.Kind != "agent" || p.Sub == "" || p.OnBehalfOf == "" {
		return AgentToken{}, ErrNotAgentToken
	}
	return AgentToken{
		TokenID: p.Sub, AccountID: p.OnBehalfOf, Aud: p.Aud,
		Caps: append([]string(nil), p.Caps...), ExpiresAt: time.Unix(p.ExpiresAt, 0),
	}, nil
}

// Verify checks raw as a blerg-core-issued token for audience "blerg-board"
// and, on success, reduces it to a Synthesized principal.
func (c *Client) Verify(raw string) (Synthesized, error) {
	p, err := c.verify(raw, "blerg-board")
	if err != nil {
		return Synthesized{}, err
	}
	return Synthesize(p), nil
}

// ThemeProxy relays only the account appearance preference to Core.
func (c *Client) ThemeProxy() http.HandlerFunc {
	if c == nil {
		return theme.Proxy("", "blerg-board")
	}
	return theme.Proxy(c.baseURL, "blerg-board")
}
