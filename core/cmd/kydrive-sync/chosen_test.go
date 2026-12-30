package main

import (
	"slices"
	"testing"

	"github.com/Busnes-app/kydrive-desktop/core/engine"
)

// A shell sends back the workspaces it shows as chosen, and Choose removes the rest. One that the
// server leaves out of its list, as while its access is being checked, is shown too, so it goes only
// when the person unchecks it.
func TestEveryChosenWorkspaceIsListed(t *testing.T) {
	srv := server(t)
	d, ctl := start(t, srv)
	if err := ctl("Link", LinkArgs{Server: srv.URL}, new(struct{})); err != nil {
		t.Fatal(err)
	}
	for _, w := range []engine.Workspace{{ID: "w1", Name: "Docs", Dir: "Docs"}, {ID: "w2", Name: "Plans", Dir: "Plans"}} {
		if err := d.db.PutWorkspace(w); err != nil {
			t.Fatal(err)
		}
	}
	choose := func(uncheck string) []string {
		t.Helper()
		var shown []Choice
		if err := ctl("Workspaces", struct{}{}, &shown); err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, c := range shown {
			if c.Chosen && c.ID != uncheck {
				ids = append(ids, c.ID)
			}
		}
		if err := ctl("Choose", map[string]any{"IDs": ids}, new(struct{})); err != nil {
			t.Fatal(err)
		}
		ws, err := d.db.Workspaces()
		if err != nil {
			t.Fatal(err)
		}
		left := []string{}
		for _, w := range ws {
			left = append(left, w.ID)
		}
		slices.Sort(left)
		return left
	}
	if left := choose(""); !slices.Equal(left, []string{"w1", "w2"}) {
		t.Fatalf("Apply without a change left %q", left)
	}
	if left := choose("w2"); !slices.Equal(left, []string{"w1"}) {
		t.Fatalf("unchecked w2, left %q", left)
	}
}
