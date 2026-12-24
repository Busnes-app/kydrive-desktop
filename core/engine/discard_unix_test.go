//go:build !windows

package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A program that has a synced file open can write to it until the file is gone, after the last look
// at it by name too. What it wrote is kept, by every removal. (On Windows such a program either allows
// the deletion, as here, or stops it.)
func TestWipePreservesWriteAfterFinalHash(t *testing.T) {
	for how, remove := range map[string]func(v *env) error{
		"wipe":       func(v *env) error { v.e.DB.Set(wipeKey, wipeConfirmed); _, err := v.e.wipe(v.binding()); return err },
		"unchoose":   func(v *env) error { return v.e.Choose(context.Background(), nil) },
		"one folder": func(v *env) error { return v.e.evict(v.binding(), "a", deleteFacts{Cause: causeFeed}) },
	} {
		for _, when := range []string{"before", "after", "never"} {
			t.Run(how+", written "+when, func(t *testing.T) {
				v := setup(t, map[string]string{"a/b.txt": "server"})
				f, err := os.OpenFile(v.path("a/b.txt"), os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				write := func() {
					if _, err := f.WriteAt([]byte("edited"), 0); err != nil {
						t.Error(err)
					}
				}
				want := []string{"Docs/a/b.txt=edited"}
				switch when {
				case "before":
					testBeforeDiscard = write
				case "after":
					testAfterDiscard = write
				default:
					want = nil
				}
				defer func() { testBeforeDiscard, testAfterDiscard = nil, nil }()
				if err := remove(v); err != nil {
					t.Fatal(err)
				}
				got := contents(t, filepath.Join(v.root, Unsynced))
				if !slices.Equal(got, want) || v.exists("a/b.txt") || len(v.asides()) != 0 {
					t.Fatalf("kept %v, want %v; recorded %v", got, want, v.asides())
				}
				issues, _ := v.e.DB.Issues()
				if listed := slices.ContainsFunc(issues, func(i Issue) bool { return i.Kind == "unsynced" }); listed != (want != nil) {
					t.Errorf("listed %v: %v", listed, issues)
				}
			})
		}
	}
}

// The name in Unsynced/ is taken: both are kept. A change that cannot be kept is said.
func TestWriteDuringRemovalNeverReplaces(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	taken := filepath.Join(v.root, Unsynced, "Docs", "a")
	os.MkdirAll(taken, 0o755)
	os.WriteFile(filepath.Join(taken, "b.txt"), []byte("older"), 0o644)
	f, err := os.OpenFile(v.path("a/b.txt"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	testBeforeDiscard = func() { f.WriteAt([]byte("edited"), 0) }
	defer func() { testBeforeDiscard = nil }()
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	got := contents(t, filepath.Join(v.root, Unsynced))
	if len(got) != 2 || !slices.ContainsFunc(got, func(s string) bool { return strings.HasSuffix(s, "=edited") }) || !slices.Contains(got, "Docs/a/b.txt=older") {
		t.Fatalf("kept %v", got)
	}
}

// What a program wrote at the last moment stays under the file's own name when Unsynced/ cannot take
// it, and goes there once it can.
func TestWriteDuringRemovalWithoutUnsynced(t *testing.T) {
	for how, remove := range map[string]func(v *env) error{
		"wipe":       func(v *env) error { v.e.DB.Set(wipeKey, wipeConfirmed); _, err := v.e.wipe(v.binding()); return err },
		"one folder": func(v *env) error { return v.e.evict(v.binding(), "a", deleteFacts{Cause: causeFeed}) },
	} {
		for _, when := range []string{"before", "after"} {
			t.Run(how+", written "+when, func(t *testing.T) {
				v := setup(t, map[string]string{"a/b.txt": "server"})
				blocked := filepath.Join(v.root, Unsynced)
				if err := os.WriteFile(blocked, []byte("a file in the way"), 0o644); err != nil {
					t.Fatal(err)
				}
				f, err := os.OpenFile(v.path("a/b.txt"), os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				write := func() { f.WriteAt([]byte("edited"), 0) }
				if when == "before" {
					testBeforeDiscard = write
				} else {
					testAfterDiscard = write
				}
				defer func() { testBeforeDiscard, testAfterDiscard = nil, nil }()
				if err := remove(v); err == nil {
					t.Error("the removal reports nothing")
				}
				f.Close()
				testBeforeDiscard, testAfterDiscard = nil, nil
				if v.read("a/b.txt") != "edited" || len(v.asides()) != 0 {
					t.Fatalf("on disk %v, recorded %v", contents(t, v.root), v.asides())
				}
				os.Remove(blocked)
				if err := remove(v); err != nil {
					t.Fatal(err)
				}
				if got := contents(t, blocked); !slices.Equal(got, []string{"Docs/a/b.txt=edited"}) || v.exists("a/b.txt") {
					t.Fatalf("kept %v, on disk %v", got, contents(t, v.root))
				}
			})
		}
	}
}

// A folder that cannot be read may hold an edit under a hidden name without a record: no workspace is
// forgotten before it was looked through, and the edit is kept then.
func TestForgetWaitsForAnUnreadableFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	for name, at := range map[string]string{"a folder": "a", "one further in": "a/deep", "the workspace folder": "", "it once it is open": ""} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, map[string]string{"a/deep/b.txt": "b", "c/d.txt": "d"})
			v.write("a/deep/"+asidePrefix+"7", "an edit")
			v.write("c/"+asidePrefix+"8", "another edit")
			block := func() {
				testBeforeLeftovers = nil
				if err := os.Chmod(v.path(at), 0); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { testBeforeLeftovers = nil; os.Chmod(v.path(at), 0o755) })
			if name == "it once it is open" {
				testBeforeLeftovers = block
			} else {
				block()
			}
			err := v.e.Release()
			if err == nil || !strings.Contains(err.Error(), v.path(at)) {
				t.Errorf("the person is told %v", err)
			}
			if all, err := v.e.DB.Bindings(); err != nil || len(all) != 1 {
				t.Fatalf("the workspace was forgotten: %v, %v", all, err)
			}
			kept := func(want ...string) {
				t.Helper()
				if got := contents(t, filepath.Join(v.root, Unsynced)); !slices.Equal(got, want) {
					t.Errorf("kept %v, want %v", got, want)
				}
			}
			if at != "" { // the folders that can be read are not held up
				kept("Docs/c/recovered-1.txt=another edit")
			}
			os.Chmod(v.path(at), 0o755)
			if err := v.e.Release(); err != nil {
				t.Fatal(err)
			}
			kept("Docs/a/deep/recovered-1.txt=an edit", "Docs/c/recovered-1.txt=another edit")
			if all, err := v.e.DB.Bindings(); err != nil || len(all) != 0 {
				t.Fatalf("still bound: %v, %v", all, err)
			}
		})
	}
}

