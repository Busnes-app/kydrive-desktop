package engine

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/api"
)

// early is a proxy that answers one request with 502 while the server has yet to do it.
type early struct {
	*httptest.Server
	mu           sync.Mutex
	method, path string // of the request; "" is none
	late         func() // does it at last
	busy         bool   // until then the server refuses the same request with a conflict
	atPush       bool   // do it when the next pass begins to send
	seen         int
}

func newEarly(t *testing.T, server string) *early {
	target, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	p := &early{}
	pass := httputil.NewSingleHostReverseProxy(target)
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		ours := p.method != "" && r.Method == p.method && strings.HasSuffix(r.URL.Path, p.path)
		if p.late != nil && p.atPush && r.Method != "GET" {
			p.doLate()
		}
		if ours && p.late != nil && p.busy {
			w.WriteHeader(409)
			w.Write([]byte(`{"error":"revision conflict"}`))
			return
		}
		if !ours || p.seen > 0 {
			pass.ServeHTTP(w, r)
			return
		}
		p.seen++
		body, _ := io.ReadAll(r.Body)
		again := r.Clone(t.Context())
		p.late = func() {
			again.Body = io.NopCloser(bytes.NewReader(body))
			pass.ServeHTTP(httptest.NewRecorder(), again)
		}
		w.WriteHeader(502)
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *early) doLate() {
	if p.late != nil {
		p.late()
		p.late = nil
	}
}

