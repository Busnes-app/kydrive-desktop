//go:build !windows

package engine

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A program that has a synced file open can write to it until the file is gone, after the last look
// at it by name too. What it wrote is kept, by every removal. (On Windows such a program either allows
// the deletion, as here, or stops it.)
func TestWipePreservesWriteAfterFinalHash(t *testing.T) {
	for how, remove := range map[string]func(v *env) error{
		"wipe":       func(v *env) error { v.e.DB.Set(wipeKey, wipeConfirmed); _, err := v.e.wipe(v.binding()); return err },
		"unchoose":   func(v *env) error { return v.e.Choose(context.Background(), nil) },
		"one folder": func(v *env) error { return v.e.evict(v.binding(), "a", deleteFacts{Cause: causeFeed}) },
	} {
		for _, when := range []string{"before", "after", "never"} {
			t.Run(how+", written "+when, func(t *testing.T) {
				v := setup(t, map[string]string{"a/b.txt": "server"})
				f, err := os.OpenFile(v.path("a/b.txt"), os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				write := func() {
					if _, err := f.WriteAt([]byte("edited"), 0); err != nil {
						t.Error(err)
					}
				}
				want := []string{"Docs/a/b.txt=edited"}
				switch when {
				case "before":
					testBeforeDiscard = write
				case "after":
					testAfterDiscard = write
				default:
					want = nil
				}
				defer func() { testBeforeDiscard, testAfterDiscard = nil, nil }()
				if err := remove(v); err != nil {
					t.Fatal(err)
				}
				got := contents(t, filepath.Join(v.root, Unsynced))
				if !slices.Equal(got, want) || v.exists("a/b.txt") || len(v.asides()) != 0 {
					t.Fatalf("kept %v, want %v; recorded %v", got, want, v.asides())
				}
				issues, _ := v.e.DB.Issues()
				if listed := slices.ContainsFunc(issues, func(i Issue) bool { return i.Kind == "unsynced" }); listed != (want != nil) {
					t.Errorf("listed %v: %v", listed, issues)
				}
			})
		}
	}
}

// The name in Unsynced/ is taken: both are kept. A change that cannot be kept is said.
func TestWriteDuringRemovalNeverReplaces(t *testing.T) {
	v := setup(t, map[string]string{"a/b.txt": "server"})
	taken := filepath.Join(v.root, Unsynced, "Docs", "a")
	os.MkdirAll(taken, 0o755)
	os.WriteFile(filepath.Join(taken, "b.txt"), []byte("older"), 0o644)
	f, err := os.OpenFile(v.path("a/b.txt"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	testBeforeDiscard = func() { f.WriteAt([]byte("edited"), 0) }
	defer func() { testBeforeDiscard = nil }()
	if err := v.e.Choose(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	got := contents(t, filepath.Join(v.root, Unsynced))
	if len(got) != 2 || !slices.ContainsFunc(got, func(s string) bool { return strings.HasSuffix(s, "=edited") }) || !slices.Contains(got, "Docs/a/b.txt=older") {
		t.Fatalf("kept %v", got)
	}
}
