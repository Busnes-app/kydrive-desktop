package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

type interceptTrash func(*http.Request) (*http.Response, error)

func (f interceptTrash) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A colleague writes after the existing feed check, just before the trash request reaches
// the server. Only the server's atomic head precondition can close this last window.
func TestFolderTrashRefusesAChangeAfterItsFeedCheck(t *testing.T) {
	v := setup(t, map[string]string{"folder/old.txt": "old"})
	folder := v.r.ID(t, v.ws, "folder")
	if err := os.RemoveAll(v.path("folder")); err != nil {
		t.Fatal(err)
	}
	var injected atomic.Bool
	transport := v.e.API.HTTP.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	v.e.API.HTTP = &http.Client{Transport: interceptTrash(func(r *http.Request) (*http.Response, error) {
		if r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/folders/"+folder+"/trash") && injected.CompareAndSwap(false, true) {
			v.r.Put(t, v.ws, "folder/new.txt", []byte("colleague"))
		}
		return transport.RoundTrip(r)
	})}
	v.sync()
	if _, ok := v.r.Read(t, v.ws, "folder/new.txt"); !ok {
		t.Fatal("folder trash lost a colleague's concurrent file")
	}
	it, err := v.e.DB.ItemAt(v.ws, "folder")
	if err != nil || it == nil || it.State != "synced" {
		t.Fatalf("409 discarded or stranded folder state: %+v,%v", it, err)
	}
	v.sync()
	if b, err := os.ReadFile(v.path("folder/new.txt")); err != nil || string(b) != "colleague" {
		t.Fatalf("next pull did not preserve the new file: %q,%v", b, err)
	}
}

// An older server cannot refuse the delete of a folder that changed meanwhile, so none is sent to it
// without that condition: the delete waits, said once, and what a colleague adds stays.
func TestFolderTrashWaitsOnAnOlderServer(t *testing.T) {
	t.Run("nothing added", func(t *testing.T) { folderTrashOnAnOlderServer(t, false) })
	t.Run("a colleague adds a file", func(t *testing.T) { folderTrashOnAnOlderServer(t, true) })
}

