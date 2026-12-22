package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// all matches every value of a field in a mayDeleteYes row.
const all = -1

// mayDeleteYes is the whole list of fact combinations that may delete synced copies, written
// out independently of mayDelete; every other combination keeps them. The PR carries it.
var mayDeleteYes = []struct {
	cause, first, second, probe, identity, counted, headBack, wipe int
}{
	{int(causeUnchoose), all, all, all, all, all, all, all},
	{int(causeWipe), all, all, all, all, all, all, 1},
	{int(causeMoved), all, all, all, all, all, 0, all},
	{int(causeFeed), all, all, all, all, all, 0, all},
	{int(causeSnapshot), all, all, all, all, all, 0, all},
	{int(causeOlder), all, all, all, all, all, 0, all},
	{int(causeLost), int(listAbsent), int(listAbsent), int(probeRefused), int(identitySame), 1, 0, all},
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Every combination of facts, checked against the written list: mayDelete says yes exactly
// for the rows listed, and for nothing else.
func TestMayDeleteTable(t *testing.T) {
	match := func(want, got int) bool { return want == all || want == got }
	var yes, n int
	for c := range causeCount {
		for first := range listingCount {
			for second := range listingCount {
				for p := range probeCount {
					for id := range identityCount {
						for _, counted := range []bool{false, true} {
							for _, back := range []bool{false, true} {
								for _, wipe := range []bool{false, true} {
									f := deleteFacts{Cause: c, First: first, Second: second, Probe: p, Identity: id, Counted: counted, HeadBack: back, Wipe: wipe}
									want := false
									for _, r := range mayDeleteYes {
										if match(r.cause, int(c)) && match(r.first, int(first)) && match(r.second, int(second)) &&
											match(r.probe, int(p)) && match(r.identity, int(id)) && match(r.counted, b2i(counted)) &&
											match(r.headBack, b2i(back)) && match(r.wipe, b2i(wipe)) {
											want = true
										}
									}
									if got := mayDelete(f); got != want {
										t.Errorf("mayDelete(%+v) = %v, want %v", f, got, want)
									}
									n++
									if want {
										yes++
									}
								}
							}
						}
					}
				}
			}
		}
	}
	// 7 causes x 4 x 4 x 4 x 3 x 2 x 2 x 2; of them, lost access is yes in exactly two (wipe
	// either way).
	if n != 10752 || yes != 1536+768+4*768+2 {
		t.Fatalf("%d combinations, %d yes", n, yes)
	}
	if mayDelete(deleteFacts{Cause: causeCount}) || mayDelete(deleteFacts{Cause: -1}) {
		t.Fatal("an unknown cause may delete")
	}
}

// frontLists puts a proxy before the server that answers a request itself when handle returns
// true, and passes every successful workspace list through edit.
func (v *env) frontLists(handle func(w http.ResponseWriter, r *http.Request) bool, edit func([]map[string]any) []map[string]any) {
	target, _ := url.Parse(v.r.URL())
	proxy := httputil.NewSingleHostReverseProxy(target)
	direct := proxy.Director
	proxy.Director = func(r *http.Request) {
		direct(r)
		r.Header.Del("Accept-Encoding") // a plain body to edit
	}
	proxy.ModifyResponse = func(res *http.Response) error {
		if edit == nil || !lists(res.Request) || res.Request.Method != http.MethodGet || res.StatusCode != 200 {
			return nil
		}
		var list []map[string]any
		err := json.NewDecoder(res.Body).Decode(&list)
		res.Body.Close()
		if err != nil {
			return err
		}
		b, _ := json.Marshal(edit(list))
		res.Body = io.NopCloser(bytes.NewReader(b))
		res.ContentLength = int64(len(b))
		res.Header.Set("Content-Length", strconv.Itoa(len(b)))
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handle == nil || !handle(w, r) {
			proxy.ServeHTTP(w, r)
		}
	}))
	v.t.Cleanup(srv.Close)
	v.via(srv.URL)
}

// listEntry keeps the workspace's own list entry as the server gave it, to put back later.
type listEntry struct {
	mu sync.Mutex
	m  map[string]any
}

