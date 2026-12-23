package engine

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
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
	t.Cleanup(func() { db.Close() }) // Windows removes no open file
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

// Another folder takes the synced one's place after the wipe has checked which it is: right after
// the check, and right after a file was moved aside. Nothing in the other one is touched, whatever
// it is, and the synced one is wiped, at once or when it is back.
func TestFolderSwappedDuringAWipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	for name, left := range map[string]func(t *testing.T, v *env, disk string){
		"nothing":          func(*testing.T, *env, string) {},
		"an empty folder":  func(t *testing.T, v *env, _ string) { mkdir(t, v.root); mkdir(t, v.path("")) },
		"a whole copy":     func(t *testing.T, v *env, disk string) { copyTree(t, v.root+"-copy", v.root) },
		"a link to a copy": func(t *testing.T, v *env, disk string) { mkdir(t, v.root); os.Symlink(v.root+"-copy/Docs", v.path("")) },
		"with an edit in it": func(t *testing.T, v *env, disk string) {
			copyTree(t, v.root+"-copy", v.root)
			v.write("b.txt", "another edit")
		},
	} {
		for _, when := range []string{"checked", "aside"} {
			t.Run(name+", "+when, func(t *testing.T) {
				v := setup(t, fewFiles)
				v.write("a/2.txt", "edited") // not uploaded yet
				disk, first := v.root+"-disk", true
				copyTree(t, v.root, v.root+"-copy")
				var before, copied []string
				swap := func() {
					if first {
						first = false
						rename(t, v.root, disk)
						left(t, v, disk)
						before, copied = contents(t, v.root), contents(t, v.root+"-copy")
					}
				}
				real := folderID
				defer func() { folderID, testAfterAside = real, nil }()
				if when == "aside" {
					testAfterAside = swap
				} else {
					checks := 0
					folderID = func(id uint64, born int64) string {
						if checks++; checks == 2 { // the first is before what a crash left aside is put back
							swap()
						}
						return real(id, born)
					}
				}
				if err := v.e.StartWipe(); err != nil && !errors.As(err, new(*WipeWaits)) {
					t.Fatal(err)
				}
				folderID, testAfterAside = real, nil
				if first {
					t.Fatal("not swapped")
				}
				if got := contents(t, v.root); !slices.Equal(got, before) {
					t.Fatalf("in its place: %v, want %v", got, before)
				}
				if got := contents(t, v.root+"-copy"); !slices.Equal(got, copied) {
					t.Fatalf("the copy: %v, want %v", got, copied)
				}
				os.RemoveAll(v.root)
				rename(t, disk, v.root)
				if err := v.e.ResumeWipe(); err != nil {
					t.Fatal(err)
				}
				if got := contents(t, v.root); !slices.Equal(got, []string{"Unsynced/Docs/a/2.txt=edited"}) {
					t.Fatalf("after the wipe: %v", got)
				}
			})
		}
	}
}

