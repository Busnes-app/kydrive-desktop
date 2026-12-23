package engine

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// double is an AppleDouble file as macOS writes it: header, two entries (Finder info and an
// empty resource fork), and their data.
var double = head + "\x00\x02" +
	"\x00\x00\x00\x09\x00\x00\x00\x32\x00\x00\x00\x20" +
	"\x00\x00\x00\x02\x00\x00\x00\x52\x00\x00\x00\x00" + strings.Repeat("\x00", 32)

const head = "\x00\x05\x16\x07\x00\x02\x00\x00Mac OS X        "

// onMac makes the engine treat AppleDouble files as it does on macOS, or as elsewhere.
func onMac(t *testing.T, mac bool) {
	t.Helper()
	keepsAttributes(t)
	aliases = mac
	t.Cleanup(func() { aliases = runtime.GOOS == "darwin" })
}

// keepsAttributes skips a test that writes such files by hand on a disk where macOS does so
// itself, and changes or removes them (TestAppleDoubleOnItsDisk is for that).
func keepsAttributes(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return
	}
	p := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("xattr", "-w", "com.busnes.test", "tag", p).Run(); err == nil && !missing(filepath.Join(filepath.Dir(p), "._x")) {
		t.Skip("macOS keeps its own AppleDouble files on this disk")
	}
}

func (v *env) onServer(want ...string) {
	v.t.Helper()
	got := v.r.Paths(v.t, v.ws)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		v.t.Fatalf("server has %v, want %v", got, want)
	}
}

func (v *env) binding() Workspace {
	v.t.Helper()
	ws, err := v.e.DB.Bindings()
	if err != nil || len(ws) != 1 {
		v.t.Fatalf("bindings %v, %v", ws, err)
	}
	return ws[0]
}

// A new AppleDouble file is not sent, counted or listed. Name, form and a file beside it that it
// belongs to must all say so: a person's own file with such a name is sent, whatever is in it.
func TestAppleDoubleIsNotSent(t *testing.T) {
	onMac(t, true)
	v := setup(t, map[string]string{"foo": "foo"})
	v.write("._foo", double)
	v.write("Sub/._bar", double)
	v.write("Sub/bar", "bar")
	v.write("._Sub", double) // a folder has attributes too
	sent := map[string]string{
		"._notes":   double, // no file "notes"
		"Sub/._foo": double, // nor one in this folder
		"._._gone":  double,
		"._":        double,
		"plain":     double,
	}
	if runtime.GOOS != "windows" { // which drops a dot at the end of a name
		sent["._."], sent["._.."] = double, double
	}
	for rel, data := range map[string]string{ // these have their file
		"._text":         "my own notes",
		"._archive":      head[:8] + "packed by a program of my own, longer than the header",
		"._short":        head[:7],
		"._cut":          head + "\x00",
		"._v1":           strings.Replace(double, "\x07\x00\x02", "\x07\x00\x01", 1),
		"._filler":       strings.Replace(double, "Mac OS X", "Mac OS 9", 1),
		"._entries none": head + "\x00\x00" + double[26:],
		"._entries many": head + "\x01\x00" + double[26:],
		"._entries over": double[:26+23],
	} {
		sent[rel], sent[strings.TrimPrefix(rel, "._")] = data, "beside"
	}
	for rel, data := range sent {
		v.write(rel, data)
	}
	if n := v.e.unuploaded(v.binding()); n != len(sent)+1 {
		t.Fatalf("%d files count as not uploaded, want %d", n, len(sent)+1)
	}
	v.sync()
	v.sync()
	v.onServer(append(slices.Collect(maps.Keys(sent)), "foo", "Sub/bar")...)
	for rel, data := range sent {
		if v.remote(rel) != data {
			t.Fatalf("%s differs on the server", rel)
		}
	}
	if v.read("._foo") != double || v.read("Sub/._bar") != double {
		t.Fatal("an AppleDouble file changed on disk")
	}
	if n := v.e.unuploaded(v.binding()); n != 0 {
		t.Fatalf("%d files count as not uploaded", n)
	}
	v.write("._text2", double)
	v.write("text2", "x")
	v.sync()
	v.write("._plain", double)
	if err := v.e.readerEdits(v.binding()); err != nil {
		t.Fatal(err)
	}
	if issues, err := v.e.DB.Issues(); err != nil || len(issues) != 0 {
		t.Fatalf("listed: %+v, %v", issues, err)
	}
}

