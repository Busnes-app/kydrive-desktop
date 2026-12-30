package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stopAt makes the nth write to the database from now on fail, and each one after it. n 0 only
// counts them.
func (v *env) stopAt(n int) {
	v.t.Helper()
	if n == 0 {
		n = 1 << 30
	}
	if _, err := v.e.DB.db.Exec(`CREATE TABLE IF NOT EXISTS steps(n INTEGER, stop INTEGER); DELETE FROM steps; INSERT INTO steps VALUES(0,?)`, n); err != nil {
		v.t.Fatal(err)
	}
	for _, table := range []string{"items", "workspaces", "retries", "issues", "config"} {
		for _, on := range []string{"INSERT", "UPDATE", "DELETE"} {
			if _, err := v.e.DB.db.Exec(`CREATE TRIGGER IF NOT EXISTS stop_` + table + on + ` BEFORE ` + on + ` ON ` + table + ` BEGIN
				UPDATE steps SET n=n+1;
				SELECT CASE WHEN (SELECT n>=stop FROM steps) THEN RAISE(ABORT,'no space left') END; END`); err != nil {
				v.t.Fatal(err)
			}
		}
	}
}

func (v *env) steps() (n int) {
	v.t.Helper()
	if err := v.e.DB.db.QueryRow(`SELECT n FROM steps`).Scan(&n); err != nil {
		v.t.Fatal(err)
	}
	return n
}

// texts is what is under dir: path to content, without folders and this app's own files.
func texts(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == rootMark {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Every step of a chain that touches a person's file is written down in the state database. At
// each of these writes the disk can be full, for that write and all later ones, or the program
// can end. The next passes find everything as if nothing had happened: no file is lost, none is
// there twice, none has come back, on the server, in the folder and in Unsynced/.
func TestEveryChainCanStopAnywhere(t *testing.T) {
	pass := func(v *env) error { return v.e.Sync(v.t.Context()) }
	for name, c := range map[string]struct {
		files       string // each with its name as the text
		before, run func(v *env) error
		leaves      bool // nothing syncs afterwards
	}{
		"download": {"new.txt", func(v *env) error {
			v.r.Put(v.t, v.ws, "new.txt", []byte("a new version"))
			v.r.Put(v.t, v.ws, "Sub/Deep/added.txt", []byte("added"))
			return nil
		}, pass, false},
		"rename and move there": {"moved.txt Old/in.txt", func(v *env) error {
			v.r.Rename(v.t, v.ws, "moved.txt", "elsewhere.txt")
			v.r.Rename(v.t, v.ws, "Old", "New")
			return nil
		}, pass, false},
		"delete there": {"gone.txt Away/x.txt edited.txt keep.txt", func(v *env) error {
			v.r.Remove(v.t, v.ws, "gone.txt")
			v.r.Remove(v.t, v.ws, "Away")
			v.r.Remove(v.t, v.ws, "edited.txt")
			v.write("edited.txt", "my edit")
			return nil
		}, pass, false},
		"conflict copy": {"both.txt", func(v *env) error {
			v.r.Put(v.t, v.ws, "both.txt", []byte("theirs"))
			v.write("both.txt", "mine")
			return nil
		}, pass, false},
		"upload": {"mine.txt", func(v *env) error {
			v.write("mine.txt", "a newer one")
			v.write("fresh.txt", "fresh")
			v.write("Fresh/in.txt", "in a new folder")
			return nil
		}, pass, false},
		"rename and move here": {"renamed.txt Old/in.txt Mine/in.txt", func(v *env) error {
			if err := os.Rename(v.path("renamed.txt"), v.path("Old/other.txt")); err != nil {
				return err
			}
			return os.Rename(v.path("Mine"), v.path("Yours"))
		}, pass, false},
		"delete here": {"deleted.txt Drop/in.txt keep.txt", func(v *env) error {
			if err := os.Remove(v.path("deleted.txt")); err != nil {
				return err
			}
			return os.RemoveAll(v.path("Drop"))
		}, pass, false},
		"unchoose": {"edited.txt same.txt Old/in.txt", func(v *env) error { v.write("edited.txt", "my edit"); v.write("only.txt", "only here"); return nil },
			func(v *env) error { return v.e.Choose(v.t.Context(), nil) }, true},
		"unlink": {"edited.txt Old/in.txt", func(v *env) error { v.write("edited.txt", "my edit"); return nil },
			func(v *env) error {
				if v.e.DB.Get(releaseKey) != "" {
					return v.e.ResumeRelease()
				}
				return v.e.StartRelease()
			}, true},
		"wipe": {"edited.txt same.txt Old/Deep/in.txt", func(v *env) error { v.write("edited.txt", "my edit"); v.write("only.txt", "only here"); return nil },
			func(v *env) error {
				if v.e.DB.Get(wipeKey) != "" {
					return v.e.ResumeWipe()
				}
				return v.e.StartWipe()
			}, true},
	} {
		type end struct{ there, here map[string]string }
		run := func(t *testing.T, at int, ends bool) (end, int) {
			files := map[string]string{}
			for _, rel := range strings.Fields(c.files) {
				files[rel] = rel
			}
			f := newFake(t)
			v := setupOn(t, f, files)
			fast := func() { // no power cut is meant here
				if _, err := v.e.DB.db.Exec(`PRAGMA synchronous=OFF`); err != nil {
					t.Fatal(err)
				}
			}
			fast()
			if err := c.before(v); err != nil {
				t.Fatal(err)
			}
			v.stopAt(at)
			if ends {
				// Asked before each change of a file: a program that has ended makes none.
				v.e.Hold = func() error { return v.e.DB.Set("probe", "1") }
			}
			err := c.run(v)
			n := v.steps()
			v.e.Hold = nil
			v.stopAt(0)
			v.reopen()
			fast()
			// Whoever was told that it failed asks again; the rest is for the passes.
			if c.leaves && err != nil {
				c.run(v)
			}
			for range 5 {
				// A folder that is gone right at its removal can have been moved away with something
				// saved in it: the person says that it is not coming back.
				if err = v.e.ResumeWipe(); errors.As(err, new(*WipeWaits)) {
					err = v.e.KeepFiles()
				}
				if err = errors.Join(err, v.e.ResumeRelease()); err == nil {
					err = pass(v)
				}
			}
			if err != nil {
				t.Errorf("stopped at %d, and later: %v", at, err)
			}
			out := end{map[string]string{}, texts(t, v.root)}
			for _, rel := range f.Paths(t, v.ws) {
				out.there[rel] = v.remote(rel)
			}
			return out, n
		}
		for _, ends := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/disk full", true: "/ended"}[ends], func(t *testing.T) {
				t.Parallel()
				want, n := run(t, 0, ends)
				if n < 2 {
					t.Fatalf("%d writes", n)
				}
				for at := 1; at <= n; at++ {
					got, _ := run(t, at, ends)
					if !maps.Equal(got.there, want.there) {
						t.Errorf("stopped at %d of %d: the server has %s", at, n, difference(got.there, want.there))
					}
					if !maps.Equal(got.here, want.here) {
						t.Errorf("stopped at %d of %d: here is %s", at, n, difference(got.here, want.here))
					}
				}
			})
		}
	}
}

func difference(got, want map[string]string) string {
	var out []string
	for p, s := range got {
		if w, ok := want[p]; !ok || w != s {
			out = append(out, fmt.Sprintf("+%s=%q", p, s))
		}
	}
	for p, s := range want {
		if g, ok := got[p]; !ok || g != s {
			out = append(out, fmt.Sprintf("-%s=%q", p, s))
		}
	}
	return strings.Join(out, " ")
}
