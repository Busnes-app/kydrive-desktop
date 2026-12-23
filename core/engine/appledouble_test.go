package engine

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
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
		"._data beyond":  double[:26] + "\x00\x00\x00\x09\x00\x00\x01\x00\x00\x00\x00\x20" + double[38:],
		"._data long":    double[:26] + "\x00\x00\x00\x09\x00\x00\x00\x32\x00\x00\x00\x21" + double[38:],
		"._data huge":    double[:26] + "\x00\x00\x00\x09\xff\xff\xff\xff\xff\xff\xff\xff" + double[38:],
		"._data second":  double[:38] + "\x00\x00\x00\x02\x00\x00\x00\x52\x00\x00\x00\x01" + double[50:],
		"._data early":   double[:26] + "\x00\x00\x00\x09\x00\x00\x00\x31\x00\x00\x00\x20" + double[38:],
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

// What is saved while a wipe runs goes to Unsynced/ too, a file with its attributes. After lost
// access it stays with them, the records stay, and the next try takes the rest.
func TestAppleDoubleStaysWithItsFile(t *testing.T) {
	for name, tc := range map[string]struct{ tagged, saved string }{
		"file":            {"", "foo"},
		"file, tagged":    {"._foo", "foo"},
		"folder":          {"", "new/x"},
		"in a subfolder":  {"", "Sub/foo"},
		"subfolder's own": {"Sub/._foo", "Sub/foo"},
	} {
		for _, evict := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, evict %v", name, evict), func(t *testing.T) {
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
				if evict {
					facts := deleteFacts{Cause: causeUnchoose} // deletes synced copies, as confirmed lost access does
					err := v.e.evict(v.binding(), "", facts)
					testAfterAside = nil
					if err == nil || strings.Count(err.Error(), "still there") != 1 || !strings.Contains(err.Error(), path.Base(strings.TrimSuffix(tc.saved, "/x"))) {
						t.Fatalf("evict %v", err)
					}
					if v.read(tc.saved) != "saved meanwhile" || tc.tagged != "" && v.read(tc.tagged) != double || v.binding().ID != v.ws {
						t.Fatalf("on disk %v", tree(t, v.root))
					}
					if err := v.e.evict(v.binding(), "", facts); err != nil {
						t.Fatal(err)
					}
				} else if err := v.e.StartWipe(); err != nil || v.e.DB.Get(wipeKey) != "" {
					t.Fatalf("wipe %v", err)
				}
				if v.exists("") || v.kept(tc.saved) != "saved meanwhile" || tc.tagged != "" && v.kept(tc.tagged) != double {
					t.Fatalf("on disk %v", tree(t, v.root))
				}
			})
		}
	}
}