// A proxy gives up while the server still works on a request. The server does it before the next
// pull, between that pull and the next push, or after the same request came again. Meanwhile the
// person goes on working with the file. There is one file on the server all the time, the same
// one, and in the end it is what the person left; nothing becomes a conflict.
func TestAnAnswerBeforeTheWorkIsDone(t *testing.T) {
	then := func(v *env, err error) {
		if err != nil {
			v.t.Fatal(err)
		}
	}
	type act struct {
		do   func(v *env)
		want map[string]string
		is   string // the path the item then has, "" for wherever
	}
	rename := func(from, to string) func(v *env) {
		return func(v *env) { then(v, os.Rename(v.path(from), v.path(to))) }
	}
	remove := func(rel string) func(v *env) { return func(v *env) { then(v, os.RemoveAll(v.path(rel))) } }
	write := func(rel, data string) func(v *env) { return func(v *env) { v.write(rel, data) } }
	all := func(do ...func(v *env)) func(v *env) {
		return func(v *env) {
			for _, f := range do {
				f(v)
			}
		}
	}
	// As editors save: a new file in the place of the old one.
	replace := func(rel, data string) func(v *env) { return all(write(rel+"~new", data), rename(rel+"~new", rel)) }
	for name, op := range map[string]struct {
		method, path string
		do           func(v *env)
		id           string // the item that has to stay the same one, by its first path
		acts         map[string]act
	}{
		"rename": {"PUT", "/location", rename("a.txt", "b.txt"), "a.txt", map[string]act{
			"nothing":              {nil, map[string]string{"b.txt": "first"}, ""},
			"edited":               {write("b.txt", "edited"), map[string]string{"b.txt": "edited"}, ""},
			"saved by an editor":   {replace("b.txt", "edited"), map[string]string{"b.txt": "edited"}, ""},
			"renamed again":        {rename("b.txt", "c.txt"), map[string]string{"c.txt": "first"}, ""},
			"edited and renamed":   {all(write("b.txt", "edited"), rename("b.txt", "c.txt")), map[string]string{"c.txt": "edited"}, ""},
			"renamed back":         {rename("b.txt", "a.txt"), map[string]string{"a.txt": "first"}, ""},
			"deleted":              {remove("b.txt"), map[string]string{}, ""},
			"moved into a new one": {func(v *env) { then(v, os.Mkdir(v.path("New"), 0o755)); rename("b.txt", "New/b.txt")(v) }, map[string]string{"New/b.txt": "first"}, "New/b.txt"},
			// Another file has the old name by then: it is not the one that was renamed.
			"another in its place":                     {write("a.txt", "other"), map[string]string{"a.txt": "other", "b.txt": "first"}, "b.txt"},
			"another in its place, edited":             {all(write("a.txt", "other"), write("b.txt", "edited")), map[string]string{"a.txt": "other", "b.txt": "edited"}, "b.txt"},
			"another in its place, saved by an editor": {all(replace("b.txt", "edited"), write("a.txt", "other")), map[string]string{"a.txt": "other", "b.txt": "edited"}, "b.txt"},
			"another in its place, renamed again":      {all(write("a.txt", "other"), rename("b.txt", "c.txt")), map[string]string{"a.txt": "other", "c.txt": "first"}, "c.txt"},
			"another in its place, with the file number of the old one": {func(v *env) {
				replace("b.txt", "edited")(v)
				v.write("a.txt", "other")
				p := v.path("a.txt")
				fi, err := os.Lstat(p)
				then(v, err)
				it, err := v.e.DB.ItemAt(v.ws, "a.txt")
				then(v, err)
				if it != nil { // the server has not shown the move yet
					it.LocalInode = inode(p, fi)
					then(v, v.e.DB.PutItem(*it))
				}
			}, map[string]string{"a.txt": "other", "b.txt": "edited"}, "b.txt"},
			"the same content in its place": {write("a.txt", "first"), map[string]string{"a.txt": "first", "b.txt": "first"}, "b.txt"},
		}},
		"folder rename": {"PUT", "/location", rename("Old", "New"), "Old", map[string]act{
			"nothing":              {nil, map[string]string{"a.txt": "first", "New/in.txt": "in"}, ""},
			"edited in":            {write("New/in.txt", "edited"), map[string]string{"a.txt": "first", "New/in.txt": "edited"}, ""},
			"added to":             {write("New/more.txt", "more"), map[string]string{"a.txt": "first", "New/in.txt": "in", "New/more.txt": "more"}, ""},
			"renamed again":        {rename("New", "Newer"), map[string]string{"a.txt": "first", "Newer/in.txt": "in"}, ""},
			"renamed back":         {rename("New", "Old"), map[string]string{"a.txt": "first", "Old/in.txt": "in"}, "Old"},
			"another in its place": {write("Old/in.txt", "other"), map[string]string{"a.txt": "first", "New/in.txt": "in", "Old/in.txt": "other"}, "New"},
			"another in its place, with a folder in it": {write("Old/Deep/in.txt", "other"), map[string]string{"a.txt": "first", "New/in.txt": "in", "New/Deep/in.txt": "deep", "Old/Deep/in.txt": "other"}, "New"},
			"another in its place, renamed again":       {all(write("Old/more.txt", "other"), rename("New", "Newer")), map[string]string{"a.txt": "first", "Newer/in.txt": "in", "Old/more.txt": "other"}, "Newer"},
			"deleted":                                   {remove("New"), map[string]string{"a.txt": "first"}, ""},
		}},
		// The new name comes after the old one, so what is in the old place is met first.
		"folder rename, further down": {"PUT", "/location", rename("Old", "Pub"), "Old", map[string]act{
			"another in its place":                      {write("Old/in.txt", "other"), map[string]string{"a.txt": "first", "Pub/in.txt": "in", "Old/in.txt": "other"}, "Pub"},
			"another in its place, with a folder in it": {write("Old/Deep/in.txt", "other"), map[string]string{"a.txt": "first", "Pub/in.txt": "in", "Pub/Deep/in.txt": "deep", "Old/Deep/in.txt": "other"}, "Pub"},
			"another in its place, saved by an editor":  {all(replace("Pub/in.txt", "edited"), write("Old/more.txt", "other")), map[string]string{"a.txt": "first", "Pub/in.txt": "edited", "Old/more.txt": "other"}, "Pub"},
		}},
		"new version": {"POST", "/complete", write("a.txt", "second"), "a.txt", map[string]act{
			"nothing":            {nil, map[string]string{"a.txt": "second"}, ""},
			"edited":             {write("a.txt", "third"), map[string]string{"a.txt": "third"}, ""},
			"saved by an editor": {replace("a.txt", "third"), map[string]string{"a.txt": "third"}, ""},
			"back to the first":  {write("a.txt", "first"), map[string]string{"a.txt": "first"}, ""},
			"renamed":            {rename("a.txt", "b.txt"), map[string]string{"b.txt": "second"}, ""},
			"deleted":            {remove("a.txt"), map[string]string{}, ""},
		}},
		"new file": {"POST", "/complete", write("n.txt", "new"), "a.txt", map[string]act{
			"nothing":            {nil, map[string]string{"a.txt": "first", "n.txt": "new"}, ""},
			"edited":             {write("n.txt", "edited"), map[string]string{"a.txt": "first", "n.txt": "edited"}, ""},
			"saved by an editor": {replace("n.txt", "edited"), map[string]string{"a.txt": "first", "n.txt": "edited"}, ""},
			"renamed":            {rename("n.txt", "m.txt"), map[string]string{"a.txt": "first", "m.txt": "new"}, ""},
			"deleted":            {remove("n.txt"), map[string]string{"a.txt": "first"}, ""},
		}},
		"new folder": {"POST", "/folders", write("Sub/s.txt", "s"), "a.txt", map[string]act{
			"nothing": {nil, map[string]string{"a.txt": "first", "Sub/s.txt": "s"}, ""},
			"renamed": {rename("Sub", "Sub2"), map[string]string{"a.txt": "first", "Sub2/s.txt": "s"}, ""},
			"deleted": {remove("Sub"), map[string]string{"a.txt": "first"}, ""},
		}},
		"delete": {"PUT", "/trash", remove("a.txt"), "", map[string]act{
			"nothing":    {nil, map[string]string{}, ""},
			"made again": {write("a.txt", "again"), map[string]string{"a.txt": "again"}, ""},
		}},
		"folder delete": {"PUT", "/trash", remove("Old"), "", map[string]act{
			"nothing":    {nil, map[string]string{"a.txt": "first"}, ""},
			"made again": {write("Old/in.txt", "again"), map[string]string{"a.txt": "first", "Old/in.txt": "again"}, ""},
		}},
	} {
		for what, a := range op.acts {
			for _, when := range []string{"before the pull", "before the push", "after the same request", "after a conflict", "never"} {
				t.Run(name+"/"+what+"/"+when, func(t *testing.T) {
					t.Parallel()
					files := map[string]string{"a.txt": "first", "keep.txt": "k"}
					if strings.HasPrefix(name, "folder") {
						files["Old/in.txt"] = "in"
					}
					if strings.HasSuffix(what, "a folder in it") {
						files["Old/Deep/in.txt"] = "deep"
					}
					v := setup(t, files)
					ids := map[string]string{}
					items, err := v.e.DB.Items(v.ws)
					then(v, err)
					for _, it := range items {
						ids[it.Path] = it.ID
					}
					p := newEarly(t, v.r.URL())
					v.via(p.URL)
					p.mu.Lock()
					p.method, p.path, p.busy, p.atPush = op.method, op.path, when == "after a conflict", when == "before the push"
					p.mu.Unlock()
					op.do(v)
					v.e.Sync(t.Context())
					if p.seen != 1 {
						t.Fatal("the request never came")
					}
					late := func(now bool) {
						p.mu.Lock()
						defer p.mu.Unlock()
						if now {
							p.doLate()
						}
					}
					if when == "never" {
						p.late = nil
					}
					late(when == "before the pull")
					made := v.serverFolders()["Sub"]
					if a.do != nil {
						a.do(v)
					}
					scan := func() []entry {
						all, err := v.e.scan(Workspace{ID: v.ws, Dir: "Docs"})
						then(v, err)
						return all
					}
					dirs := foldersIn(scan()) // as the person left them
					v.reopen()                // the program ended meanwhile
					v.via(p.URL)
					// What was moved is known to be elsewhere here, so nobody is asked about its old place.
					unasked := func() {
						if q := v.question(); strings.HasPrefix(name, "folder rename") && q.ID != "" {
							t.Errorf("asked %+v", q)
						}
					}
					v.e.Sync(t.Context())
					unasked()
					late(true)
					for range 4 {
						v.e.Sync(t.Context())
						unasked()
						// Another folder in the place of a synced one is always asked about.
						if name == "folder delete" && what == "made again" {
							if all, err := v.e.DB.Bindings(); err != nil || all[0].Asked.ID != "" && !all[0].Asked.Allowed {
								then(v, err)
								then(v, v.answer(true))
							}
						}
					}
					want := maps.Clone(a.want)
					want["keep.txt"] = "k"
					got := map[string]string{}
					for _, rel := range v.r.Paths(t, v.ws) {
						got[rel] = v.remote(rel)
					}
					if !maps.Equal(got, want) {
						t.Errorf("the server has %v, want %v", got, want)
					}
					here := map[string]string{}
					entries := scan()
					for _, n := range entries {
						if !n.dir() {
							here[n.rel] = v.read(n.rel)
						}
					}
					if !maps.Equal(here, want) {
						t.Errorf("here is %v, want %v", here, want)
					}
					// Nor does a folder come back that was renamed or deleted here meanwhile.
					if there, here := slices.Sorted(maps.Keys(v.serverFolders())), foldersIn(entries); !slices.Equal(there, dirs) || !slices.Equal(here, dirs) {
						t.Errorf("the server has the folders %v, here are %v, want %v", there, here, dirs)
					}
					// The new folder is the one the server made, not another beside its trashed one.
					if is := v.serverFolders()[map[string]string{"nothing": "Sub", "renamed": "Sub2"}[what]]; made != "" && is != made && what != "deleted" {
						t.Errorf("the folder is %q, the server had made %q", is, made)
					}
					if op.id != "" && what != "deleted" {
						it, err := v.e.DB.Item(ids[op.id])
						then(v, err)
						if it == nil || it.State != "synced" || a.is != "" && it.Path != a.is {
							t.Errorf("%s is another item now: %+v", op.id, it)
						}
					}
					if issues, _ := v.e.DB.Issues(); len(issues) > 0 {
						t.Errorf("issues: %v", issues)
					}
					// What a pull has not shown for an hour is forgotten.
					if left, err := v.e.DB.allRequests(v.ws); err != nil {
						t.Error(err)
					} else {
						for id, all := range left {
							for i := range all {
								all[i].At -= int64(lateFor/time.Second) + 1
							}
							then(v, v.e.DB.setRequests(v.ws, id, all))
						}
					}
					v.e.Sync(t.Context())
					if left, err := v.e.DB.allRequests(v.ws); err != nil || len(left) > 0 {
						t.Errorf("still noted: %v, %v", left, err)
					}
				})
			}
		}
	}
}

