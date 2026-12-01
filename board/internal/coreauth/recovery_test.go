package coreauth

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestInitialRevocationsRecover(t *testing.T) {
	var up atomic.Bool
	recovered := make(chan struct{}, 1)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/revocations" {
			_, _ = w.Write([]byte("{}"))
			return
		}
		if !up.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("[]"))
		select {
		case recovered <- struct{}{}:
		default:
		}
	}))
	defer s.Close()
	c := NewClient(s.URL)
	c.Start(t.Context())
	if !c.StaleBeyondCeiling() {
		t.Fatal("unfetched revocations must fail closed")
	}
	up.Store(true)
	select {
	case <-recovered:
	case <-time.After(5 * time.Second):
		t.Fatal("revocations did not recover")
	}
}