// Only macOS writes them on its own: elsewhere the name and header are a file like any other.
func TestAppleDoubleIsSentElsewhere(t *testing.T) {
	onMac(t, false)
	v := setup(t, nil)
	v.write("._foo", double)
	v.sync()
	v.onServer("._foo")
}

// One the server has (sent by an earlier version, or from another computer) stays there and
// syncs on: edits, a rename and a delete by the person go as for any file.
func TestAppleDoubleOnServerStays(t *testing.T) {
	onMac(t, false)
	v := setup(t, map[string]string{"foo": "foo"})
	v.write("._foo", double)
	v.sync()
	onMac(t, true)
	v.sync()
	v.onServer("foo", "._foo")
	v.write("._foo", double+"edited")
	v.sync()
	if v.remote("._foo") != double+"edited" {
		t.Fatal("the edit was not sent")
	}
	for _, r := range [][2]string{{"foo", "bar"}, {"._foo", "._bar"}} { // as macOS does for one rename
		if err := os.Rename(v.path(r[0]), v.path(r[1])); err != nil {
			t.Fatal(err)
		}
	}
	v.sync()
	v.onServer("bar", "._bar")
	if err := os.Remove(v.path("._bar")); err != nil {
		t.Fatal(err)
	}
	v.sync()
	v.onServer("bar")
}

// An unchoose leaves an AppleDouble file to macOS, which removes it with its file; one left
// alone is kept in Unsynced/, never deleted. A synced one goes like any synced copy.
func TestAppleDoubleUnchoose(t *testing.T) {
	onMac(t, true)
	v := setup(t, map[string]string{"foo": "foo", "Sub/bar": "bar", "Sub/._bar": double, "._old": double})
	v.write("._foo", double)
	v.write("._Sub", double)
	v.write("Sub/._gone", double+"alone")
	v.write("Sub/gone", "gone")
	v.sync()
	if err := os.Remove(v.path("Sub/gone")); err != nil {
		t.Fatal(err)
	}
	testAfterAside = func() { os.Remove(v.path("._foo")) } // macOS, with foo
	t.Cleanup(func() { testAfterAside = nil })
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/._Sub", "Unsynced/Docs/Sub/._gone"}) {
		t.Fatalf("on disk %v", got)
	}
	if v.kept("Sub/._gone") != double+"alone" {
		t.Fatal("its content changed")
	}
	if v.exists("") {
		t.Fatal("the workspace folder stayed")
	}
}

// The attributes of attributes: once the one goes, the other is alone and goes too, in a wipe
// and in an unchoose. Nothing stays in the folder, whose records are gone by then.
func TestAppleDoubleOfAppleDouble(t *testing.T) {
	for name, end := range map[string]func(v *env) error{
		"wipe":     func(v *env) error { return v.e.StartWipe() },
		"unchoose": func(v *env) error { return v.e.Choose(context.Background(), nil) },
	} {
		t.Run(name, func(t *testing.T) {
			onMac(t, true)
			v := setup(t, map[string]string{"foo": "foo"})
			for _, rel := range []string{"._foo", "._._foo", "._._._foo"} {
				v.write(rel, double)
			}
			v.sync()
			v.onServer("foo")
			if err := end(v); err != nil {
				t.Fatal(err)
			}
			if got := tree(t, v.root); v.exists("") || !slices.Equal(got, []string{"Unsynced/Docs/._._._foo", "Unsynced/Docs/._._foo", "Unsynced/Docs/._foo"}) {
				t.Fatalf("on disk %v", got)
			}
			if ws, err := v.e.DB.Bindings(); err != nil || len(ws) != 0 || v.e.DB.Get(wipeKey) != "" {
				t.Fatalf("not finished: %v, %v", ws, err)
			}
		})
	}
}

