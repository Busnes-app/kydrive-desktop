package engine

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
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

// The folder can go to another app at any moment: at each question, during each answer of the
// server, during each long read and after each removal. From then on nothing in it changes, and
// nobody is told about a file that could not sync. Once the folder is free again the work is done,
// and what the person had is there.
func TestNothingChangesOnceTheFolderIsAnotherApps(t *testing.T) {
	refused := errors.New("another app")
	put := func(rel, data string) func(v *env) { return func(v *env) { v.r.Put(v.t, v.ws, rel, []byte(data)) } }
	write := func(rel, data string) func(v *env) { return func(v *env) { v.write(rel, data) } }
	gone := func(rel string) func(v *env) { return func(v *env) { v.r.Remove(v.t, v.ws, rel) } }
	named := func(rel, to string) func(v *env) { return func(v *env) { v.r.Rename(v.t, v.ws, rel, to) } }
	all := func(do ...func(v *env)) func(v *env) {
		return func(v *env) {
			for _, f := range do {
				f(v)
			}
		}
	}
	files := map[string]string{"a.txt": "a", "Old/in.txt": "in", "Old/on.txt": "on", "Old/Sub/deep.txt": "deep"}
	pass := func(v *env) error { return v.e.Sync(v.t.Context()) }
	for name, c := range map[string]struct {
		before func(v *env)
		do     func(v *env) error
		want   []string // these contents are here in the end
		least  int      // moments: fewer means that the test looks at less than it did
	}{
		"a new file":            {put("n.txt", "new"), pass, []string{"a", "in", "new"}, 6},
		"a new version":         {put("a.txt", "a2"), pass, []string{"a2", "in"}, 6},
		"a new folder":          {put("New/Sub/n.txt", "new"), pass, []string{"a", "in", "new"}, 8},
		"a file renamed":        {named("a.txt", "b.txt"), pass, []string{"a", "in"}, 5},
		"a folder renamed":      {named("Old", "New"), pass, []string{"a", "in", "on", "deep"}, 5},
		"a file removed":        {gone("a.txt"), pass, []string{"in", "on"}, 7},
		"a folder removed":      {gone("Old"), pass, []string{"a"}, 12},
		"an edited one removed": {all(gone("Old"), write("Old/on.txt", "mine")), pass, []string{"a", "mine"}, 10},
		"both edited":           {all(put("a.txt", "theirs"), write("a.txt", "mine")), pass, []string{"mine", "theirs"}, 6},
		"its folder is gone here": {all(put("Old/in.txt", "in2"), func(v *env) { os.RemoveAll(v.path("Old")) }),
			pass, []string{"a", "in2"}, 6},
		"a name given away": {all(named("a.txt", "b.txt"), write("b.txt", "mine")), pass, []string{"a", "mine"}, 8},
		"put back":          {func(v *env) { v.crashAside("a.txt") }, pass, []string{"a", "in"}, 4},
		"put in Unsynced":   {func(v *env) { v.crashAside("a.txt"); v.write("a.txt", "mine") }, pass, []string{"a", "mine"}, 4},
		"no longer chosen": {write("Old/on.txt", "mine"), func(v *env) error {
			// What could not go is said in the messages, and goes later.
			if err := v.e.Choose(v.t.Context(), nil); err != nil {
				return err
			}
			return v.e.Sync(v.t.Context())
		}, []string{"mine"}, 12},
		"wiped": {write("Old/on.txt", "mine"), func(v *env) error {
			if err := v.e.DB.Set(wipeKey, wipeConfirmed); err != nil {
				return err
			}
			return v.e.ResumeWipe()
		}, []string{"mine"}, 12},
		"moved by the person": {func(*env) {}, func(v *env) error { return v.e.Move(v.ws, "a.txt", v.shown("a.txt"), "Old/a.txt") }, []string{"a", "in"}, 1},
		"deleted by the person": {write("Old/on.txt", "mine"), func(v *env) error {
			return v.e.Delete(v.t.Context(), v.ws, "Old", v.shown("Old"))
		}, []string{"a", "mine"}, 10},
		"added by the person": {func(*env) {}, func(v *env) error {
			from := filepath.Join(v.t.TempDir(), "added.txt")
			if err := os.WriteFile(from, []byte("added"), 0o600); err != nil {
				return err
			}
			return v.e.Add(v.t.Context(), v.ws, "Old", from)
		}, []string{"a", "in", "added"}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			n := takenAt(t, files, c.before, c.do, c.want, 0, refused)
			if n < c.least {
				t.Fatalf("only %d moments", n)
			}
			for at := 1; at <= n; at++ {
				takenAt(t, files, c.before, c.do, c.want, at, refused)
			}
		})
	}
}

