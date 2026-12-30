package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// poll is the daemon's poll interval.
const poll = 45 * time.Second

// later moves the engine's wall clock on by d (negative: back).
func (v *env) later(d time.Duration) {
	now := v.e.Now()
	v.e.Now = func() time.Time { return now.Add(d) }
}

// counting gives the engine a monotonic clock the test moves, and the memory a daemon keeps.
func (v *env) counting() {
	v.e.Clock = func() time.Duration { return v.mono }
	if v.e.Memory == nil {
		v.e.Memory = NewMemory()
	}
}

// pass moves the monotonic clock on by d, then runs a full pass.
func (v *env) pass(d time.Duration) error {
	v.mono += d
	return v.e.Sync(context.Background())
}

// passes runs a full pass every poll for d; a pass may fail (a refused, still listed workspace).
func (v *env) passes(d time.Duration) {
	for end := v.mono + d; v.mono < end; {
		v.pass(poll)
	}
}

// restart reopens the state database, as a new core would; its memory starts empty.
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
	e.Memory = NewMemory()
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

func (v *env) marked() bool { _, m := v.e.DB.lostMark(v.ws); return m }

// front puts a test proxy before the server: handle answers a request itself by returning true.
func (v *env) front(handle func(w http.ResponseWriter, r *http.Request) bool) {
	target, _ := url.Parse(v.r.URL())
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !handle(w, r) {
			proxy.ServeHTTP(w, r)
		}
	}))
	v.t.Cleanup(srv.Close)
	v.via(srv.URL)
}

func feed(r *http.Request) bool {
	return strings.HasSuffix(r.URL.Path, "/changes") || strings.HasSuffix(r.URL.Path, "/snapshot")
}

func lists(r *http.Request) bool { return r.URL.Path == "/api/drive/workspaces" }

// A workspace the server stops listing is only suspected lost: it pauses, keeps every file,
// says so in the status, and the count survives a restart. Answering again before the bound,
// it syncs on as before; refused and unlisted for LostAfter counted, its synced copies go.
func TestLostAccessWaitsForTheBound(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	v.counting()
	f.DropAccess(t, v.ws)
	v.write("mine.txt", "local edit")
	v.sync()
	if !v.exists("a.txt") || !v.exists("mine.txt") || !v.chosen() {
		t.Fatal("a first sign of lost access removed files")
	}
	if checking, n := v.e.DB.AccessCheck(v.ws); !checking || n != 1 {
		t.Fatalf("status: checking %v, %d unuploaded; want true, 1", checking, n)
	}
	if _, ok := f.Read(t, v.ws, "mine.txt"); ok {
		t.Fatal("a paused workspace uploaded")
	}
	v.passes(LostAfter / 2)
	v.restart()
	v.pass(time.Hour) // the core was not running: that counts nothing
	v.passes(LostAfter/2 - 2*poll)
	if !v.exists("a.txt") || !v.chosen() {
		t.Fatal("removed before LostAfter counted")
	}

	// It answers again: the mark goes and syncing resumes both ways.
	f.mu.Lock()
	f.access[v.ws] = true
	f.mu.Unlock()
	f.Put(t, v.ws, "b.txt", []byte("new on server"))
	v.sync()
	if v.marked() {
		t.Fatal("the mark outlived the workspace's return")
	}
	if b, ok := f.Read(t, v.ws, "mine.txt"); !ok || string(b) != "local edit" {
		t.Fatal("the local edit did not upload after the pause")
	}
	if v.read("b.txt") != "new on server" {
		t.Fatal("the server change did not arrive after the pause")
	}

	// Gone again: the count starts over, and only LostAfter later are the copies removed.
	f.DropAccess(t, v.ws)
	v.sync()
	v.passes(LostAfter - poll)
	if !v.exists("a.txt") {
		t.Fatal("an earlier suspicion counted towards this one")
	}
	v.passes(lostSpread + 2*poll)
	if v.exists("a.txt") || v.chosen() {
		t.Fatal("still here LostAfter later")
	}
}