// One in another folder that took the place meanwhile is not touched.
func TestAppleDoubleInASwappedFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	onMac(t, true)
	v := setup(t, map[string]string{"Sub/foo": "foo"})
	v.write("Sub/._foo", double)
	v.sync()
	testBeforeSweep = func() {
		testBeforeSweep = nil
		rename(t, v.path("Sub"), v.root+"-away")
		v.write("Sub/._foo", double+"other")
	}
	defer func() { testBeforeSweep = nil }()
	if err := v.e.evict(v.binding(), "", deleteFacts{Cause: causeUnchoose}); !errors.Is(err, errSwapped) {
		t.Fatalf("evict %v", err)
	}
	if got := tree(t, v.root); !slices.Equal(got, []string{"Docs/Sub/._foo"}) {
		t.Fatalf("on disk %v", got)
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

// One that macOS's own tar wrote has the form (TestAppleDoubleOnItsDisk needs a disk for it).
func TestAppleDoubleOfTar(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	dir := t.TempDir()
	foo := filepath.Join(dir, "foo")
	if err := os.WriteFile(foo, []byte("foo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, a := range [][2]string{{"com.busnes.test", "tag"}, {"com.busnes.long", strings.Repeat("x", 5000)}, {"com.apple.ResourceFork", "fork"}} {
		if out, err := exec.Command("xattr", "-w", a[0], a[1], foo).CombinedOutput(); err != nil {
			t.Skipf("no xattr: %v %s", err, out)
		}
	}
	out, err := exec.Command("/usr/bin/tar", "-cf", "-", "-C", dir, "foo").Output()
	if err != nil {
		t.Fatal(err)
	}
	for r := tar.NewReader(bytes.NewReader(out)); ; {
		h, err := r.Next()
		if err != nil {
			t.Fatalf("no ._foo in the archive: %v", err)
		}
		if filepath.Base(h.Name) != "._foo" {
			continue
		}
		var b bytes.Buffer
		if _, err := b.ReadFrom(r); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "._foo")
		if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if !regular(p, isAttributes) {
			t.Fatalf("not taken for one: %q", b.Bytes()[:min(b.Len(), 80)])
		}
		return
	}
}

// A folder that cannot be removed is still there, also an empty one: a wipe is not finished
// until it goes, and an unchoose names it.
func TestFolderThatCannotGo(t *testing.T) {
	stuck := func(t *testing.T) *env {
		v := setup(t, map[string]string{"foo": "foo", "Sub/bar": "bar"})
		if err := os.MkdirAll(v.path("Sub/deep/empty"), 0o755); err != nil {
			t.Fatal(err)
		}
		v.sync()
		readOnly(t, v.path("Sub/deep"))
		return v
	}
	t.Run("wipe", func(t *testing.T) {
		v := stuck(t)
		for range 2 {
			err := v.e.StartWipe()
			if err == nil || !strings.Contains(err.Error(), v.path("Sub/deep/empty")) || strings.Contains(err.Error(), "still there") {
				t.Fatalf("wipe: %v", err)
			}
			if v.e.DB.Get(wipeKey) == "" || v.binding().ID != v.ws || v.exists("foo") || v.exists("Sub/bar") {
				t.Fatalf("mark %q, on disk %v", v.e.DB.Get(wipeKey), tree(t, v.root))
			}
		}
		os.Chmod(v.path("Sub/deep"), 0o755)
		if err := v.e.ResumeWipe(); err != nil || v.exists("") || v.e.DB.Get(wipeKey) != "" {
			t.Fatalf("not finished: %v", err)
		}
	})
	t.Run("unchoose", func(t *testing.T) {
		v := stuck(t)
		if err := v.e.Choose(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		a, err := v.e.DB.Activity(0)
		if err != nil || !slices.ContainsFunc(a, func(a Activity) bool { return strings.Contains(a.Message, "Sub/deep/empty") }) {
			t.Fatalf("activity %+v, %v", a, err)
		}
		if !v.exists("Sub/deep/empty") || v.exists("foo") {
			t.Fatalf("on disk %v", tree(t, v.root))
		}
	})
	// The folder of the whole workspace can be the mount point of a disk, which only goes with it.
	t.Run("mount point", func(t *testing.T) {
		for _, saved := range []bool{false, true} {
			v := setup(t, map[string]string{"foo": "foo"})
			dropFolder = func(dir *os.Root, name string) error {
				p := filepath.Join(dir.Name(), name)
				if p == v.path("") {
					if saved {
						v.write("new", "saved meanwhile")
					}
					return &os.PathError{Op: "remove", Path: p, Err: syscall.EBUSY}
				}
				return removeFolder(dir, name)
			}
			t.Cleanup(func() { dropFolder = removeFolder })
			if err := v.e.StartWipe(); (err != nil) != saved || (v.e.DB.Get(wipeKey) != "") != saved {
				t.Fatalf("saved %v: %v, mark %q", saved, err, v.e.DB.Get(wipeKey))
			}
		}
	})
	t.Run("mount point, evict", func(t *testing.T) {
		v := setup(t, map[string]string{"foo": "foo"})
		dropFolder = func(dir *os.Root, name string) error {
			return &os.PathError{Op: "remove", Path: name, Err: syscall.EBUSY}
		}
		t.Cleanup(func() { dropFolder = removeFolder })
		if err := v.e.evict(v.binding(), "", deleteFacts{Cause: causeLost}); err != nil || v.exists("foo") || !v.exists("") {
			t.Fatalf("evict: %v, on disk %v", err, tree(t, v.root))
		}
	})
	t.Run("busy inside", func(t *testing.T) {
		v := setup(t, map[string]string{"Sub/bar": "bar"})
		dropFolder = func(dir *os.Root, name string) error {
			p := filepath.Join(dir.Name(), name)
			if p == v.path("Sub") {
				return &os.PathError{Op: "remove", Path: p, Err: syscall.EBUSY}
			}
			return removeFolder(dir, name)
		}
		t.Cleanup(func() { dropFolder = removeFolder })
		if err := v.e.evict(v.binding(), "", deleteFacts{Cause: causeLost}); !errors.Is(err, syscall.EBUSY) || strings.Contains(err.Error(), "still there") || v.binding().ID != v.ws {
			t.Fatalf("evict: %v", err)
		}
	})
}