// What is saved while a wipe runs stays, a file with its attributes, and the wipe is not
// finished: its mark and the records stay, and the next try takes the rest.
func TestAppleDoubleStaysWithItsFile(t *testing.T) {
	for name, tc := range map[string]struct{ tagged, saved string }{
		"file":            {"", "foo"},
		"file, tagged":    {"._foo", "foo"},
		"folder":          {"", "new/x"},
		"in a subfolder":  {"", "Sub/foo"},
		"subfolder's own": {"Sub/._foo", "Sub/foo"},
	} {
		t.Run(name, func(t *testing.T) {
			onMac(t, true)
			v := setup(t, map[string]string{"foo": "foo"})
			if tc.saved == "Sub/foo" {
				v = setup(t, map[string]string{"Sub/foo": "foo"})
			}
			if tc.tagged != "" {
				v.write(tc.tagged, double)
			}
			v.sync()
			testAfterAside = func() { v.write(tc.saved, "saved meanwhile") }
			t.Cleanup(func() { testAfterAside = nil })
			err := v.e.StartWipe()
			testAfterAside = nil
			if err == nil || !strings.Contains(err.Error(), v.path(strings.TrimSuffix(tc.saved, "/x"))) {
				t.Fatalf("wipe %v", err)
			}
			if n := strings.Count(err.Error(), "is still there"); n != 1 && tc.tagged == "" { // not its folder too
				t.Fatalf("%d said to be there: %v", n, err)
			}
			if v.read(tc.saved) != "saved meanwhile" || tc.tagged != "" && v.read(tc.tagged) != double {
				t.Fatalf("on disk %v", tree(t, v.root))
			}
			if v.e.DB.Get(wipeKey) == "" || v.binding().ID != v.ws {
				t.Fatal("the wipe counts as finished")
			}
			if err := v.e.ResumeWipe(); err != nil {
				t.Fatal(err)
			}
			if v.exists("") || v.e.DB.Get(wipeKey) != "" || v.kept(tc.saved) != "saved meanwhile" || tc.tagged != "" && v.kept(tc.tagged) != double {
				t.Fatalf("on disk %v", tree(t, v.root))
			}
		})
	}
}

// After an unchoose what was saved meanwhile stays where it is, and the app names it.
func TestUnchooseNamesWhatStays(t *testing.T) {
	v := setup(t, map[string]string{"foo": "foo"})
	testAfterAside = func() { v.write("new.txt", "saved meanwhile") }
	t.Cleanup(func() { testAfterAside = nil })
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	a, err := v.e.DB.Activity(0)
	if err != nil || !slices.ContainsFunc(a, func(a Activity) bool { return strings.Contains(a.Message, "new.txt") }) {
		t.Fatalf("activity %+v, %v", a, err)
	}
	if v.read("new.txt") != "saved meanwhile" || v.exists("foo") {
		t.Fatalf("on disk %v", tree(t, v.root))
	}
}

// The real thing: run with TMPDIR on an exFAT or FAT disk on macOS (core/AGENTS.md), where
// setting an attribute makes the file; skipped elsewhere.
func TestAppleDoubleOnItsDisk(t *testing.T) {
	v := setup(t, map[string]string{"foo": "foo", "Sub/bar": "bar"})
	tag := func(rel string) {
		if out, err := exec.Command("xattr", "-w", "com.busnes.test", "tag", v.path(rel)).CombinedOutput(); err != nil {
			t.Skipf("no xattr: %v %s", err, out)
		}
	}
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	v.write("new", "new")
	for _, rel := range []string{"foo", "new", "Sub", "Sub/bar"} {
		tag(rel)
		if !v.exists(filepath.Join(filepath.Dir(rel), "._"+filepath.Base(rel))) {
			t.Skip("this disk keeps attributes itself")
		}
	}
	v.sync()
	v.sync()
	v.onServer("foo", "new", "Sub/bar")
	if err := os.Rename(v.path("new"), v.path("Sub/moved")); err != nil {
		t.Fatal(err)
	}
	v.sync()
	v.onServer("foo", "Sub/moved", "Sub/bar")
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, v.root); len(got) != 0 || v.exists("") {
		t.Fatalf("on disk %s", strings.Join(got, ", "))
	}
}
