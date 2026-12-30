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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

// all matches every value of a field in a mayDeleteYes row.
const all = -1

// mayDeleteYes is the whole list of fact combinations that may delete synced copies, written
// out independently of mayDelete; every other combination keeps them. The PR carries it.
var mayDeleteYes = []struct {
	cause, first, second, probe, identity, counted, headBack, wipe, sealed int
}{
	{int(causeUnchoose), all, all, all, all, all, all, all, 0},
	{int(causeWipe), all, all, all, all, all, all, 1, all},
	{int(causeMoved), all, all, all, all, all, 0, all, all},
	{int(causeFeed), all, all, all, all, all, 0, all, all},
	{int(causeSnapshot), all, all, all, all, all, 0, all, all},
	{int(causeReplaced), all, all, all, all, all, 0, all, all},
	{int(causeDeleted), all, all, all, all, all, 0, all, all},
	{int(causeLost), int(listAbsent), int(listAbsent), int(probeRefused), int(identitySame), 1, 0, all, all},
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
								for bits := range 4 {
									wipe, sealed := bits&1 != 0, bits&2 != 0
									f := deleteFacts{Cause: c, First: first, Second: second, Probe: p, Identity: id, Counted: counted, HeadBack: back, Wipe: wipe, Sealed: sealed}
									want := false
									for _, r := range mayDeleteYes {
										if match(r.cause, int(c)) && match(r.first, int(first)) && match(r.second, int(second)) &&
											match(r.probe, int(p)) && match(r.identity, int(id)) && match(r.counted, b2i(counted)) &&
											match(r.headBack, b2i(back)) && match(r.wipe, b2i(wipe)) && match(r.sealed, b2i(sealed)) {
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
	// 8 causes x 4 x 4 x 4 x 3 x 2 x 2 x 2 x 2; of them, lost access is yes in exactly four
	// (wipe and sealed either way).
	if n != 24576 || yes != 1536+2*(768+5*768+2) {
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
		if err := v.pass(poll); err != nil && strings.Contains(err.Error(), "could not confirm this "+brand.Device+"'s account") {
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
		if err != nil && strings.Contains(err.Error(), "has not confirmed this "+brand.Device+"'s account before") {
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
	back := v.headBack()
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

// headBack makes the next list report the workspace's head as 0, once per Store(true).
func (v *env) headBack() *atomic.Bool { return v.headBackFront(nil) }

// headBackFront is headBack behind a proxy that answers what handle takes.
func (v *env) headBackFront(handle func(w http.ResponseWriter, r *http.Request) bool) *atomic.Bool {
	back := new(atomic.Bool)
	v.frontLists(handle, func(list []map[string]any) []map[string]any {
		if back.Swap(false) {
			for _, m := range list {
				if m["id"] == v.ws {
					m["head"] = 0
				}
			}
		}
		return list
	})
	return back
}

// kept reads rel from the workspace's folder in Unsynced/, "" when it is not there.
func (v *env) kept(rel string) string {
	b, _ := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", filepath.FromSlash(rel)))
	return string(b)
}

// restoreFile gives a file on the fake other content, its revision moved by d, without a feed
// entry, as a restored server has it.
func (f *fake) restoreFile(t *testing.T, ws, rel, data string, d int64) {
	id := f.ID(t, ws, rel)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items[id].rev += d
	f.items[id].data = []byte(data)
}

// A head below the cursor with another version of a synced file, whatever its revision: the
// copy here is kept in Unsynced/, not overwritten. Fake only: the real server never lowers or
// reuses a revision without a restore.
func TestHeadBackKeepsACopyThatDiffers(t *testing.T) {
	for name, d := range map[string]int64{"older": -1, "same revision": 0, "newer": 1} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			v := setupOn(t, f, map[string]string{"a.txt": "v1", "same.txt": "same"})
			f.Put(t, v.ws, "a.txt", []byte("v2"))
			v.sync()
			f.restoreFile(t, v.ws, "a.txt", "server", d)
			f.restoreFile(t, v.ws, "same.txt", "same", d)
			v.headBack().Store(true)
			v.sync()
			if got := v.kept("a.txt"); got != "v2" {
				t.Fatalf("the copy here was overwritten: %q in Unsynced/", got)
			}
			if v.read("a.txt") != "server" || v.read("same.txt") != "same" {
				t.Fatal("the server's versions did not arrive")
			}
			if v.kept("same.txt") != "" {
				t.Fatal("a copy equal to the server's was kept twice")
			}
		})
	}
}

// A copy a head-back snapshot could not move to Unsynced/ is still kept, never deleted, by
// the passes that try again, across restarts, though they see an ordinary head. What the
// snapshot confirmed is deleted as usual by a later removal.
func TestHeadBackOutlivesAFailedMove(t *testing.T) {
	v := setup(t, map[string]string{"b.txt": "b", "c.txt": "c", "d/x.txt": "x"})
	back := v.headBack()
	v.r.Remove(t, v.ws, "b.txt")
	v.r.Remove(t, v.ws, "d")
	dir := filepath.Join(v.root, Unsynced)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	readOnly(t, dir)
	back.Store(true)
	for range 3 {
		v.sync()
		if v.read("b.txt") != "b" || v.read("d/x.txt") != "x" {
			t.Fatal("a copy that could not be kept in Unsynced/ was deleted")
		}
		v.restart()
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if v.kept("b.txt") != "b" || v.kept("d/x.txt") != "x" || v.exists("b.txt") || v.exists("d") {
		t.Fatalf("not kept in Unsynced/: b.txt %q, d/x.txt %q", v.kept("b.txt"), v.kept("d/x.txt"))
	}
	v.r.Remove(t, v.ws, "c.txt")
	v.sync()
	if v.exists("c.txt") || v.kept("c.txt") != "" {
		t.Fatal("a confirmed copy's ordinary removal did not delete it")
	}
}

// The same for a copy that differs from the restored server's: a retry does not overwrite it,
// nor does the removal of the folder above it delete it.
func TestHeadBackOutlivesAFailedReplace(t *testing.T) {
	for _, removed := range []bool{false, true} {
		f := newFake(t)
		v := setupOn(t, f, map[string]string{"d/a.txt": "here"})
		back := v.headBack()
		f.restoreFile(t, v.ws, "d/a.txt", "server", 0)
		dir := filepath.Join(v.root, Unsynced)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		readOnly(t, dir)
		back.Store(true)
		v.sync()
		v.restart()
		v.sync()
		if v.read("d/a.txt") != "here" {
			t.Fatal("a retry overwrote the copy")
		}
		if removed {
			f.Remove(t, v.ws, "d")
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		v.restart()
		v.sync()
		if got := v.kept("d/a.txt"); got != "here" {
			t.Fatalf("folder removed %v: the copy is gone: %q in Unsynced/", removed, got)
		}
		if !removed && v.read("d/a.txt") != "server" {
			t.Fatal("the server's version did not arrive")
		}
	}
}

// A head-back snapshot cut off before its end is taken again, by a new core too, though the
// server's head has passed the cursor since: what the restore lost has no feed entry. An
// unchoose forgets it.
func TestHeadBackSnapshotCutOff(t *testing.T) {
	v := setup(t, map[string]string{"b.txt": "b", "lost.txt": "lost"})
	var back, fail atomic.Bool
	v.frontLists(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/snapshot") && fail.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return true
		}
		return false
	}, func(list []map[string]any) []map[string]any {
		for _, m := range list {
			if m["id"] == v.ws && back.Load() {
				m["head"] = 0
			}
		}
		return list
	})
	v.r.Remove(t, v.ws, "b.txt")
	back.Store(true)
	fail.Store(true)
	if err := v.e.Sync(context.Background()); err == nil {
		t.Fatal("the snapshot did not fail")
	}
	if f, ok := v.r.(*fake); ok {
		id := f.ID(t, v.ws, "lost.txt")
		f.mu.Lock()
		delete(f.items, id)
		f.mu.Unlock()
	}
	back.Store(false)
	fail.Store(false)
	v.restart()
	v.sync()
	if v.exists("b.txt") || v.kept("b.txt") != "b" {
		t.Fatalf("b.txt was not kept after the snapshot was cut off: %q", v.kept("b.txt"))
	}
	if v.e.DB.Get(headBackKey(v.ws)) != "" {
		t.Fatal("the finished snapshot is still recorded as cut off")
	}
	if _, ok := v.r.(*fake); ok && v.kept("lost.txt") != "lost" {
		t.Fatal("the snapshot was not taken again: a file the restore lost still reads as synced")
	}
	back.Store(true)
	fail.Store(true)
	if err := v.e.Sync(context.Background()); err == nil || v.e.DB.Get(headBackKey(v.ws)) == "" {
		t.Fatal("the second cut off is not recorded", err)
	}
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if v.e.DB.Get(headBackKey(v.ws)) != "" {
		t.Fatal("an unchoose left the snapshot due")
	}
}

// A copy that comes back to its place while the restored server's version downloads is not
// overwritten: the next pass keeps it in Unsynced/. Fake only, as above.
func TestHeadBackCopyPutBackDuringDownload(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "here"})
	away := filepath.Join(t.TempDir(), "a.txt")
	var once sync.Once
	back := v.headBackFront(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/download") {
			once.Do(func() {
				if err := os.Rename(away, v.path("a.txt")); err != nil {
					t.Error(err)
				}
			})
		}
		return false
	})
	f.restoreFile(t, v.ws, "a.txt", "server", 0)
	if err := os.Rename(v.path("a.txt"), away); err != nil {
		t.Fatal(err)
	}
	back.Store(true)
	v.sync()
	if v.read("a.txt") != "here" {
		t.Fatal("the copy put back during the download was overwritten")
	}
	v.restart()
	v.sync()
	if v.kept("a.txt") != "here" || v.read("a.txt") != "server" {
		t.Fatalf("not settled: %q in Unsynced/, %q in place", v.kept("a.txt"), v.read("a.txt"))
	}
}