// contents lists what is below dir with its content.
func contents(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(dir, p)
		switch {
		case errors.Is(err, fs.ErrNotExist) && rel == ".":
			return nil
		case err != nil:
			return err
		case d.Type().IsRegular():
			b, err := os.ReadFile(p)
			out = append(out, filepath.ToSlash(rel)+"="+string(b))
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A crash once every file is gone leaves nothing to wait for, although the folder is gone too.
func TestWipeAfterACrashWaitsForNothing(t *testing.T) {
	v := setup(t, fewFiles)
	if err := errors.Join(v.e.DB.Emptied(v.ws), os.RemoveAll(v.root)); err != nil {
		t.Fatal(err)
	}
	if err := v.e.StartWipe(); err != nil || v.e.DB.Get(wipeKey) != "" {
		t.Fatalf("%v, wipe %q", err, v.e.DB.Get(wipeKey))
	}
}

// A workspace whose folder is known is waited for even if no synced file is recorded in it: what
// is there is not known either.
func TestWipeWaitsForAFolderWithoutFiles(t *testing.T) {
	v := setup(t, map[string]string{})
	v.sync()
	if v.e.DB.Get(folderKey(v.ws)) == "" {
		t.Fatal("not recorded")
	}
	rename(t, v.root, v.root+"-disk")
	for name, wipe := range map[string]func() error{"before an unlink": v.e.WipeCan, "wipe": v.e.StartWipe} {
		var away *WipeWaits
		if err := wipe(); !errors.As(err, &away) || !slices.Equal(away.Folders, []string{v.path("")}) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	rename(t, v.root+"-disk", v.root)
	if err := v.e.ResumeWipe(); err != nil || v.exists("") {
		t.Fatalf("%v, still there: %v", err, v.exists(""))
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
	v.e.DB.Set(wipeKey, wipeConfirmed)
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

// A folder that no pass has recorded, as right after an upgrade, is not certain to be the synced
// one, even with every file in it. A wipe never records it: the files stay, and the person is told.
func TestWipeOfAFolderNotRecorded(t *testing.T) {
	v := setup(t, fewFiles)
	v.e.DB.Set(folderKey(v.ws), "")
	before := tree(t, v.root)
	for name, wipe := range map[string]func() error{"before an unlink": v.e.WipeCan, "wipe": v.e.StartWipe, "again": v.e.ResumeWipe} {
		v.notRemoved(name, wipe(), before)
	}
	if v.e.DB.Get(folderKey(v.ws)) != "" {
		t.Fatal("recorded by a wipe")
	}
	if err := v.e.KeepFiles(); err != nil || v.e.DB.Get(wipeKey) != "" || !slices.Equal(tree(t, v.root), before) {
		t.Fatalf("%v, wipe %q, on disk %v", err, v.e.DB.Get(wipeKey), tree(t, v.root))
	}
}

// notRemoved fails unless err says that the workspace folder cannot be recognised, and all is there.
func (v *env) notRemoved(when string, err error, before []string) {
	v.t.Helper()
	var away *WipeWaits
	if !errors.As(err, &away) || !slices.Equal(away.Unsure, []string{v.path("")}) || len(away.Folders) != 0 ||
		!strings.Contains(err.Error(), "this folder can't be recognised for certain, so its files were not removed. Delete them yourself") {
		v.t.Fatalf("%s: %v", when, err)
	}
	if got := tree(v.t, v.root); !slices.Equal(got, before) {
		v.t.Fatalf("%s, on disk %v, want %v", when, got, before)
	}
}

// A folder inside the synced one that is not the one synced there, as when its own disk is away,
// keeps what is in it. The rest goes.
func TestWipeLeavesAReplacedFolderInside(t *testing.T) {
	v := setup(t, fewFiles)
	v.swapped("a", map[string]string{"1.txt": "1", "mine.txt": "mine"})
	if err := v.e.StartWipe(); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, v.root); !slices.Equal(got, []string{"Docs/a/1.txt", "Docs/a/mine.txt"}) || v.told("Delete them yourself") != 1 {
		t.Fatalf("on disk %v, told %d times", got, v.told("Delete them yourself"))
	}
}

// oldWipe is a computer on which v0.7.3 left a removal half done, after a single answer of the
// server: a.txt is gone, keep/b.txt could not be read. testdata/wipe-0.7.3.sql is a dump of the
// database that v0.7.3 left of just that.
func oldWipe(t *testing.T) *env {
	t.Helper()
	v := setupOn(t, newFake(t), map[string]string{})
	for _, p := range []string{"a.txt", "keep/b.txt"} {
		v.r.Put(t, v.ws, p, []byte(p))
	}
	dump, err := os.ReadFile("testdata/wipe-0.7.3.sql")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "state.db")
	old, err := sql.Open("sqlite", file)
	if err == nil {
		_, err = old.Exec(string(dump))
	}
	if err := errors.Join(err, old.Close(), v.e.DB.Close()); err != nil {
		t.Fatal(err)
	}
	if v.e.DB, err = Open(file); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.e.DB.Close() })
	v.write("keep/b.txt", "keep/b.txt")
	v.write("mine.txt", "mine")
	if v.e.DB.Get(wipeKey) != "1" {
		t.Fatalf("wipe %q", v.e.DB.Get(wipeKey))
	}
	return v
}

// A removal that an older release began was never confirmed, so the update does not go on with it.
func TestOldWipeIsNotConfirmed(t *testing.T) {
	left := []string{"Docs/keep/b.txt", "Docs/mine.txt"}
	bound := func(v *env) int { all, _ := v.e.DB.Bindings(); return len(all) }
	t.Run("no credential", func(t *testing.T) {
		v := oldWipe(t)
		v.e.API.Token = ""
		if err := v.e.ResumeWipe(); err != nil || v.e.DB.Get(wipeKey) != "" {
			t.Fatalf("%v, wipe %q", err, v.e.DB.Get(wipeKey))
		}
		if got := tree(t, v.root); !slices.Equal(got, left) || bound(v) != 0 || v.told("stay where they are") != 1 {
			t.Fatalf("on disk %v, %d bound, told %d times", got, bound(v), v.told("stay where they are"))
		}
	})
	t.Run("credential not read", func(t *testing.T) {
		v := oldWipe(t)
		v.e.API.Token, v.e.Unread = "", true
		if err := v.e.ResumeWipe(); err != nil || !slices.Equal(tree(t, v.root), left) || bound(v) != 1 {
			t.Fatalf("%v, on disk %v, %d bound", err, tree(t, v.root), bound(v))
		}
	})
	t.Run("still linked", func(t *testing.T) {
		v := oldWipe(t)
		if err := v.e.ResumeWipe(); err != nil {
			t.Fatal(err)
		}
		v.sync()
		v.sync()
		if want := []string{"a.txt", "keep/b.txt", "mine.txt"}; !slices.Equal(tree(t, v.path("")), want) || !slices.Equal(v.r.Paths(t, v.ws), want) {
			t.Fatalf("on disk %v, server %v", tree(t, v.path("")), v.r.Paths(t, v.ws))
		}
	})
	for _, confirmed := range []bool{true, false} {
		t.Run("revoked, confirmed="+strconv.FormatBool(confirmed), func(t *testing.T) {
			v := oldWipe(t)
			// The folder is known, as after a pass of the new version.
			id, err := IDAt(v.path(""))
			if err := errors.Join(err, v.e.DB.Set(folderKey(v.ws), id)); err != nil {
				t.Fatal(err)
			}
			it, err := v.e.DB.ItemAt(v.ws, "keep")
			if fi, serr := os.Lstat(v.path("keep")); err != nil || serr != nil {
				t.Fatal(err, serr)
			} else if it.LocalInode, it.LocalCtime = inode(v.path("keep"), fi), birth(v.path("keep"), fi); v.e.DB.PutItem(*it) != nil {
				t.Fatal("not recorded")
			}
			v.r.Revoke(t, true)
			asked := 0
			v.r.(*fake).set(func(w http.ResponseWriter, _ *http.Request) bool {
				if asked++; asked == 1 || confirmed {
					return false
				}
				w.WriteHeader(502)
				return true
			})
			if err := v.e.ResumeWipe(); err != nil || !slices.Equal(tree(t, v.root), left) {
				t.Fatalf("before any answer: %v, on disk %v", err, tree(t, v.root))
			}
			err, want := v.e.Sync(context.Background()), left
			if confirmed {
				want = []string{"Unsynced/Docs/mine.txt"}
			}
			if !errors.Is(err, map[bool]error{true: ErrRevoked, false: ErrWipeUnconfirmed}[confirmed]) || !slices.Equal(tree(t, v.root), want) {
				t.Fatalf("%v, on disk %v, want %v", err, tree(t, v.root), want)
			}
		})
	}
}

// A copy left aside on the missing disk is not forgotten with the rest: it gets its name back
// when the disk does, though the wipe was ended meanwhile.
func TestKeepFilesRemembersAnAside(t *testing.T) {
	v := setup(t, fewFiles)
	disk := v.root + "-disk"
	testAfterAside = func() { panic("a crash") }
	func() {
		defer func() { testAfterAside = nil; recover() }()
		v.e.StartWipe()
	}()
	rename(t, v.root, disk)
	if err := v.e.ResumeWipe(); !errors.As(err, new(*WipeWaits)) {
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

// On a disk that gives folders no ID, or does not say when they were made, the synced one cannot
// be told from another: its files stay.
func TestWipeOnADiskWithoutCertainIDs(t *testing.T) {
	real := folderID
	defer func() { folderID = real }()
	for name, id := range map[string]func(uint64, int64) string{
		"no ID":            func(uint64, int64) string { return "" },
		"no creation time": func(id uint64, _ int64) string { return real(id, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			folderID = id
			v := setup(t, fewFiles)
			v.sync()
			v.notRemoved("wipe", v.e.StartWipe(), tree(t, v.root))
		})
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
