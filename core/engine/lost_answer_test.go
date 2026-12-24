package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// The server saved the file but its answer to the last step never arrived. The next pass takes
// the saved file as this one: nothing is sent again, and no conflict copy appears.
func TestSavedUploadIsAdoptedWhenItsAnswerIsLost(t *testing.T) {
	for _, answer := range []string{"dropped connection", "502"} {
		for _, rel := range []string{"new.txt", "old.txt"} {
			t.Run(answer+"/"+rel, func(t *testing.T) {
				v := setup(t, map[string]string{"old.txt": "before"})
				target, _ := url.Parse(v.r.URL())
				proxy := httputil.NewSingleHostReverseProxy(target)
				var started, lost atomic.Int32
				proxy.ModifyResponse = func(r *http.Response) error {
					p := r.Request.URL.Path
					if strings.HasSuffix(p, "/upload-sessions") {
						started.Add(1)
					}
					if strings.HasSuffix(p, "/complete") && r.StatusCode/100 == 2 && lost.CompareAndSwap(0, 1) {
						return errors.New("answer lost")
					}
					return nil
				}
				proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
					if answer == "502" {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					panic(http.ErrAbortHandler)
				}
				front := httptest.NewServer(proxy)
				defer front.Close()
				v.via(front.URL)

				v.write(rel, "written here")
				// A dropped connection ends the pass; a 502 warns about this file and goes on.
				if err := v.e.Sync(context.Background()); err == nil {
					activity, _ := v.e.DB.Activity(0)
					if !slices.ContainsFunc(activity, func(a Activity) bool { return strings.Contains(a.Message, "Could not sync "+rel) }) {
						t.Errorf("an upload without an answer went unreported: %+v", activity)
					}
				}
				if lost.Load() != 1 || v.remote(rel) != "written here" {
					t.Fatalf("answers lost %d, server has %q", lost.Load(), v.remote(rel))
				}
				v.sync()
				v.sync()
				if n := started.Load(); n != 1 {
					t.Errorf("%d uploads started, want 1", n)
				}
				want := []string{"new.txt", "old.txt"}
				if rel == "old.txt" {
					want = want[1:]
				}
				if got := v.r.Paths(t, v.ws); !slices.Equal(got, want) {
					t.Errorf("server has %v, want %v", got, want)
				}
				noConflicts(t, v)
				if issues, err := v.e.DB.Issues(); err != nil || len(issues) != 0 {
					t.Errorf("issues %+v %v", issues, err)
				}
				// The saved revision is the recorded one: the next edit goes up on top of it.
				v.write(rel, "a later edit, longer")
				v.sync()
				if v.remote(rel) != "a later edit, longer" || v.read(rel) != "a later edit, longer" || started.Load() != 2 {
					t.Errorf("later edit: server %q, here %q, %d uploads", v.remote(rel), v.read(rel), started.Load())
				}
				noConflicts(t, v)
			})
		}
	}
}

