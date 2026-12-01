package coreauth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"

	"github.com/blerglab/blerg-ai/contracts/identity"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestInitialFetchRecovers(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	var up atomic.Bool
	keys, revs := make(chan struct{}, 1), make(chan struct{}, 1)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/revocations" {
			_, _ = w.Write([]byte("[]"))
			select {
			case revs <- struct{}{}:
			default:
			}
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"k": base64.RawURLEncoding.EncodeToString(pub)})
		select {
		case keys <- struct{}{}:
		default:
		}
	}))
	defer s.Close()
	c := newClient(t.Context(), s.URL, time.Hour, time.Hour, time.Second)
	defer c.Close()
	if !c.StaleBeyondCeiling() {
		t.Fatal("unfetched revocations must fail closed")
	}
	up.Store(true)
	for name, ch := range map[string]<-chan struct{}{"keys": keys, "revocations": revs} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Errorf("%s did not recover", name)
		}
	}
}

func TestUnknownKeyRefreshIsSharedAndRateLimited(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/revocations" {
			_, _ = w.Write([]byte("[]"))
			return
		}
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{"new": base64.RawURLEncoding.EncodeToString(pub)})
	}))
	defer s.Close()
	c := NewWithContext(t.Context(), s.URL)
	defer c.Close()
	c.mu.Lock()
	c.keys = nil
	c.mu.Unlock()
	c.jwksMu.Lock()
	c.jwksLast = time.Time{}
	c.jwksMu.Unlock()
	token := mint(t, priv, "new", identity.Claims{Aud: "blerg-runner", ExpiresAt: time.Now().Unix() + 60})
	if _, err := c.Verify(token, "blerg-runner", func(string) bool { return false }); err != nil {
		t.Fatalf("refresh verification: %v", err)
	}
	unknown := mint(t, priv, "unknown", identity.Claims{Aud: "blerg-runner", ExpiresAt: time.Now().Unix() + 60})
	for i := 0; i < 100; i++ {
		if _, err := c.Verify(unknown, "blerg-runner", func(string) bool { return false }); !errors.Is(err, identity.ErrUnknownKid) {
			t.Fatalf("unknown key: %v", err)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("key fetches = %d, want 2", n)
	}
}
