package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/kydrive-desktop/core/api"
)

// list is a folder's items as "name state", folders with a slash.
func (v *env) list(rel string) []string {
	v.t.Helper()
	l, err := v.e.List(v.ws, rel)
	if err != nil {
		v.t.Fatal(err)
	}
	out := []string{}
	for _, x := range l.Entries {
		name := x.Name
		if x.Folder {
			name += "/"
		}
		out = append(out, name+" "+x.State)
	}
	return out
}

func (v *env) wantList(rel string, want ...string) {
	v.t.Helper()
	if got := v.list(rel); !slices.Equal(got, want) {
		v.t.Fatalf("%q lists %q, want %q", rel, got, want)
	}
}

func TestListShowsEachItemsState(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a", "Plans/q1/deep.txt": "d", "Plans/top.txt": "t"})
	v.wantList("", "Plans/ synced", "a.txt synced")
	v.wantList("Plans", "q1/ synced", "top.txt synced")
	v.write("new.txt", "n")
	v.write("Plans/q1/deep.txt", "edited")
	v.write("Plans/bad\u200b.txt", "b") // a format character: the server refuses the name
	v.write("~$lock.docx", "never synced")
	v.wantList("", "Plans/ refused", "a.txt synced", "new.txt waiting")
	v.wantList("Plans", "bad\u200b.txt refused", "q1/ waiting", "top.txt synced")
	v.sync()
	v.wantList("", "Plans/ refused", "a.txt synced", "new.txt synced")
	// One whose download failed is listed before it is here.
	items, err := v.e.DB.Items(v.ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Path == "Plans/q1" {
			if _, err := v.e.DB.AddRetry(v.ws, api.File{ID: "f-later", Workspace: v.ws, Parent: it.ID, Name: "later.pdf", Digest: "d", Size: 7}); err != nil {
				t.Fatal(err)
			}
		}
	}
	v.wantList("Plans/q1", "deep.txt synced", "later.pdf download")
	l, _ := v.e.List(v.ws, "Plans/q1")
	if x := l.Entries[1]; x.Path != "Plans/q1/later.pdf" || x.Size != 7 {
		t.Fatalf("got %+v", x)
	}
	if _, err := v.e.File(v.ws, "Plans/q1/later.pdf"); err == nil {
		t.Fatal("a file that is not here has a path")
	}
}

// Move, rename and delete change the local tree only; the next pass sends them.
func TestFileActionsReachTheServer(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a", "Plans/q1.txt": "q", "Old/x.txt": "x", "Old/sub/y.txt": "y"})
	id := v.r.ID(t, v.ws, "a.txt")
	if err := v.e.Move(v.ws, "a.txt", "Plans/b.txt"); err != nil {
		t.Fatal(err)
	}
	v.wantList("Plans", "b.txt waiting", "q1.txt synced")
	if err := v.e.Delete(context.Background(), v.ws, "Old"); err != nil {
		t.Fatal(err)
	}
	if v.exists("Old") {
		t.Fatal("the folder is still here")
	}
	v.sync()
	v.wantList("Plans", "b.txt synced", "q1.txt synced")
	if got := v.r.Paths(t, v.ws); len(got) != 2 || v.r.ID(t, v.ws, "Plans/b.txt") != id {
		t.Fatalf("the server has %q", got)
	}
}

