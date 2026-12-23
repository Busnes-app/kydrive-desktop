package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var lostFacts = deleteFacts{Cause: causeLost, First: listAbsent, Second: listAbsent, Probe: probeRefused, Identity: identitySame, Counted: true}

// The record of an aside that moved with its folder goes only once the file is in Unsynced/, and no
// workspace is forgotten before that: under its hidden name nobody would find the edit.
func TestMovedAsideMoveFailureKeepsRecord(t *testing.T) {
	for how, end := range map[string]func(v *env) error{
		"pass":           func(v *env) error { return nil },
		"unchoose":       func(v *env) error { v.e.Choose(context.Background(), nil); return nil }, // it only warns
		"keep the files": func(v *env) error { return v.e.Release() },
		"lost access":    func(v *env) error { return v.e.lose(v.binding(), lostFacts) },
	} {
		t.Run(how, func(t *testing.T) {
			v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
			v.write("a/b.txt", "edited")
			ar := v.crashAside("a/b.txt")
			rename(t, v.path("a"), v.path("z"))
			blocked := filepath.Join(v.root, Unsynced)
			if err := os.WriteFile(blocked, []byte("a file in the way"), 0o644); err != nil {
				t.Fatal(err)
			}
			v.e.Sync(context.Background())
			if v.asides()[ar] != "a/b.txt" || !v.exists(strings.Replace(ar, "a/", "z/", 1)) {
				t.Fatalf("recorded %v, on disk %v", v.asides(), contents(t, v.root))
			}
			end(v)
			if ws, err := v.e.DB.Bindings(); err != nil || len(ws) != 1 {
				t.Fatalf("the workspace was forgotten: %v, %v, %v", ws, err, contents(t, v.root))
			}
			os.Remove(blocked)
			end(v)
			v.e.Sync(context.Background())
			if got := contents(t, blocked); len(v.asides()) != 0 || len(got) != 1 || !strings.HasSuffix(got[0], "=edited") {
				t.Fatalf("recorded %v, kept %v", v.asides(), got)
			}
		})
	}
}

// A core up to v0.7.3 recorded no ID for the workspace folder. Until a pass has, another folder of
// that name, with the only copies left, cannot be told from the synced one.
func TestEvictWithoutRecordedFolderIDLeavesReplacement(t *testing.T) {
	for how, remove := range map[string]func(v *env) error{
		"unchoose":    func(v *env) error { return v.e.Choose(context.Background(), nil) },
		"lost access": func(v *env) error { return v.e.lose(v.binding(), lostFacts) },
	} {
		t.Run(how, func(t *testing.T) {
			v := setup(t, map[string]string{"a/b.txt": "server", "top.txt": "top"})
			copyTree(t, v.path(""), v.root+"-copy")
			rename(t, v.path(""), v.root+"-disk")
			rename(t, v.root+"-copy", v.path(""))
			if err := errors.Join(v.e.DB.Set(folderKey(v.ws), ""), v.e.DB.Set(madeKey(v.ws), "")); err != nil {
				t.Fatal(err)
			}
			if err := remove(v); err != nil {
				t.Fatal(err)
			}
			if v.read("top.txt") != "top" || v.read("a/b.txt") != "server" {
				t.Fatalf("on disk %v", contents(t, v.root))
			}
			if w, err := v.e.workspace(v.ws); err != nil || w.ID != "" {
				t.Fatalf("the binding stays: %+v, %v", w, err)
			}
		})
	}
}

// What is in another folder than the synced one is not the workspace's, a hidden file of its own too.
func TestForgetLeavesHiddenFilesInAnotherFolder(t *testing.T) {
	v := setup(t, map[string]string{"top.txt": "top"})
	rename(t, v.path(""), v.root+"-disk")
	mkdir(t, v.path(""))
	v.write(asidePrefix+"7", "another one's")
	if err := v.e.Release(); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, v.root); len(got) != 1 || got[0] != "Docs/"+asidePrefix+"7=another one's" {
		t.Fatalf("on disk %v", got)
	}
}
