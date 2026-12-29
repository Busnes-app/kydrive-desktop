//go:build !windows

package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// unlinkable makes the disk one without hard links, as exFAT and FAT are.
func unlinkable(t *testing.T) {
	old, in := linkNew, linkIn
	t.Cleanup(func() { linkNew, linkIn = old, in })
	linkNew = func(_, _ string) error { return syscall.EPERM }
	linkIn = func(*os.Root, string, string) error { return syscall.EPERM }
}

// A disk without a rename that refuses a taken name but with hard links (NFS): downloads, added
// files and folders the server renames still arrive, a person's file is never moved, and
// nothing is replaced.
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
	if err := v.e.Move(v.ws, "Papers/new.txt", v.shown("Papers/new.txt"), "Papers/other.txt"); !errors.Is(err, errNoSafeMove) || v.read("Papers/new.txt") != "new" {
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

// A disk that can do neither: the real name of a new file is not touched, it is listed and
// counted, and its content is not fetched again and again. The rest syncs both ways, and once the
// folder is on a better disk the new files come.
func TestDiskThatCannotPlaceAFile(t *testing.T) {
	v := setup(t, map[string]string{"Docs/a.txt": "a", "b.txt": "b", "c.txt": "c"})
	v.e.Memory = NewMemory()
	var fetched atomic.Int32
	v.front(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/download") {
			fetched.Add(1)
		}
		return false
	})
	moving(t, false, nil, nil)
	unlinkable(t)
	v.r.Put(t, v.ws, "Docs/new.txt", []byte("new"))
	v.r.Put(t, v.ws, "Docs/gone.txt", []byte("gone"))
	v.r.Put(t, v.ws, "b.txt", []byte("b, newer"))
	v.write("mine.txt", "mine")
	v.write("c.txt", "c, edited")
	listed := func() (out []string) {
		issues, err := v.e.DB.Issues()
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range issues {
			if i.Kind == unplacedKind {
				out = append(out, i.Path)
			}
		}
		slices.Sort(out)
		return out
	}
	again := func() { v.e.Memory.next = map[string]time.Time{}; v.sync() }
	v.sync()
	again()
	again()
	if got := filled(t, v.path("")); len(got) != 4 || got["b.txt"] != "b, newer" || v.remote("mine.txt") != "mine" || v.remote("c.txt") != "c, edited" {
		t.Fatalf("here %v", got)
	}
	if got := listed(); !slices.Equal(got, []string{"Docs/gone.txt", "Docs/new.txt"}) || v.told("cannot be stored") != 1 {
		t.Fatalf("listed %q, told %d", got, v.told("cannot be stored"))
	}
	if n, err := v.e.DB.Unplaced(v.ws); n != 2 || err != nil {
		t.Errorf("%d counted, %v", n, err)
	}
	if n := fetched.Load(); n != 2 { // b.txt, and the first new one
		t.Errorf("fetched %d times", n)
	}
	from := filepath.Join(t.TempDir(), "added.txt")
	if err := os.WriteFile(from, []byte("added"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := v.e.Add(t.Context(), v.ws, "Docs", from); err == nil || !strings.Contains(err.Error(), "file manager") || v.exists("Docs/added.txt") {
		t.Fatalf("added: %v", err)
	}
	v.r.Remove(t, v.ws, "Docs/gone.txt")
	again()
	if got := listed(); !slices.Equal(got, []string{"Docs/new.txt"}) {
		t.Fatalf("listed %q", got)
	}
	linkNew = os.Link
	again()
	if v.read("Docs/new.txt") != "new" || len(listed()) != 0 {
		t.Fatalf("listed %q", listed())
	}
	v.sync()
	v.settled()
	if left, _ := filepath.Glob(filepath.Join(v.path("Docs"), ".kydrive-*")); len(left) != 0 {
		t.Errorf("left %q", left)
	}
}

// At no moment does the real name hold anything but the whole file, and a rename or a link that
// worked but was reported as failed counts as done.
func TestPlaceNewIsOneStep(t *testing.T) {
	const whole = "the whole file"
	for name, tc := range map[string]struct {
		excl bool
		link func(src, dst string) error
		want string
		ok   bool
	}{
		"rename":             {true, os.Link, whole, true},
		"link":               {false, os.Link, whole, true},
		"neither":            {false, func(_, _ string) error { return syscall.EPERM }, "", false},
		"linked, said no":    {false, func(a, b string) error { os.Link(a, b); return syscall.EIO }, whole, true},
		"linked, then twice": {false, func(a, b string) error { os.Link(a, b); return os.Link(a, b) }, whole, true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			tmp, p := filepath.Join(dir, "tmp"), filepath.Join(dir, "a")
			if err := os.WriteFile(tmp, []byte(whole), 0o600); err != nil {
				t.Fatal(err)
			}
			moving(t, tc.excl, nil, nil)
			old := linkNew
			defer func() { linkNew = old }()
			linkNew = func(a, b string) error {
				if !missing(b) {
					t.Error("something has the name before the link")
				}
				return tc.link(a, b)
			}
			if err := placeNew(tmp, p); (err == nil) != tc.ok || err != nil && !errors.Is(err, errNoSafeMove) {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(p); string(b) != tc.want {
				t.Errorf("%q", b)
			}
		})
	}
	// The same for a rename.
	dir := t.TempDir()
	tmp, p := filepath.Join(dir, "tmp"), filepath.Join(dir, "a")
	if err := os.WriteFile(tmp, []byte(whole), 0o600); err != nil {
		t.Fatal(err)
	}
	old := renameExcl
	defer func() { renameExcl = old }()
	renameExcl = func(a int, src string, b int, dst string) error { old(a, src, b, dst); return syscall.EIO }
	if err := placeNew(tmp, p); err != nil {
		t.Errorf("renamed, said no: %v", err)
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

// A save that lands right before a download takes the place of the old copy is kept on these disks
// too: with hard links whenever it lands, with neither if it is there at the last look.
func TestASaveOnADiskWithoutASafeMove(t *testing.T) {
	for name, tc := range map[string]struct {
		hook  *func()
		links bool
	}{
		"links, read, not yet moved":   {&testBeforeReplace, true},
		"links, moved aside":           {&testAfterAside, true},
		"neither, read, not yet moved": {&testBeforeReplace, false},
	} {
		for how, save := range map[string]func(p string){
			"in place":     func(p string) { appendTo(p, ", edited") },
			"by an editor": func(p string) { os.WriteFile(p+".new", []byte("first, edited"), 0o600); os.Rename(p+".new", p) },
		} {
			t.Run(name+", "+how, func(t *testing.T) {
				v := setup(t, map[string]string{"a.txt": "first"})
				moving(t, false, nil, nil)
				if !tc.links {
					unlinkable(t)
				}
				v.r.Put(t, v.ws, "a.txt", []byte("second"))
				ran := false
				*tc.hook = func() { *tc.hook = nil; ran = true; save(v.path("a.txt")) }
				defer func() { *tc.hook = nil }()
				for range 3 {
					v.e.Memory = NewMemory()
					v.sync()
					if got := v.everywhere(); !ran || !slices.Contains(got, "first, edited") && !slices.Contains(got, ", edited") {
						t.Fatalf("ran %v; the save is gone: %q", ran, got)
					}
				}
				if v.remote("a.txt") != "second" {
					t.Errorf("the server has %q", v.remote("a.txt"))
				}
			})
		}
	}
}

// Nor does a removal there delete a file that took the name of the one it read.
func TestARemovalOnADiskWithoutASafeMove(t *testing.T) {
	for _, links := range []bool{true, false} {
		for _, temp := range []bool{false, true} {
			t.Run(fmt.Sprintf("links %v, temp %v", links, temp), func(t *testing.T) {
				v := setup(t, map[string]string{"Docs/a.txt": "first"})
				pattern := asidePrefix + "*"
				if temp {
					v.leftDownload()
					pattern = ".kydrive-*.tmp"
				}
				moving(t, false, nil, nil)
				if !links {
					unlinkable(t)
				}
				ran := false
				testBeforeDiscard = func() {
					if all, _ := filepath.Glob(v.path("Docs/" + pattern)); len(all) == 1 {
						testBeforeDiscard, ran = nil, true
						saveOver(t, all[0])
					}
				}
				defer func() { testBeforeDiscard = nil }()
				for range 3 {
					v.e.Memory = NewMemory()
					v.e.StartWipe()
					if got := v.everywhere(); !ran || !slices.Contains(got, "saved") {
						t.Fatalf("ran %v; the save is gone: %q", ran, got)
					}
				}
			})
		}
	}
}
