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
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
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
					as := v.asides()
					for ar := range as {
						at := v.root
						if !first {
							at = disk
						}
						if b, err := os.ReadFile(filepath.Join(at, rootMark)); err != nil || string(b) != v.e.DB.asideRoot(v.ws, ar) {
							t.Errorf("the record does not name the disk the copy is on: %q %v", b, err)
						}
					}
					if first {
						first = false
						rename(t, v.root, disk)
						left(t, v, disk)
						before, copied = contents(t, v.root), contents(t, v.root+"-copy")
					}
				}
				real := folderID
				defer func() { folderID, testAfterAside = real, nil }()
				testAfterAside = swap
				if when == "checked" {
					folderID = func(id uint64, born int64) string {
						if first {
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

func TestWipeStopsWithTheApp(t *testing.T) {
	v := setup(t, fewFiles)
	ctx, stop := context.WithCancel(t.Context())
	v.e.Context, testAfterAside = ctx, stop
	defer func() { testAfterAside = nil }()
	all := len(contents(t, v.path("")))
	if err := v.e.StartWipe(); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	testAfterAside = nil
	if left := len(contents(t, v.path(""))); left != all-1 {
		t.Fatalf("%d of %d files left, want one less", left, all)
	}
	v.e.Context = t.Context()
	if err := v.e.ResumeWipe(); err != nil || v.exists("") {
		t.Fatalf("%v, still there: %v", err, v.exists(""))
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

// The missing folder is back just as the person ends the wait: all of it goes, and nothing is
// waited for after that.
func TestKeepFilesAsTheFolderComesBack(t *testing.T) {
	v := setup(t, map[string]string{"a/1.txt": "1", "b.txt": "b"})
	v.e.DB.Set(wipeKey, wipeConfirmed)
	disk := v.root + "-disk"
	rename(t, v.path("a"), disk)
	testAfterAside = func() { testAfterAside = nil; rename(t, disk, v.path("a")) }
	defer func() { testAfterAside = nil }()
	if err := v.e.KeepFiles(); err != nil || !missing(v.path("")) {
		t.Fatalf("%v, there: %v", err, !missing(v.path("")))
	}
	if err := v.e.ResumeWipe(); err != nil || v.e.DB.Get(wipeKey) != "" {
		t.Fatalf("%v, wipe %q", err, v.e.DB.Get(wipeKey))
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
	v.notRemoved("before an unlink", v.e.WipeCan(), before)
	v.notRemoved("wipe", v.e.StartWipe(), before)
	v.notRemoved("again", v.e.ResumeWipe(), before)
	if v.e.DB.Get(folderKey(v.ws)) != "" {
		t.Fatal("recorded by a wipe")
	}
	if err := v.e.KeepFiles(); err != nil || v.e.DB.Get(wipeKey) != "" || !slices.Equal(tree(t, v.root), before) {
		t.Fatalf("%v, wipe %q, on disk %v", err, v.e.DB.Get(wipeKey), tree(t, v.root))
	}
}

func (v *env) binding() Workspace {
	v.t.Helper()
	all, err := v.e.DB.Bindings()
	if err != nil || len(all) != 1 {
		v.t.Fatal(all, err)
	}
	return all[0]
}

func (v *env) asides() map[string]string {
	v.t.Helper()
	as, err := v.e.DB.Asides(v.ws)
	if err != nil {
		v.t.Fatal(err)
	}
	return as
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

// A folder inside the synced one that is not the one synced there, as when its own disk is away, or
// a link, a file or nothing: the rest goes, that is waited for, and nothing is forgotten. It goes too when
// it is back. KeepFiles and the year end this wait like any other; removing what is there does not.
func TestWipeWaitsForAReplacedFolderInside(t *testing.T) {
	another := []string{"Docs/a/1.txt=1", "Docs/a/mine.txt=mine"}
	for _, what := range []string{"folder", "link", "file", "nothing"} {
		link := what == "link"
		for _, end := range []string{"back", "deleted", "by hand", "after a year"} {
			t.Run(end+", "+what, func(t *testing.T) {
				if link && runtime.GOOS == "windows" {
					t.Skip("making links needs a privilege")
				}
				v := setup(t, fewFiles)
				var disk string
				left := another
				if link {
					disk, left = v.root+"-synced", nil
					rename(t, v.path("a"), disk)
					if err := os.Symlink(disk, v.path("a")); err != nil {
						t.Fatal(err)
					}
				} else if what == "file" {
					disk, left = v.root+"-synced", []string{"Docs/a=mine"}
					rename(t, v.path("a"), disk)
					v.write("a", "mine")
				} else if what == "nothing" {
					disk, left = v.root+"-synced", nil
					rename(t, v.path("a"), disk)
				} else {
					disk = v.swapped("a", map[string]string{"1.txt": "1", "mine.txt": "mine"})
				}
				for i, wipe := range []func() error{v.e.WipeCan, v.e.StartWipe, v.e.ResumeWipe} {
					var away *WipeWaits
					if err := wipe(); !errors.As(err, &away) || !slices.Equal(away.Folders, []string{v.path("a")}) || len(away.Unsure) != 0 {
						t.Fatalf("%d: %v", i, err)
					}
				}
				if got := contents(t, v.root); !slices.Equal(got, left) || len(contents(t, disk)) != 2 {
					t.Fatalf("on disk %v, want %v; the synced one %v", got, left, contents(t, disk))
				}
				reopen(t, v)
				var err error
				switch end {
				case "back":
					os.RemoveAll(v.path("a"))
					rename(t, disk, v.path("a"))
					err, left = v.e.ResumeWipe(), nil
				case "deleted": // nothing there says whether the synced one is
					os.RemoveAll(v.path("a"))
					if err := v.e.ResumeWipe(); !errors.As(err, new(*WipeWaits)) {
						t.Fatal(err)
					}
					err, left = v.e.KeepFiles(), nil
				case "by hand":
					err = v.e.KeepFiles()
				default:
					v.e.DB.Set(waitKey, strconv.FormatInt(time.Now().Add(-waitAtMost).Unix(), 10))
					err = v.e.ResumeWipe()
				}
				if err != nil || v.e.DB.Get(wipeKey) != "" || v.e.DB.Get(waitKey) != "" {
					t.Fatalf("%v, wipe %q", err, v.e.DB.Get(wipeKey))
				}
				if all, _ := v.e.DB.Bindings(); len(all) != 0 || !slices.Equal(contents(t, v.root), left) {
					t.Fatalf("still bound: %+v, on disk %v", all, contents(t, v.root))
				}
				if kept := v.told("were not removed and stay where they are"); kept != 0 != (end != "back") {
					t.Fatalf("told %d times", kept)
				}
				if what == "file" && left != nil && v.read("a") != "mine" {
					t.Fatal("the file in its place was changed")
				}
				if gone := end == "back" || end == "deleted" || what == "nothing"; gone != missing(v.path("a")) || end == "back" != missing(disk) {
					t.Fatalf("the folder is there: %v, the synced one: %v", !missing(v.path("a")), !missing(disk))
				}
			})
		}
	}
}

// A folder inside that is not there is waited for only while copies are recorded in it, by the path
// of the topmost one: not one without files, nor one whose files were deleted here before the wipe
// removed it.
func TestWipeWaitsForCopiesInAMissingFolder(t *testing.T) {
	for away, others := range map[string][]string{"a": nil, "a/sub": {"a"}, ".b/sub": {".b"}} {
		t.Run(away, func(t *testing.T) {
			v := setup(t, map[string]string{"a/1.txt": "1", "a/sub/2.txt": "2", "a/sub/deep/3.txt": "3", ".b/sub/7.txt": "7", "c/4.txt": "4", "c/e/5.txt": "5", "empty/6.txt": "6"})
			for _, rel := range []string{"empty/6.txt", "c/e/5.txt"} {
				os.Remove(v.path(rel))
			}
			if err := v.e.Sync(context.Background()); err != nil {
				t.Fatal(err)
			}
			if it, err := v.e.DB.ItemAt(v.ws, "empty"); err != nil || !syncedFolder(it) {
				t.Fatal(it, err)
			}
			os.Remove(v.path("empty"))
			os.Remove(v.path("c/4.txt")) // no pass has seen this
			disk := v.root + "-synced"
			rename(t, v.path(away), disk)
			for i, wipe := range []func() error{v.e.WipeCan, v.e.StartWipe, v.e.ResumeWipe, v.e.ResumeWipe} {
				var waits *WipeWaits
				if err := wipe(); !errors.As(err, &waits) || !slices.Equal(waits.Folders, []string{v.path(away)}) || len(waits.Unsure) != 0 {
					t.Fatalf("%d: %v", i, err)
				}
			}
			if !missing(v.path("c")) || len(contents(t, v.root)) != 0 {
				t.Fatalf("on disk %v", tree(t, v.root))
			}
			for _, rel := range others {
				if missing(v.path(rel)) {
					t.Fatalf("%s is gone, with nothing to put the other back in", rel)
				}
			}
			reopen(t, v)
			rename(t, disk, v.path(away))
			if err := v.e.ResumeWipe(); err != nil || v.e.DB.Get(wipeKey) != "" || len(tree(t, v.root)) != 0 {
				t.Fatalf("%v, wipe %q, on disk %v", err, v.e.DB.Get(wipeKey), tree(t, v.root))
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 0 {
				t.Fatalf("still bound: %+v", all)
			}
		})
	}
}

// A disk pulled before the open folder is looked at (a closed handle here) is an error, and nothing
// was gone through that could be removed.
func TestSweepWithoutALook(t *testing.T) {
	v := setup(t, fewFiles)
	dir, err := os.OpenRoot(v.path(""))
	if err != nil {
		t.Fatal(err)
	}
	dir.Close()
	r := &remover{e: v.e, w: v.binding(), waits: &WipeWaits{}}
	if err := r.folder(dir, ""); err == nil {
		t.Fatal("looked at a closed folder")
	}
	if err := r.sweep(dir); err != nil {
		t.Fatal(err)
	}
}

// While a folder inside waits, a file elsewhere that cannot go is not forgotten with it.
func TestKeepFilesKeepsAFileThatCannotGo(t *testing.T) {
	v := setup(t, fewFiles)
	v.swapped("a", nil)
	readOnly(t, v.path("c"))
	v.e.StartWipe()
	since := v.e.DB.Get(waitKey)
	if err := v.e.KeepFiles(); err == nil || errors.As(err, new(*WipeWaits)) || since == "" || v.e.DB.Get(waitKey) != since || v.e.DB.Get(wipeKey) == "" {
		t.Fatalf("%v, waits since %q, then %q", err, since, v.e.DB.Get(waitKey))
	}
	v.binding()
	os.Chmod(v.path("c"), 0o755)
	if err := v.e.KeepFiles(); err != nil || v.e.DB.Get(wipeKey) != "" || len(contents(t, v.root)) != 0 {
		t.Fatalf("%v, wipe %q, on disk %v", err, v.e.DB.Get(wipeKey), contents(t, v.root))
	}
}

// A copy left aside in a folder whose own disk is away keeps its record too, through the wipe and
// through KeepFiles, and has its name back when that disk is.
func TestWipeKeepsAnAsideInAReplacedFolder(t *testing.T) {
	for _, end := range []string{"back", "back, with nothing there meanwhile", "by hand", "given up"} {
		t.Run(end, func(t *testing.T) {
			v := setup(t, fewFiles)
			v.write("a/1.txt", "edited")
			ar := v.crashAside("a/1.txt")
			disk := v.swapped("a", map[string]string{"mine.txt": "mine"})
			if strings.Contains(end, "nothing") {
				os.RemoveAll(v.path("a"))
				end = "back"
			}
			if err := v.e.StartWipe(); !errors.As(err, new(*WipeWaits)) || len(v.asides()) != 1 {
				t.Fatalf("%v, recorded %v", err, v.asides())
			}
			if end != "back" {
				if err := v.e.KeepFiles(); err == nil || !strings.Contains(err.Error(), rootGone) || v.e.DB.Get(wipeKey) != "" || len(v.asides()) != 1 {
					t.Fatalf("%v, wipe %q, recorded %v", err, v.e.DB.Get(wipeKey), v.asides())
				}
			}
			var want []string
			switch end {
			case "back":
				want = []string{"Unsynced/Docs/a/1.txt=edited"}
			case "by hand":
				want = []string{"Docs/a/1.txt=edited", "Docs/a/2.txt=2"}
			default: // the person says that the disk is not coming back
				want = []string{"Docs/a/mine.txt=mine"}
				mkdir(t, filepath.Join(v.root, rootGone))
			}
			if end != "given up" {
				os.RemoveAll(v.path("a"))
				rename(t, disk, v.path("a"))
			}
			if err := errors.Join(v.e.ResumeWipe(), v.e.ResumeRelease()); err != nil || !slices.Equal(contents(t, v.root), want) || v.exists(ar) {
				t.Fatalf("%v, on disk %v, want %v", err, contents(t, v.root), want)
			}
			if all, _ := v.e.DB.Bindings(); len(all) != 0 {
				t.Fatalf("still bound: %+v", all)
			}
		})
	}
}

// A folder that took the place of the one with the copy left aside may hold a file of that name
// too, as a backup does. The wipe doesn't touch it.
func TestWipeLeavesAnAsideInACopiedFolder(t *testing.T) {
	v := setup(t, fewFiles)
	v.write("a/1.txt", "edited")
	ar := v.crashAside("a/1.txt")
	v.swapped("a", map[string]string{filepath.Base(ar): "a copy"})
	before := contents(t, v.path("a"))
	if err := v.e.StartWipe(); !errors.As(err, new(*WipeWaits)) || len(v.asides()) != 1 || !slices.Equal(contents(t, v.path("a")), before) {
		t.Fatalf("%v, recorded %v, in the copy %v", err, v.asides(), contents(t, v.path("a")))
	}
}

// So is a file in the place of the workspace folder, or of the sync folder.
func TestWipeWaitsForAFolderBehindAFile(t *testing.T) {
	for _, whole := range []bool{false, true} {
		for _, end := range []string{"back", "by hand"} {
			t.Run(end+", the sync folder="+strconv.FormatBool(whole), func(t *testing.T) {
				v := setup(t, fewFiles)
				at, away := v.path(""), v.root+"-away"
				if whole {
					at = v.root
				}
				rename(t, at, away)
				if err := os.WriteFile(at, []byte("mine"), 0o600); err != nil {
					t.Fatal(err)
				}
				before := contents(t, away)
				for name, wipe := range map[string]func() error{"before an unlink": v.e.WipeCan, "wipe": v.e.StartWipe} {
					var waits *WipeWaits
					if err := wipe(); !errors.As(err, &waits) || !slices.Equal(waits.Folders, []string{v.path("")}) {
						t.Fatalf("%s: %v", name, err)
					}
				}
				if end == "by hand" {
					if err := v.e.KeepFiles(); err != nil || v.e.DB.Get(wipeKey) != "" {
						t.Fatalf("%v, wipe %q", err, v.e.DB.Get(wipeKey))
					}
				}
				if b, err := os.ReadFile(at); err != nil || string(b) != "mine" || !slices.Equal(contents(t, away), before) {
					t.Fatalf("in its place %q %v, away %v", b, err, contents(t, away))
				}
				if end == "back" {
					os.Remove(at)
					rename(t, away, at)
					if err := v.e.ResumeWipe(); err != nil || len(contents(t, v.root)) != 0 {
						t.Fatalf("%v, on disk %v", err, contents(t, v.root))
					}
				}
			})
		}
	}
}

// A disk is mounted at a folder: its files go, the empty folder stays, and the person is told so
// once. What is saved beside it meanwhile is moved to Unsynced/ first.
func TestWipeSaysWhichMountPointStays(t *testing.T) {
	for rel, want := range map[string]string{"a": "Docs/a", "": "Docs"} {
		for _, late := range []bool{false, true} {
			t.Run(want+", late="+strconv.FormatBool(late), func(t *testing.T) {
				v := setup(t, fewFiles)
				defer func() { dropFolder, testBeforeSweep = removeFolder, nil }()
				dropFolder = func(dir *os.Root, name string, was fs.FileInfo) error {
					if filepath.Join(dir.Name(), name) == filepath.Clean(v.path(rel)) {
						return syscall.EBUSY
					}
					return removeFolder(dir, name, was)
				}
				var left []string
				if late {
					left = []string{"Unsynced/Docs/late.txt=late"}
					testBeforeSweep = func() { testBeforeSweep = nil; v.write("late.txt", "late") }
				}
				if err := v.e.StartWipe(); err != nil || v.e.DB.Get(wipeKey) != "" || !slices.Equal(contents(t, v.root), left) || missing(v.path(rel)) {
					t.Fatalf("%v, wipe %q, on disk %v", err, v.e.DB.Get(wipeKey), contents(t, v.root))
				}
				if n := v.told(filepath.Join("<sync root>", filepath.FromSlash(want)) + " is empty now, but the folder itself stays"); n != 1 || v.told("the folder itself stays") != 1 {
					all, _ := v.e.DB.Activity(0)
					t.Fatalf("told %d times: %+v", n, all)
				}
			})
		}
	}
}

// A link in the place of the workspace folder, or of the sync folder, is that folder away: it is
// waited for, never followed, and the wait has the same ends.
func TestWipeWaitsForAFolderBehindALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("making links needs a privilege")
	}
	for _, whole := range []bool{false, true} {
		for _, end := range []string{"back", "by hand"} {
			t.Run(end+", the sync folder="+strconv.FormatBool(whole), func(t *testing.T) {
				v := setup(t, fewFiles)
				at, away := v.path(""), v.root+"-away"
				if whole {
					at = v.root
				}
				rename(t, at, away)
				if err := os.Symlink(away, at); err != nil {
					t.Fatal(err)
				}
				before := contents(t, away)
				for name, wipe := range map[string]func() error{"before an unlink": v.e.WipeCan, "wipe": v.e.StartWipe} {
					var waits *WipeWaits
					if err := wipe(); !errors.As(err, &waits) || !slices.Equal(waits.Folders, []string{v.path("")}) {
						t.Fatalf("%s: %v", name, err)
					}
				}
				if v.e.StartWipe(); !slices.Equal(contents(t, away), before) || v.e.DB.Get(waitKey) == "" {
					t.Fatalf("behind the link %v, want %v; waits since %q", contents(t, away), before, v.e.DB.Get(waitKey))
				}
				if end == "by hand" {
					if err := v.e.KeepFiles(); err != nil || v.e.DB.Get(wipeKey) != "" || !slices.Equal(contents(t, away), before) {
						t.Fatalf("%v, wipe %q, behind the link %v", err, v.e.DB.Get(wipeKey), contents(t, away))
					}
					return
				}
				os.Remove(at)
				rename(t, away, at)
				if err := v.e.ResumeWipe(); err != nil || len(contents(t, v.root)) != 0 {
					t.Fatalf("%v, on disk %v", err, contents(t, v.root))
				}
			})
		}
	}
}

// What is saved in a folder after the wipe went through it is kept in Unsynced/, and the wipe is not
// done before the folder is gone. A program that keeps saving does not keep the wipe busy.
func TestWipeKeepsWhatIsSavedMeanwhile(t *testing.T) {
	for _, rel := range []string{"late.txt", "a/late.txt", "a/new/late.txt"} {
		for _, times := range []int{1, 2, 1000} {
			t.Run(rel+" "+strconv.Itoa(times), func(t *testing.T) {
				v := setup(t, fewFiles)
				n := 0
				testBeforeSweep = func() {
					if n < times {
						n++
						os.MkdirAll(filepath.Dir(v.path(rel)), 0o755)
						v.write(rel, strconv.Itoa(n))
					}
				}
				defer func() { testBeforeSweep = nil }()
				err := v.e.StartWipe()
				if times == 1000 {
					if !errors.Is(err, errLate) || errors.As(err, new(*WipeWaits)) || n > 3 || v.e.DB.Get(wipeKey) == "" || v.binding().ID == "" {
						t.Fatalf("%v after %d times, wipe %q", err, n, v.e.DB.Get(wipeKey))
					}
					testBeforeSweep = nil
					err = v.e.ResumeWipe()
				}
				if err != nil || v.e.DB.Get(wipeKey) != "" || !missing(v.path("")) {
					t.Fatalf("%v, wipe %q, on disk %v", err, v.e.DB.Get(wipeKey), contents(t, v.root))
				}
				kept := map[string]bool{}
				for _, c := range contents(t, filepath.Join(v.root, Unsynced, "Docs", filepath.Dir(rel))) {
					_, data, _ := strings.Cut(c, "=")
					kept[data] = true
				}
				if len(kept) != n || len(contents(t, v.root)) != n {
					t.Fatalf("saved %d times, on disk %v", n, contents(t, v.root))
				}
			})
		}
	}
}

// The same for a folder that another took the place of right after: it is not done, but waited for.
func TestWipeKeepsWhatIsSavedAsTheDiskGoes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	v := setup(t, fewFiles)
	disk := v.root + "-disk"
	testBeforeSweep = func() {
		testBeforeSweep = nil
		v.write("late.txt", "late")
		rename(t, v.path(""), disk)
		mkdir(t, v.path(""))
	}
	defer func() { testBeforeSweep = nil }()
	if err := v.e.StartWipe(); !errors.As(err, new(*WipeWaits)) || !slices.Equal(contents(t, disk), []string{"late.txt=late"}) {
		t.Fatalf("%v, on the disk %v", err, contents(t, disk))
	}
	os.Remove(v.path(""))
	rename(t, disk, v.path(""))
	if err := v.e.ResumeWipe(); err != nil || !slices.Equal(contents(t, v.root), []string{"Unsynced/Docs/late.txt=late"}) {
		t.Fatalf("%v, on disk %v", err, contents(t, v.root))
	}
}

// The same for a folder that moves away with it after the last look, whatever is there then: it was
// not removed here, so it is waited for, also when nothing is recorded in it any more.
func TestWipeWaitsForAFolderMovedBeforeItGoes(t *testing.T) {
	for _, rel := range []string{"", "a", "a/sub"} {
		for _, there := range []string{"nothing", "another folder", "another folder, then nothing", "nothing, and the files kept"} {
			t.Run("Docs/"+rel+", "+there, func(t *testing.T) {
				v := setup(t, map[string]string{"a/1.txt": "1", "a/sub/2.txt": "2", "b.txt": "b"})
				disk := v.root + "-disk"
				defer func() { testBeforeDrop = nil }()
				testBeforeDrop = func(at string) {
					if at != filepath.Clean(v.path(rel)) {
						return
					}
					testBeforeDrop = nil
					v.write(path.Join(rel, "late.txt"), "late")
					rename(t, v.path(rel), disk)
					if strings.HasPrefix(there, "another") {
						mkdir(t, v.path(rel))
					}
				}
				for i, wipe := range []func() error{v.e.StartWipe, v.e.WipeCan, v.e.ResumeWipe, v.e.ResumeWipe} {
					var waits *WipeWaits
					if err := wipe(); !errors.As(err, &waits) || !slices.Equal(waits.Folders, []string{v.path(rel)}) || len(waits.Unsure) != 0 {
						t.Fatalf("%d: %v", i, err)
					}
					if there == "another folder, then nothing" {
						os.Remove(v.path(rel))
					}
				}
				v.binding()
				reopen(t, v)
				end, want := v.e.KeepFiles, []string(nil)
				if there != "nothing, and the files kept" {
					os.Remove(v.path(rel))
					rename(t, disk, v.path(rel))
					end, want = v.e.ResumeWipe, []string{path.Join(Unsynced, "Docs", rel, "late.txt") + "=late"}
				}
				if err := end(); err != nil || v.e.DB.Get(wipeKey) != "" || !slices.Equal(contents(t, v.root), want) || want != nil && !missing(v.path("")) {
					t.Fatalf("%v, wipe %q, on disk %v", err, v.e.DB.Get(wipeKey), contents(t, v.root))
				}
				var marks int
				if err := v.e.DB.db.QueryRow(`SELECT count(*) FROM config WHERE key LIKE '%'||?||'%'`, v.ws).Scan(&marks); err != nil || marks != 0 {
					t.Fatalf("%v, %d marks left", err, marks)
				}
			})
		}
	}
}

// Nor is one forgotten that moves away after the app closed or crashed, its files gone by then.
func TestWipeWaitsForAnEmptiedFolderAfterARestart(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run("crash="+strconv.FormatBool(crash), func(t *testing.T) {
			v := setup(t, map[string]string{"a/1.txt": "1", "b.txt": "b"})
			ctx, stop := context.WithCancel(t.Context())
			v.e.Context = ctx
			testBeforeSweep = func() {
				if stop(); crash {
					panic("a crash")
				}
			}
			func() {
				defer func() { testBeforeSweep = nil; recover() }()
				if err := v.e.StartWipe(); !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			}()
			v.e.Context = t.Context()
			reopen(t, v)
			v.write("a/late.txt", "late")
			disk := v.root + "-disk"
			rename(t, v.path("a"), disk)
			for i := range 2 {
				var waits *WipeWaits
				if err := v.e.ResumeWipe(); !errors.As(err, &waits) || !slices.Equal(waits.Folders, []string{v.path("a")}) {
					t.Fatalf("%d: %v", i, err)
				}
			}
			rename(t, disk, v.path("a"))
			if err := v.e.ResumeWipe(); err != nil || !slices.Equal(contents(t, v.root), []string{"Unsynced/Docs/a/late.txt=late"}) {
				t.Fatalf("%v, on disk %v", err, contents(t, v.root))
			}
		})
	}
}

// After a crash right at its removal a folder that is gone was removed by the wipe, or moved away
// with something saved in it: that can't be told, so it is waited for until the person ends that.
func TestWipeWaitsAfterACrashAtAFolder(t *testing.T) {
	for _, rel := range []string{"", "a", "a/sub"} {
		for _, removed := range []bool{true, false} {
			t.Run("Docs/"+rel+", removed="+strconv.FormatBool(removed), func(t *testing.T) {
				v := setup(t, map[string]string{"a/1.txt": "1", "a/sub/2.txt": "2", "b.txt": "b"})
				defer func() { dropFolder = removeFolder }()
				dropFolder = func(dir *os.Root, name string, was fs.FileInfo) error {
					at := filepath.Join(dir.Name(), name) == filepath.Clean(v.path(rel))
					if at && !removed {
						panic("a crash")
					}
					err := removeFolder(dir, name, was)
					if at {
						panic("a crash")
					}
					return err
				}
				func() {
					defer func() { recover() }()
					v.e.StartWipe()
					t.Error("no crash")
				}()
				dropFolder = removeFolder
				reopen(t, v)
				disk := v.root + "-disk"
				if !removed {
					v.write(path.Join(rel, "late.txt"), "late")
					rename(t, v.path(rel), disk)
				}
				for i := range 2 {
					var waits *WipeWaits
					if err := v.e.ResumeWipe(); !errors.As(err, &waits) || !slices.Equal(waits.Folders, []string{v.path(rel)}) || len(waits.Unsure) != 0 {
						t.Fatalf("%d: %v", i, err)
					}
				}
				end, want := v.e.KeepFiles, []string(nil)
				if !removed {
					rename(t, disk, v.path(rel))
					end, want = v.e.ResumeWipe, []string{path.Join(Unsynced, "Docs", rel, "late.txt") + "=late"}
				}
				if err := end(); err != nil || v.e.DB.Get(wipeKey) != "" || !slices.Equal(contents(t, v.root), want) {
					t.Fatalf("%v, wipe %q, on disk %v", err, v.e.DB.Get(wipeKey), contents(t, v.root))
				}
			})
		}
	}
}

// What took the emptied folder's name after the last look into it is not removed for it: no file,
// and no other folder.
func TestRemoveFolderIsForThatFolder(t *testing.T) {
	for there, want := range map[string]error{"the folder": nil, "the folder, read-only": nil, "a file": errNoFolder, "another folder": errSwapped, "nothing": fs.ErrNotExist} {
		t.Run(there, func(t *testing.T) {
			at := t.TempDir()
			p := filepath.Join(at, "d")
			mkdir(t, p)
			dir, err := os.OpenRoot(at)
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Close()
			sub, err := dir.OpenRoot("d")
			if err != nil {
				t.Fatal(err)
			}
			was, err := sub.Stat(".")
			if sub.Close(); err != nil {
				t.Fatal(err)
			}
			switch there {
			case "the folder, read-only":
				err = os.Chmod(p, 0o500)
			case "a file":
				rename(t, p, p+"-away")
				err = os.WriteFile(p, []byte("saved"), 0o600)
			case "another folder":
				rename(t, p, p+"-away")
				mkdir(t, p)
			case "nothing":
				rename(t, p, p+"-away")
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := removeFolder(dir, "d", was); !errors.Is(err, want) {
				t.Fatalf("%v, want %v", err, want)
			}
			if gone := there != "a file" && there != "another folder"; missing(p) != gone {
				t.Fatalf("%s is gone: %v", there, missing(p))
			}
		})
	}
}

// A folder that cannot be removed keeps the wipe unfinished and the workspace known, also once
// its disk is away: it may hold something by then.
func TestWipeIsNotDoneWithAFolderLeft(t *testing.T) {
	for name, above := range map[string]string{"inside": "Docs", "the workspace folder": "."} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, map[string]string{"a/1.txt": "1"})
			readOnly(t, filepath.Join(v.root, above))
			if err := v.e.StartWipe(); err == nil || errors.As(err, new(*WipeWaits)) || v.e.DB.Get(wipeKey) == "" || len(contents(t, v.root)) != 0 {
				t.Fatalf("%v, wipe %q, on disk %v", err, v.e.DB.Get(wipeKey), contents(t, v.root))
			}
			v.binding()
			os.Chmod(filepath.Join(v.root, above), 0o755)
			rename(t, v.root, v.root+"-disk")
			if err := v.e.ResumeWipe(); !errors.As(err, new(*WipeWaits)) {
				t.Fatal(err)
			}
			rename(t, v.root+"-disk", v.root)
			if err := v.e.ResumeWipe(); err != nil || !missing(v.path("")) {
				t.Fatalf("%v, there: %v", err, !missing(v.path("")))
			}
		})
	}
}

// An evict is not led into another folder either: a copy that takes the disk's place is untouched.
func TestFolderSwappedDuringAnEvict(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	v := setup(t, fewFiles)
	v.write("d.txt", "edited")
	disk := v.root + "-disk"
	copyTree(t, v.root, v.root+"-copy")
	copied := contents(t, v.root+"-copy")
	testAfterAside = func() { testAfterAside = nil; rename(t, v.root, disk); rename(t, v.root+"-copy", v.root) }
	defer func() { testAfterAside = nil }()
	if err := v.e.evict(v.binding(), "", deleteFacts{Cause: causeUnchoose}); err == nil {
		t.Fatal("done, though the edit had nowhere to go")
	}
	if got := contents(t, v.root); !slices.Equal(got, copied) || !missing(filepath.Join(v.root, Unsynced)) || !slices.Equal(contents(t, disk), []string{"Docs/d.txt=edited"}) {
		t.Fatalf("the copy: %v, want %v; the disk %v", got, copied, contents(t, disk))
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

// A folder at the recorded place with only the number, or only the creation time, of the synced one
// is another folder: disks use the same numbers, and tools set times.
func TestWipeLeavesAFolderWithHalfTheID(t *testing.T) {
	for name, change := range map[string]func(*Item){
		"another number": func(it *Item) { it.LocalInode++ },
		"another time":   func(it *Item) { it.LocalCtime++ },
	} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, fewFiles)
			it, err := v.e.DB.ItemAt(v.ws, "a")
			if err != nil {
				t.Fatal(err)
			}
			change(it)
			var away *WipeWaits
			if err := errors.Join(v.e.DB.PutItem(*it), v.e.StartWipe()); !errors.As(err, &away) || !slices.Equal(away.Folders, []string{v.path("a")}) {
				t.Fatal(err)
			}
			if got := tree(t, v.root); !slices.Equal(got, []string{"Docs/a/1.txt", "Docs/a/2.txt"}) {
				t.Fatalf("on disk %v", got)
			}
		})
	}
}