// The server did what was asked and the answer never came: a server error in front of it, or a
// broken connection. The next passes must find their own work by its content and place, not
// send it twice, and leave no conflict copy.
func TestALostAnswerIsNotSentTwice(t *testing.T) {
	for _, broken := range []bool{false, true} {
		for _, c := range []struct {
			name, method, path string
			do                 func(v *env)
			want               []string
		}{
			{"new file", "POST", "/complete", func(v *env) { v.write("new.txt", "new") }, []string{"a.txt", "new.txt"}},
			{"new version", "POST", "/complete", func(v *env) { v.write("a.txt", "second version") }, []string{"a.txt"}},
			{"folder", "POST", "/folders", func(v *env) { v.write("Sub/b.txt", "b") }, []string{"Sub/b.txt", "a.txt"}},
			{"folder rename", "PUT", "/location", func(v *env) { os.Rename(v.path("Old"), v.path("New")) }, []string{"New/o.txt", "a.txt"}},
			{"rename", "PUT", "/location", func(v *env) { os.Rename(v.path("a.txt"), v.path("c.txt")) }, []string{"c.txt"}},
			{"delete", "PUT", "/trash", func(v *env) { os.Remove(v.path("a.txt")) }, nil},
		} {
			t.Run(c.name+map[bool]string{true: ", connection lost", false: ", server error"}[broken], func(t *testing.T) {
				f := newFake(t)
				v := setupOn(t, f, nil)
				v.write("a.txt", "first version")
				v.write("keep.txt", "k")
				if c.name == "folder rename" {
					v.write("Old/o.txt", "o")
				}
				v.sync()
				var lose atomic.Bool
				var done atomic.Int32
				inner := f.srv.Config.Handler
				front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != c.method || !strings.HasSuffix(r.URL.Path, c.path) {
						inner.ServeHTTP(w, r)
						return
					}
					rec := httptest.NewRecorder()
					inner.ServeHTTP(rec, r)
					if rec.Code < 300 {
						done.Add(1)
					}
					if rec.Code < 300 && lose.CompareAndSwap(true, false) {
						if broken {
							panic(http.ErrAbortHandler)
						}
						w.WriteHeader(502)
						return
					}
					for k, h := range rec.Header() {
						w.Header()[k] = h
					}
					w.WriteHeader(rec.Code)
					w.Write(rec.Body.Bytes())
				}))
				defer front.Close()
				v.via(front.URL)
				c.do(v)
				lose.Store(true)
				for range 4 {
					v.e.Sync(t.Context())
				}
				if lose.Load() {
					t.Fatal("no answer was lost")
				}
				want := append(slices.Clone(c.want), "keep.txt")
				slices.Sort(want)
				got := f.Paths(t, v.ws)
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("server has %v, want %v", got, want)
				}
				if n := done.Load(); n != 1 {
					t.Errorf("done %d times", n)
				}
				if issues, _ := v.e.DB.Issues(); len(issues) > 0 {
					t.Errorf("issues: %v", issues)
				}
				entries, err := v.e.scan(Workspace{ID: v.ws, Dir: "Docs"})
				if err != nil {
					t.Fatal(err)
				}
				var local []string
				for _, n := range entries {
					if !n.dir() {
						local = append(local, n.rel)
					}
				}
				slices.Sort(local)
				if !slices.Equal(local, want) {
					t.Errorf("here: %v, want %v", local, want)
				}
			})
		}
	}
}

// The server failed before it did anything. The change stays here and goes out later; a delete
// is not undone by a fresh copy, nor asked about again.
func TestAChangeOutlivesAServerError(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "a", "b.txt": "b", "Old/o.txt": "o"})
	var failing atomic.Bool
	inner := f.srv.Config.Handler
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" && failing.Load() {
			w.WriteHeader(503)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer front.Close()
	v.via(front.URL)
	for _, err := range []error{os.Rename(v.path("a.txt"), v.path("c.txt")), os.Rename(v.path("Old"), v.path("New")), os.Remove(v.path("b.txt"))} {
		if err != nil {
			t.Fatal(err)
		}
	}
	id := f.ID(t, v.ws, "a.txt")
	failing.Store(true)
	for range 3 {
		v.e.Sync(t.Context())
	}
	if v.exists("a.txt") || v.exists("b.txt") || v.exists("Old") || v.read("c.txt") != "a" || v.read("New/o.txt") != "o" {
		t.Error("a server error undid a change made here")
	}
	if got := f.Paths(t, v.ws); len(got) != 3 {
		t.Errorf("the server has %v", got)
	}
	failing.Store(false)
	v.sync()
	got := f.Paths(t, v.ws)
	slices.Sort(got)
	if !slices.Equal(got, []string{"New/o.txt", "c.txt"}) || f.ID(t, v.ws, "c.txt") != id {
		t.Errorf("afterwards the server has %v", got)
	}
	if issues, _ := v.e.DB.Issues(); len(issues) > 0 {
		t.Errorf("issues: %v", issues)
	}
}