// While the server has not said where a moved item is, what has its old place waits, listed: nothing
// of it is sent into the moved folder, and nothing in that is deleted. Here the moved folder is in the
// new one, so its own move waits as well.
func TestAMovedFolderInTheOneInItsPlace(t *testing.T) {
	v := setup(t, map[string]string{"Old/in.txt": "in", "Old/more.txt": "more", "keep.txt": "k"})
	id := v.serverFolders()["Old"]
	p := newEarly(t, v.r.URL())
	v.via(p.URL)
	p.mu.Lock()
	p.method, p.path, p.busy = "PUT", "/location", true
	p.mu.Unlock()
	v.move("Old", "New")
	v.e.Sync(t.Context())
	v.write("Old/other.txt", "other")
	v.move("New", "Old/New")
	if err := os.Remove(v.path("Old/New/more.txt")); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		v.e.Sync(t.Context())
		got := v.r.Paths(t, v.ws)
		slices.Sort(got)
		if want := []string{"Old/in.txt", "Old/more.txt", "keep.txt"}; !slices.Equal(got, want) || v.serverFolders()["Old"] != id {
			t.Fatalf("the server has %v, want %v", got, want)
		}
		issues, err := v.e.DB.Issues()
		if err != nil || !slices.ContainsFunc(issues, func(i Issue) bool { return strings.HasSuffix(i.Path, "Old") && i.Detail == sentWhy }) {
			t.Fatalf("not listed: %v, %v", issues, err)
		}
	}
	p.mu.Lock()
	p.doLate()
	p.mu.Unlock()
	for range 4 {
		v.e.Sync(t.Context())
	}
	got := v.r.Paths(t, v.ws)
	slices.Sort(got)
	if want := []string{"Old/New/in.txt", "Old/other.txt", "keep.txt"}; !slices.Equal(got, want) || v.serverFolders()["Old/New"] != id {
		t.Fatalf("the server has %v in %v, want %v", got, v.serverFolders(), want)
	}
	if issues, err := v.e.DB.Issues(); err != nil || len(issues) != 0 {
		t.Errorf("still listed: %v, %v", issues, err)
	}
}