func folderTrashOnAnOlderServer(t *testing.T, added bool) {
	v := setupOn(t, newFake(t), map[string]string{"folder/old.txt": "old", "gone.txt": "gone"})
	if err := errors.Join(os.RemoveAll(v.path("folder")), os.Remove(v.path("gone.txt"))); err != nil {
		t.Fatal(err)
	}
	var heads, legacy atomic.Int32
	transport := v.e.API.HTTP.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	v.e.API.HTTP = &http.Client{Transport: interceptTrash(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/drive/device" { // the older server has no device-account route
			return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`404 page not found`))}, nil
		}
		if r.Method == "PUT" && strings.Contains(r.URL.Path, "/folders/") && strings.HasSuffix(r.URL.Path, "/trash") {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			var body map[string]any
			if err := json.Unmarshal(b, &body); err != nil {
				t.Fatal(err)
			}
			if _, ok := body["head"]; ok {
				if heads.Add(1) == 1 && added {
					v.r.Put(t, v.ws, "folder/new.txt", []byte("colleague"))
				}
				return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"invalid drive input"}`))}, nil
			}
			legacy.Add(1)
		}
		return transport.RoundTrip(r)
	})}
	for range 3 {
		v.sync()
	}
	if heads.Load() == 0 || legacy.Load() != 0 {
		t.Fatalf("head=%d legacy=%d; expected only requests with the condition", heads.Load(), legacy.Load())
	}
	server, waiting := []string{"folder/old.txt"}, []string{"folder"}
	if added {
		// The folder comes back with it. What was deleted here goes on its own, checked by its revision.
		server, waiting = []string{"folder/new.txt"}, nil
	}
	if got := v.r.Paths(t, v.ws); !slices.Equal(got, server) || v.exists("folder/old.txt") || v.exists("folder/new.txt") != added {
		t.Fatalf("on the server %v, here %v", got, tree(t, v.path("")))
	}
	if got := v.waiting(); !slices.Equal(got, waiting) || v.told("too old") != 1 {
		t.Fatalf("waiting %v, told %d times", got, v.told("too old"))
	}
}

// What was deleted here is back by the time its turn comes, as when an app saves it again: the server's
// copy stays, and so does the record.
func TestTrashLooksAgainRightBefore(t *testing.T) {
	for name, back := range map[string]func(v *env){
		"file":            func(v *env) { v.write("b.txt", "b") },
		"file, edited":    func(v *env) { v.write("b.txt", "edited") },
		"folder":          func(v *env) { mkdir(v.t, v.path("c")) },
		"with its folder": func(v *env) { v.write("c/d/3.txt", "3") },
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{"a.txt": "a", "b.txt": "b", "c/d/3.txt": "3", "top.txt": "top"}
			v := setupOn(t, newFake(t), files)
			rel := "b.txt"
			if strings.Contains(name, "folder") {
				rel = "c"
			}
			id := v.r.ID(t, v.ws, rel)
			if err := errors.Join(os.Remove(v.path("a.txt")), os.RemoveAll(v.path(rel))); err != nil {
				t.Fatal(err)
			}
			first, sent := true, false
			v.front(func(_ http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/trash") {
					if first {
						first = false
						back(v)
					}
					sent = sent || strings.Contains(r.URL.Path, id)
				}
				return false
			})
			w := v.binding()
			if err := v.e.push(context.Background(), w); err != nil {
				t.Fatal(err)
			}
			if it, err := v.e.DB.ItemAt(v.ws, rel); err != nil || it == nil || it.State != "synced" || sent || !v.e.Unsettled || slices.Contains(v.r.Paths(t, v.ws), "a.txt") {
				t.Fatalf("recorded %+v, %v; sent %v, unsettled %v; on the server %v", it, err, sent, v.e.Unsettled, v.r.Paths(t, v.ws))
			}
			v.sync()
			if want := map[string]string{"file": "b", "file, edited": "edited"}[name]; want != "" && v.remote("b.txt") != want {
				t.Fatalf("b.txt on the server: %q", v.remote("b.txt"))
			}
		})
	}
}

// In a folder the user has accepted in the place of the synced one, a file that is back with other
// content was in no question: it is asked about before it is sent.
func TestTrashLooksAgainInAnAcceptedFolder(t *testing.T) {
	v := setupOn(t, newFake(t), map[string]string{"a/1.txt": "1", "a/2.txt": "2", "b.txt": "b"})
	v.swapped("a", nil)
	v.sync()
	if err := v.answer(true); err != nil {
		t.Fatal(err)
	}
	first := true
	v.front(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/trash") && first {
			first = false
			v.write("a/2.txt", "another")
		}
		return false
	})
	for range 3 { // sent the rest, found it changed, asked
		v.sync()
		if first || v.remote("a/2.txt") != "2" || slices.Contains(v.r.Paths(t, v.ws), "a/1.txt") {
			t.Fatalf("on the server %v, a/2.txt %q", v.r.Paths(t, v.ws), v.remote("a/2.txt"))
		}
	}
	if held(v) != 1 {
		t.Fatalf("%d held", held(v))
	}
}

// A folder in the place of a deleted file, or a file in that of a folder, is not the item back.
func TestTrashOfAnItemOfAnotherKind(t *testing.T) {
	v := setupOn(t, newFake(t), map[string]string{"b.txt": "b", "c/3.txt": "3", "d.txt": "d"})
	if err := errors.Join(os.Remove(v.path("b.txt")), os.RemoveAll(v.path("c"))); err != nil {
		t.Fatal(err)
	}
	v.write("b.txt/new.txt", "new")
	v.write("c", "a file")
	for range 3 {
		v.sync()
	}
	v.server("another kind", map[string]string{"b.txt/new.txt": "new", "c": "a file", "d.txt": "d"})
}