// A pass can be long, and the folder can go to another app in the middle of it.
func TestTheFolderIsAskedForBeforeEachWorkspace(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "a"})
	second := f.NewWorkspace(t, "Second")
	f.Put(t, second, "b.txt", []byte("b"))
	if err := v.e.Choose(t.Context(), []string{v.ws, second}); err != nil {
		t.Fatal(err)
	}
	taken, calls := errors.New("taken"), 0
	v.e.Hold = func() error {
		if calls++; calls > 2 { // the pass, the first workspace
			return taken
		}
		return nil
	}
	if err := v.e.Sync(t.Context()); !errors.Is(err, taken) {
		t.Errorf("the pass went on: %v", err)
	}
	if _, err := os.Stat(filepath.Join(v.root, "Second", "b.txt")); err == nil {
		t.Error("the second workspace was filled in another app's folder")
	}
}

// A removal, a wait's end and a release also run without a pass: each asks for the folder first.
func TestEveryRemovalAsksForTheFolder(t *testing.T) {
	busy := errors.New("another app")
	for name, do := range map[string]func(e *Engine, ws string) error{
		"unchoose": func(e *Engine, _ string) error { return e.Choose(t.Context(), nil) },
		"wipe":     func(e *Engine, _ string) error { return e.StartWipe() },
		"keep": func(e *Engine, _ string) error {
			return errors.Join(e.DB.Set(wipeKey, wipeConfirmed), os.Rename(filepath.Join(e.Root, "Docs"), filepath.Join(e.Root, "away")), e.KeepFiles())
		},
		"release": func(e *Engine, _ string) error { return e.StartRelease() },
		"evict": func(e *Engine, ws string) error {
			return e.evict(Workspace{ID: ws, Dir: "Docs"}, "a.txt", deleteFacts{Cause: causeUnchoose})
		},
		"delete": func(e *Engine, ws string) error { return e.Delete(t.Context(), ws, "a.txt", "") },
	} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, map[string]string{"a.txt": "a"})
			v.e.Hold = func() error { return busy }
			if err := do(v.e, v.ws); !errors.Is(err, busy) {
				t.Fatal(err)
			}
			if all, err := v.e.DB.Bindings(); err != nil || len(all) != 1 {
				t.Fatalf("bound: %v, %v", all, err)
			}
			if it, err := v.e.DB.ItemAt(v.ws, "a.txt"); err != nil || it == nil {
				t.Fatalf("record: %v, %v", it, err)
			}
			if name != "keep" && v.read("a.txt") != "a" {
				t.Fatal("the file changed")
			}
		})
	}
}

// Only the very folder that was synced counts as moved here: a disk gives a freed ID away again.
func TestAnotherFolderWithTheSameIDIsNotTheMovedOne(t *testing.T) {
	v := setup(t, map[string]string{"Old/o.txt": "o"})
	it, err := v.e.DB.ItemAt(v.ws, "Old")
	if err != nil || it == nil {
		t.Fatal(it, err)
	}
	if it.LocalCtime == 0 {
		t.Skip("this disk does not say when a folder was made")
	}
	fi, err := os.Lstat(v.path("Old"))
	if err != nil {
		t.Fatal(err)
	}
	if !it.isAt(v.path("Old"), fi) {
		t.Error("not the synced folder")
	}
	it.LocalCtime++
	if it.isAt(v.path("Old"), fi) {
		t.Error("a folder made at another time")
	}
}

// A sync folder that a pass itself makes is asked for before anything is put into it.
func TestAFolderMadeInAPassIsAskedForFirst(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a"})
	busy := errors.New("another app")
	v.e.Root = filepath.Join(t.TempDir(), "new")
	v.e.Hold = func() error {
		if missing(v.e.Root) {
			return nil
		}
		return busy
	}
	if _, err := v.e.makeWorkspaceFolder(filepath.Join(v.e.Root, "Docs")); !errors.Is(err, busy) {
		t.Fatal(err)
	}
	if all, _ := os.ReadDir(v.e.Root); len(all) != 0 {
		t.Fatalf("made %v", all)
	}
}