func (v *env) move(from, to string) {
	v.t.Helper()
	if err := os.Rename(v.path(from), v.path(to)); err != nil {
		v.t.Fatal(err)
	}
}

// Once the move is done, what has the old place is sent soon, not when something else changes.
func TestWhatHasTheOldPlaceIsSentSoon(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "first"})
	p := newEarly(t, v.r.URL())
	v.via(p.URL)
	p.mu.Lock()
	p.method, p.path = "PUT", "/location"
	p.mu.Unlock()
	v.move("a.txt", "b.txt")
	v.e.Sync(t.Context())
	v.write("a.txt", "other")
	v.e.Unsettled = false
	v.e.Sync(t.Context()) // asks for the move again
	if got := v.r.Paths(t, v.ws); !slices.Equal(got, []string{"b.txt"}) || !v.e.Unsettled {
		t.Fatalf("the server has %v, unsettled %v", got, v.e.Unsettled)
	}
	v.e.Sync(t.Context())
	if v.remote("a.txt") != "other" || v.remote("b.txt") != "first" {
		t.Fatalf("the server has %v", v.r.Paths(t, v.ws))
	}
}

// serverFolders are the IDs of all folders of the workspace on the server, by path.
func (v *env) serverFolders() map[string]string {
	v.t.Helper()
	all, after := map[string]api.Folder{}, ""
	for {
		s, err := v.e.plain[v.ws].Snapshot(v.t.Context(), after)
		if err != nil {
			v.t.Fatal(err)
		}
		for _, f := range s.Folders {
			all[f.ID] = f
		}
		if after = s.Next; after == "" {
			break
		}
	}
	out := map[string]string{}
	for id, f := range all {
		p := f.Name
		for up, ok := all[f.Parent]; ok; up, ok = all[up.Parent] {
			p = path.Join(up.Name, p)
		}
		out[p] = id
	}
	return out
}

func foldersIn(entries []entry) []string {
	out := []string{}
	for _, n := range entries {
		if n.dir() {
			out = append(out, n.rel)
		}
	}
	slices.Sort(out)
	return out
}