// waiting lists the paths shown as waiting.
func (v *env) waiting() []string {
	v.t.Helper()
	issues, err := v.e.DB.Issues()
	if err != nil {
		v.t.Fatal(err)
	}
	var out []string
	for _, i := range issues {
		if i.Kind == "waiting" {
			out = append(out, i.Path)
		}
	}
	slices.Sort(out)
	return out
}

// Nothing is sent for an item the server has not shown since its head went back: the revision
// recorded here may name other content there. An edit, a delete, a rename and a folder wait,
// listed, until a pull settles the item. Fake only, as above.
func TestHeadBackSendsNothingForWhatWaits(t *testing.T) {
	type tc struct {
		change  func(t *testing.T, v *env)
		waiting []string
		server  map[string]string // while it waits; "" is not there
		after   map[string]string // here and on the server once settled
		kept    map[string]string
	}
	rename := func(from, to string) func(*testing.T, *env) {
		return func(t *testing.T, v *env) {
			if err := os.Rename(v.path(from), v.path(to)); err != nil {
				t.Fatal(err)
			}
		}
	}
	remove := func(rel string) func(*testing.T, *env) {
		return func(t *testing.T, v *env) {
			if err := os.RemoveAll(v.path(rel)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]tc{
		"edit": {
			change: func(t *testing.T, v *env) { v.write("d/a.txt", "edited here") }, waiting: []string{"d/a.txt"},
			server: map[string]string{"d/a.txt": "server"},
			after:  map[string]string{"d/a.txt": "server", "d/ok.txt": "ok"},
			kept:   map[string]string{"d/a.txt": "edited here"},
		},
		"delete": {
			change: remove("d/a.txt"), waiting: []string{"d/a.txt"},
			server: map[string]string{"d/a.txt": "server"},
			after:  map[string]string{"d/a.txt": "server", "d/ok.txt": "ok"},
		},
		"rename": {
			change: rename("d/a.txt", "d/b.txt"), waiting: []string{"d/b.txt"},
			server: map[string]string{"d/a.txt": "server", "d/b.txt": ""},
			after:  map[string]string{"d/a.txt": "server", "d/b.txt": "here", "d/ok.txt": "ok"},
		},
		"delete its folder": {
			change: remove("d"), waiting: []string{"d"},
			server: map[string]string{"d/a.txt": "server", "d/ok.txt": ""},
			after:  map[string]string{"d/a.txt": "server", "d/ok.txt": ""},
		},
		"rename its folder": {
			change: rename("d", "e"), // the folder itself was confirmed
			server: map[string]string{"e/a.txt": "server", "e/ok.txt": "ok"},
			after:  map[string]string{"e/a.txt": "server", "e/ok.txt": "ok", "d/a.txt": ""},
			kept:   map[string]string{"e/a.txt": "here"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			v := setupOn(t, f, map[string]string{"d/a.txt": "here", "d/ok.txt": "ok"})
			back := v.headBack()
			v.e.Memory = NewMemory() // the retry backs off: pulls leave it to the pushes
			f.restoreFile(t, v.ws, "d/a.txt", "server", 0)
			dir := filepath.Join(v.root, Unsynced)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			readOnly(t, dir)
			back.Store(true)
			v.sync()
			v.sync() // the retry fails once, so it backs off
			if v.read("d/a.txt") != "here" {
				t.Fatal("the copy was overwritten")
			}
			if len(v.waiting()) != 0 {
				t.Fatal("an unchanged copy is listed as waiting to be sent")
			}
			c.change(t, v)
			for range 2 {
				v.sync()
				for rel, want := range c.server {
					if got, ok := f.Read(t, v.ws, rel); string(got) != want || ok != (want != "") {
						t.Fatalf("%s on the server while it waits: %q %v, want %q", rel, got, ok, want)
					}
				}
				if got := v.waiting(); !slices.Equal(got, c.waiting) {
					t.Fatalf("listed as waiting: %q, want %q", got, c.waiting)
				}
			}
			os.Chmod(dir, 0o755)
			for range 2 {
				v.restart()
				v.sync()
			}
			for rel, want := range c.after {
				got, ok := f.Read(t, v.ws, rel)
				if string(got) != want || ok != (want != "") || v.exists(rel) != ok || ok && v.read(rel) != want {
					t.Fatalf("%s once settled: %q %v on the server, here %v, want %q", rel, got, ok, v.exists(rel), want)
				}
			}
			for rel, want := range c.kept {
				if v.kept(rel) != want {
					t.Fatalf("%s in Unsynced/: %q, want %q", rel, v.kept(rel), want)
				}
			}
			if got := v.waiting(); len(got) != 0 {
				t.Fatalf("still listed as waiting: %q", got)
			}
		})
	}
}

// The notice that something waits goes when the workspace is no longer chosen or only read.
func TestHeadBackWaitingEnds(t *testing.T) {
	for _, reader := range []bool{false, true} {
		f := newFake(t)
		v := setupOn(t, f, map[string]string{"a.txt": "here"})
		role := "editor"
		v.frontLists(nil, func(list []map[string]any) []map[string]any {
			for _, m := range list {
				m["role"] = role
				if role == "editor" {
					m["head"] = 0
				}
			}
			return list
		})
		f.restoreFile(t, v.ws, "a.txt", "server", 0)
		dir := filepath.Join(v.root, Unsynced)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		readOnly(t, dir)
		v.write("a.txt", "edited here")
		v.sync()
		if got := v.waiting(); !slices.Equal(got, []string{"a.txt"}) {
			t.Fatalf("listed as waiting: %q", got)
		}
		if reader {
			role = "reader"
			v.sync()
		} else {
			os.Chmod(dir, 0o755)
			if err := v.e.Choose(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
		}
		if got := v.waiting(); len(got) != 0 {
			t.Fatalf("reader %v: still listed as waiting: %q", reader, got)
		}
	}
}

// A folder the restored server has under another name, which cannot move there yet, waits
// with everything moved into it or renamed with it: none of it is trashed on the server.
func TestHeadBackFolderWaits(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"d/x.txt": "x", "top.txt": "top", "other/y.txt": "y"})
	back := v.headBack()
	f.mu.Lock()
	f.find(v.ws, "d").name = "z" // no feed entry, as a restored server has it
	f.mu.Unlock()
	v.write("z", "in the way")
	now := time.Now()
	if err := os.Chtimes(v.path("z"), now, now); err != nil {
		t.Fatal(err)
	}
	v.e.Settle = time.Hour // z is still being written: not sent, so it stays in the way
	back.Store(true)
	v.sync()
	for _, m := range [][2]string{{"top.txt", "d/top.txt"}, {"other", "d/other"}, {"d", "e"}} {
		if err := os.Rename(v.path(m[0]), v.path(m[1])); err != nil {
			t.Fatal(err)
		}
		switch m[0] {
		case "other":
			v.write("d/new.txt", "new")
		case "d":
			v.write("e/x.txt", "x edited") // no longer recognised as d/x.txt moved
		}
		v.sync()
		got := f.Paths(t, v.ws)
		slices.Sort(got)
		if want := []string{"other/y.txt", "top.txt", "z/x.txt"}; !slices.Equal(got, want) {
			t.Fatalf("after moving %s: the server has %q, want %q", m[0], got, want)
		}
		if len(v.waiting()) == 0 {
			t.Fatalf("after moving %s: nothing is listed as waiting", m[0])
		}
	}
	if err := os.Remove(v.path("z")); err != nil {
		t.Fatal(err)
	}
	v.e.Settle = 0
	for range 3 {
		v.restart()
		v.sync()
	}
	for rel, want := range map[string]string{"e/x.txt": "x edited", "e/top.txt": "top", "e/other/y.txt": "y", "e/new.txt": "new"} {
		if v.read(rel) != want || v.remote(rel) != want {
			t.Fatalf("%s did not settle", rel)
		}
	}
	if got := v.waiting(); len(got) != 0 {
		t.Fatalf("still listed as waiting: %q", got)
	}
}

// A file and a folder deleted here, which the restored server still has as recorded, are
// confirmed by its snapshot: the delete is sent.
func TestHeadBackConfirmsADeletedCopy(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a", "d/x.txt": "x", "b.txt": "b"})
	back := v.headBack()
	for _, rel := range []string{"a.txt", "d"} {
		if err := os.RemoveAll(v.path(rel)); err != nil {
			t.Fatal(err)
		}
	}
	back.Store(true)
	v.sync()
	if got := v.r.Paths(t, v.ws); !slices.Equal(got, []string{"b.txt"}) {
		t.Fatalf("the server has %q, want only b.txt", got)
	}
	if v.exists("a.txt") || v.exists("d") || len(v.waiting()) != 0 {
		t.Fatal("the deletes were undone or wait")
	}
}

// A 410 that is not KyDrive's own (a proxy's) is an error of the pass: no snapshot, and
// nothing here or in the record changes.
func TestPlainGoneTakesNoSnapshot(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a", "b.txt": "b"})
	var on atomic.Bool
	var snapshots atomic.Int32
	v.frontLists(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/snapshot") {
			snapshots.Add(1)
		}
		if on.Load() && strings.HasSuffix(r.URL.Path, "/changes") {
			http.Error(w, "gone", http.StatusGone)
			return true
		}
		return false
	}, nil)
	before, _ := v.e.workspace(v.ws)
	v.r.Remove(t, v.ws, "b.txt")
	on.Store(true)
	if err := v.e.Sync(context.Background()); api.Status(err) != http.StatusGone {
		t.Fatalf("the pass ended with %v", err)
	}
	after, _ := v.e.workspace(v.ws)
	if snapshots.Load() != 0 || !v.exists("b.txt") || after != before {
		t.Fatalf("%d snapshots, b.txt here %v, record %+v, was %+v", snapshots.Load(), v.exists("b.txt"), after, before)
	}
	on.Store(false)
	v.sync()
	if v.exists("b.txt") || snapshots.Load() != 0 {
		t.Fatal("the feed did not go on")
	}
}