// A delete never takes work the server does not have.
func TestDeleteKeepsWhatNeverUploaded(t *testing.T) {
	v := setup(t, map[string]string{"Work/kept.txt": "old", "Work/plain.txt": "p"})
	v.write("Work/kept.txt", "edited here")
	v.write("Work/new.txt", "never sent")
	if err := v.e.Delete(context.Background(), v.ws, "Work"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"kept.txt": "edited here", "new.txt": "never sent"} {
		b, err := os.ReadFile(filepath.Join(v.root, Unsynced, "Docs", "Work", name))
		if err != nil || string(b) != want {
			t.Fatalf("%s: %q, %v", name, b, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(v.root, Unsynced, "Docs", "Work", "plain.txt")); err == nil {
		t.Fatal("a synced file was kept too")
	}
	v.sync()
	if got := v.r.Paths(t, v.ws); len(got) != 0 {
		t.Fatalf("the server still has %q", got)
	}
}

func TestAddCopiesUnderAFreeName(t *testing.T) {
	v := setup(t, map[string]string{"In/photo.jpg": "server"})
	src := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(src, []byte("phone"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := v.e.Add(context.Background(), v.ws, "In", src); err != nil {
		t.Fatal(err)
	}
	if v.read("In/photo.jpg") != "server" || v.read("In/photo (2).jpg") != "phone" {
		t.Fatal("the copy replaced a file, or is missing")
	}
	v.wantList("In", "photo (2).jpg waiting", "photo.jpg synced")
	v.sync()
	if v.remote("In/photo (2).jpg") != "phone" {
		t.Fatal("the copy did not upload")
	}
	for _, bad := range []string{t.TempDir(), filepath.Join(t.TempDir(), "gone.txt")} {
		if err := v.e.Add(context.Background(), v.ws, "In", bad); err == nil {
			t.Errorf("added %s", bad)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(v.path("In"), ".kydrive-*")); len(left) != 0 {
		t.Errorf("left %q", left)
	}
	// A missing workspace folder is never made again here: what was in it would look deleted.
	if err := os.RemoveAll(v.path("")); err != nil {
		t.Fatal(err)
	}
	if err := v.e.Add(context.Background(), v.ws, "", src); err == nil || v.exists("") {
		t.Fatalf("made the workspace folder again: %v", err)
	}
}

// Nothing in the browser leads out of the workspace folder, by name or through a link.
func TestFileActionsStayInside(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a", "Dir/b.txt": "b"})
	out := t.TempDir()
	secret := filepath.Join(out, "secret.txt")
	if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(out, v.path("link")); err != nil {
		t.Skip("no symlinks here")
	}
	if err := os.Symlink(secret, v.path("file-link")); err != nil {
		t.Fatal(err)
	}
	v.wantList("", "Dir/ synced", "a.txt synced")
	ctx := context.Background()
	for _, p := range []string{"link", "link/secret.txt", "file-link", "../Docs/a.txt", "../../x", "/etc/passwd", `Dir\b.txt`, "Dir/../../x"} {
		if _, err := v.e.File(v.ws, p); err == nil {
			t.Errorf("File(%s)", p)
		}
		if _, err := v.e.List(v.ws, p); err == nil {
			t.Errorf("List(%s)", p)
		}
		if err := v.e.Delete(ctx, v.ws, p); err == nil {
			t.Errorf("Delete(%s)", p)
		}
		if err := v.e.Move(v.ws, p, "moved"); err == nil {
			t.Errorf("Move(%s)", p)
		}
		if err := v.e.Move(v.ws, "a.txt", p+"/a.txt"); err == nil {
			t.Errorf("Move to %s", p)
		}
		if err := v.e.Add(ctx, v.ws, p, secret); err == nil {
			t.Errorf("Add to %s", p)
		}
	}
	if err := v.e.Delete(ctx, v.ws, ""); err == nil {
		t.Error("deleted the workspace folder")
	}
	if b, err := os.ReadFile(secret); err != nil || string(b) != "s" || !v.exists("a.txt") {
		t.Fatalf("%q, %v", b, err)
	}
}

func TestMoveRefuses(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a", "b.txt": "b", "Dir/c.txt": "c"})
	for to, why := range map[string]string{"b.txt": "already", "Dir": "already", "x.tmp": "does not accept", " x": "does not accept",
		"No/a.txt": "no longer", "b.txt/a.txt": "not a folder", "": "leaves"} {
		if err := v.e.Move(v.ws, "a.txt", to); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("a.txt to %q: %v", to, err)
		}
	}
	if err := v.e.Move(v.ws, "Dir", "Dir/In"); err == nil {
		t.Error("a folder moved into itself")
	}
	if err := v.e.Move("other", "a.txt", "z.txt"); err == nil {
		t.Error("moved in a workspace that is not chosen")
	}
	if v.read("a.txt") != "a" || v.read("b.txt") != "b" {
		t.Error("something changed")
	}
}

func TestReaderCanOnlyLook(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "a"})
	f.mu.Lock()
	f.reader = true
	f.mu.Unlock()
	v.sync()
	v.write("mine.txt", "m")
	l, err := v.e.List(v.ws, "")
	if err != nil || !l.ReadOnly {
		t.Fatalf("%+v, %v", l, err)
	}
	v.wantList("", "a.txt synced", "mine.txt readonly")
	if v.e.Move(v.ws, "a.txt", "b.txt") == nil || v.e.Delete(context.Background(), v.ws, "a.txt") == nil ||
		v.e.Add(context.Background(), v.ws, "", v.path("a.txt")) == nil {
		t.Fatal("a reader changed the workspace")
	}
	f.mu.Lock()
	f.reader = false
	f.mu.Unlock()
	v.sync()
	if err := v.e.Move(v.ws, "a.txt", "b.txt"); err != nil {
		t.Fatal(err)
	}
}

// The server takes no plain change to an encrypted workspace, so none is made here first.
func TestEncryptedWorkspaceIsNotChanged(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "a"})
	f.mu.Lock()
	f.vault = "v1"
	f.mu.Unlock()
	v.sync()
	src := filepath.Join(t.TempDir(), "new.txt")
	if err := os.WriteFile(src, []byte("n"), 0o600); err != nil {
		t.Fatal(err)
	}
	add := v.e.Add(context.Background(), v.ws, "", src)
	for name, err := range map[string]error{
		"add":    add,
		"move":   v.e.Move(v.ws, "a.txt", "b.txt"),
		"delete": v.e.Delete(context.Background(), v.ws, "a.txt"),
	} {
		if err == nil || !strings.Contains(err.Error(), "encrypted") {
			t.Errorf("%s: %v", name, err)
		}
	}
	v.wantList("", "a.txt synced")
}

