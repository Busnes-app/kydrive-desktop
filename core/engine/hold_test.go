package engine

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// filesNow is everything in the sync folder but this app's own unfinished downloads and marks.
func filesNow(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) || strings.HasSuffix(p, ".tmp") || d != nil && d.Name() == rootMark {
			return nil
		}
		if err != nil {
			return err
		}
		out[p] = ""
		if !d.IsDir() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[p] = fmt.Sprintf("%x", sha256.Sum256(b))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The folder can go to another app at any moment of a pass. From the first refusal on, nothing in
// it changes, whichever step comes next; and once it is free again the work is done.
func TestNothingChangesOnceTheFolderIsAnotherApps(t *testing.T) {
	refused := errors.New("another app")
	run := func(t *testing.T, at int) (asked int) {
		f := newFake(t)
		v := setupOn(t, f, map[string]string{"new.txt": "1", "moved.txt": "2", "gone.txt": "3", "both.txt": "4", "Old/in.txt": "5", "Away/x.txt": "6", "edited.txt": "7"})
		f.Put(t, v.ws, "new.txt", []byte("a new version"))
		f.Rename(t, v.ws, "moved.txt", "elsewhere.txt")
		f.Remove(t, v.ws, "gone.txt")
		f.Remove(t, v.ws, "edited.txt")
		f.Put(t, v.ws, "both.txt", []byte("theirs"))
		f.Rename(t, v.ws, "Old", "New")
		f.Remove(t, v.ws, "Away")
		f.Put(t, v.ws, "Sub/Deep/added.txt", []byte("added"))
		v.write("both.txt", "mine")
		v.write("edited.txt", "my edit")
		var then map[string]string
		v.e.Hold = func() error {
			if asked++; at > 0 && asked >= at {
				if then == nil {
					then = filesNow(t, v.root)
				}
				return refused
			}
			return nil
		}
		err := v.e.Sync(t.Context())
		if at == 0 {
			if err != nil {
				t.Fatal(err)
			}
			return asked
		}
		if !errors.Is(err, refused) {
			t.Errorf("refused at step %d, and the pass ended with %v", at, err)
		}
		now := filesNow(t, v.root)
		for p, h := range then {
			// The one it was about to remove goes back under its name: nothing else may.
			if strings.HasPrefix(filepath.Base(p), asidePrefix) {
				delete(then, p)
				for q := range now {
					if _, ok := then[q]; !ok && filepath.Dir(q) == filepath.Dir(p) && now[q] == h {
						delete(now, q)
					}
				}
			}
		}
		if !maps.Equal(then, now) {
			t.Errorf("refused at step %d, and the folder changed:\n%v\n%v", at, then, now)
		}
		v.e.Hold = nil
		for range 3 {
			v.e.Sync(t.Context())
		}
		texts := map[string]bool{}
		for _, h := range filesNow(t, v.root) {
			texts[h] = true
		}
		for _, want := range []string{"a new version", "2", "theirs", "mine", "my edit", "5", "added"} {
			if !texts[fmt.Sprintf("%x", sha256.Sum256([]byte(want)))] {
				t.Errorf("refused at step %d: %q is not there afterwards", at, want)
			}
		}
		return asked
	}
	n := run(t, 0)
	if n < 12 {
		t.Fatalf("only %d questions in a pass that changes ten things", n)
	}
	for at := 1; at <= n; at++ {
		t.Run(fmt.Sprint(at), func(t *testing.T) { t.Parallel(); run(t, at) })
	}
}