// Refused and unlisted (on the real server too), with a restart in between: removed once 15
// minutes have been counted, edits kept in Unsynced/.
func TestRefusedAndUnlistedGoesAfterCountedTime(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "server"})
	v.counting()
	v.e.Settle = time.Hour
	v.write("mine.txt", "local edit")
	v.r.DropAccess(t, v.ws)
	v.sync()
	v.passes(LostAfter / 3)
	v.restart()
	v.passes(LostAfter*2/3 - 2*poll)
	if !v.exists("a.txt") || !v.chosen() {
		t.Fatal("removed before LostAfter counted")
	}
	v.passes(lostSpread + 2*poll)
	if v.exists("a.txt") || v.chosen() {
		t.Fatal("still here once LostAfter was counted")
	}
	if b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "mine.txt")); err != nil || string(b) != "local edit" {
		t.Fatalf("the edit was not kept: %q %v", b, err)
	}
}

// Empty lists alone never remove anything: a workspace whose feed answers keeps its files for
// an hour of them, and the second list is asked only at the first absence and at the bound.
func TestHealthyFeedBehindEmptyLists(t *testing.T) {
	v := setupOn(t, newFake(t), map[string]string{"a.txt": "server"})
	v.counting()
	var listed, passes atomic.Int32
	v.front(func(w http.ResponseWriter, r *http.Request) bool {
		if lists(r) {
			listed.Add(1)
			reply(w, 200, []any{})
			return true
		}
		return false
	})
	for end := v.mono + time.Hour; v.mono < end; passes.Add(1) {
		v.pass(poll)
	}
	if !v.exists("a.txt") || !v.chosen() {
		t.Fatal("a workspace whose feed answers lost its files to empty lists")
	}
	// Each suspicion asks twice (first absence, bound), and lasts at least LostAfter.
	if extra := listed.Load() - passes.Load(); extra > 2*int32(time.Hour/LostAfter)+2 {
		t.Fatalf("%d second lists in %d passes", extra, passes.Load())
	}
}

// A list that wrongly holds the workspace every 10 minutes, its feed refused, does not stop
// the count: the copies still go.
func TestWrongListEveryTenMinutes(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	v.counting()
	f.DropAccess(t, v.ws)
	var wrong atomic.Bool
	v.front(func(w http.ResponseWriter, r *http.Request) bool {
		if lists(r) && wrong.Load() {
			reply(w, 200, []map[string]any{{"id": v.ws, "name": "Docs", "kind": "shared", "role": "editor", "head": 1 << 20}})
			return true
		}
		return false
	})
	for end := v.mono + LostAfter + lostSpread + 4*poll; v.mono < end; {
		wrong.Store(v.mono%(10*time.Minute) < poll)
		v.pass(poll)
	}
	if v.exists("a.txt") || v.chosen() {
		t.Fatal("a wrong list every 10 minutes kept a refused workspace forever")
	}
}

// Only KyDrive's own refusal removes: a 5xx, a proxy's 404 or a gateway's JSON 403 or 404 keeps
// files and mark, though the lists leave the workspace out and the account is confirmed.
func TestOnlyTheWorkspacesRefusalRemoves(t *testing.T) {
	for name, answer := range map[string]func(http.ResponseWriter){
		"5xx":         func(w http.ResponseWriter) { reply(w, 502, map[string]string{"error": "bad gateway"}) },
		"foreign 404": func(w http.ResponseWriter) { http.Error(w, "404 page not found", 404) },
		"gateway's JSON 403": func(w http.ResponseWriter) {
			reply(w, 403, map[string]string{"error": "Forbidden", "code": "forbidden"})
		},
		"gateway's JSON 404": func(w http.ResponseWriter) {
			reply(w, 404, map[string]string{"error": "no route matched"})
		},
		"JSON 404 Not found":  func(w http.ResponseWriter) { reply(w, 404, map[string]string{"error": "Not found"}) },
		"the text with a 404": func(w http.ResponseWriter) { reply(w, 404, map[string]string{"error": "Document access denied"}) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			v := setupOn(t, f, map[string]string{"a.txt": "server"})
			v.counting()
			f.DropAccess(t, v.ws)
			v.front(func(w http.ResponseWriter, r *http.Request) bool {
				if feed(r) {
					answer(w)
					return true
				}
				return false
			})
			v.passes(LostAfter + lostSpread + 4*poll)
			if !v.exists("a.txt") || !v.chosen() || !v.marked() {
				t.Fatal("removed without the workspace's own refusal")
			}
		})
	}
}