// takenAt runs do while another app takes the folder at the moment at (0: never), and counts them.
func takenAt(t *testing.T, files map[string]string, before func(*env), do func(*env) error, want []string, at int, refused error) int {
	f := newFake(t)
	v := setupOn(t, f, files)
	before(v)
	var mu sync.Mutex
	moments, what, then := 0, "", map[string]string(nil)
	moment := func(now string) {
		mu.Lock()
		defer mu.Unlock()
		if moments++; moments == at {
			what, then = now, filesNow(t, v.root)
		}
	}
	defer func(a, b, c, d, e, f func()) {
		testAfterAside, testBeforeDiscard, testStaged, testAfterDiscard, testBeforeSweep, testBeforeAdd = a, b, c, d, e, f
	}(testAfterAside, testBeforeDiscard, testStaged, testAfterDiscard, testBeforeSweep, testBeforeAdd)
	testStaged = func() { moment("once it has its last name") }
	testAfterAside = func() { moment("once it is aside") }
	testBeforeDiscard = func() { moment("once it was read") }
	testAfterDiscard = func() { moment("once one was removed") }
	testBeforeSweep = func() { moment("once the files are gone") }
	testBeforeAdd = func() { moment("once it was copied") }
	f.mu.Lock()
	f.answer = func(_ http.ResponseWriter, r *http.Request) bool { moment(r.Method + " " + r.URL.Path); return false }
	f.mu.Unlock()
	v.e.Hold = func() error {
		moment("the question")
		mu.Lock()
		defer mu.Unlock()
		if then != nil {
			return refused
		}
		return nil
	}
	err := do(v)
	f.mu.Lock()
	f.answer = nil
	f.mu.Unlock()
	v.e.Hold = nil
	if at == 0 && err != nil {
		t.Fatal(err)
	}
	if at > 0 {
		if err != nil && !errors.Is(err, refused) {
			t.Errorf("taken at %d (%s): it ended with %v", at, what, err)
		}
		now := filesNow(t, v.root)
		for p, h := range then {
			// The one that was aside at that moment is back under its name: nothing else moved.
			if _, still := now[p]; still || !strings.HasPrefix(filepath.Base(p), asidePrefix) {
				continue
			}
			for q := range now {
				if _, ok := then[q]; !ok && filepath.Dir(q) == filepath.Dir(p) && now[q] == h {
					delete(then, p)
					delete(now, q)
				}
			}
		}
		if !maps.Equal(then, now) {
			t.Errorf("taken at %d (%s), and the folder changed:\n%v\n%v", at, what, then, now)
		}
		msgs, err := v.e.DB.Activity(0)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			if strings.HasPrefix(m.Message, "Could not ") && strings.Contains(m.Message, refused.Error()) {
				t.Errorf("taken at %d (%s), and told about one file: %s", at, what, m.Message)
			}
		}
	}
	var lost []string
	for range 5 {
		v.e.Sync(t.Context())
		texts := map[string]bool{}
		for _, h := range filesNow(t, v.root) {
			texts[h] = true
		}
		lost = slices.DeleteFunc(slices.Clone(want), func(w string) bool {
			return texts[fmt.Sprintf("%x", sha256.Sum256([]byte(w)))] || at > 0 && w == "added" // that one the person adds again
		})
		if len(lost) == 0 {
			break
		}
	}
	if len(lost) > 0 {
		t.Errorf("taken at %d (%s): %q are not there afterwards: %v", at, what, lost, tree(t, v.root))
	}
	return moments
}

