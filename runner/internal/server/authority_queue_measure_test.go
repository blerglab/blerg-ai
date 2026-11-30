package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/blerglab/blerg-ai/runner/internal/db"
)

func TestLiveDoesNotQueueBehindDesktopDelivery(t *testing.T) {
	fx := newLiveFx(t)
	token := fx.token(topicOwner, "human")
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- db.WithDesktopSnapshotFences(context.Background(), fx.pool, []string{topicDaemonID}, func(context.Context) error { close(entered); <-release; return nil })
	}()
	<-entered
	result := make(chan int, 1)
	start := time.Now()
	go func() { result <- fx.getLive(fx.sess, token, "").Code }()
	select {
	case status := <-result:
		close(release)
		<-done
		if status != http.StatusOK {
			t.Fatalf("live status %d after %s", status, time.Since(start))
		}
		t.Logf("live completed in %s with blocked delivery", time.Since(start))
	case <-time.After(time.Second):
		elapsed := time.Since(start)
		close(release)
		<-done
		status := <-result
		t.Fatalf("live queued for at least %s; completed with status %d after release in %s", elapsed, status, time.Since(start))
	}
}

func TestDesktopAuthorityChangeWaitsForDeliveryAndNewDeliverySeesOwner(t *testing.T) {
	fx := newLiveFx(t)
	entered, release := make(chan struct{}), make(chan struct{})
	delivery := make(chan error, 1)
	go func() {
		delivery <- db.WithDesktopSnapshotFences(context.Background(), fx.pool, []string{topicDaemonID}, func(context.Context) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	change := make(chan error, 1)
	go func() {
		change <- db.WithDesktopFence(context.Background(), fx.pool, topicDaemonID, func(ctx context.Context) error {
			_, err := fx.pool.Exec(ctx, `UPDATE daemons SET desktop_owner_id=$2 WHERE id=$1`, topicDaemonID, topicOther)
			return err
		})
	}()
	select {
	case err := <-change:
		close(release)
		<-delivery
		t.Fatalf("authority change completed before delivery: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-delivery; err != nil {
		t.Fatal(err)
	}
	if err := <-change; err != nil {
		t.Fatal(err)
	}
	if err := db.WithDesktopSnapshotFences(t.Context(), fx.pool, []string{topicDaemonID}, func(ctx context.Context) error {
		row, err := db.GetDesktop(ctx, fx.pool, topicDaemonID)
		if err != nil {
			return err
		}
		if row == nil || row.OwnerID != topicOther {
			t.Errorf("subsequent delivery saw stale owner: %+v", row)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
