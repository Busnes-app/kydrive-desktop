package engine

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// leftDownload leaves the finished download of "second" for Docs/a.txt, recorded, as a crash does.
func (v *env) leftDownload() string {
	v.t.Helper()
	v.r.Put(v.t, v.ws, "Docs/a.txt", []byte("second"))
	left, at, record := filepath.Join(v.t.TempDir(), "left"), "", map[string]string{}
	testBeforeReplace = func() {
		testBeforeReplace = nil
		if all, _ := filepath.Glob(v.path("Docs/.kydrive-*.tmp")); len(all) == 1 {
			at = all[0]
			os.Link(at, left)
		}
	}
	testAfterAside = func() { testAfterAside = nil; record = v.temps(); panic("crash") }
	func() {
		defer func() { testBeforeReplace, testAfterAside = nil, nil; recover() }()
		v.sync()
	}()
	if at == "" || len(record) != 1 {
		v.t.Fatalf("no download at %q, records %v", at, record)
	}
	if err := os.Rename(left, at); err != nil {
		v.t.Fatal(err)
	}
	for k, val := range record {
		if err := v.e.DB.Set(k, val); err != nil {
			v.t.Fatal(err)
		}
	}
	return at
}

// saveOver saves as an editor does: a new file renamed over p. Through an os.Root, as on Windows
// os.Rename does not replace a file the app has open, but a program that asks for POSIX rules can.
func saveOver(t *testing.T, p string) {
	t.Helper()
	if err := os.WriteFile(p+"~", []byte("saved"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(filepath.Dir(p))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := dir.Rename(filepath.Base(p)+"~", filepath.Base(p)); err != nil {
		t.Fatal(err)
	}
}

// What a removal deletes is the file it read, not whatever has its name by then: a file renamed over
// that name stays or goes to Unsynced/, and so does one saved there once the name is free.
func TestARemovalDeletesOnlyTheFileItRead(t *testing.T) {
	for how, tc := range map[string]struct {
		do   func(v *env) error
		temp bool
	}{
		"wipe":             {func(v *env) error { v.e.StartWipe(); return nil }, false},
		"unchoose":         {func(v *env) error { v.e.Choose(t.Context(), nil); return nil }, false},
		"new version":      {func(v *env) error { v.r.Put(t, v.ws, "Docs/a.txt", []byte("second")); v.sync(); return nil }, false},
		"temp of a wipe":   {func(v *env) error { v.e.StartWipe(); return nil }, true},
		"temp, unchoose":   {func(v *env) error { v.e.Choose(t.Context(), nil); return nil }, true},
		"after a crash":    {nil, false},
		"server's removal": {func(v *env) error { v.r.Remove(t, v.ws, "Docs/a.txt"); v.sync(); return nil }, false},
	} {
		for when, hook := range map[string]*func(){"read": &testBeforeDiscard, "under its last name": &testStaged} {
			for _, crash := range []bool{false, true} {
				name := how + ", " + when
				if crash {
					name += ", then a crash"
				}
				t.Run(name, func(t *testing.T) {
					v := setup(t, map[string]string{"Docs/a.txt": "first"})
					pattern, do := asidePrefix+"*", tc.do
					if tc.temp {
						v.leftDownload()
						if when == "read" {
							pattern = ".kydrive-*.tmp"
						}
					}
					if do == nil { // the new version is in place, the old one still aside
						v.r.Put(t, v.ws, "Docs/a.txt", []byte("second"))
						testBeforeDiscard = func() { testBeforeDiscard = nil; panic("crash") }
						func() {
							defer func() { testBeforeDiscard = nil; recover() }()
							v.sync()
						}()
						do = func(v *env) error { v.sync(); return nil }
					}
					saved := 0
					*hook = func() {
						all, _ := filepath.Glob(v.path("Docs/" + pattern))
						if tc.temp && when != "read" {
							all = slices.DeleteFunc(all, func(p string) bool { b, _ := os.ReadFile(p); return string(b) != "second" })
						}
						if len(all) == 0 {
							return // another file's turn
						}
						*hook = nil
						for _, p := range all {
							saveOver(t, p)
							saved++
						}
						if crash {
							panic("crash")
						}
					}
					func() {
						defer func() { *hook = nil; recover() }()
						do(v)
					}()
					if saved != 1 {
						t.Fatalf("%d saved", saved)
					}
					kept := func() {
						t.Helper()
						if got := v.everywhere(); !slices.Contains(got, "saved") {
							t.Fatalf("the save is gone: %q", got)
						}
					}
					kept()
					for range 3 { // what waits goes on
						v.e.Memory = NewMemory()
						v.e.Sync(t.Context())
						kept()
					}
					if as := v.asides(); len(as) != 0 {
						t.Errorf("still aside: %v, %v", as, tree(t, v.root))
					}
				})
			}
		}
	}
}

// Once the file read has its last name, its own name is free: what is saved there stays.
func TestASaveAtTheNameARemovalLeft(t *testing.T) {
	v := setup(t, map[string]string{"Docs/a.txt": "first"})
	at := v.leftDownload()
	testStaged = func() {
		if missing(at) {
			testStaged = nil
			saveOver(t, at)
		}
	}
	defer func() { testStaged = nil }()
	v.e.StartWipe()
	if testStaged != nil {
		t.Fatal("not removed")
	}
	if got := v.everywhere(); !slices.Contains(got, "saved") {
		t.Fatalf("the save is gone: %q", got)
	}
}

// A write into the file before its last step is seen there: the file itself is kept, not a copy, for
// which the disk can be too full.
func TestAWriteBeforeTheLastStepOfARemoval(t *testing.T) {
	v := setup(t, map[string]string{"Docs/a.txt": "first"})
	was, err := os.Stat(v.path("Docs/a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	os.SameFile(was, was) // Windows looks its ID up only now, by a path that is gone later
	testStaged = func() {
		testStaged = nil
		all, _ := filepath.Glob(v.path("Docs/" + asidePrefix + "*"))
		for _, p := range all {
			if err := os.WriteFile(p, []byte("written"), 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { testStaged = nil }()
	v.e.StartWipe()
	kept := false
	filepath.WalkDir(v.root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			now, err := os.Stat(p)
			kept = kept || err == nil && os.SameFile(was, now) && now.Size() == int64(len("written"))
		}
		return nil
	})
	if !kept {
		t.Errorf("not the same file: %q, %v", v.everywhere(), tree(t, v.root))
	}
}

// Two saves meet a removal, one right after the other: neither replaces the other.
func TestTwoSavesDuringARemoval(t *testing.T) {
	for _, crash := range []bool{false, true} {
		v := setup(t, map[string]string{"Docs/a.txt": "first"})
		at, ran := v.leftDownload(), false
		testBeforeDiscard = func() {
			if there := !missing(at); there && !ran {
				if ran = true; crash {
					testStaged = func() { testStaged = nil; os.WriteFile(at, []byte("again"), 0o600); panic("crash") }
				} else {
					testStaged = func() { testStaged = nil; os.WriteFile(at, []byte("again"), 0o600) }
				}
				saveOver(t, at)
			}
		}
		func() {
			defer func() { testBeforeDiscard, testStaged = nil, nil; recover() }()
			v.e.StartWipe()
		}()
		for range 3 {
			if got := v.everywhere(); !ran || !slices.Contains(got, "saved") || !slices.Contains(got, "again") {
				t.Fatalf("ran %v, crash %v: a save is gone: %q", ran, crash, got)
			}
			v.e.Memory = NewMemory()
			v.e.StartWipe()
		}
		if as := v.asides(); len(as) != 0 {
			t.Errorf("still aside: %v", as)
		}
	}
}

// A crash between the two keeps nothing twice: the next pass finds the file by its record.
func TestACrashBeforeTheLastStepOfARemoval(t *testing.T) {
	for how, tc := range map[string]struct {
		do   func(v *env)
		want []string
	}{
		"new version": {func(v *env) { v.r.Put(t, v.ws, "Docs/a.txt", []byte("second")); v.sync() }, []string{"second"}},
		"wipe":        {func(v *env) { v.e.StartWipe() }, nil},
		"temp":        {func(v *env) { v.leftDownload(); v.e.StartWipe() }, nil},
	} {
		t.Run(how, func(t *testing.T) {
			v := setup(t, map[string]string{"Docs/a.txt": "first"})
			crashed := false
			testStaged = func() { testStaged = nil; crashed = true; panic("crash") }
			func() {
				defer func() { testStaged = nil; recover() }()
				tc.do(v)
			}()
			if !crashed || len(v.asides()) == 0 {
				t.Fatalf("crashed %v, asides %v", crashed, v.asides())
			}
			for range 2 {
				v.e.Memory = NewMemory()
				if tc.want == nil {
					v.e.StartWipe()
				} else {
					v.sync()
				}
			}
			if got := v.everywhere(); !slices.Equal(got, tc.want) && len(got)+len(tc.want) > 0 {
				t.Errorf("here %q, want %q: %v", got, tc.want, tree(t, v.root))
			}
			for _, prefix := range []string{"aside:", "replaced:", "temp:"} {
				var n int
				if err := v.e.DB.db.QueryRow(`SELECT count(*) FROM config WHERE substr(key,1,?)=?`, len(prefix), prefix).Scan(&n); err != nil || n != 0 {
					t.Errorf("%d records of %q left: %v", n, prefix, err)
				}
			}
			if as := v.asides(); len(as) != 0 {
				t.Errorf("still aside: %v", as)
			}
		})
	}
}
