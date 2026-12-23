package engine

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
