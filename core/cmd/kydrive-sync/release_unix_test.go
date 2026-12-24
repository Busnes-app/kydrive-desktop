//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/engine"
)

// linkedAwayAside binds a workspace whose folder a, holding the aside of a/b.txt a crash left,
// was moved elsewhere with a link left in its place. back moves it back.
func linkedAwayAside(t *testing.T, d *daemon) (back func()) {
	t.Helper()
	if err := d.db.PutWorkspace(engine.Workspace{ID: "docs", Name: "Docs", Dir: "Docs", Cursor: 5}); err != nil {
		t.Fatal(err)
	}
	if err := d.db.Set("aside:docs:a/.kydrive-aside-1", "a/b.txt"); err != nil {
		t.Fatal(err)
	}
	away, at := filepath.Join(t.TempDir(), "a"), filepath.Join(d.root, "Docs", "a")
	for _, dir := range []string{away, filepath.Dir(at)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(away, ".kydrive-aside-1"), []byte("edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(away, at); err != nil {
		t.Fatal(err)
	}
	synced(t, d, "docs", "Docs")
	return func() {
		t.Helper()
		if err := os.Remove(at); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(away, at); err != nil {
			t.Fatal(err)
		}
	}
}

// An unlink that keeps files completes while an aside is linked away, says what to do, and
// keeps the binding; a new link is refused before the browser opens, and a later pass, with no
// link, recovers the file.
func TestUnlinkKeepingFilesResumes(t *testing.T) {
	srv := server(t)
	d, ctl := start(t, srv)
	var out struct{}
	if err := ctl("Link", LinkArgs{Server: srv.URL}, &out); err != nil {
		t.Fatal(err)
	}
	back := linkedAwayAside(t, d)
	if err := ctl("Unlink", map[string]bool{"RemoveFiles": false}, &out); err == nil || !strings.Contains(err.Error(), "put the folder back") {
		t.Fatalf("unlink answered %v", err)
	}
	var st Status
	if err := ctl("Status", struct{}{}, &st); err != nil || st.Linked || st.State != "unlinked" {
		t.Fatalf("status %+v, %v", st, err)
	}
	opened, open := false, d.open
	d.open = func(raw string) error { opened = true; return open(raw) }
	if err := ctl("Link", LinkArgs{Server: srv.URL}, &out); err == nil || !strings.Contains(err.Error(), "put the folder back") || opened {
		t.Fatalf("link answered %v, browser opened %v", err, opened)
	}
	back()
	d.pass(t.Context(), false)
	if b, err := os.ReadFile(filepath.Join(d.root, "Docs", "a", "b.txt")); err != nil || string(b) != "edit" {
		t.Fatalf("not recovered: %q %v", b, err)
	}
	if all, err := d.db.Bindings(); err != nil || len(all) != 0 {
		t.Fatalf("bindings %+v, %v", all, err)
	}
	if err := ctl("Link", LinkArgs{Server: srv.URL}, &out); err != nil {
		t.Fatal(err)
	}
}

// Removing the files after all takes over: a wipe that cannot finish keeps its bindings, which
// the unfinished unlink no longer forgets.
func TestUnlinkRemovingFilesTakesOver(t *testing.T) {
	srv := server(t)
	d, ctl := start(t, srv)
	var out struct{}
	if err := ctl("Link", LinkArgs{Server: srv.URL}, &out); err != nil {
		t.Fatal(err)
	}
	back := linkedAwayAside(t, d)
	if err := ctl("Unlink", map[string]bool{"RemoveFiles": false}, &out); err == nil {
		t.Fatal("unlink passed with an aside waiting")
	}
	if err := ctl("Unlink", map[string]bool{"RemoveFiles": true}, &out); err == nil {
		t.Fatal("removing files passed with an aside waiting")
	}
	if d.db.Get("release") != "" || d.db.Get("wipe") == "" {
		t.Fatalf("release %q, wipe %q", d.db.Get("release"), d.db.Get("wipe"))
	}
	back()
	d.pass(t.Context(), false)
	if b, err := os.ReadFile(filepath.Join(d.root, engine.Unsynced, "Docs", "a", "b.txt")); err != nil || string(b) != "edit" {
		t.Fatalf("not kept: %q %v", b, err)
	}
	if all, err := d.db.Bindings(); err != nil || len(all) != 0 || d.db.Get("wipe") != "" {
		t.Fatalf("bindings %+v, %v, wipe %q", all, err, d.db.Get("wipe"))
	}
}

// Adding a removed account again never picks up a binding its removal still holds.
func TestReAddWaitsForAnUnfinishedRemoval(t *testing.T) {
	f := newAccountLinkFixture(t)
	f.identity.Store(api.Account{UserID: "local-person", User: "person"})
	var original, again AccountStatus
	if err := f.core.AddAccount(LinkArgs{Server: f.server.URL}, &original); err != nil {
		t.Fatal(err)
	}
	d := f.core.m.accounts[original.ID]
	back := linkedAwayAside(t, d)
	if err := f.core.RemoveAccount(struct {
		AccountID   string
		RemoveFiles bool
	}{original.ID, false}, &struct{}{}); err == nil {
		t.Fatal("removal passed with an aside waiting")
	}
	if err := f.core.AddAccount(LinkArgs{Server: f.server.URL}, &again); err == nil || !strings.Contains(err.Error(), "put the folder back") {
		t.Fatalf("re-add answered %v", err)
	}
	if all, err := d.db.Bindings(); err != nil || len(all) != 1 || d.token != "" {
		t.Fatalf("bindings %+v, %v, linked %v", all, err, d.token != "")
	}
	back()
	if err := f.core.AddAccount(LinkArgs{Server: f.server.URL}, &again); err != nil {
		t.Fatal(err)
	}
	if all, err := d.db.Bindings(); err != nil || len(all) != 0 {
		t.Fatalf("bindings %+v, %v", all, err)
	}
	if b, err := os.ReadFile(filepath.Join(d.root, "Docs", "a", "b.txt")); err != nil || string(b) != "edit" {
		t.Fatalf("not recovered: %q %v", b, err)
	}
}
