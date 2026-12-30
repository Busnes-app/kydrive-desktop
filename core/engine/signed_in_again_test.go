package engine

import (
	"context"
	"errors"
	"testing"
	"time"
)

// After a new sign-in the server may be one restored from a backup whose head has already
// passed the cursor again: what it lacks, or has in another version, is kept in Unsynced/,
// across a restart, and not uploaded again. What it has arrives.
func TestSignedInAgainKeepsWhatTheServerLacks(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "v1", "b.txt": "b"})
	f.Remove(t, v.ws, "b.txt")
	f.restoreFile(t, v.ws, "a.txt", "older", 0)
	f.Put(t, v.ws, "c.txt", []byte("c"))
	if err := v.e.DB.SignedInAgain(); err != nil {
		t.Fatal(err)
	}
	v.restart()
	v.sync()
	if v.exists("b.txt") || v.kept("b.txt") != "b" {
		t.Fatalf("b.txt was not kept in Unsynced/: here %v, kept %q", v.exists("b.txt"), v.kept("b.txt"))
	}
	if v.kept("a.txt") != "v1" || v.read("a.txt") != "older" {
		t.Fatalf("a.txt: kept %q, here %q", v.kept("a.txt"), v.read("a.txt"))
	}
	if v.read("c.txt") != "c" {
		t.Fatal("c.txt did not arrive")
	}
	v.sync()
	if _, ok := f.Read(t, v.ws, "b.txt"); ok {
		t.Fatal("the kept copy was uploaded again")
	}
}

// After a new sign-in, a workspace whose access is found gone keeps its synced copies in
// Unsynced/ with its edits, also across restarts, instead of deleting them.
func TestSignedInAgainKeepsAWorkspaceThatIsGone(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "server"})
	v.counting()
	v.e.Settle = time.Hour
	v.write("mine.txt", "local edit")
	if err := v.e.DB.SignedInAgain(); err != nil {
		t.Fatal(err)
	}
	v.restart()
	v.r.DropAccess(t, v.ws)
	v.sync()
	v.passes(LostAfter / 2)
	v.restart()
	v.passes(LostAfter/2 + lostSpread + 4*poll)
	if v.chosen() {
		t.Fatal("still chosen once LostAfter was counted")
	}
	if v.exists("a.txt") || v.kept("a.txt") != "server" {
		t.Fatalf("a.txt was not kept in Unsynced/: here %v, kept %q", v.exists("a.txt"), v.kept("a.txt"))
	}
	if v.kept("mine.txt") != "local edit" {
		t.Fatal("the edit was not kept")
	}
}

// An unchoose and a wipe still remove synced copies after a new sign-in.
func TestSignedInAgainStillUnchoosesAndWipes(t *testing.T) {
	for name, act := range map[string]func(e *Engine) error{
		"unchoose": func(e *Engine) error { return e.Choose(context.Background(), nil) },
		"wipe":     func(e *Engine) error { return e.StartWipe() },
	} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, map[string]string{"a.txt": "server"})
			if err := v.e.DB.SignedInAgain(); err != nil {
				t.Fatal(err)
			}
			if err := act(v.e); err != nil {
				t.Fatal(err)
			}
			if v.exists("a.txt") || v.kept("a.txt") != "" {
				t.Fatalf("a.txt: here %v, kept %q", v.exists("a.txt"), v.kept("a.txt"))
			}
		})
	}
}

// Marking after a sign-in is all or none, across workspaces: a failure on one leaves none
// marked, so SignIn fails and no credential is activated with a half-marked state. A leaving
// binding is marked too.
func TestSignedInAgainMarksAllOrNone(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a"})
	err := errors.Join(v.e.DB.PutWorkspace(Workspace{ID: "second", Name: "Second", Dir: "Second"}),
		v.e.DB.SetLeaving("second", causeUnchoose),
		v.e.DB.PutItem(Item{ID: "f", Workspace: "second", Path: "f.txt", Kind: "file", State: "synced"}))
	if err != nil {
		t.Fatal(err)
	}
	marked := func(ws string) (bool, int) {
		var n int
		if err := v.e.DB.db.QueryRow(`SELECT count(*) FROM items WHERE workspace=? AND head_back=1`, ws).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return v.e.DB.Get(headBackKey(ws)) != "", n
	}
	for _, failOn := range []string{v.ws, "second"} {
		if _, err := v.e.DB.db.Exec(`CREATE TRIGGER fail_mark BEFORE UPDATE OF head_back ON items WHEN NEW.workspace='` + failOn + `' BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
			t.Fatal(err)
		}
		if err := v.e.DB.SignedInAgain(); err == nil {
			t.Fatalf("marking did not fail on %s", failOn)
		}
		for _, ws := range []string{v.ws, "second"} {
			if key, n := marked(ws); key || n != 0 {
				t.Fatalf("failing on %s left %s marked: key %v, items %d", failOn, ws, key, n)
			}
		}
		if _, err := v.e.DB.db.Exec(`DROP TRIGGER fail_mark`); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.e.DB.SignedInAgain(); err != nil {
		t.Fatal(err)
	}
	for _, ws := range []string{v.ws, "second"} {
		if key, n := marked(ws); !key || n == 0 {
			t.Fatalf("%s not marked: key %v, items %d", ws, key, n)
		}
	}
}

// A workspace left leaving by an unchoose that could not finish, chosen again after a new
// sign-in, keeps what the server lacks or has in another version.
func TestSignedInAgainKeepsALeavingWorkspaceChosenAgain(t *testing.T) {
	f := newFake(t)
	v := setupOn(t, f, map[string]string{"a.txt": "v1", "b.txt": "b"})
	if err := v.e.DB.SetLeaving(v.ws, causeUnchoose); err != nil {
		t.Fatal(err)
	}
	f.Remove(t, v.ws, "b.txt")
	f.restoreFile(t, v.ws, "a.txt", "older", 0)
	if err := v.e.DB.SignedInAgain(); err != nil {
		t.Fatal(err)
	}
	v.restart()
	if err := v.e.Choose(context.Background(), []string{v.ws}); err != nil {
		t.Fatal(err)
	}
	v.sync()
	if v.exists("b.txt") || v.kept("b.txt") != "b" {
		t.Fatalf("b.txt was not kept in Unsynced/: here %v, kept %q", v.exists("b.txt"), v.kept("b.txt"))
	}
	if v.kept("a.txt") != "v1" || v.read("a.txt") != "older" {
		t.Fatalf("a.txt: kept %q, here %q", v.kept("a.txt"), v.read("a.txt"))
	}
}