func (en *listEntry) keep(ws string, list []map[string]any) {
	en.mu.Lock()
	defer en.mu.Unlock()
	for _, m := range list {
		if m["id"] == ws {
			en.m = m
		}
	}
}

func (en *listEntry) get() map[string]any {
	en.mu.Lock()
	defer en.mu.Unlock()
	return en.m
}

// The second list at the bound names the workspace: nothing goes on that try, whatever the
// workspace itself says; mark and files stay, and once both lists leave it out it goes.
func TestSecondListNamingItAtTheBoundKeepsFiles(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "server"})
	v.counting()
	var own listEntry
	var inject atomic.Bool
	var n atomic.Int32
	v.frontLists(nil, func(list []map[string]any) []map[string]any {
		own.keep(v.ws, list)
		if inject.Load() && n.Add(1) == 2 && own.get() != nil {
			list = append(list, own.get()) // the pass's second list: only asked at the bound
		}
		return list
	})
	v.sync()
	if own.get() == nil {
		t.Fatal("the list never named the workspace")
	}
	v.r.DropAccess(t, v.ws)
	v.sync()
	if !v.marked() {
		t.Fatal("not suspected")
	}
	inject.Store(true)
	for end := v.mono + LostAfter + 2*lostSpread + 6*poll; v.mono < end; {
		n.Store(0)
		v.pass(poll)
	}
	if !v.exists("a.txt") || !v.chosen() || !v.marked() {
		t.Fatal("a second list naming the workspace at the bound let its files go")
	}
	inject.Store(false)
	v.passes(2*lostSpread + 4*poll)
	if v.exists("a.txt") || v.chosen() {
		t.Fatal("both lists leaving it out did not end it")
	}
}

// A 410 is proof of access only as KyDrive's own answer for an expired cursor, followed by a
// snapshot that succeeds. A proxy's plain 410, or a snapshot that fails, keeps the mark; the
// server's 410 with a refused snapshot ends it at the bound.
func TestOnlyKyDrivesOwn410FollowedByASnapshotCounts(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "server"})
	v.counting()
	var mode atomic.Int32 // 0: pass through, 1: a plain 410, 2: KyDrive's 410 and a failing snapshot, 3: KyDrive's 410
	v.frontLists(func(w http.ResponseWriter, r *http.Request) bool {
		m := mode.Load()
		switch {
		case m == 0:
		case strings.HasSuffix(r.URL.Path, "/changes") && m == 1:
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusGone)
			io.WriteString(w, "Gone\n")
			return true
		case strings.HasSuffix(r.URL.Path, "/changes"):
			reply(w, 410, map[string]string{"error": "Change cursor expired; take a new snapshot"})
			return true
		case strings.HasSuffix(r.URL.Path, "/snapshot") && m == 2:
			reply(w, 503, map[string]string{"error": "Drive operation failed"})
			return true
		}
		return false
	}, nil)
	v.r.DropAccess(t, v.ws)
	v.sync()
	if !v.marked() {
		t.Fatal("not suspected")
	}
	for _, m := range []int32{1, 2} {
		mode.Store(m)
		v.passes(LostAfter + 2*lostSpread + 6*poll)
		if !v.exists("a.txt") || !v.chosen() || !v.marked() {
			t.Fatalf("mode %d: a 410 without a successful snapshot cleared the mark or removed files", m)
		}
	}
	mode.Store(3)
	v.passes(2*lostSpread + 4*poll)
	if v.exists("a.txt") || v.chosen() {
		t.Fatal("KyDrive's 410 and a refused snapshot did not end it")
	}
}

// Without a successful answer naming this computer's account nothing is removed: a 404 from
// the device route (an older server, a changed address, a proxy) keeps the files and says so.
func TestNoConfirmedAccountRemovesNothing(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "server"})
	v.counting()
	v.frontLists(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/drive/device" {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, "404 page not found\n")
			return true
		}
		return false
	}, nil)
	v.r.DropAccess(t, v.ws)
	v.sync()
	var shown bool
	for end := v.mono + LostAfter + 2*lostSpread + 6*poll; v.mono < end; {
		if err := v.pass(poll); err != nil && strings.Contains(err.Error(), "could not confirm this computer's account") {
			shown = true
		}
	}
	if !v.exists("a.txt") || !v.chosen() || !v.marked() {
		t.Fatal("removed without a confirmed account")
	}
	if !shown {
		t.Fatal("the kept files were not explained")
	}
}

