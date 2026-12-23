package engine

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func reopen(t *testing.T, v *env) {
	t.Helper()
	var file string
	if err := v.e.DB.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file); err != nil {
		t.Fatal(err)
	}
	v.e.DB.Close()
	db, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	v.e.DB = db
}

func (f *fake) set(answer func(http.ResponseWriter, *http.Request) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = answer
}

func orgNotActive(w http.ResponseWriter) bool {
	reply(w, 403, map[string]string{"error": "KyDrive is not active for your organization", "code": "org_not_active"})
	return true
}

// copyTree copies the folder from to to, with the files' times, as a person or a backup does.
func copyTree(t *testing.T, from, to string) {
	t.Helper()
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	for _, rel := range tree(t, from) {
		fi, err := os.Stat(filepath.Join(from, filepath.FromSlash(rel)))
		if err == nil {
			err = os.Chtimes(filepath.Join(to, filepath.FromSlash(rel)), fi.ModTime(), fi.ModTime())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Files are removed only when two routes, each on a new connection, repeat the server's own
// verdict. Any other answer to either keeps every file, and a later pass asks again.
func TestWipeIsConfirmedByTwoRoutes(t *testing.T) {
	page := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.WriteHeader(status); io.WriteString(w, body) }
	}
	others := map[string]func(http.ResponseWriter){
		"no wipe":            page(401, `{"error":"device_revoked","wipe":false}`),
		"signed out":         page(401, `{"error":"Authentication required"}`),
		"a proxy's page":     page(401, `<html>device_revoked wipe true</html>`),
		"a proxy's own JSON": page(403, `{"error":"device_revoked","wipe":true}`),
		"a server error":     page(503, `{"error":"KyDrive is temporarily unavailable; try again"}`),
		"org not active":     func(w http.ResponseWriter) { orgNotActive(w) },
		"an empty success":   page(200, `[]`),
		"no answer":          func(http.ResponseWriter) { panic(http.ErrAbortHandler) },
	}
	for _, route := range []string{"/api/drive/device", "/api/drive/workspaces"} {
		for name, other := range others {
			t.Run(filepath.Base(route)+", "+name, func(t *testing.T) {
				v := setupOn(t, newFake(t), fewFiles)
				f := v.r.(*fake)
				before := tree(t, v.root)
				v.r.Revoke(t, true)
				asked, conns := 0, map[string]bool{}
				f.set(func(w http.ResponseWriter, r *http.Request) bool {
					asked++
					conns[r.RemoteAddr] = true
					if asked == 1 || r.URL.Path != route { // the pass's own request, then the two
						return false
					}
					other(w)
					return true
				})
				err := v.e.Sync(context.Background())
				f.set(nil)
				if !errors.Is(err, ErrWipeUnconfirmed) || errors.Is(err, ErrRevoked) || v.e.DB.Get(wipeKey) != "" {
					t.Fatalf("not confirmed: %v, wipe %q", err, v.e.DB.Get(wipeKey))
				}
				if got := tree(t, v.root); !slices.Equal(got, before) {
					t.Fatalf("not confirmed, on disk: %v, want %v", got, before)
				}
				if len(conns) < 2 {
					t.Fatalf("asked %d times on %d connections", asked, len(conns))
				}
				if err := v.e.Sync(context.Background()); !errors.Is(err, ErrRevoked) || len(tree(t, v.root)) != 0 {
					t.Fatalf("confirmed: %v, on disk %v", err, tree(t, v.root))
				}
			})
		}
	}
}

// A wipe whose disk is not there waits for it, whatever is in its place, and touches nothing
// else. Once the disk is back its synced files go, and an edited one is kept.
func TestWipeWaitsForItsDisk(t *testing.T) {
	for name, left := range map[string]func(t *testing.T, v *env, disk string){
		"nothing":                   func(*testing.T, *env, string) {},
		"an empty mount point":      func(t *testing.T, v *env, _ string) { mkdir(t, v.root) },
		"an empty workspace folder": func(t *testing.T, v *env, _ string) { mkdir(t, v.root); mkdir(t, v.path("")) },
		"a copy of everything":      func(t *testing.T, v *env, disk string) { copyTree(t, disk, v.root) },
		"other files": func(t *testing.T, v *env, _ string) {
			v.write("a/1.txt", "another file")
			v.write("mine.txt", "mine")
		},
	} {
		for _, server := range []bool{true, false} {
			t.Run(name+", server="+strconv.FormatBool(server), func(t *testing.T) {
				v := setup(t, fewFiles)
				v.write("a/2.txt", "edited") // not uploaded yet
				disk := v.root + "-disk"
				rename(t, v.root, disk)
				left(t, v, disk)
				before := tree(t, v.root)
				var err error
				said, _ := v.e.DB.Activity(0)
				if server {
					v.r.Revoke(t, true)
					err = v.e.Sync(context.Background())
				} else {
					err = v.e.StartWipe()
				}
				for range 2 {
					var away *WipeWaits
					if !errors.As(err, &away) || !slices.Equal(away.Folders, []string{v.path("")}) || server != errors.Is(err, ErrRevoked) {
						t.Fatalf("the disk is away: %v", err)
					}
					if got := tree(t, v.root); !slices.Equal(got, before) {
						t.Fatalf("in its place: %v, want %v", got, before)
					}
					reopen(t, v)
					server = false
					err = v.e.ResumeWipe()
				}
				if now, _ := v.e.DB.Activity(0); len(now) != len(said)+1 {
					t.Fatalf("said %d times: %+v", len(now)-len(said), now)
				}
				os.RemoveAll(v.root)
				rename(t, disk, v.root)
				if err := v.e.ResumeWipe(); err != nil || v.e.DB.Get(wipeKey) != "" || v.e.DB.Get(waitKey) != "" {
					t.Fatalf("the disk is back: %v, wipe %q", err, v.e.DB.Get(wipeKey))
				}
				if got := tree(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/a/2.txt"}) {
					t.Fatalf("after the wipe: %v", got)
				}
			})
		}
	}
}

// The disk goes in the middle of a wipe: what is on it is still known, and goes when it is back.
func TestDiskPulledDuringAWipe(t *testing.T) {
	for _, copied := range []bool{false, true} {
		t.Run("copied="+strconv.FormatBool(copied), func(t *testing.T) {
			v := setup(t, fewFiles)
			disk := v.root + "-disk"
			if copied {
				copyTree(t, v.root, v.root+"-copy")
			}
			testAfterAside = func() {
				testAfterAside = nil
				rename(t, v.root, disk)
				if copied {
					rename(t, v.root+"-copy", v.root)
				}
			}
			defer func() { testAfterAside = nil }()
			var away *WipeWaits
			if err := v.e.StartWipe(); !errors.As(err, &away) {
				t.Fatalf("pulled during the wipe: %v", err)
			}
			if got := tree(t, v.root); copied && len(got) != len(fewFiles) {
				t.Fatalf("the copy lost files: %v", got)
			}
			os.RemoveAll(v.root)
			rename(t, disk, v.root)
			if err := v.e.ResumeWipe(); err != nil {
				t.Fatal(err)
			}
			for _, rel := range tree(t, v.root) {
				if !strings.HasPrefix(rel, Unsynced+"/") {
					t.Fatalf("after the wipe: %v", tree(t, v.root))
				}
			}
		})
	}
}

// A crash once every file is gone leaves nothing to wait for, although the folder is gone too.
func TestWipeAfterACrashWaitsForNothing(t *testing.T) {
	v := setup(t, fewFiles)
	for rel := range fewFiles {
		os.Remove(v.path(rel))
		if err := v.e.DB.DropTree(v.ws, rel); err != nil {
			t.Fatal(err)
		}
	}
	os.RemoveAll(v.root)
	if err := v.e.StartWipe(); err != nil || v.e.DB.Get(wipeKey) != "" {
		t.Fatalf("%v, wipe %q", err, v.e.DB.Get(wipeKey))
	}
}

// The wait ends by hand, or after a year. The files stay where they are, also on the disk that
// comes back later, and this computer no longer knows them.
func TestWipeWaitEnds(t *testing.T) {
	for _, how := range []string{"by hand", "after a year"} {
		t.Run(how, func(t *testing.T) {
			v := setup(t, fewFiles)
			disk := v.root + "-disk"
			rename(t, v.root, disk)
			want := tree(t, disk)
			if err := v.e.StartWipe(); err == nil {
				t.Fatal("did not wait")
			}
			var err error
			if how == "by hand" {
				err = v.e.KeepFiles()
			} else {
				v.e.DB.Set(waitKey, strconv.FormatInt(time.Now().Add(time.Hour-waitAtMost).Unix(), 10))
				if err := v.e.ResumeWipe(); err == nil {
					t.Fatal("ended an hour early")
				}
				v.e.DB.Set(waitKey, strconv.FormatInt(time.Now().Add(-waitAtMost).Unix(), 10))
				err = v.e.ResumeWipe()
			}
			if err != nil || v.e.DB.Get(wipeKey) != "" || v.e.DB.Get(waitKey) != "" {
				t.Fatalf("%v, wipe %q", err, v.e.DB.Get(wipeKey))
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 0 {
				t.Fatalf("still bound: %+v", all)
			}
			if items, _ := v.e.DB.Items(v.ws); len(items) != 0 {
				t.Fatalf("%d records left", len(items))
			}
			rename(t, disk, v.root)
			if err := v.e.ResumeWipe(); err != nil || !slices.Equal(tree(t, v.root), want) {
				t.Fatalf("%v, on disk %v, want %v", err, tree(t, v.root), want)
			}
		})
	}
}

// KeepFiles leaves a folder that is there to the wipe, which goes on with it.
func TestKeepFilesIsForMissingFolders(t *testing.T) {
	v := setup(t, fewFiles)
	if err := v.e.KeepFiles(); err != nil {
		t.Fatal(err)
	}
	rename(t, v.root, v.root+"-disk")
	if err := v.e.KeepFiles(); err != nil {
		t.Fatal(err)
	}
	rename(t, v.root+"-disk", v.root)
	if all, _ := v.e.DB.Bindings(); len(all) != 1 {
		t.Fatal("forgotten without a wipe")
	}
	v.e.DB.Set(wipeKey, "1")
	if err := v.e.KeepFiles(); err != nil || v.e.DB.Get(wipeKey) == "" {
		t.Fatalf("%v, wipe %q", err, v.e.DB.Get(wipeKey))
	}
	if err := v.e.ResumeWipe(); err != nil || len(tree(t, v.root)) != 0 {
		t.Fatalf("%v, on disk %v", err, tree(t, v.root))
	}
}

// A reader's folder is known too, though nothing is ever pushed from it.
func TestReadersFilesAreWiped(t *testing.T) {
	v := setupOn(t, newFake(t), map[string]string{})
	f := v.r.(*fake)
	f.reader = true
	v.r.Put(t, v.ws, "a/1.txt", []byte("1"))
	v.sync()
	v.r.Revoke(t, true)
	if err := v.e.Sync(context.Background()); !errors.Is(err, ErrRevoked) || len(tree(t, v.root)) != 0 {
		t.Fatalf("%v, on disk %v", err, tree(t, v.root))
	}
}

// While the organization is not active a pass ends at once, wherever it was, and keeps
// everything: an upload is not announced as failed, a download is not taken for a removal.
func TestOrgNotActiveKeepsEverything(t *testing.T) {
	for _, at := range []string{"/api/drive/workspaces", "/changes", "/download", "/upload-sessions", "/complete", "/folders", "/trash", "/location"} {
		t.Run(filepath.Base(at), func(t *testing.T) {
			v := setupOn(t, newFake(t), fewFiles)
			f := v.r.(*fake)
			v.r.Put(t, v.ws, "theirs.txt", []byte("theirs"))
			v.write("new/mine.txt", "mine")
			rename(t, v.path("b.txt"), v.path("moved.txt"))
			os.Remove(v.path("d.txt"))
			stopped := false
			f.set(func(w http.ResponseWriter, r *http.Request) bool {
				stopped = stopped || strings.HasSuffix(r.URL.Path, at)
				return stopped && orgNotActive(w)
			})
			said, _ := v.e.DB.Activity(0)
			if err := v.e.Sync(context.Background()); !errors.Is(err, ErrOrgNotActive) {
				t.Fatalf("stopped: %v", err)
			}
			if now, _ := v.e.DB.Activity(0); len(now) != len(said) {
				t.Fatalf("announced: %+v", now)
			}
			f.set(nil)
			v.sync()
			v.sync()
			want := []string{"a/1.txt", "a/2.txt", "c/3.txt", "moved.txt", "new/mine.txt", "theirs.txt"}
			got := v.r.Paths(t, v.ws)
			slices.Sort(got)
			if !slices.Equal(got, want) || !slices.Equal(tree(t, v.path("")), want) {
				t.Fatalf("after the return: server %v, on disk %v", got, tree(t, v.path("")))
			}
		})
	}
}

// The first pass may take hours: a wipe during it knows the folder already.
func TestWipeDuringTheFirstPass(t *testing.T) {
	v := setupOn(t, newFake(t), map[string]string{})
	ctx := context.Background()
	if err := errors.Join(v.e.Choose(ctx, nil), v.e.Sync(ctx)); err != nil || v.exists("") {
		t.Fatal(err, "still there")
	}
	for rel := range fewFiles {
		v.r.Put(t, v.ws, rel, []byte("theirs"))
	}
	if err := v.e.Choose(ctx, []string{v.ws}); err != nil {
		t.Fatal(err)
	}
	got := 0
	v.r.(*fake).set(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/download") {
			got++
		}
		if got < 3 {
			return false
		}
		reply(w, 401, map[string]any{"error": "device_revoked", "wipe": true})
		return true
	})
	if err := v.e.Sync(ctx); got < 3 || !errors.Is(err, ErrRevoked) || errors.As(err, new(*WipeWaits)) || len(tree(t, v.root)) != 0 {
		log, _ := v.e.DB.Activity(0)
		t.Fatalf("%v, %d downloads, on disk %v, %+v, server %v", err, got, tree(t, v.root), log, v.r.Paths(t, v.ws))
	}
}

