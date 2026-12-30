package engine

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// everywhere is the content of every file in the sync folder, sorted, the app's own mark aside.
func (v *env) everywhere() (out []string) {
	v.t.Helper()
	err := filepath.WalkDir(v.root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == rootMark {
			return err
		}
		b, err := os.ReadFile(p)
		out = append(out, string(b))
		return err
	})
	if err != nil {
		v.t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// A save that lands while a download takes the place of the synced copy is kept, whenever and
// however it lands, and so is the server's newer version.
func TestADownloadReplacesNoSave(t *testing.T) {
	inPlace := func(p string) { appendTo(p, ", edited") }
	editor := func(p string) { // an editor's save: a new file renamed over the name
		os.WriteFile(p+".new", []byte("first, edited"), 0o600)
		os.Rename(p+".new", p)
	}
	for when, hook := range map[string]*func(){"read, not yet moved": &testBeforeReplace, "moved aside": &testAfterAside} {
		for how, save := range map[string]func(p string){"in place": inPlace, "by an editor": editor} {
			t.Run(when+", "+how, func(t *testing.T) {
				v := setup(t, map[string]string{"Docs/a.txt": "first"})
				v.r.Put(t, v.ws, "Docs/a.txt", []byte("second"))
				ran := false
				*hook = func() { *hook = nil; ran = true; save(v.path("Docs/a.txt")) }
				defer func() { *hook = nil }()
				v.sync()
				if !ran {
					t.Fatal("nothing was replaced")
				}
				if got := v.everywhere(); !slices.Contains(got, "first, edited") && !slices.Contains(got, ", edited") {
					t.Fatalf("the save is gone: %q", got)
				}
				v.e.Memory = NewMemory()
				v.sync()
				v.sync()
				got := v.everywhere()
				if !slices.Contains(got, "second") || len(got) != 2 || len(v.asides()) != 0 {
					t.Fatalf("here %q, asides %v", got, v.asides())
				}
				if n := len(v.r.Paths(t, v.ws)); n != 2 || v.remote("Docs/a.txt") != "second" {
					t.Errorf("server %v", v.r.Paths(t, v.ws))
				}
			})
		}
	}
}

// What a program that had the old copy open writes once the new one has its place is kept too.
func TestALateWriteToTheReplacedCopy(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "first"})
	// Through an os.Root, which on Windows lets others move the file: else it is not replaced at all.
	dir, err := os.OpenRoot(v.path(""))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	f, err := dir.OpenFile("a.txt", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v.r.Put(t, v.ws, "a.txt", []byte("second"))
	testBeforeDiscard = func() { testBeforeDiscard = nil; f.WriteString(", late") }
	defer func() { testBeforeDiscard = nil }()
	v.sync()
	if got := v.everywhere(); !slices.Equal(got, []string{"first, late", "second"}) || v.read("a.txt") != "second" || len(v.asides()) != 0 {
		t.Fatalf("here %q", got)
	}
}

// A crash at each step of it loses nothing, and the next pass goes on.
func TestACrashWhileADownloadReplaces(t *testing.T) {
	for name, hook := range map[string]*func(){"aside": &testAfterAside, "in place": &testBeforeDiscard} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, map[string]string{"a.txt": "first"})
			v.r.Put(t, v.ws, "a.txt", []byte("second"))
			*hook = func() { *hook = nil; panic("crash") }
			func() {
				defer func() { *hook = nil; recover() }()
				v.sync()
				t.Error("no crash")
			}()
			if len(v.asides()) != 1 {
				t.Fatalf("asides %v", v.asides())
			}
			v.sync()
			v.sync()
			if v.read("a.txt") != "second" || v.remote("a.txt") != "second" || len(v.asides()) != 0 {
				t.Fatalf("here %q", v.everywhere())
			}
			if got := v.r.Paths(t, v.ws); !slices.Equal(got, []string{"a.txt"}) {
				t.Errorf("server %v", got)
			}
			if got := v.everywhere(); !slices.Equal(got, []string{"second"}) {
				t.Errorf("left %q in %v", got, tree(t, v.root))
			}
		})
	}
}

// Of what a crash left aside once the new version has the name, only an edit is kept; and the old
// version does not come back if the new one was deleted here meanwhile.
func TestAfterACrashWithTheNewVersionInPlace(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(v *env, aside string)
		want   []string
	}{
		"edited":  {func(_ *env, p string) { appendTo(p, ", edited") }, []string{"first, edited", "second"}},
		"deleted": {func(v *env, _ string) { os.Remove(v.path("a.txt")) }, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, map[string]string{"a.txt": "first"})
			v.r.Put(t, v.ws, "a.txt", []byte("second"))
			testBeforeDiscard = func() { testBeforeDiscard = nil; panic("crash") }
			func() {
				defer func() { testBeforeDiscard = nil; recover() }()
				v.sync()
			}()
			for ar := range v.asides() {
				tc.change(v, v.path(ar))
			}
			v.sync()
			v.sync()
			if got := v.everywhere(); !slices.Equal(got, tc.want) && len(got)+len(tc.want) > 0 {
				t.Errorf("here %q, want %q", got, tc.want)
			}
			if got := v.r.Paths(t, v.ws); (len(got) == 0) != (name == "deleted") {
				t.Errorf("server %v", got)
			}
		})
	}
}

func appendTo(p, s string) {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err == nil {
		f.WriteString(s)
		f.Close()
	}
}

// After a crash before the new version had the name, the old one is back under it even if the server
// cannot be reached: it is not removed, as nothing is in its place.
func TestAfterACrashTheOldVersionIsBack(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "first"})
	v.r.Put(t, v.ws, "a.txt", []byte("second"))
	testAfterAside = func() { testAfterAside = nil; panic("crash") }
	func() {
		defer func() { testAfterAside = nil; recover() }()
		v.sync()
	}()
	if v.exists("a.txt") || len(v.asides()) != 1 {
		t.Fatalf("no crash in between: %v", tree(t, v.root))
	}
	if err := v.e.recoverAsides(Workspace{ID: v.ws, Dir: "Docs"}, false); err != nil {
		t.Fatal(err)
	}
	if got := v.everywhere(); !slices.Equal(got, []string{"first"}) || !v.exists("a.txt") || len(v.asides()) != 0 {
		t.Fatalf("here %q in %v", got, tree(t, v.root))
	}
}
