package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// later moves the engine's clock on by d.
func (v *env) later(d time.Duration) {
	now := v.e.Now()
	v.e.Now = func() time.Time { return now.Add(d) }
}

// restart reopens the state database, as a new core would.
func (v *env) restart() {
	v.t.Helper()
	var seq int
	var name, file string
	if err := v.e.DB.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		v.t.Fatal(err)
	}
	v.e.DB.Close()
	db, err := Open(file)
	if err != nil {
		v.t.Fatal(err)
	}
	v.t.Cleanup(func() { db.Close() })
	e := *v.e
	e.DB = db
	v.e = &e
}

func (v *env) chosen() bool {
	v.t.Helper()
	ws, err := v.e.DB.Workspaces()
	if err != nil {
		v.t.Fatal(err)
	}
	return len(ws) == 1
}

// A workspace the server stops listing is only suspected lost: it pauses, keeps every file
// and the mark survives a restart. Listed again before LostAfter, it syncs on as before; left
// out for LostAfter, its synced copies go.
func TestLostAccessWaitsForTheBound(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	f.DropAccess(t, v.ws)
	v.write("mine.txt", "local edit")
	v.sync()
	if !v.exists("a.txt") || !v.exists("mine.txt") || !v.chosen() {
		t.Fatal("a first sign of lost access removed files")
	}
	if v.e.DB.Get(lostKey(v.ws)) == "" {
		t.Fatal("the suspicion was not recorded")
	}
	if _, ok := f.Read(t, v.ws, "mine.txt"); ok {
		t.Fatal("a paused workspace uploaded")
	}
	v.restart()
	v.later(LostAfter - time.Second)
	v.sync()
	if !v.exists("a.txt") || !v.chosen() {
		t.Fatal("removed before LostAfter")
	}

	// Listed again: the mark goes and syncing resumes both ways.
	f.mu.Lock()
	f.access[v.ws] = true
	f.mu.Unlock()
	f.Put(t, v.ws, "b.txt", []byte("new on server"))
	v.sync()
	if v.e.DB.Get(lostKey(v.ws)) != "" {
		t.Fatal("the mark outlived the workspace's return")
	}
	if b, ok := f.Read(t, v.ws, "mine.txt"); !ok || string(b) != "local edit" {
		t.Fatal("the local edit did not upload after the pause")
	}
	if v.read("b.txt") != "new on server" {
		t.Fatal("the server change did not arrive after the pause")
	}

	// Gone again: the clock starts over, and only LostAfter later are the copies removed.
	f.DropAccess(t, v.ws)
	v.later(LostAfter)
	v.sync()
	if !v.exists("a.txt") {
		t.Fatal("an earlier suspicion counted towards this one")
	}
	v.later(LostAfter - time.Second)
	v.sync()
	if !v.exists("a.txt") {
		t.Fatal("removed before LostAfter")
	}
	v.later(time.Second)
	v.sync()
	if v.exists("a.txt") || v.chosen() {
		t.Fatal("still here LostAfter later")
	}
}

// One short list is not lost access: a second list that holds the workspace leaves nothing
// recorded, however long it goes on.
func TestLostAccessNeedsASecondList(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	target, _ := url.Parse(f.URL())
	proxy := httputil.NewSingleHostReverseProxy(target)
	var lists atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/drive/workspaces" && lists.Add(1)%2 == 1 {
			reply(w, 200, []any{}) // every pass's first list is short
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer front.Close()
	v.via(front.URL)
	for range 3 {
		lists.Store(0)
		v.sync()
		v.later(LostAfter)
	}
	if !v.exists("a.txt") || !v.chosen() || v.e.DB.Get(lostKey(v.ws)) != "" {
		t.Fatal("a short list that a second list contradicts counted as lost access")
	}
}

// KyDrive's own refusal of a workspace's feed counts only while a second list leaves it out
// too. Refused but still listed, it pauses with an error and nothing is recorded.
func TestRefusedFeedNeedsTheListToAgree(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	target, _ := url.Parse(f.URL())
	proxy := httputil.NewSingleHostReverseProxy(target)
	var unlisted atomic.Bool
	var lists atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/changes") || strings.HasSuffix(r.URL.Path, "/snapshot") {
			reply(w, 403, map[string]string{"error": "Document access denied", "code": "denied"})
			return
		}
		if r.URL.Path == "/api/drive/workspaces" && unlisted.Load() && lists.Add(1)%2 == 0 {
			reply(w, 200, []any{}) // the confirming list leaves it out
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer front.Close()
	v.via(front.URL)
	f.Put(t, v.ws, "b.txt", []byte("moves the head, so the feed is read"))
	if err := v.e.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "still lists it") {
		t.Fatalf("a refused but listed workspace: %v", err)
	}
	v.later(LostAfter)
	v.e.Sync(context.Background())
	if !v.exists("a.txt") || !v.chosen() || v.e.DB.Get(lostKey(v.ws)) != "" {
		t.Fatal("a refusal the list contradicts counted as lost access")
	}

	unlisted.Store(true)
	v.sync()
	if !v.exists("a.txt") || v.e.DB.Get(lostKey(v.ws)) == "" {
		t.Fatal("a refusal the list confirms was not suspected, or removed files at once")
	}
	v.later(LostAfter)
	v.sync()
	if v.exists("a.txt") || v.chosen() {
		t.Fatal("a confirmed refusal did not end LostAfter later")
	}
}

// The mark goes with the binding: a workspace chosen again starts afresh.
func TestUnchooseForgetsTheSuspicion(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	f.DropAccess(t, v.ws)
	v.sync()
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if v.e.DB.Get(lostKey(v.ws)) != "" {
		t.Fatal("unchoosing kept the mark")
	}
}