// After an upgrade no folder is recorded yet: the one with every synced item by name is wiped,
// any other is waited for.
func TestWipeRightAfterAnUpgrade(t *testing.T) {
	for _, whole := range []bool{true, false} {
		t.Run("whole="+strconv.FormatBool(whole), func(t *testing.T) {
			v := setup(t, fewFiles)
			v.e.DB.Set(folderKey(v.ws), "")
			if !whole {
				os.Remove(v.path("b.txt"))
			}
			before := tree(t, v.root)
			err := v.e.StartWipe()
			if whole && (err != nil || len(tree(t, v.root)) != 0) || !whole && (!errors.As(err, new(*WipeWaits)) || !slices.Equal(tree(t, v.root), before)) {
				t.Fatalf("%v, on disk %v", err, tree(t, v.root))
			}
		})
	}
}

// A copy left aside on the missing disk is not forgotten with the rest: it gets its name back
// when the disk does, though the wipe was ended meanwhile.
func TestKeepFilesRemembersAnAside(t *testing.T) {
	v := setup(t, fewFiles)
	disk := v.root + "-disk"
	testAfterAside = func() { testAfterAside = nil; rename(t, v.root, disk) }
	defer func() { testAfterAside = nil }()
	if err := v.e.StartWipe(); !errors.As(err, new(*WipeWaits)) {
		t.Fatal(err)
	}
	if err := v.e.KeepFiles(); err == nil || v.e.DB.Get(wipeKey) != "" {
		t.Fatalf("%v, wipe %q", err, v.e.DB.Get(wipeKey))
	}
	os.RemoveAll(v.root)
	rename(t, disk, v.root)
	if err := v.e.ResumeRelease(); err != nil || !slices.Equal(tree(t, v.path("")), slices.Sorted(maps.Keys(fewFiles))) {
		t.Fatalf("%v, on disk %v", err, tree(t, v.root))
	}
	if all, _ := v.e.DB.Bindings(); len(all) != 0 {
		t.Fatalf("still bound: %+v", all)
	}
}