// A different account answering removes nothing.
func TestAnotherAccountRemovesNothing(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	v.counting()
	if err := v.e.DB.SetConfig(map[string]string{"issuer": "https://id.example", "sub": "u1", "org_id": "o1"}); err != nil {
		t.Fatal(err)
	}
	v.front(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/drive/device" {
			reply(w, 200, map[string]string{"issuer": "https://id.example", "sub": "u2", "org_id": "o1", "user": "someone"})
			return true
		}
		return false
	})
	f.DropAccess(t, v.ws)
	v.passes(LostAfter + lostSpread + 4*poll)
	if !v.exists("a.txt") || !v.chosen() {
		t.Fatal("a refusal from another account removed files")
	}
}

// A list alone never ends a suspicion: listed again, its feed still refused, it stays paused
// even when the head is the cursor (a pull would ask nothing). A successful request ends it.
func TestOneListDoesNotClearTheMark(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	v.counting()
	f.DropAccess(t, v.ws)
	v.sync()
	var refuse atomic.Bool
	var asked atomic.Int32
	refuse.Store(true)
	v.front(func(w http.ResponseWriter, r *http.Request) bool {
		if feed(r) {
			asked.Add(1)
			if refuse.Load() {
				reply(w, 403, map[string]string{"error": "Document access denied"})
				return true
			}
		}
		return false
	})
	f.mu.Lock()
	f.access[v.ws] = true // listed again, head unchanged
	f.mu.Unlock()
	if err := v.pass(poll); err == nil || !strings.Contains(err.Error(), "still lists it") {
		t.Fatalf("a refused, listed workspace: %v", err)
	}
	if !v.marked() {
		t.Fatal("a list alone cleared the mark")
	}
	refuse.Store(false)
	asked.Store(0)
	if err := v.pass(poll); err != nil {
		t.Fatal(err)
	}
	if v.marked() || asked.Load() == 0 {
		t.Fatalf("the mark: %v after %d requests to the workspace", v.marked(), asked.Load())
	}
}

// The count is monotonic time between passes, capped per pass: setting the clock forward or
// back changes nothing, and a long sleep adds one capped pass.
func TestLostAccessIgnoresTheWallClock(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "server"})
	v.counting()
	v.r.DropAccess(t, v.ws)
	v.sync()
	v.later(48 * time.Hour)
	v.pass(poll)
	v.later(-96 * time.Hour)
	v.pass(10 * time.Hour) // asleep: one capped pass
	v.passes(LostAfter - countCap - 3*poll)
	if !v.exists("a.txt") || !v.chosen() {
		t.Fatal("the wall clock or a sleep counted")
	}
	v.passes(lostSpread + 3*poll)
	if v.exists("a.txt") || v.chosen() {
		t.Fatal("moving the clock kept a lost workspace")
	}
}

// A head below the cursor (the server restored from an earlier state) takes a fresh snapshot,
// keeping local edits.
func TestHeadBelowTheCursor(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server", "b.txt": "b"})
	var back atomic.Bool
	var snapshots atomic.Int32
	v.front(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/snapshot") {
			snapshots.Add(1)
		}
		if lists(r) && back.Swap(false) {
			reply(w, 200, []map[string]any{{"id": v.ws, "name": "Docs", "kind": "shared", "role": "editor", "head": 0}})
			return true
		}
		return false
	})
	v.write("a.txt", "local edit")
	back.Store(true)
	v.sync()
	if snapshots.Load() == 0 {
		t.Fatal("a head below the cursor read the feed")
	}
	if b, ok := f.Read(t, v.ws, "a.txt"); !ok || string(b) != "local edit" {
		t.Fatalf("the local edit was lost: %q", b)
	}
	if v.read("b.txt") != "b" {
		t.Fatal("a server file went missing")
	}
}

