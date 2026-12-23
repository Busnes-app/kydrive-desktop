package main

import (
	"testing"

	"github.com/Busnes-app/kydrive-desktop/core/engine"
)

// The status names the question its count belongs to, and only an answer to that one deletes.
func TestConfirmDeletesAnswersTheQuestionShown(t *testing.T) {
	d, ctl := start(t, server(t))
	if err := d.db.PutWorkspace(engine.Workspace{ID: "w1", Name: "Docs", Dir: "Docs"}); err != nil {
		t.Fatal(err)
	}
	asked := func() string {
		t.Helper()
		var s Status
		if err := ctl("Status", struct{}{}, &s); err != nil || len(s.Workspaces) != 1 {
			t.Fatalf("%+v %v", s, err)
		}
		if w := s.Workspaces[0]; (w.HeldDeletes > 0) != (w.HeldQuestion != "") {
			t.Fatalf("%d held, question %q", w.HeldDeletes, w.HeldQuestion)
		}
		return s.Workspaces[0].HeldQuestion
	}
	allowed := func() bool {
		t.Helper()
		ws, err := d.db.Workspaces()
		if err != nil || len(ws) != 1 {
			t.Fatalf("%v %v", ws, err)
		}
		return ws[0].Asked.Allowed
	}
	if q := asked(); q != "" {
		t.Fatalf("asked %q with nothing held", q)
	}
	if err := d.db.Ask("w1", "q2", "", "", map[string]string{"a": "", "b": ""}); err != nil {
		t.Fatal(err)
	}
	var out struct{}
	if err := ctl("ConfirmDeletes", map[string]any{"Workspace": "w1", "Question": "q1", "Allow": true}, &out); err == nil || allowed() {
		t.Fatalf("an answer to an older question: %v, allowed %v", err, allowed())
	}
	if err := ctl("ConfirmDeletes", map[string]any{"Workspace": "w1", "Question": asked(), "Allow": true}, &out); err != nil || !allowed() {
		t.Fatalf("an answer to the question shown: %v, allowed %v", err, allowed())
	}
	for folders, want := range map[string]bool{"": false, `{"a":"1-2"}`: true} {
		if err := d.db.Ask("w1", "q3", "", folders, map[string]string{"a": ""}); err != nil {
			t.Fatal(err)
		}
		var s Status
		if err := ctl("Status", struct{}{}, &s); err != nil || s.Workspaces[0].HeldReplaced != want {
			t.Fatalf("%q: %+v %v", folders, s, err)
		}
	}
	for root, want := range map[string]bool{"1-2": false, engine.AskedGone: true} {
		if err := d.db.Ask("w1", "q4", root, "", map[string]string{"a": ""}); err != nil {
			t.Fatal(err)
		}
		var s Status
		if err := ctl("Status", struct{}{}, &s); err != nil || s.Workspaces[0].HeldMissing != want {
			t.Fatalf("%q: %+v %v", root, s, err)
		}
	}
}
