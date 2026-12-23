package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/engine"
)

// answering is server, of which refusal, when set, answers every drive request with its status
// and body.
func answering(t *testing.T) (*httptest.Server, *atomic.Value, *atomic.Int32) {
	t.Helper()
	inner := server(t)
	var refusal atomic.Value
	var asked atomic.Int32
	refusal.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body := refusal.Load().(string); body != "" && strings.HasPrefix(r.URL.Path, "/api/drive/") {
			asked.Add(1)
			w.WriteHeader(map[bool]int{true: 403, false: 401}[strings.Contains(body, "org_not_active")])
			io.WriteString(w, body)
			return
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &refusal, &asked
}

// boundAway records a synced file in a folder that is not there.
func boundAway(t *testing.T, d *daemon) {
	t.Helper()
	if err := d.db.PutWorkspace(engine.Workspace{ID: "w1", Name: "Docs", Dir: "Docs", Cursor: 7}); err != nil {
		t.Fatal(err)
	}
	if err := d.db.PutItem(engine.Item{ID: "f1", Workspace: "w1", Kind: "file", Name: "a.txt", Path: "a.txt", State: "synced"}); err != nil {
		t.Fatal(err)
	}
}

func status(t *testing.T, ctl func(string, any, any) error) Status {
	t.Helper()
	var st Status
	if err := ctl("Status", struct{}{}, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// A wipe that waits for a folder is shown until it is over, also after a restart, and refuses a
// new link. The user can end it, and the files stay.
func TestAWaitingWipeIsShownAndCanBeEnded(t *testing.T) {
	srv, refusal, _ := answering(t)
	d, ctl := start(t, srv)
	var out struct{}
	if err := ctl("Link", LinkArgs{Server: srv.URL}, &out); err != nil {
		t.Fatal(err)
	}
	boundAway(t, d)
	refusal.Store(`{"error":"device_revoked","wipe":true}`)
	d.pass(t.Context(), false)
	if st := status(t, ctl); !st.FilesWait || st.State != "revoked" || !strings.Contains(st.Error, filepath.Join(d.root, "Docs")) {
		t.Fatalf("waiting: %+v", st)
	}
	d.mu.Lock()
	d.filesWait = "" // as after a restart
	d.mu.Unlock()
	d.pass(t.Context(), false)
	if st := status(t, ctl); !st.FilesWait {
		t.Fatalf("after a restart: %+v", st)
	}
	refusal.Store("")
	if err := ctl("Link", LinkArgs{Server: srv.URL}, &out); err == nil || !strings.Contains(err.Error(), "keep the files") {
		t.Fatalf("linked over a waiting wipe: %v", err)
	}
	if err := ctl("KeepFiles", struct{}{}, &out); err != nil {
		t.Fatal(err)
	}
	if st := status(t, ctl); st.FilesWait || strings.Contains(st.Error, "Docs") || d.db.Get("wipe") != "" {
		t.Fatalf("ended: %+v, wipe %q", st, d.db.Get("wipe"))
	}
	if err := ctl("Link", LinkArgs{Server: srv.URL}, &out); err != nil {
		t.Fatal(err)
	}
}

// Removing the files with an unlink says at once that a folder is not there: nothing changes.
func TestUnlinkDoesNotWaitForAFolder(t *testing.T) {
	srv, _, _ := answering(t)
	d, ctl := start(t, srv)
	var out struct{}
	if err := ctl("Link", LinkArgs{Server: srv.URL}, &out); err != nil {
		t.Fatal(err)
	}
	boundAway(t, d)
	revoked := selfRevoked.Load()
	if err := ctl("Unlink", map[string]bool{"RemoveFiles": true}, &out); err == nil || !strings.Contains(err.Error(), "keep the files") {
		t.Fatalf("unlink answered %v", err)
	}
	if st := status(t, ctl); !st.Linked || d.db.Get("wipe") != "" || selfRevoked.Load() != revoked {
		t.Fatalf("%+v, wipe %q", st, d.db.Get("wipe"))
	}
	if err := ctl("Unlink", map[string]bool{"RemoveFiles": false}, &out); err != nil {
		t.Fatal(err)
	}
}

// While the organization is not active the link and the files stay; the server is asked ever more
// rarely, and syncing goes on by itself.
func TestOrgNotActiveIsAskedAgain(t *testing.T) {
	srv, refusal, asked := answering(t)
	d, ctl := start(t, srv)
	var out struct{}
	if err := ctl("Link", LinkArgs{Server: srv.URL}, &out); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(d.root, 0o700); err != nil {
		t.Fatal(err)
	}
	d.pass(t.Context(), true)
	refusal.Store(`{"error":"KyDrive is not active for your organization","code":"org_not_active"}`)
	for _, want := range []time.Duration{pollEvery, 2 * pollEvery} {
		before := asked.Load()
		d.pass(t.Context(), false)
		if st := status(t, ctl); !st.Linked || st.State != "error" || st.Error != engine.ErrOrgNotActive.Error() || st.FilesWait {
			t.Fatalf("stopped: %+v", st)
		}
		if asked.Load() == before {
			t.Fatal("not asked")
		}
		before = asked.Load()
		d.pass(t.Context(), true)
		if asked.Load() != before {
			t.Fatal("asked before its time")
		}
		d.mu.Lock()
		if d.backoff != want {
			t.Fatalf("backoff %v, want %v", d.backoff, want)
		}
		d.retryAt = time.Time{}
		d.mu.Unlock()
	}
	refusal.Store("")
	d.pass(t.Context(), false)
	if st := status(t, ctl); st.State != "idle" || st.Error != "" {
		t.Fatalf("after the return: %+v", st)
	}
	// A new link does not wait for what the old one was told.
	refusal.Store(`{"error":"KyDrive is not active for your organization","code":"org_not_active"}`)
	d.pass(t.Context(), false)
	refusal.Store("")
	if err := ctl("Unlink", map[string]bool{"RemoveFiles": false}, &out); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.lastSync = 0
	d.mu.Unlock()
	if err := ctl("Link", LinkArgs{Server: srv.URL}, &out); err != nil {
		t.Fatal(err)
	}
	d.pass(t.Context(), false)
	if st := status(t, ctl); st.LastSync == 0 || st.State != "idle" {
		t.Fatalf("a new link: %+v", st)
	}
}