// Another folder takes the synced one's place before the wipe lists its files: finding none of
// them there does not mean that they are gone.
func TestDiskPulledBeforeTheWipeLists(t *testing.T) {
	v := setup(t, fewFiles)
	real, disk := folderID, v.root+"-disk"
	defer func() { folderID = real }()
	folderID = func(id uint64, born int64) string {
		if _, err := os.Stat(disk); err != nil {
			rename(t, v.root, disk)
			mkdir(t, v.root)
			mkdir(t, v.path(""))
		}
		return real(id, born)
	}
	if err := v.e.StartWipe(); !errors.As(err, new(*WipeWaits)) {
		t.Fatal(err)
	}
	folderID = real
	os.RemoveAll(v.root)
	rename(t, disk, v.root)
	if err := v.e.ResumeWipe(); err != nil || len(tree(t, v.root)) != 0 {
		t.Fatalf("%v, on disk %v", err, tree(t, v.root))
	}
}

// On a disk that gives folders no ID the synced one cannot be told from another: files stay.
func TestWipeOnADiskWithoutIDs(t *testing.T) {
	real := folderID
	defer func() { folderID = real }()
	folderID = func(uint64, int64) string { return "" }
	v := setup(t, fewFiles)
	before := tree(t, v.root)
	if err := v.e.StartWipe(); !errors.As(err, new(*WipeWaits)) || !slices.Equal(tree(t, v.root), before) {
		t.Fatalf("%v, on disk %v", err, tree(t, v.root))
	}
}

// A copy that a pass has taken for the synced folder is the synced one, a reader's too.
func TestWipeAfterAPassTookACopy(t *testing.T) {
	for _, reader := range []bool{false, true} {
		t.Run("reader="+strconv.FormatBool(reader), func(t *testing.T) {
			v := setupOn(t, newFake(t), fewFiles)
			v.r.(*fake).reader = reader
			rename(t, v.root, v.root+"-disk")
			copyTree(t, v.root+"-disk", v.root)
			v.sync()
			if err := v.e.StartWipe(); err != nil || len(tree(t, v.root)) != 0 {
				t.Fatalf("%v, on disk %v", err, tree(t, v.root))
			}
		})
	}
}
