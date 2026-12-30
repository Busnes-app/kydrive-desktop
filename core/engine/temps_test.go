package engine

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A removal takes a hidden temp file for the app's own only if the app recorded that very file and
// it holds what the server sent. The name says nothing: a file of the user, and a download that was
// written to or replaced since, go to Unsynced/.
func TestRemovalKeepsATempThatIsNotItsOwn(t *testing.T) {
	const theirs = ".kydrive-12345.tmp"
	for name, tc := range map[string]struct {
		change func(p string) // of the finished download a crash left
		kept   []string
	}{
		"as it was left": {func(string) {}, nil},
		"edited":         {func(p string) { appendTo(p, ", edited") }, []string{"second, edited"}},
		"cut short":      {func(p string) { os.Truncate(p, 3) }, []string{"sec"}},
		"replaced by the same content": {func(p string) {
			os.WriteFile(p+".new", []byte("second"), 0o600)
			os.Rename(p+".new", p)
		}, []string{"second"}},
	} {
		for how, remove := range map[string]func(v *env) error{
			"wipe":     func(v *env) error { return v.e.StartWipe() },
			"unchoose": func(v *env) error { return v.e.Choose(t.Context(), nil) },
		} {
			t.Run(name+", "+how, func(t *testing.T) {
				v := setup(t, map[string]string{"Docs/a.txt": "first"})
				v.r.Put(t, v.ws, "Docs/a.txt", []byte("second"))
				// A crash, as the disk finds it: the removal of the temp file never ran.
				left := filepath.Join(v.t.TempDir(), "left")
				var at string
				testBeforeReplace = func() {
					testBeforeReplace = nil
					all, _ := filepath.Glob(v.path("Docs/.kydrive-*.tmp"))
					if len(all) != 1 {
						t.Errorf("temps %q", all)
						return
					}
					at = all[0]
					os.Link(at, left)
				}
				defer func() { testBeforeReplace = nil }()
				record := map[string]string{}
				testAfterAside = func() { testAfterAside = nil; record = v.temps(); panic("crash") }
				func() {
					defer func() { testAfterAside = nil; recover() }()
					v.sync()
				}()
				if at == "" || len(record) != 1 {
					t.Fatalf("no download at %q, records %v", at, record)
				}
				if err := os.Rename(left, at); err != nil {
					t.Fatal(err)
				}
				for k, val := range record {
					if err := v.e.DB.Set(k, val); err != nil {
						t.Fatal(err)
					}
				}
				tc.change(at)
				v.write(theirs, "mine")
				v.write("Docs/"+theirs, "mine too")
				v.write("Docs/.kydrive-7-probe.tmp", "mine as well")
				if err := remove(v); err != nil {
					t.Fatal(err)
				}
				want := append([]string{"mine", "mine too", "mine as well"}, tc.kept...)
				slices.Sort(want)
				if got := v.everywhere(); !slices.Equal(got, want) {
					t.Fatalf("kept %q, want %q; %v", got, want, tree(t, v.root))
				}
				if got := v.temps(); len(got) != 0 {
					t.Errorf("records left: %v", got)
				}
			})
		}
	}
}

// A download that ends leaves no record of its temp file.
func TestNoTempIsRecordedAfterAPass(t *testing.T) {
	v := setup(t, map[string]string{"a.txt": "a", "Docs/b.txt": "b"})
	v.r.Put(t, v.ws, "a.txt", []byte("newer"))
	v.sync()
	if got := v.temps(); v.read("a.txt") != "newer" || len(got) != 0 {
		t.Fatalf("%v", got)
	}
}

func (v *env) temps() map[string]string {
	v.t.Helper()
	rows, err := v.e.DB.db.Query(`SELECT key,value FROM config WHERE substr(key,1,5)='temp:'`)
	if err != nil {
		v.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, val string
		if err := rows.Scan(&k, &val); err != nil {
			v.t.Fatal(err)
		}
		out[k] = val
	}
	return out
}
