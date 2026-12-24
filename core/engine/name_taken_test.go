package engine

import (
	"os"
	"strings"
	"testing"
)

// Something on the server has the name of a new file here, and it is not at that name here. The
// new file gets a name of its own and is sent: it does not wait for a name that never gets free.
func TestAFileWhoseNameTheServerGaveAwayIsSent(t *testing.T) {
	for name, c := range map[string]struct {
		files  map[string]string
		server func(v *env)
		here   func(v *env)
		want   []string // the contents on the server in the end
	}{
		"to a file renamed there": {
			map[string]string{"a.txt": "a"},
			func(v *env) { v.r.Rename(v.t, v.ws, "a.txt", "b.txt") },
			func(v *env) { v.write("b.txt", "mine") }, []string{"a", "mine"},
		},
		"to an edited file renamed there": {
			map[string]string{"a.txt": "a"},
			func(v *env) { v.r.Rename(v.t, v.ws, "a.txt", "b.txt") },
			func(v *env) { v.write("a.txt", "edited"); v.write("b.txt", "mine") }, []string{"edited", "mine"},
		},
		"to a folder renamed there": {
			map[string]string{"Old/in.txt": "in"},
			func(v *env) { v.r.Rename(v.t, v.ws, "Old", "New") },
			func(v *env) { v.write("New", "mine") }, []string{"in", "mine"},
		},
		"in a new folder, to a folder renamed there": {
			map[string]string{"Old/in.txt": "in"},
			func(v *env) { v.r.Rename(v.t, v.ws, "Old", "New") },
			func(v *env) { v.write("New/n.txt", "mine") }, []string{"in", "mine"},
		},
		"to a file here in another case": {
			map[string]string{"Name.txt": "a"},
			func(v *env) {},
			func(v *env) {
				if _, err := os.Stat(v.path("name.txt")); err == nil {
					v.t.Skip("a disk that does not tell the case of names")
				}
				v.write("name.txt", "mine")
			}, []string{"a", "mine"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, c.files)
			c.server(v)
			c.here(v)
			for range 6 {
				v.e.Sync(t.Context())
			}
			got := map[string]bool{}
			for _, p := range v.r.Paths(t, v.ws) {
				got[v.remote(p)] = true
			}
			for _, w := range c.want {
				if !got[w] {
					all, _ := v.e.DB.Activity(0)
					is, _ := v.e.DB.Issues()
					t.Errorf("%q never came to the server, which has %s\n%v\n%v\nhere: %v", w, strings.Join(v.r.Paths(t, v.ws), ", "), all, is, tree(t, v.path("")))
				}
			}
		})
	}
}
