package server

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/blerglab/blerg-ai/contracts/failurelog"
	"github.com/blerglab/blerg-ai/runner/internal/db"
	"github.com/blerglab/blerg-ai/runner/internal/protocol"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestP6DesktopStopKeepsOnlyCleanupAuthority(t *testing.T) {
	for _, runtime := range []string{"host", "sandbox"} {
		for _, preparing := range []bool{false, true} {
			name := runtime + "-bound"
			if preparing {
				name = runtime + "-preparing"
			}
			t.Run(name, func(t *testing.T) { testDesktopCleanupAuthority(t, runtime, preparing, false) })
		}
	}
	t.Run("preparing-lost-bind-reply", func(t *testing.T) { testDesktopCleanupAuthority(t, "sandbox", true, true) })
}
func testDesktopCleanupAuthority(t *testing.T, runtime string, preparing, lostBind bool) {
	f := newTopicFx(t)
	f.api.SetRunnerKey(runnerTestKey)
	dc := workspaceOwnedDesktop(t, f.api.hub, f.pool, topicOwner, "review-stop-desktop")
	if _, err := f.pool.Exec(t.Context(), `UPDATE sessions SET daemon_id=$2,runtime='docker' WHERE id=$1`, f.sess, dc.ID); err != nil {
		t.Fatal(err)
	}
	if runtime == "host" {
		if _, err := f.pool.Exec(t.Context(), `UPDATE sessions SET runtime='daemon' WHERE id=$1`, f.sess); err != nil {
			t.Fatal(err)
		}
	}
	f.api.hub.SetSessionOwner(f.sess, dc.ID)
	m := protocol.WorkspaceManifest{Version: 2, Kind: "folder", Runtime: runtime, OwnerID: topicOwner, LaunchGeneration: newUUID(), Digest: "review-stop-digest", Members: []protocol.WorkspaceMember{{ID: "one", Name: "one", Path: "one", SourceIdentity: "source", CommonDirectoryIdentity: "common", Destination: "source"}}}
	if err := db.InsertSessionWorkspace(t.Context(), f.pool, f.sess, m); err != nil {
		t.Fatal(err)
	}
	call := func(req protocol.LocalWorkspaceControl) protocol.LocalWorkspaceControlResult {
		req.SessionID = f.sess
		req.RequestID = newUUID()
		var reply protocol.LocalWorkspaceControlResult
		if err := db.WithDesktopFence(t.Context(), f.pool, dc.ID, func(ctx context.Context) error {
			reply = f.api.hub.localWorkspaceControl(ctx, f.pool, dc, req)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	token := newUUID()
	launch := call(protocol.LocalWorkspaceControl{Operation: "launch", Token: token, Manifest: &m})
	if !launch.OK {
		t.Fatal("launch failed")
	}
	binding := protocol.WorkspaceRuntimeBinding{WorkspaceRuntimeRef: protocol.WorkspaceRuntimeRef{LaunchGeneration: m.LaunchGeneration, Generation: launch.Launch.RuntimeGeneration}, ManifestDigest: m.Digest, Root: protocol.WorkspaceRoot{Inode: 7}}
	if !preparing && !call(protocol.LocalWorkspaceControl{Operation: "bind", Launch: launch.Launch, Binding: binding}).OK {
		t.Fatal("bind failed")
	}
	current := protocol.LocalWorkspaceControl{Operation: "current", Launch: launch.Launch, Binding: binding}
	if !preparing && !call(current).OK {
		t.Fatal("positive Current failed")
	}
	if runtime == "host" && !preparing {
		// An undelivered cleanup remains retained when its daemon queue is full.
		for len(dc.send) < cap(dc.send) {
			dc.send <- []byte("fixture")
		}
		var logs bytes.Buffer
		req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+f.sess, nil)
		req.SetPathValue("id", f.sess)
		req.Header.Set("Authorization", "Bearer "+f.token(topicOwner, "human", "session.start"))
		rec := httptest.NewRecorder()
		failurelog.New(slog.New(slog.NewJSONHandler(&logs, nil))).HTTP("runner", http.HandlerFunc(f.api.HandleDeleteSession)).ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "all work are retained") || !strings.Contains(logs.String(), `"cause":`) {
			t.Fatalf("incomplete cleanup: status=%d body=%s log=%s", rec.Code, rec.Body.String(), logs.String())
		}
		for len(dc.send) > 0 {
			<-dc.send
		}
	}
	if err := f.api.stopSession(t.Context(), f.sess, db.SessionEnd{Reason: db.EndReasonStoppedByAgent, ByKind: db.EndedByRunnerKey}); err != nil {
		t.Fatal(err)
	}
	row, err := db.GetSession(t.Context(), f.pool, f.sess)
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.api.buildSessionResult(t.Context(), f.sess)
	if err != nil {
		t.Fatal(err)
	}
	if result.Lifecycle != "ending" || result.Terminal {
		t.Fatalf("pending workspace cleanup reports lifecycle %q terminal=%v", result.Lifecycle, result.Terminal)
	}
	var strictStop <-chan error
	after := call(current)
	if row.EndedAt == nil || after.OK {
		t.Fatal("stop did not immediately revoke ordinary admission")
	}
	if lostBind {
		conflict := call(protocol.LocalWorkspaceControl{Operation: "cleanup_launch", Token: newUUID(), Manifest: &m})
		if conflict.OK || conflict.Cause != protocol.WorkspaceControlLaunchConflict {
			t.Fatalf("active preparation did not refuse cleanup launch: %+v", conflict)
		}
		if !call(protocol.LocalWorkspaceControl{Operation: "cleanup_bind", Launch: launch.Launch, Binding: binding}).OK {
			t.Fatal("cleanup bind of original preparation refused")
		}
		if call(current).OK {
			t.Fatal("cleanup bind reopened ordinary authority")
		}
		return
	}
	if preparing {
		// Abort fences preparation before physical Docker removal and before a
		// replacement cleanup launch exists. It must not look complete.
		if !call(protocol.LocalWorkspaceControl{Operation: "abort", Token: token, Manifest: &m}).OK {
			t.Fatal("abort refused")
		}
		// A connected daemon must receive a retry even after its launch is fenced.
		for len(dc.send) > 0 {
			<-dc.send
		}
		f.api.reconcileLocalWorkspaceFinals(t.Context())
		select {
		case raw := <-dc.send:
			var kill protocol.KillSession
			if err := json.Unmarshal(raw, &kill); err != nil || kill.Type != "kill_session" || kill.SessionID != f.sess {
				t.Fatalf("wrong retry: %s", raw)
			}
		default:
			t.Fatal("aborted cleanup was not retried")
		}
		pending, err := f.api.buildSessionResult(t.Context(), f.sess)
		if err != nil || pending.Lifecycle != "ending" {
			t.Fatalf("aborted preparation lifecycle=%q err=%v", pending.Lifecycle, err)
		}
		// Exercise the shipped HTTP stop/status boundary in the fenced gap.
		stopRequest := httptest.NewRequest(http.MethodPost, "/api/runner/sessions/"+f.sess+"/stop", nil)
		stopRequest.SetPathValue("id", f.sess)
		stopRequest.Header.Set("Authorization", "Bearer "+f.token(topicOwner, "human", "session.start"))
		stopResponse := httptest.NewRecorder()
		f.api.HandleRunnerStop(stopResponse, stopRequest)
		var stop map[string]string
		if err := json.Unmarshal(stopResponse.Body.Bytes(), &stop); err != nil || stopResponse.Code != http.StatusOK || stop["status"] != "stopping" {
			t.Fatalf("repeat stop: status=%d body=%s err=%v", stopResponse.Code, stopResponse.Body.String(), err)
		}
		statusRequest := httptest.NewRequest(http.MethodGet, "/api/runner/sessions/"+f.sess, nil)
		statusRequest.SetPathValue("id", f.sess)
		statusRequest.Header.Set("Authorization", "Bearer "+f.token(topicOwner, "human", "session.start"))
		statusResponse := httptest.NewRecorder()
		f.api.HandleRunnerStatus(statusResponse, statusRequest)
		var status map[string]any
		if err := json.Unmarshal(statusResponse.Body.Bytes(), &status); err != nil || statusResponse.Code != http.StatusOK || status["lifecycle"] != "ending" {
			t.Fatalf("gap status: status=%d body=%s err=%v", statusResponse.Code, statusResponse.Body.String(), err)
		}
		for len(dc.send) > 0 {
			<-dc.send
		}
		strictDone := make(chan error, 1)
		strictStop = strictDone
		go func() {
			strictDone <- f.api.stopSessionWithDelivery(t.Context(), f.sess, db.SessionEnd{Reason: db.EndReasonStoppedByAgent, ByKind: db.EndedByRunnerKey}, true)
		}()
		select {
		case <-dc.send:
		case <-time.After(5 * time.Second):
			t.Fatal("strict stop did not request cleanup")
		}
		select {
		case err := <-strictDone:
			t.Fatalf("strict stop returned before cleanup: %v", err)
		default:
		}
		// Recovery allocates a fresh cleanup-only incarnation after the abort.
		cleanupLaunch := call(protocol.LocalWorkspaceControl{Operation: "cleanup_launch", Token: newUUID(), Manifest: &m})
		if !cleanupLaunch.OK {
			t.Fatal("cleanup launch refused")
		}
		binding.Generation = cleanupLaunch.Launch.RuntimeGeneration
		launch = cleanupLaunch
		current = protocol.LocalWorkspaceControl{Operation: "current", Launch: launch.Launch, Binding: binding}
		if !call(protocol.LocalWorkspaceControl{Operation: "cleanup_bind", Launch: launch.Launch, Binding: binding}).OK {
			t.Fatal("PREPARED_CLEANUP: unable to bind exact preparation after stop")
		}
		if call(current).OK {
			t.Fatal("cleanup bind reopened ordinary authority")
		}
	}
	cleanup := current
	cleanup.Operation = "cleanup_current"
	if !call(cleanup).OK {
		t.Fatal("STOP_AUTHORITY: exact desktop cleanup was revoked before settlement")
	}
	cleanup.Binding.Root.Inode++
	if call(cleanup).OK {
		t.Fatal("cleanup admitted a replaced root")
	}
	cleanup = current
	cleanup.Operation = "cleanup_results"
	cleanup.Results = []protocol.WorkspaceMemberResult{{WorkspaceMemberRef: protocol.WorkspaceMemberRef{MemberID: "one", LaunchGeneration: m.LaunchGeneration}, Pending: true, SyncError: "retained"}}
	if _, err := f.pool.Exec(t.Context(), `UPDATE sessions SET discard_requested_at=now() WHERE id=$1`, f.sess); err != nil {
		t.Fatal(err)
	}
	if !call(cleanup).OK {
		t.Fatal("discard lost exact member settlement authority")
	}
	final := protocol.WorkspaceFinalization{Binding: binding, Message: protocol.SessionEnded{Type: "session_ended", SessionID: f.sess}, Results: cleanup.Results}
	if !call(protocol.LocalWorkspaceControl{Operation: "final", Launch: launch.Launch, Binding: binding, Final: &final}).OK {
		t.Fatal("discard cleanup could not commit immutable results")
	}
	if call(cleanup).OK {
		t.Fatal("cleanup rewrote an immutable completion")
	}
	if strictStop != nil {
		select {
		case err := <-strictStop:
			if err != nil {
				t.Fatalf("strict stop after final: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("strict stop did not observe final receipt")
		}
	}
	// A retired preparation's stop remains in history after the replacement
	// cleanup launch commits its final receipt.
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO local_workspace_authority(session_id,token,launch_generation,runtime_generation,connection_generation,aborted,stop_requested) VALUES($1,'old-token',$2,1,'old-connection',true,true)`, f.sess, m.LaunchGeneration); err != nil {
		t.Fatal(err)
	}
	for len(dc.send) > 0 {
		<-dc.send
	}
	f.api.reconcileLocalWorkspaceFinals(t.Context())
	select {
	case <-dc.send:
		t.Fatal("final cleanup was retried")
	default:
	}
	result, err = f.api.buildSessionResult(t.Context(), f.sess)
	if err != nil || result.Lifecycle != "ended" || !result.Terminal {
		t.Fatalf("final cleanup lifecycle=%q terminal=%v err=%v", result.Lifecycle, result.Terminal, err)
	}

}