// An account linked before the device route recorded no identity: it learns it at the next
// successful contact, keeps the files on that try, and matches from the next.
func TestOldAccountLearnsItsIdentityFirst(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "server"})
	v.counting()
	if err := v.e.DB.SetConfig(map[string]string{"user_id": "", "issuer": "", "sub": "", "org_id": "", "identity_checked": "1"}); err != nil {
		t.Fatal(err)
	}
	v.r.DropAccess(t, v.ws)
	v.sync()
	for end := v.mono + LostAfter + 2*lostSpread + 6*poll; ; {
		err := v.pass(poll)
		if err != nil && strings.Contains(err.Error(), "has not confirmed this computer's account before") {
			break
		}
		if v.mono >= end || !v.exists("a.txt") {
			t.Fatalf("no account recorded, yet: %v (a.txt there: %v)", err, v.exists("a.txt"))
		}
	}
	if !v.exists("a.txt") || !v.chosen() || v.e.DB.Get("user_id") == "" && v.e.DB.Get("issuer") == "" {
		t.Fatal("the first contact removed files or recorded nothing")
	}
	v.passes(2*lostSpread + 4*poll)
	if v.exists("a.txt") || v.chosen() {
		t.Fatal("the recorded account did not confirm it")
	}
}

// A head below the cursor (a server restored from an earlier state) deletes nothing: what its
// snapshot lacks is kept in Unsynced/ with a notice, and is not uploaded again. Ordinary
// removals with a rising head still delete.
func TestHeadBackDeletesNothing(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a", "b.txt": "b", "c.txt": "c"})
	var back atomic.Bool
	v.frontLists(nil, func(list []map[string]any) []map[string]any {
		if back.Swap(false) {
			for _, m := range list {
				if m["id"] == v.ws {
					m["head"] = 0
				}
			}
		}
		return list
	})
	v.r.Remove(t, v.ws, "b.txt") // as if the restored state never had it
	back.Store(true)
	v.sync()
	if v.exists("b.txt") {
		t.Fatal("b.txt is back in the folder")
	}
	if b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "b.txt")); err != nil || string(b) != "b" {
		t.Fatalf("b.txt was deleted after the head went back: %q %v", b, err)
	}
	v.sync()
	if _, ok := v.r.Read(t, v.ws, "b.txt"); ok || v.exists("b.txt") {
		t.Fatal("the kept copy was uploaded again")
	}
	if v.read("a.txt") != "a" || v.read("c.txt") != "c" {
		t.Fatal("the snapshot lost a file the server has")
	}
	v.r.Remove(t, v.ws, "c.txt")
	v.sync()
	if v.exists("c.txt") {
		t.Fatal("an ordinary removal no longer deletes")
	}
	if _, err := os.Stat(filepath.Join(v.root, Unsynced, "Docs", "c.txt")); err == nil {
		t.Fatal("an ordinary removal kept its copy in Unsynced/")
	}
}

// A head below the cursor with an older version of a synced file: the newer copy here is kept
// in Unsynced/, not overwritten. Fake only: the real server never lowers a revision.
func TestHeadBackKeepsTheNewerCopy(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "v1"})
	f.Put(t, v.ws, "a.txt", []byte("v2"))
	v.sync()
	id := f.ID(t, v.ws, "a.txt")
	f.mu.Lock()
	f.items[id].rev--
	f.items[id].data = []byte("v1")
	f.mu.Unlock()
	var back atomic.Bool
	v.frontLists(nil, func(list []map[string]any) []map[string]any {
		if back.Swap(false) {
			for _, m := range list {
				if m["id"] == v.ws {
					m["head"] = 0
				}
			}
		}
		return list
	})
	back.Store(true)
	if err := v.e.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "a.txt")); err != nil || string(b) != "v2" {
		t.Fatalf("the newer copy was overwritten: %q %v", b, err)
	}
	if v.read("a.txt") != "v1" {
		t.Fatal("the server's version did not arrive")
	}
}
