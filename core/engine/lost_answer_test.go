package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// The server saved the file but its answer to the last step never arrived. The next pass takes
// the saved file as this one: nothing is sent again, and no conflict copy appears.
func TestSavedUploadIsAdoptedWhenItsAnswerIsLost(t *testing.T) {
	for _, answer := range []string{"dropped connection", "502"} {
		for _, rel := range []string{"new.txt", "old.txt"} {
			t.Run(answer+"/"+rel, func(t *testing.T) {
				v := setup(t, map[string]string{"old.txt": "before"})
				target, _ := url.Parse(v.r.URL())
				proxy := httputil.NewSingleHostReverseProxy(target)
				var started, lost atomic.Int32
				proxy.ModifyResponse = func(r *http.Response) error {
					p := r.Request.URL.Path
					if strings.HasSuffix(p, "/upload-sessions") {
						started.Add(1)
					}
					if strings.HasSuffix(p, "/complete") && r.StatusCode/100 == 2 && lost.CompareAndSwap(0, 1) {
						return errors.New("answer lost")
					}
					return nil
				}
				proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
					if answer == "502" {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					panic(http.ErrAbortHandler)
				}
				front := httptest.NewServer(proxy)
				defer front.Close()
				v.via(front.URL)

				v.write(rel, "written here")
				// A dropped connection ends the pass; a 502 warns about this file and goes on.
				if err := v.e.Sync(context.Background()); err == nil {
					activity, _ := v.e.DB.Activity(0)
					if !slices.ContainsFunc(activity, func(a Activity) bool { return strings.Contains(a.Message, "Could not sync "+rel) }) {
						t.Errorf("an upload without an answer went unreported: %+v", activity)
					}
				}
				if lost.Load() != 1 || v.remote(rel) != "written here" {
					t.Fatalf("answers lost %d, server has %q", lost.Load(), v.remote(rel))
				}
				v.sync()
				v.sync()
				if n := started.Load(); n != 1 {
					t.Errorf("%d uploads started, want 1", n)
				}
				want := []string{"new.txt", "old.txt"}
				if rel == "old.txt" {
					want = want[1:]
				}
				if got := v.r.Paths(t, v.ws); !slices.Equal(got, want) {
					t.Errorf("server has %v, want %v", got, want)
				}
				noConflicts(t, v)
				if issues, err := v.e.DB.Issues(); err != nil || len(issues) != 0 {
					t.Errorf("issues %+v %v", issues, err)
				}
				// The saved revision is the recorded one: the next edit goes up on top of it.
				v.write(rel, "a later edit, longer")
				v.sync()
				if v.remote(rel) != "a later edit, longer" || v.read(rel) != "a later edit, longer" || started.Load() != 2 {
					t.Errorf("later edit: server %q, here %q, %d uploads", v.remote(rel), v.read(rel), started.Load())
				}
				noConflicts(t, v)
			})
		}
	}
}