// Syncing goes on beside an unreadable folder it leaves alone anyway.
func TestSyncPassesAnUnreadableIgnoredFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	v := setup(t, map[string]string{"a/b.txt": "b"})
	v.write("a/"+asidePrefix+"7", "an edit")
	mkdir(t, v.path("x.tmp"))
	os.Chmod(v.path("x.tmp"), 0)
	t.Cleanup(func() { os.Chmod(v.path("x.tmp"), 0o755) })
	v.write("new.txt", "new")
	v.sync()
	if got := contents(t, filepath.Join(v.root, Unsynced)); !slices.Equal(got, []string{"Docs/a/recovered-1.txt=an edit"}) {
		t.Fatalf("kept %v", got)
	}
	if it, err := v.e.DB.ItemAt(v.ws, "new.txt"); err != nil || it == nil || it.State != "synced" {
		t.Fatalf("not sent: %+v, %v", it, err)
	}
}

// A link in the place of Unsynced/, or of a folder in it, leads elsewhere: an edit is never kept there, and
// the removal goes on once the link is gone.
func TestUnsyncedIsNeverReachedThroughALink(t *testing.T) {
	for _, at := range []string{Unsynced, Unsynced + "/Docs", Unsynced + "/Docs/a"} {
		for how, end := range ending {
			t.Run(how+", "+at, func(t *testing.T) {
				v := setup(t, fewFiles)
				v.write("a/1.txt", "edited")
				outside, link := t.TempDir(), filepath.Join(v.root, filepath.FromSlash(at))
				if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Symlink(outside, link)); err != nil {
					t.Fatal(err)
				}
				err := end(t, v)
				if left, _ := os.ReadDir(outside); len(left) != 0 || v.read("a/1.txt") != "edited" {
					t.Fatalf("%v, outside %v, on disk %v", err, left, contents(t, v.root))
				}
				if how == "unchoose" {
					return // forgotten: what could not go stays
				}
				if err == nil || !strings.Contains(err.Error(), "is a link or a file") {
					t.Fatal(err)
				}
				if err := errors.Join(os.Remove(link), end(t, v)); err != nil || !slices.Equal(contents(t, v.root), []string{"Unsynced/Docs/a/1.txt=edited"}) {
					t.Fatalf("%v, on disk %v", err, contents(t, v.root))
				}
			})
		}
	}
}