// Adding a file during a pass leaves the pass its own context, which Pause and Unlink cancel.
func TestAddLeavesThePassItsContext(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a"})
	src := filepath.Join(t.TempDir(), "new.txt")
	if err := os.WriteFile(src, []byte("n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pass, cancel := context.WithCancel(context.Background())
	v.e.Context = pass
	if err := v.e.Add(context.Background(), v.ws, "", src); err != nil {
		t.Fatal(err)
	}
	cancel()
	if v.e.canceled() == nil {
		t.Fatal("the pass can no longer be stopped")
	}
	// The race detector watches this part.
	done := make(chan error)
	go func() {
		var err error
		for range 10 {
			err = errors.Join(err, v.e.Sync(context.Background()))
		}
		done <- err
	}()
	for range 10 {
		if err := v.e.Add(context.Background(), v.ws, "", src); err != nil {
			t.Error(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// And one that is itself cancelled leaves nothing.
	if err := v.e.Add(pass, v.ws, "", src); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(v.path(""), ".kydrive-*")); len(left) != 0 {
		t.Errorf("left %q", left)
	}
}

// Another app gets a file to edit only while this account may change its workspace, as known at
// that moment and not when the folder was listed; not known is no.
func TestFileSaysWhetherItMayBeEdited(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "a"})
	want := func(when string, may bool) {
		t.Helper()
		got, err := v.e.File(v.ws, "a.txt")
		if err != nil || got.Path != v.path("a.txt") || got.Writable != may {
			t.Errorf("%s: %+v, %v", when, got, err)
		}
	}
	want("editor", true)
	f.mu.Lock()
	f.reader = true
	f.mu.Unlock()
	v.sync()
	want("reader", false)
	f.mu.Lock()
	f.reader = false
	f.mu.Unlock()
	v.sync()
	want("editor again", true)
	v.e.DB.putMark(v.ws, lostMark{})
	want("access is being checked", false)
	v.sync()
	v.sync()
	want("checked", true)
	if _, err := v.e.DB.db.Exec(`DELETE FROM config WHERE key=?`, readerKey(v.ws)); err != nil {
		t.Fatal(err)
	}
	want("no list has said so yet", false)
	v.sync()
	want("said again", true)
	v.e.DB.Seal(v.ws)
	want("encrypted", false)
}

// A long copy runs beside passes. What happened to the workspace meanwhile decides whether the
// finished file gets its name; if not, nothing of it is left.
func TestAddAsksAgainBeforeTheFileAppears(t *testing.T) {
	for name, meanwhile := range map[string]func(v *env){
		"encrypted": func(v *env) { v.e.DB.Seal(v.ws) },
		"read only": func(v *env) { v.e.DB.setReader(v.ws, true) },
		"unchosen": func(v *env) {
			if err := v.e.Choose(context.Background(), nil); err != nil {
				v.t.Error(err)
			}
		},
		"folder moved": func(v *env) { os.Rename(v.path("In"), v.path("Elsewhere")) },
	} {
		t.Run(name, func(t *testing.T) {
			v := setupOn(t, newFake(t), map[string]string{"In/a.txt": "a"})
			src := filepath.Join(t.TempDir(), "new.txt")
			if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
				t.Fatal(err)
			}
			defer func() { testBeforeAdd = nil }()
			testBeforeAdd = func() { testBeforeAdd = nil; meanwhile(v) }
			if err := v.e.Add(context.Background(), v.ws, "In", src); err == nil {
				t.Error("added")
			}
			for _, rel := range tree(t, v.root) {
				if strings.Contains(rel, "new") {
					t.Errorf("%s is there", rel)
				}
			}
		})
	}
}

// Files added or moved to one name at the same moment never replace each other.
func TestOneNameAtOnceReplacesNothing(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a"})
	const rounds, each = 20, 12
	for round := range rounds {
		var wg sync.WaitGroup
		start := make(chan struct{})
		var moved atomic.Int32
		for i := range each {
			src := filepath.Join(t.TempDir(), fmt.Sprintf("added-%d.txt", round))
			if err := os.WriteFile(src, fmt.Appendf(nil, "%d", i), 0o600); err != nil {
				t.Fatal(err)
			}
			from := fmt.Sprintf("from-%d-%d.txt", round, i)
			v.write(from, fmt.Sprint(i))
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				if err := v.e.Add(context.Background(), v.ws, "", src); err != nil {
					t.Error(err)
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				if v.e.Move(v.ws, from, fmt.Sprintf("moved-%d.txt", round)) == nil {
					moved.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		added, _ := filepath.Glob(filepath.Join(v.path(""), fmt.Sprintf("added-%d*", round)))
		kept, _ := filepath.Glob(filepath.Join(v.path(""), fmt.Sprintf("from-%d-*", round)))
		if len(added) != each || moved.Load() != 1 || len(kept) != each-1 {
			t.Fatalf("round %d: %d of %d added files, %d moved, %d not moved", round, len(added), each, moved.Load(), len(kept))
		}
	}
}

func TestRenameNewReplacesNothing(t *testing.T) {
	dir := t.TempDir()
	at := func(n string) string { return filepath.Join(dir, n) }
	for n, data := range map[string]string{"a": "a", "b": "b", "D/x": "x", "E/y": "y"} {
		os.MkdirAll(filepath.Dir(at(n)), 0o700)
		if err := os.WriteFile(at(n), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(at("empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, x := range [][2]string{{"a", "b"}, {"a", "D"}, {"a", "empty"}, {"D", "a"}, {"D", "E"}, {"D", "empty"}} {
		if err := renameNew(at(x[0]), at(x[1])); !errors.Is(err, fs.ErrExist) {
			t.Errorf("%s to %s: %v", x[0], x[1], err)
		}
	}
	if err := renameNew(at("gone"), at("new")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing file: %v", err)
	}
	for _, x := range [][2]string{{"a", "a2"}, {"D", "D2"}} {
		if err := renameNew(at(x[0]), at(x[1])); err != nil {
			t.Error(err)
		}
	}
	for n, want := range map[string]string{"a2": "a", "b": "b", "D2/x": "x", "E/y": "y"} {
		if got, err := os.ReadFile(at(n)); err != nil || string(got) != want {
			t.Errorf("%s: %q, %v", n, got, err)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 5 {
		t.Errorf("%d entries, want 5", len(left))
	}
}