// One short list is not lost access: a second list that holds the workspace leaves nothing
// recorded, however long it goes on.
func TestLostAccessNeedsASecondList(t *testing.T) {
	v := setupOn(t, newFake(t), map[string]string{"a.txt": "server"})
	v.counting()
	var n atomic.Int32
	v.front(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && lists(r) && n.Add(1)%2 == 1 {
			reply(w, 200, []any{}) // every pass's first list is short
			return true
		}
		return false
	})
	for range 30 {
		n.Store(0)
		v.pass(poll)
	}
	if !v.exists("a.txt") || !v.chosen() || v.marked() {
		t.Fatal("a short list that a second list contradicts counted as lost access")
	}
}

// KyDrive's own refusal of a workspace's feed counts only while the lists leave it out. Refused
// but still listed, it pauses with an error and nothing is recorded; at the bound, a list that
// names it keeps its files, and only once both lists leave it out does it go.
func TestRefusedFeedNeedsTheListToAgree(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	v.counting()
	var unlisted, gone atomic.Bool
	var n atomic.Int32
	v.front(func(w http.ResponseWriter, r *http.Request) bool {
		if feed(r) {
			reply(w, 403, map[string]string{"error": "Document access denied", "code": "denied"})
			return true
		}
		if lists(r) && unlisted.Load() && (gone.Load() || n.Add(1)%2 == 0) {
			reply(w, 200, []any{}) // every other list leaves it out, then every list
			return true
		}
		return false
	})
	f.Put(t, v.ws, "b.txt", []byte("moves the head, so the feed is read"))
	if err := v.pass(poll); err == nil || !strings.Contains(err.Error(), "still lists it") {
		t.Fatalf("a refused but listed workspace: %v", err)
	}
	v.passes(LostAfter + lostSpread)
	if !v.exists("a.txt") || !v.chosen() || v.marked() {
		t.Fatal("a refusal the list contradicts counted as lost access")
	}

	unlisted.Store(true)
	v.pass(poll)
	if !v.exists("a.txt") || !v.marked() {
		t.Fatal("a refusal the list confirms was not suspected, or removed files at once")
	}
	v.passes(LostAfter + lostSpread + 4*poll)
	if !v.exists("a.txt") || !v.chosen() || !v.marked() {
		t.Fatal("a list that still names the workspace at the bound let its files go")
	}
	gone.Store(true)
	v.passes(2*lostSpread + 4*poll)
	if v.exists("a.txt") || v.chosen() {
		t.Fatal("a refusal both lists confirm did not end at the bound")
	}
}

// Apply while a chosen workspace is missing from the list: its files stay, and it syncs on both
// ways once the server lists it again.
func TestApplyWhileAWorkspaceIsMissing(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	v.counting()
	f.DropAccess(t, v.ws)
	v.write("mine.txt", "local edit")
	v.sync()
	if err := v.e.Choose(context.Background(), []string{v.ws}); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if !v.exists("a.txt") || !v.exists("mine.txt") || !v.chosen() {
		t.Fatal("Apply removed the files of a workspace the server did not list")
	}
	f.mu.Lock()
	f.access[v.ws] = true
	f.mu.Unlock()
	f.Put(t, v.ws, "b.txt", []byte("new on server"))
	v.sync()
	if b, ok := f.Read(t, v.ws, "mine.txt"); !ok || string(b) != "local edit" {
		t.Fatal("the local edit did not upload once the workspace was back")
	}
	if v.read("b.txt") != "new on server" {
		t.Fatal("the server's change did not arrive once the workspace was back")
	}
}

// The mark goes with the binding: a workspace chosen again starts afresh.
func TestUnchooseForgetsTheSuspicion(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "server"})
	f.DropAccess(t, v.ws)
	v.sync()
	if !v.marked() {
		t.Fatal("not suspected")
	}
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if v.marked() {
		t.Fatal("unchoosing kept the mark")
	}
}
