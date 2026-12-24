//go:build !windows

package engine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A disk without a rename that refuses a taken name: downloads, added files and folders the
// server renames still arrive, a person's file is never moved, and nothing is replaced.
func TestDiskWithoutASafeMove(t *testing.T) {
	v := setup(t, map[string]string{"Docs/a.txt": "a"})
	moving(t, false, nil, nil)

	v.r.Put(t, v.ws, "Docs/new.txt", []byte("new"))
	v.sync()
	if v.read("Docs/new.txt") != "new" {
		t.Fatal("not downloaded")
	}
	from := filepath.Join(t.TempDir(), "added.txt")
	if err := os.WriteFile(from, []byte("added"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := v.e.Add(t.Context(), v.ws, "Docs", from); err != nil {
		t.Fatal(err)
	}
	v.r.Rename(t, v.ws, "Docs", "Papers")
	v.sync()
	v.sync()
	want := []string{"Papers/a.txt", "Papers/added.txt", "Papers/new.txt"}
	got := v.r.Paths(t, v.ws)
	slices.Sort(got)
	if !slices.Equal(got, want) || v.read("Papers/added.txt") != "added" || v.remote("Papers/added.txt") != "added" {
		t.Fatalf("server %v, here %v", got, tree(t, v.path("")))
	}

	// The server renames a file: it stays here under its name until the person moves it.
	v.r.Rename(t, v.ws, "Papers/a.txt", "b.txt")
	v.sync()
	v.sync()
	if v.read("Papers/a.txt") != "a" || v.told("move it yourself") != 1 {
		t.Fatalf("told %d times; here %v", v.told("move it yourself"), tree(t, v.path("")))
	}
	if err := v.e.Move(v.ws, "Papers/new.txt", "Papers/other.txt"); !errors.Is(err, errNoSafeMove) || v.read("Papers/new.txt") != "new" {
		t.Fatalf("moved in the file browser: %v", err)
	}
	v.rename("Papers/a.txt", "Papers/b.txt")
	v.sync()
	v.settled()
	want = []string{"Papers/added.txt", "Papers/b.txt", "Papers/new.txt"}
	got = v.r.Paths(t, v.ws)
	slices.Sort(got)
	if !slices.Equal(got, want) || v.read("Papers/b.txt") != "a" {
		t.Fatalf("server %v, here %v", got, tree(t, v.path("")))
	}
}

func TestPlaceNewReplacesNothing(t *testing.T) {
	dir := t.TempDir()
	tmp, p := filepath.Join(dir, "tmp"), filepath.Join(dir, "a")
	if err := os.WriteFile(tmp, []byte("download"), 0o600); err != nil {
		t.Fatal(err)
	}
	moving(t, false, func(_, dst string) { os.WriteFile(dst, []byte("saved just now"), 0o600) }, nil)
	if err := placeNew(tmp, p); !errors.Is(err, fs.ErrExist) {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "saved just now" {
		t.Fatalf("%q", b)
	}
}
