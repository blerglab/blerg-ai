//go:build linux || darwin

package server

import (
	"context"
	"testing"
	"time"

	"github.com/blerglab/blerg-ai/runner/internal/db"
)

func TestWorkspaceDeliveryExcludesRuntimeReplacement(t *testing.T) {
	f, dc, _ := p6ExplorerDeliveryFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	delivered := make(chan error, 1)
	go func() {
		delivered <- withWorkspaceDesktopFence(context.Background(), f.pool, dc, f.sess, func(ctx context.Context) error {
			if _, _, err := loadExplorerBinding(ctx, f.pool, f.sess); err != nil {
				return err
			}
			close(entered)
			<-release
			return nil
		})
	}()
	select {
	case <-entered:
	case err := <-delivered:
		t.Fatalf("delivery failed before entering: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("delivery did not start")
	}
	replaced := make(chan error, 1)
	go func() {
		replaced <- db.WithDesktopDeliveryFence(context.Background(), f.pool, dc.ID, func(ctx context.Context) error {
			_, err := db.BeginWorkspaceRuntime(ctx, f.pool, f.sess, "launch", 1)
			return err
		})
	}()
	select {
	case err := <-replaced:
		close(release)
		<-delivered
		t.Fatalf("runtime replaced during delivery: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-delivered; err != nil {
		t.Fatal(err)
	}
	if err := <-replaced; err != nil {
		t.Fatal(err)
	}
	generation, binding, err := db.GetWorkspaceRuntime(t.Context(), f.pool, f.sess)
	if err != nil || generation != 2 || binding != nil {
		t.Fatalf("replacement not committed after delivery: generation=%d binding=%v err=%v", generation, binding, err)
	}
}
