package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// double is an AppleDouble file as macOS writes it, up to its entries.
const double = "\x00\x05\x16\x07\x00\x02\x00\x00Mac OS X        \x00\x02"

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

// A new AppleDouble file is not sent, counted or listed. Name and header must both say so:
// a person's own "._" file, one of version 1 and one cut short are sent.
func TestAppleDoubleIsNotSent(t *testing.T) {
	onMac(t, true)
	v := setup(t, map[string]string{"foo": "foo"})
	v.write("._foo", double)
	v.write("Sub/._bar", double)
	v.write("Sub/bar", "bar")
	v.write("._.kydrive-aside-1", double)
	v.write("._notes", "my own notes")
	v.write("._short", double[:7])
	v.write("._v1", "\x00\x05\x16\x07\x00\x01\x00\x00")
	v.write("plain", double)
	v.write("._dir/x", "x")
	if n := v.e.unuploaded(v.binding()); n != 6 {
		t.Fatalf("%d files count as not uploaded", n)
	}
	v.sync()
	v.sync()
	v.onServer("foo", "Sub/bar", "._notes", "._short", "._v1", "plain", "._dir/x")
	if v.read("._foo") != double || v.read("Sub/._bar") != double {
		t.Fatal("an AppleDouble file changed on disk")
	}
	if n := v.e.unuploaded(v.binding()); n != 0 {
		t.Fatalf("%d files count as not uploaded", n)
	}
	v.write("._later", double)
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
	v.sync()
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

// While its file cannot go, the AppleDouble file stays beside it, with its tags.
func TestAppleDoubleStaysWithItsFile(t *testing.T) {
	onMac(t, true)
	v := setup(t, map[string]string{"foo": "foo"})
	v.write("._foo", double)
	v.sync()
	testAfterAside = func() { v.write("foo", "saved meanwhile") }
	t.Cleanup(func() { testAfterAside = nil })
	v.e.Choose(context.Background(), nil)
	if v.read("foo") != "saved meanwhile" || v.read("._foo") != double {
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