// An empty folder that takes the emptied one's place is not removed for it, and that one waited for.
func TestWipeLeavesAnEmptyFolderInItsPlace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps an open folder in its place")
	}
	v := setup(t, map[string]string{"a.txt": "a"})
	synced := v.root + "-synced"
	testAfterAside = func() { rename(t, v.path(""), synced); mkdir(t, v.path("")) }
	defer func() { testAfterAside = nil }()
	if err := v.e.StartWipe(); !errors.As(err, new(*WipeWaits)) || !v.exists("") || len(tree(t, synced)) != 0 {
		t.Fatalf("%v, there: %v, on the disk %v", err, v.exists(""), tree(t, synced))
	}
}

// What a wipe finds other than as it was synced is never deleted.
func TestWipeKeepsWhatChanged(t *testing.T) {
	// wiping wipes a folder with one synced file, and runs then when that is aside.
	wiping := func(t *testing.T, then func(v *env, aside string)) (*env, error) {
		v := setup(t, map[string]string{"a.txt": "a"})
		testAfterAside = func() {
			at, _ := filepath.Glob(v.path(asidePrefix + "*"))
			if len(at) != 1 {
				t.Fatalf("aside: %v", at)
			}
			then(v, at[0])
		}
		defer func() { testAfterAside = nil }()
		return v, v.e.StartWipe()
	}
	save := func(p string) {
		if err := os.WriteFile(p, []byte("saved meanwhile"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	content := func(p string) string { b, _ := os.ReadFile(p); return string(b) }

	t.Run("saved while aside", func(t *testing.T) {
		v, err := wiping(t, func(_ *env, aside string) { save(aside) })
		if got := content(filepath.Join(v.root, Unsynced, "Docs", "a.txt")); err != nil || got != "saved meanwhile" {
			t.Fatalf("%v, kept %q, on disk %v", err, got, tree(t, v.root))
		}
	})
	t.Run("and nowhere to keep it", func(t *testing.T) {
		v, err := wiping(t, func(v *env, aside string) { save(aside); save(filepath.Join(v.root, Unsynced)) })
		if got := content(v.path("a.txt")); err == nil || got != "saved meanwhile" || len(v.asides()) != 0 {
			t.Fatalf("%v, under its name %q, on disk %v", err, got, tree(t, v.root))
		}
	})
	t.Run("and its disk away then", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows keeps an open folder in its place")
		}
		v, err := wiping(t, func(v *env, aside string) {
			save(aside)
			save(filepath.Join(v.root, Unsynced))
			rename(t, v.path(""), v.root+"-disk")
		})
		// The wait counts, not the error that the loss of the disk caused.
		if away := (*WipeWaits)(nil); !errors.As(err, &away) || !slices.Equal(away.Folders, []string{v.path("")}) || v.e.DB.Get(waitKey) == "" {
			t.Fatalf("%v, waits since %q", err, v.e.DB.Get(waitKey))
		}
	})
	t.Run("a new file under the name of a kept one", func(t *testing.T) {
		v := setup(t, map[string]string{"a.txt": "a"})
		v.write("a.txt", "edited")
		// A first run that got no further than this file.
		if err := v.e.DB.SetConfig(map[string]string{wipeKey: wipeConfirmed}); err != nil {
			t.Fatal(err)
		}
		root, dir, err := v.e.openSynced(v.binding())
		if err != nil {
			t.Fatal(err)
		}
		defer closeAll(root, dir)
		first := &remover{e: v.e, w: v.binding(), root: root, facts: deleteFacts{Cause: causeWipe, Wipe: true}, waits: &WipeWaits{}}
		if err := first.folder(dir, ""); err != nil {
			t.Fatal(err)
		}
		v.write("a.txt", "a")
		if err := v.e.ResumeWipe(); err != nil {
			t.Fatal(err)
		}
		if got := tree(t, v.root); len(got) != 2 {
			t.Fatalf("on disk %v, want both files kept", got)
		}
	})
	t.Run("not up to date", func(t *testing.T) {
		v := setup(t, map[string]string{"a.txt": "a"})
		it, err := v.e.DB.ItemAt(v.ws, "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		it.State = "stale"
		if err := errors.Join(v.e.DB.PutItem(*it), v.e.StartWipe()); err != nil || !slices.Equal(tree(t, v.root), []string{"Unsynced/Docs/a.txt"}) {
			t.Fatalf("%v, on disk %v", err, tree(t, v.root))
		}
	})
	t.Run("no confirmed order", func(t *testing.T) {
		v := setup(t, map[string]string{"a.txt": "a"})
		if _, err := v.e.wipe(v.binding()); err != nil || !slices.Equal(tree(t, v.root), []string{"Unsynced/Docs/a.txt"}) {
			t.Fatalf("%v, on disk %v", err, tree(t, v.root))
		}
	})
	t.Run("a Finder alias", func(t *testing.T) {
		aliases = true
		defer func() { aliases = runtime.GOOS == "darwin" }()
		v := setup(t, map[string]string{"a.txt": "a"})
		v.write("a.txt", "book\x00\x00\x00\x00mark")
		if err := v.e.StartWipe(); err == nil || !strings.Contains(err.Error(), "is a link") || !v.exists("a.txt") {
			t.Fatalf("%v, on disk %v", err, tree(t, v.root))
		}
	})
	t.Run("only litter goes with the files", func(t *testing.T) {
		v := setup(t, map[string]string{"a.txt": "a"})
		for _, p := range []string{".kydrive-1.tmp", ".kydrive-1-probe.tmp", ".DS_Store", "mine.tmp", ".kydrive-MINE.tmp"} {
			v.write(p, "x")
		}
		v.write(".kydrive-2.tmp", "")
		if err := v.e.StartWipe(); err != nil || !slices.Equal(tree(t, v.root), []string{"Unsynced/Docs/.kydrive-1-probe.tmp", "Unsynced/Docs/.kydrive-1.tmp", "Unsynced/Docs/.kydrive-MINE.tmp", "Unsynced/Docs/mine.tmp"}) {
			t.Fatalf("%v, on disk %v", err, tree(t, v.root))
		}
	})
}

// The same for folders inside the synced one, such as a disk of that kind mounted there.
func TestWipeLeavesFoldersInsideWithoutACertainID(t *testing.T) {
	v := setup(t, fewFiles)
	real, top := folderID, v.e.DB.Get(folderKey(v.ws))
	defer func() { folderID = real }()
	folderID = func(id uint64, born int64) string {
		if s := real(id, born); s == top {
			return s
		}
		return real(id, 0)
	}
	for range 2 {
		var away *WipeWaits
		if err := v.e.StartWipe(); !errors.As(err, &away) || !slices.Equal(away.Unsure, []string{v.path("a"), v.path("c")}) || len(away.Folders) != 0 {
			t.Fatal(err)
		}
		if got := tree(t, v.root); !slices.Equal(got, []string{"Docs/a/1.txt", "Docs/a/2.txt", "Docs/c/3.txt"}) || v.told("Delete them yourself") != 1 {
			t.Fatalf("on disk %v, told %d times", got, v.told("Delete them yourself"))
		}
	}
	if err := v.e.KeepFiles(); err != nil || v.e.DB.Get(wipeKey) != "" || len(tree(t, v.root)) != 3 {
		t.Fatalf("%v, wipe %q, on disk %v", err, v.e.DB.Get(wipeKey), tree(t, v.root))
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