// Each function that changes something in the folder asks by itself, right before it does: the
// questions of its callers are answered with yes here, so none of them can stand in for its own.
// From its question on the folder is another app's (or for that one question only: once), and then
// the operation ends there and everything is as it was.
func TestEachChangeAsksByItself(t *testing.T) {
	refused := errors.New("another app")
	files := map[string]string{"a.txt": "a", "Old/A/x.txt": "x", "Old/B/y.txt": "y", "Old/in.txt": "in", "Old/on.txt": "on"}
	pass := func(v *env) error { return v.e.Sync(v.t.Context()) }
	gone := func(rel string) func(*env) { return func(v *env) { v.r.Remove(v.t, v.ws, rel) } }
	newer := func(v *env) { v.r.Put(v.t, v.ws, "a.txt", []byte("newer")) }
	aside := func(v *env) { v.crashAside("a.txt") }
	add := func(v *env) error {
		from := filepath.Join(v.t.TempDir(), "added.txt")
		if err := os.WriteFile(from, []byte("added"), 0o600); err != nil {
			return err
		}
		return v.e.Add(v.t.Context(), v.ws, "Old", from)
	}
	for name, c := range map[string]struct {
		before func(v *env)
		do     func(v *env) error
		asks   string // the function whose own question is answered with no
		nth    int    // which of its questions
		once   bool   // the next questions are answered with yes again
		done   bool   // it had changed something before that question, which is right
	}{
		"evict":            {func(*env) {}, func(v *env) error { return v.e.evict(v.binding(), "Old", deleteFacts{Cause: causeFeed}) }, "evict", 1, false, false},
		"wipe":             {func(v *env) { v.e.DB.Set(wipeKey, wipeConfirmed) }, func(v *env) error { return v.e.ResumeWipe() }, "wipe", 1, false, false},
		"a removed file":   {gone("a.txt"), pass, "file", 1, false, false},
		"the system's own": {func(v *env) { v.write("Old/.DS_Store", "junk"); gone("Old")(v) }, pass, "file", 1, false, false},
		"Move":             {func(*env) {}, func(v *env) error { return v.e.Move(v.ws, "a.txt", v.shown("a.txt"), "Old/a.txt") }, "Move", 1, false, false},
		"Add, the copy":    {func(*env) {}, add, "Add", 1, false, false},
		"Add, its name":    {func(*env) {}, add, "Add", 2, false, true},
		"asides":           {aside, func(v *env) error { return v.e.recoverAsides(v.binding(), false) }, "recoverIn", 1, false, false},
		"an aside":         {aside, func(v *env) error { return v.e.recoverAsides(v.binding(), false) }, "recoverAside", 1, false, false},
		"a leftover": {func(*env) {}, func(v *env) error {
			w := v.binding()
			root, dir, err := v.e.openFolder(w)
			defer closeAll(root, dir)
			if err != nil {
				return err
			}
			return v.e.keepLeftover(w, root, dir, "a.txt", "a.txt")
		}, "keepLeftover", 1, false, false},
		"a new version":           {newer, pass, "replace", 1, false, false},
		"a new version, in place": {newer, pass, "replace", 2, false, true},
		// One no ends it, also if the next answer would be yes.
		"the next file":   {gone("Old"), pass, "file", 1, true, false},
		"the next folder": {gone("Old"), pass, "drop", 1, true, true},
		"the last folder": {gone("Old"), pass, "drop", 3, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			v := setupOn(t, newFake(t), files)
			c.before(v)
			was := everythingIn(t, v.root)
			var mu sync.Mutex
			asked, then := 0, []string(nil)
			v.e.Hold = func() error {
				mu.Lock()
				defer mu.Unlock()
				if then != nil && !c.once {
					return refused
				}
				if asker() != c.asks {
					return nil
				}
				if asked++; asked != c.nth {
					return nil
				}
				then = everythingIn(t, v.root)
				return refused
			}
			err := c.do(v)
			if then == nil {
				t.Fatalf("%s did not ask: %v\n%v\n%v", c.asks, err, was, everythingIn(t, v.root))
			}
			if !errors.Is(err, refused) {
				t.Errorf("it went on, and ended with %v", err)
			}
			// Add and a download take their own copy away.
			then = slices.DeleteFunc(then, func(p string) bool { return strings.Contains(p, ".tmp ") })
			if !c.done && !slices.Equal(was, then) {
				t.Errorf("changed before it asked:\n%v\n%v", was, then)
			}
			if c.asks == "replace" {
				then = was // what it had moved aside has its name again
			}
			if now := everythingIn(t, v.root); !slices.Equal(then, now) {
				t.Errorf("changed after the no:\n%v\n%v", then, now)
			}
		})
	}
}

// asker is the name of the function that calls hold.
func asker() string {
	pc := make([]uintptr, 16)
	frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "(*Engine).hold") {
			f, _ = frames.Next()
			return f.Function[strings.LastIndex(f.Function, ".")+1:]
		}
		if !more {
			return ""
		}
	}
}

// everythingIn is each name in the sync folder with its content, unfinished copies too.
func everythingIn(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() == rootMark {
			return err
		}
		var b []byte
		if !d.IsDir() {
			b, err = os.ReadFile(p)
		}
		out = append(out, fmt.Sprintf("%s %q", strings.TrimPrefix(p, root), b))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}
