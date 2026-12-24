package engine

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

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
