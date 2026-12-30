package engine

import (
	"cmp"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

// Every removal (an evict, a wipe) reaches what it moves or deletes through folders it has open,
// from the sync folder down, so another folder that takes the place of one of them meanwhile, as
// when a disk is disconnected, is not touched.

func isLink(fi fs.FileInfo) bool { return fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 }

func closeAll(rs ...*os.Root) {
	for _, r := range rs {
		if r != nil {
			r.Close()
		}
	}
}

// errNoFolder is a file in the place of a folder.
var errNoFolder = errors.New("a file is in the place of this folder")

// enter opens the folder name in dir: errLinked if a link is in its place, errNoFolder if a file is.
func enter(dir *os.Root, name string) (*os.Root, error) {
	return entered(func() (fs.FileInfo, error) { return dir.Lstat(name) }, func() (*os.Root, error) { return dir.OpenRoot(name) })
}

func entered(look func() (fs.FileInfo, error), open func() (*os.Root, error)) (*os.Root, error) {
	at, err := look()
	switch {
	case err != nil:
		return nil, err
	case isLink(at):
		return nil, errLinked
	case !at.IsDir():
		return nil, errNoFolder
	}
	sub, err := open()
	if err != nil {
		return nil, err
	}
	// A link that took its place since would have led elsewhere.
	if here, err := sub.Stat("."); err != nil || !os.SameFile(at, here) {
		sub.Close()
		return nil, errors.Join(errSwapped, err)
	}
	return sub, nil
}

// openFolder opens the sync folder and in it the folder of w. root is open even if that fails.
func (e *Engine) openFolder(w Workspace) (root, dir *os.Root, err error) {
	root, err = entered(func() (fs.FileInfo, error) { return os.Lstat(e.Root) }, func() (*os.Root, error) { return os.OpenRoot(e.Root) })
	if err != nil {
		return nil, nil, err
	}
	dir, err = enter(root, w.Dir)
	return root, dir, err
}

// errNotThere is the workspace folder, or the sync folder with it, away with what is to be removed from it.
var errNotThere = errors.New("the folder that was synced is not there, as when it was moved or its disk is disconnected")

// openLeaving is openFolder when all of w goes. If the folder of w is away with synced copies (away),
// it is errNotThere: a folder that was moved or whose disk is disconnected looks the same as a deleted
// one. A person can say that it is not coming back.
func (e *Engine) openLeaving(w Workspace) (root, dir *os.Root, err error) {
	root, dir, err = e.openFolder(w)
	away, aerr := e.away(w, root, dir, err)
	if aerr == nil && (!away || isGone(root)) {
		return root, dir, err
	}
	closeAll(root, dir)
	if aerr != nil {
		return nil, nil, aerr
	}
	return nil, nil, e.notThere(w, "")
}

func (e *Engine) notThere(w Workspace, rel string) error {
	return fmt.Errorf("%s: %w; its synced files are removed when it is back. If it is not coming back, or you deleted it, create a folder named %s in %s", filepath.Join(e.dir(w), filepath.FromSlash(rel)), errNotThere, rootGone, e.Root)
}

// away reports, of what openFolder said, that the folder of w is not there with synced copies recorded.
// An empty folder that is not known to be the synced one, as where a disk was mounted, is none.
func (e *Engine) away(w Workspace, root, dir *os.Root, err error) (bool, error) {
	if dir != nil {
		if empty, err := vacant(dir); err != nil || !empty {
			return false, err
		}
		if want := e.folderOf(w); certain(want) {
			if same, err := is(dir, want); err != nil || same {
				return false, err
			}
		}
	} else if root != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return e.hasCopies(w)
}

// vacant reports that the open folder dir holds nothing of anybody's, or is gone meanwhile.
func vacant(dir *os.Root) (bool, error) {
	names, err := namesIn(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return err == nil && !slices.ContainsFunc(names, func(n string) bool { return !osJunk(n) }), err
}

// down opens the folder at rel ("." is dir itself), one name after the other from dir. check, if
// not nil, looks at each on the way.
func down(dir *os.Root, rel string, check func(sub *os.Root, rel string) error) (*os.Root, error) {
	r, err := dir.OpenRoot(".")
	at := ""
	for _, name := range strings.Split(rel, "/") {
		if err != nil || rel == "." {
			break
		}
		next, nerr := enter(r, name)
		r.Close()
		r, err, at = next, nerr, path.Join(at, name)
		if err == nil && check != nil {
			if err = check(r, at); err != nil {
				r.Close()
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// fileID is the folderID of the file name in the open folder dir, "" if it cannot be read. It stays
// when the file is renamed, moved on its disk or edited in place.
func fileID(dir *os.Root, name string) string {
	n, born, err := openedAt(dir, name)
	if err != nil {
		return ""
	}
	return folderID(n, born)
}

// is reports that the open folder is the one with this ID.
func is(dir *os.Root, id string) (bool, error) {
	n, born, err := opened(dir)
	return err == nil && folderID(n, born) == id, err
}

// remover takes one folder or file of a workspace away: synced, unchanged copies are deleted if
// mayDelete(facts) says so, all else moves to Unsynced/.
type remover struct {
	e       *Engine
	w       Workspace
	root    *os.Root // the sync folder
	facts   deleteFacts
	why     string            // for what goes to Unsynced/
	asides  map[string]string // recorded ones that could not be put back
	whole   bool              // an evict of the whole workspace
	waits   *WipeWaits        // of a wipe: the folders it leaves. nil is an evict
	folders map[string][]Item // the synced folders recorded in each folder, to wait for if missing; nil for none
	been    []beenIn          // each before those in it
	missing []Item            // of an evict of the whole workspace: the ones of folders that are not at their place
	met     map[string]bool   // and the IDs of the folders gone through, for one that was only moved in it
	kept    map[string]bool   // what stays, and the folders that hold it
}

// beenIn is a folder whose files are gone.
type beenIn struct {
	rel string
	fi  fs.FileInfo
}

// keep marks what is at rel, and each folder above it, as staying.
func (r *remover) keep(rel string) {
	if r.kept == nil {
		r.kept = map[string]bool{}
	}
	for ; ; rel = path.Dir(rel) {
		if rel == "." {
			rel = ""
		}
		if r.kept[rel] = true; rel == "" {
			return
		}
	}
}

// folder takes away the files in the open folder dir, at rel. What cannot go (open elsewhere, no
// permission) does not keep the rest.
func (r *remover) folder(dir *os.Root, rel string) error {
	fi, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if r.waits != nil && rel != "" {
		// Until it is removed here, it is waited for if it is gone, also without a file recorded in it.
		if err := r.e.DB.Set(leftKey(r.w.ID, rel), "1"); err != nil {
			return err
		}
	}
	r.been = append(r.been, beenIn{rel, fi})
	if r.folders != nil && r.whole {
		id, born, err := opened(dir)
		if err != nil {
			return err
		}
		if r.met == nil {
			r.met = map[string]bool{}
		}
		r.met[folderID(id, born)] = true
	}
	names, failed := namesIn(dir)
	if failed != nil {
		r.keep(rel)
	}
	for _, name := range names {
		if err := r.e.canceled(); err != nil {
			return err
		}
		if err := r.entry(dir, name, path.Join(rel, name)); isNotHeld(err) {
			return err
		} else if err != nil {
			r.keep(rel)
			failed = errors.Join(failed, err)
		}
	}
	for _, it := range r.folders[rel] {
		if gone, err := r.e.absent(dir, path.Base(it.Path), &it, r.waits); gone && r.whole {
			r.missing = append(r.missing, it) // away says whether it is waited for
		} else if gone || err != nil {
			r.keep(rel)
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// recorded is what folders holds.
func recorded(items []Item) map[string][]Item {
	out := map[string][]Item{}
	for _, it := range items {
		if syncedFolder(&it) {
			in := path.Dir(it.Path)
			if in == "." {
				in = ""
			}
			out[in] = append(out[in], it)
		}
	}
	return out
}

func namesIn(dir *os.Root) ([]string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	slices.Sort(names)
	return names, err
}

// entry takes away name in the open folder dir, at rel ("" is the workspace folder).
func (r *remover) entry(dir *os.Root, name, rel string) error {
	fi, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	var sub *os.Root
	if r.waits != nil {
		it, err := r.e.DB.ItemAt(r.w.ID, rel)
		if err != nil {
			return err
		}
		if (!fi.IsDir() || isLink(fi)) && !syncedFolder(it) {
			return r.file(dir, name, rel, fi)
		}
		if sub, err = enterSynced(dir, name, it, r.waits); err != nil {
			return err
		} else if sub == nil {
			r.keep(rel)
			return nil
		}
	} else if !fi.IsDir() || isLink(fi) {
		return r.file(dir, name, rel, fi)
	} else if sub, err = enter(dir, name); err != nil {
		return err
	} else if other, err := r.other(sub, rel); err != nil || other {
		if other {
			err = r.emptied(sub, rel)
		}
		sub.Close()
		if err != nil {
			return err
		}
		if other {
			r.e.leftFolder = true
			r.e.warn("%s couldn't be sure that %s is the folder it synced, so the files in it were left on this %s", brand.Name, path.Join(r.w.Dir, rel), brand.Device)
			r.keep(rel)
		}
		return err
	}
	defer sub.Close()
	return r.folder(sub, rel)
}

// away is errNotThere for each folder with copies that the walk did not find anywhere in the workspace.
func (r *remover) away() error {
	var err error
	for _, it := range r.missing {
		if id := syncedID(&it); !certain(id) || !r.met[id] {
			err = errors.Join(err, r.e.notThere(r.w, it.Path))
		}
	}
	return err
}

// emptied is errNotThere if the open folder sub at rel, another than was synced there, holds nothing, as
// where a disk was mounted, and copies are waited for in it. openLeaving asks it of the workspace folder.
func (r *remover) emptied(sub *os.Root, rel string) error {
	if rel == "" || r.folders == nil {
		return nil
	}
	if empty, err := vacant(sub); err != nil || !empty {
		return err
	}
	if has, err := r.e.DB.HasFiles(r.w.ID, rel); err != nil || !has {
		return err
	}
	return r.e.notThere(r.w, rel)
}

// other reports that the open folder sub at rel is another one than was synced there. When the whole
// workspace goes, also that this cannot be told: a core up to v0.7.3 recorded no ID for the workspace
// folder (the first pass that finds every item does), and one without the time it was made is not
// certain. In a removal of the server's, the user is asked about such a folder first (unansweredIn), so
// one here came since, and the removal waits; a reader is never asked, and keeps it.
func (r *remover) other(sub *os.Root, rel string) (bool, error) {
	if !r.whole {
		return r.e.stranger(r.w, sub, rel)
	}
	want := r.e.folderOf(r.w)
	if rel != "" {
		it, err := r.e.DB.ItemAt(r.w.ID, rel)
		if err != nil || !syncedFolder(it) {
			return false, err
		}
		want = syncedID(it)
	}
	if !certain(want) {
		return true, nil
	}
	ok, err := is(sub, want)
	return err == nil && !ok, err
}

// madeTemp is the name os.CreateTemp gives a download, and the one beside it (replace, canPlace). Such
// a name alone says nothing of whose it is.
var madeTemp = regexp.MustCompile(`^\.kydrive-([0-9]+)(-probe)?\.tmp$`)

// temp takes away the file name in the open folder dir if it is empty, or is the download recorded under
// that name (ownTemp) and still holds what the server sent. What was cut short, or changed, or is of
// anybody else cannot be proven to be a copy: it is not the same, and stays.
func (r *remover) temp(dir *os.Root, name, rel, why string) (same bool, err error) {
	if fi, err := dir.Lstat(name); err != nil || !fi.Mode().IsRegular() {
		return false, nil
	} else if fi.Size() == 0 {
		return r.discard(dir, name, rel, emptyDigest, why)
	}
	made := strings.Replace(name, "-probe.tmp", ".tmp", 1)
	id, digest, _ := strings.Cut(r.e.DB.Get(tempKey(r.w.ID, made)), "/")
	if !certain(id) || digest == "" || fileID(dir, name) != id {
		return false, nil
	}
	return r.discard(dir, name, rel, digest, why)
}

// emptyDigest is the SHA-256 of no bytes.
const emptyDigest = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// file takes away the file name in the open folder dir, at rel.
func (r *remover) file(dir *os.Root, name, rel string, fi fs.FileInfo) error {
	e, w := r.e, r.w
	if r.waits != nil && (isLink(fi) || fi.Mode().IsRegular() && aliasIn(dir, name)) {
		return errLink(filepath.Join(dir.Name(), name))
	}
	for ar := range r.asides {
		if ar == rel || rel == "" || strings.HasPrefix(ar, rel+"/") {
			r.keep(rel)
			return nil // what stands between an aside and its record stays (forget says so)
		}
	}
	if osJunk(name) {
		if err := e.hold(); err != nil {
			return err
		}
		return dir.Remove(name)
	}
	if madeTemp.MatchString(name) {
		same, err := r.temp(dir, name, rel, r.why)
		if !same {
			// Its name was hidden, so it never stays, and the person is told the new one.
			err = e.keepAside(r.root, dir, w, name, rel, r.why, notACopy, true)
		}
		if err != nil {
			return err
		}
		return r.e.DB.dropTemp(r.w.ID, strings.Replace(name, "-probe.tmp", ".tmp", 1))
	}
	// Each file's record goes with it, so a removal cut short leaves no record of a file that is
	// gone, which the next push would read as a local delete.
	it, err := e.DB.ItemAt(w.ID, rel)
	if err != nil {
		return err
	}
	// A copy the server has not shown since it went back is kept, whatever the facts say of the head.
	facts, why := r.facts, r.why
	if it != nil && it.HeadBack && !facts.HeadBack {
		if facts.HeadBack = true; !mayDelete(facts) {
			why = headBackWhy
		}
	}
	// An edited copy is not deleted, so it does not go aside, where a disk without a safe move
	// back (renameNewTo) would leave it.
	if !mayDelete(facts) || it == nil || it.State != "synced" || !fi.Mode().IsRegular() || !e.untouched(dir, name, *it) {
		return r.unsynced(dir, name, rel, why)
	}
	// Moved aside first, the copy deleted is the one checked: an editor's save landing at the name
	// after the check is never deleted. Not a .tmp name: one left by a crash is kept like any
	// unsynced file, never discarded. Its real path is recorded first, so one a crash leaves
	// aside gets its name back.
	if err := e.hold(); err != nil { // the hash was long
		return err
	}
	aside := fmt.Sprintf("%s%d", asidePrefix, time.Now().UnixNano())
	ar := path.Join(path.Dir(rel), aside)
	// Without a mark (a full disk) the removal goes on: it may be what frees the space.
	if err := e.DB.PutAside(w.ID, ar, rel, markRoot(r.root), fileID(dir, name)); err != nil {
		return err
	}
	if err := dir.Rename(name, aside); err != nil {
		return errors.Join(err, e.DB.DropAside(w.ID, ar))
	}
	if testAfterAside != nil {
		testAfterAside()
	}
	// Finish this one file even if canceled; the next one stops.
	// Hashed too: an edit written in place that kept the size and mtime is kept.
	if same, derr := r.discard(dir, aside, rel, it.Digest, why); same {
		err = derr
	} else if err = e.keepAside(r.root, dir, w, aside, rel, why, whileRemoved, !free(dir, name)); err != nil && putBack(dir, aside, name) == nil {
		// Not kept: back under its own name, where the user left it.
		return errors.Join(err, e.DB.DropAside(w.ID, ar))
	}
	if err != nil {
		return err
	}
	return errors.Join(r.forget(rel), e.DB.DropAside(w.ID, ar))
}

// errChanged is a synced copy that was edited, or replaced, before a download took its place.
var errChanged = errors.New("changed meanwhile")

// testBeforeReplace, set only by tests, runs once the copy a download replaces was read and found
// unchanged.
var testBeforeReplace func()

// replace puts tmp, a finished download beside the synced copy at rel, in its place, and has done
// record it. The copy is moved aside first, under a recorded name (see file), and tmp gets the free
// name without replacing anything: a save that lands at any moment is under the name, back under it,
// or in Unsynced/. It is errChanged if there was one before tmp had the name, which then has not. A
// disk that can give no name in one step has nothing better than a plain rename right after a look.
func (e *Engine) replace(w Workspace, rel, tmp, digest string, done func() error) error {
	root, top, err := e.openFolder(w)
	defer func() { closeAll(root, top) }()
	if err != nil {
		return err
	}
	dir, err := down(top, path.Dir(rel), nil)
	if err != nil {
		return err
	}
	defer dir.Close()
	name, p := path.Base(rel), filepath.Join(filepath.Dir(tmp), path.Base(rel))
	fi, err := dir.Lstat(name)
	id := fileID(dir, name)
	if err != nil || !fi.Mode().IsRegular() || !e.sameAt(dir, name, digest) {
		return errChanged
	}
	if testBeforeReplace != nil {
		testBeforeReplace()
	}
	// same: the file at n is the one that was read, as it was then.
	same := func(n string) bool {
		now, err := dir.Lstat(n)
		return err == nil && now.Mode().IsRegular() && now.Size() == fi.Size() && now.ModTime().Equal(fi.ModTime()) && fileID(dir, n) == id
	}
	if err := e.hold(); err != nil { // the download was long, and so was the hash
		return err
	}
	ready := strings.TrimSuffix(tmp, ".tmp") + "-probe.tmp"
	defer os.Remove(ready)
	if err := placeNew(tmp, ready); errors.Is(err, errNoSafeMove) {
		if !same(name) {
			return errChanged
		}
		if err := os.Rename(tmp, p); err != nil {
			return err
		}
		return done()
	} else if err != nil {
		return err
	}
	// Not canceled with the pass: it ends as one.
	r := &remover{e: &Engine{DB: e.DB, Root: e.Root, Hold: e.Hold}, w: w, root: root}
	aside := fmt.Sprintf("%s%d", asidePrefix, time.Now().UnixNano())
	ar := path.Join(path.Dir(rel), aside)
	if err := e.DB.Set(replacedKey(w.ID, ar), digest); err != nil {
		return err
	}
	if err := e.DB.PutAside(w.ID, ar, rel, markRoot(root), id); err != nil {
		return errors.Join(err, e.DB.DropAside(w.ID, ar))
	}
	defer e.unmarkRoot(root)
	if err := dir.Rename(name, aside); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = errChanged // deleted meanwhile
		}
		return errors.Join(err, e.DB.DropAside(w.ID, ar))
	}
	if testAfterAside != nil {
		testAfterAside()
	}
	err = errChanged
	if herr := e.hold(); herr != nil {
		err = herr // back under its name
	} else if same(aside) {
		if err = placeNew(ready, p); err == nil {
			err = done()
			// Read again: a program that had it open can have written to it since.
			if same, derr := r.discard(dir, aside, rel, digest, neverWhy); same {
				return errors.Join(err, derr, e.DB.DropAside(w.ID, ar))
			}
		} else if errors.Is(err, fs.ErrExist) {
			err = errChanged // saved under the free name
		}
	}
	// Still aside: back under its name, or in Unsynced/ if another has that.
	if berr := giveBack(dir, aside, name); berr != nil {
		if errors.Is(berr, fs.ErrExist) {
			if same, derr := r.discard(dir, aside, rel, digest, neverWhy); same {
				return errors.Join(err, derr, e.DB.DropAside(w.ID, ar))
			}
			berr = e.keepAside(root, dir, w, aside, rel, neverWhy, whileReplaced, true)
		}
		if berr != nil {
			return errors.Join(err, berr) // still recorded: recoverAsides, or held, goes on
		}
	}
	return errors.Join(err, e.DB.DropAside(w.ID, ar))
}

// linkIn makes a hard link in an open folder; tests take it away.
var linkIn = (*os.Root).Link

// giveBack is putBack, on a disk without its rename by a link: the aside's name is only this app's.
func giveBack(dir *os.Root, aside, name string) error {
	err := putBack(dir, aside, name)
	if errors.Is(err, errNoSafeMove) {
		if err = linkIn(dir, aside, name); err == nil {
			err = dir.Remove(aside)
		}
	}
	return err
}

// sameAt is sameContent of the file name in the open folder dir.
func (e *Engine) sameAt(dir *os.Root, name, digest string) bool {
	f, err := dir.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	return e.sameBytes(f, digest)
}

// testBeforeDiscard and testAfterDiscard, set only by tests, run right before and after a checked
// copy is deleted (a program that has it open writes).
var testBeforeDiscard, testAfterDiscard func()

// testStaged, set only by tests, runs once the file to delete has its last name.
var testStaged func()

// discard deletes the file name in the open folder dir if its content is that of digest. It is moved to
// a fresh name first, recorded like any aside, and only the file that was read is deleted there: one
// that a program put under name since goes back, or to Unsynced/ if name is taken again. A program
// that has the file open can still write to it until it is gone: what it wrote since the check is read
// from the deleted file, which stays open here, and kept in Unsynced/ as rel. If that cannot take it,
// it is written back as name, still recorded, and not reported the same. Only a disk too full for a
// second copy can keep neither: to demand the room first would leave no way to free it.
func (r *remover) discard(dir *os.Root, name, rel, digest, why string) (same bool, err error) {
	db, id := r.e.DB, r.w.ID
	if fi, err := dir.Lstat(name); err != nil || !fi.Mode().IsRegular() {
		return false, nil
	}
	f, err := dir.Open(name)
	if err != nil {
		return false, nil
	}
	defer f.Close()
	if !r.e.sameBytes(f, digest) {
		return false, nil
	}
	if testBeforeDiscard != nil {
		testBeforeDiscard()
	}
	if r.e.hold() != nil { // the hash was long; file puts it back under its name
		return false, nil
	}
	last := asidePrefix + crand.Text()
	in := path.Dir(rel)
	lr := path.Join(in, last)
	if was := db.Get(replacedKey(id, path.Join(in, name))); was != "" {
		if err := db.Set(replacedKey(id, lr), was); err != nil {
			return true, err
		}
	}
	if err := db.PutAside(id, lr, rel, markRoot(r.root), fileID(dir, name)); err != nil {
		return true, errors.Join(err, db.DropAside(id, lr))
	}
	if err := dir.Rename(name, last); err != nil {
		return true, errors.Join(err, db.DropAside(id, lr))
	}
	if testStaged != nil {
		testStaged()
	}
	_, err = f.Seek(0, io.SeekStart)
	// Asked last: that hash was long too.
	if err != nil || !r.e.sameBytes(f, digest) || !isOpen(dir, last, f) || r.e.hold() != nil {
		if err := r.unstage(dir, last, name, rel, why); err != nil {
			return true, err // still recorded
		}
		// Free: it is in Unsynced/, and nothing came here since, so name is done with.
		return free(dir, name), db.DropAside(id, lr)
	}
	if err := dir.Remove(last); err != nil {
		return true, err
	}
	if testAfterDiscard != nil {
		testAfterDiscard()
	}
	// Not canceled: this is the last look there is.
	h := sha256.New()
	_, err = f.Seek(0, io.SeekStart)
	if err == nil {
		_, err = io.Copy(h, f)
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != digest {
		var at string
		if at, err = r.e.toUnsynced(r.root, r.w, inSight(rel, f), why, func(to *os.Root, base string) error { return copyNew(f, to, base) }); at != "" {
			r.e.tellKept(r.w, rel, whileRemoved, at)
		}
		if err != nil && copyNew(f, dir, name) == nil {
			return false, db.DropAside(id, lr)
		}
	}
	if err != nil {
		err = fmt.Errorf("%s changed while it was being removed, or could not be read again, and the change could not be kept: %w", path.Join(r.w.Dir, rel), err)
	}
	return true, errors.Join(err, db.DropAside(id, lr))
}

func free(dir *os.Root, name string) bool {
	_, err := dir.Lstat(name)
	return errors.Is(err, fs.ErrNotExist)
}

// isOpen reports that the file name in the open folder dir is the open file f.
func isOpen(dir *os.Root, name string, f *os.File) bool {
	a, err := dir.Lstat(name)
	b, ferr := f.Stat()
	return err == nil && ferr == nil && os.SameFile(a, b)
}

// unstage gives the file last, which discard does not delete, its name back, never replacing what is
// there: then it goes to Unsynced/ (keepAside). What cannot go there either stays, recorded, as last.
func (r *remover) unstage(dir *os.Root, last, name, rel, why string) error {
	if giveBack(dir, last, name) == nil {
		return nil
	}
	return r.e.keepAside(r.root, dir, r.w, last, rel, why, whileRemoved, true)
}

const (
	whileRemoved  = "saved while it was being removed"
	whileReplaced = "saved while a newer version took its place"
	afterACrash   = "interrupted while being removed"
	notACopy      = "a hidden file that is no copy of one on the server"
)

// keepAside moves an aside (or a hidden temp file) in the open folder dir that is the user's and has no
// way back to its name to
// Unsynced/ as rel, lists it with why and tells the person where it is; how says what happened. A disk
// without a safe move refuses that. With must it is then renamed to a random name there that a person
// sees: this app alone knows the name it has, and nobody else picks the new one.
func (e *Engine) keepAside(root, dir *os.Root, w Workspace, aside, rel, why, how string, must bool) error {
	at, err := e.unsyncedAt(root, dir, w, aside, rel, why)
	if must && errors.Is(err, errNoSafeMove) {
		to := seenRel(dir, aside, rel)
		stem, ext := splitName(path.Base(to))
		to = path.Join(path.Dir(to), fitName(stem, " (kept "+crand.Text()[:12]+")", ext))
		at, err = e.toUnsynced(root, w, to, why, func(in *os.Root, base string) error { return renameRandom(dir, aside, in, base) })
	}
	if at != "" {
		e.tellKept(w, rel, how, at)
	}
	return err
}

// tellKept is the notice, in every shell, that the file at rel was kept at at.
func (e *Engine) tellKept(w Workspace, rel, how, at string) {
	e.warn("%s, %s, was kept as %s", path.Join(w.Dir, rel), how, at)
}

// inSight is rel, or, if that is the name of a hidden temp file (madeTemp), one in its folder that a
// person sees, with the extension of the content of f.
func inSight(rel string, f io.ReaderAt) string {
	n := madeTemp.FindStringSubmatch(path.Base(rel))
	if n == nil {
		return rel
	}
	return path.Join(path.Dir(rel), "recovered-"+n[1]+sniff(io.NewSectionReader(f, 0, 512)))
}

// seenRel is inSight of the file name in the open folder dir.
func seenRel(dir *os.Root, name, rel string) string {
	if fi, err := dir.Lstat(name); err != nil || !fi.Mode().IsRegular() || !madeTemp.MatchString(path.Base(rel)) {
		return rel
	}
	f, err := dir.Open(name)
	if err != nil {
		return inSight(rel, strings.NewReader(""))
	}
	defer f.Close()
	return inSight(rel, f)
}

// copyNew writes the content of f to the new file base in the open folder to, which has that name
// only once it is whole. A disk that can do that neither by a rename nor by a link gets it written
// under the name at once: it is kept in Unsynced/ or as an aside, which nothing uploads, and f is
// the last there is of it.
func copyNew(f *os.File, to *os.Root, base string) error {
	tmp := ".kydrive-" + crand.Text() + ".tmp"
	if err := writeNew(f, to, tmp); err != nil {
		return err
	}
	defer to.Remove(tmp)
	err := renameNewTo(to, tmp, to, base)
	if !errors.Is(err, errNoSafeMove) {
		return err
	}
	if err = linkIn(to, tmp, base); err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	return writeNew(f, to, base)
}

func writeNew(f *os.File, to *os.Root, base string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	out, err := to.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, f)
	if err = errors.Join(err, out.Sync(), out.Close()); err != nil {
		return errors.Join(err, to.Remove(base))
	}
	return nil
}

func (r *remover) unsynced(dir *os.Root, name, rel, why string) error {
	if err := r.e.unsynced(r.root, dir, r.w, name, rel, why); err != nil {
		return err
	}
	return r.forget(rel)
}

// forget drops the records of what was taken away at rel. After the user's own delete they stay:
// the next push must read them as a local delete.
func (r *remover) forget(rel string) error {
	if r.facts.Cause == causeDeleted {
		return nil
	}
	return r.e.DB.DropTree(r.w.ID, rel)
}

// testBeforeSweep, set only by tests, runs once the files are gone, before their folders are.
var testBeforeSweep func()

// errLate is a file that came into a folder after a removal went through it.
var errLate = errors.New("something was saved there while its files were being removed; the rest goes later")

// errWent is a folder that went away after a removal went through it, with whatever was saved in it since.
var errWent = errors.New("its folder went away while its files were being removed; the rest goes later")

// went is errWent for the folder at p if err says that it is not there, else err.
func went(p string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: %w", p, errWent)
	}
	return err
}

// sweep removes the folders in the open folder top, the first one gone through, that are empty
// now, each after those in it. A wipe is not done while one cannot go, nor an evict of the whole
// workspace while one holds something; an evict of a folder leaves it, and what is in it uploads.
func (r *remover) sweep(top *os.Root) error {
	if testBeforeSweep != nil {
		testBeforeSweep()
	}
	if len(r.been) == 0 {
		return nil // not even the first could be looked at, which folder has said
	}
	var failed error
	for _, b := range slices.Backward(r.been[1:]) {
		if err := r.e.canceled(); err != nil {
			return err
		}
		if r.kept[b.rel] {
			continue
		}
		in, err := down(top, path.Dir(strings.TrimPrefix(b.rel, r.been[0].rel+"/")), nil)
		if err == nil {
			err = r.drop(in, path.Base(b.rel), b)
			in.Close()
		}
		if isNotHeld(err) {
			return err
		}
		if r.waits == nil && !r.whole && errors.Is(err, fs.ErrNotExist) {
			err = nil
		} else if r.whole {
			err = went(filepath.Join(r.e.dir(r.w), filepath.FromSlash(b.rel)), err)
		} else if r.waits != nil && err == nil {
			// Only now is there nothing to wait for if it is not there (absent). A file still recorded in
			// it was deleted here.
			err = errors.Join(r.e.DB.DropFiles(r.w.ID, b.rel), r.e.DB.DropLeft(r.w.ID, b.rel))
		}
		if err != nil {
			r.keep(path.Dir(b.rel))
			failed = errors.Join(failed, err)
		}
	}
	if r.waits == nil && !r.whole {
		return nil
	}
	return failed
}

// late is errLate if something came since into a folder that stays, below the open folder top, and an
// error if that folder is not there any more.
func (r *remover) late(top *os.Root) error {
	for _, b := range r.been {
		if !r.kept[b.rel] {
			continue
		}
		dir, err := down(top, cmp.Or(b.rel, "."), nil)
		if err != nil && r.whole {
			return went(filepath.Join(r.e.dir(r.w), filepath.FromSlash(b.rel)), err)
		} else if err != nil {
			return err // a wipe looks again
		}
		names, err := namesIn(dir)
		dir.Close()
		if err != nil {
			return err
		}
		if slices.ContainsFunc(names, func(n string) bool { return !r.kept[path.Join(b.rel, n)] }) {
			return fmt.Errorf("%s: %w", dir.Name(), errLate)
		}
	}
	return nil
}

// testBeforeDrop, set only by tests, runs before the folder at is removed, the last look into it done.
var testBeforeDrop func(at string)

// dropFolder is replaced only by tests, for a folder a disk is mounted at.
var dropFolder = removeFolder

// drop removes the folder name in the open folder in, if it is the one gone through and empty.
func (r *remover) drop(in *os.Root, name string, b beenIn) error {
	at := filepath.Join(in.Name(), name)
	if testBeforeDrop != nil {
		testBeforeDrop(at)
	}
	if err := r.e.hold(); err != nil {
		return err
	}
	err := dropFolder(in, name, b.fi)
	if errors.Is(err, errSwapped) || errors.Is(err, errNoFolder) {
		return fmt.Errorf("%s: %w", at, err)
	} else if err == nil || r.waits == nil && !r.whole || errors.Is(err, fs.ErrNotExist) {
		return err
	}
	sub, oerr := enter(in, name)
	if oerr != nil {
		return errors.Join(err, oerr)
	}
	defer sub.Close()
	switch names, lerr := namesIn(sub); {
	case lerr != nil:
		return errors.Join(err, lerr)
	case len(names) > 0:
		return fmt.Errorf("%s: %w", at, errLate)
	case r.waits == nil:
		r.keep(b.rel) // empty, so nothing is left for a later pass
		return nil
	case errors.Is(err, syscall.EBUSY):
		r.keep(b.rel) // a disk is mounted there: empty is all it can be
		r.waits.mounts = append(r.waits.mounts, at)
		return nil
	}
	return err
}

// untouched reports that the file is as the last sync left it, or at least its content is.
func (e *Engine) untouched(dir *os.Root, name string, it Item) bool {
	f, err := dir.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	id, changed := openedIdentity(f, fi)
	return fi.Size() == it.LocalSize && fi.ModTime().UnixNano() == it.LocalMtime && id == it.LocalInode && it.LocalCtime != 0 && changed == it.LocalCtime ||
		e.sameBytes(f, it.Digest)
}

// unsynced moves the file name in the open folder dir to Unsynced/<workspace folder>/rel, in the
// open sync folder root, and lists it with why. A hidden temp file gets a name a person sees.
func (e *Engine) unsynced(root, dir *os.Root, w Workspace, name, rel, why string) error {
	_, err := e.unsyncedAt(root, dir, w, name, rel, why)
	return err
}

// unsyncedAt is unsynced and says where the file is now, "" if it was not moved.
func (e *Engine) unsyncedAt(root, dir *os.Root, w Workspace, name, rel, why string) (string, error) {
	if err := e.hold(); err != nil {
		return "", err
	}
	return e.toUnsynced(root, w, seenRel(dir, name, rel), why, func(to *os.Root, base string) error { return renameNewTo(dir, name, to, base) })
}

// toUnsynced has put make a file at Unsynced/<workspace folder>/rel, or at the next free name there,
// in the open sync folder root, and lists it with why. put never replaces one (fs.ErrExist). It says where
// the file is, also when it could not be listed.
func (e *Engine) toUnsynced(root *os.Root, w Workspace, rel, why string, put func(to *os.Root, base string) error) (string, error) {
	dst := path.Join(Unsynced, w.Dir, rel)
	to, err := e.openUnsynced(root, path.Dir(dst))
	if err != nil {
		return "", err
	}
	defer to.Close()
	base := path.Base(dst)
	stem, ext := splitName(base)
	for i := 2; ; i++ {
		if err := put(to, base); errors.Is(err, fs.ErrExist) {
			base = fitName(stem, fmt.Sprintf(" (%d)", i), ext)
		} else if err != nil {
			return "", err
		} else {
			at := path.Join(path.Dir(dst), base)
			return at, e.DB.AddIssue(w.ID, at, "unsynced", why)
		}
	}
}

// openUnsynced makes and opens the folder rel, which is in Unsynced/, one name after the other from the
// open sync folder root: a link in the place of one would lead out of it.
func (e *Engine) openUnsynced(root *os.Root, rel string) (*os.Root, error) {
	// What goes there is listed for the sync folder at its path.
	if a, err := root.Stat("."); err != nil {
		return nil, err
	} else if b, err := os.Lstat(e.Root); err != nil || !os.SameFile(a, b) {
		return nil, errAway
	}
	to, err := root.OpenRoot(".")
	for _, name := range strings.Split(rel, "/") {
		if err != nil {
			return nil, err
		}
		in := to
		if err = in.Mkdir(name, 0o700); err == nil || errors.Is(err, fs.ErrExist) {
			to, err = enter(in, name)
		}
		if errors.Is(err, errLinked) || errors.Is(err, errNoFolder) {
			err = fmt.Errorf("%s is a link or a file, so nothing can be kept in it. Move it away: %w", filepath.Join(in.Name(), name), err)
		}
		in.Close()
	}
	return to, err
}

// putBack returns an aside in the open folder dir to its real name, never replacing what is there.
func putBack(dir *os.Root, aside, name string) error {
	if _, err := dir.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(fs.ErrExist, err)
	}
	if testBeforePutBack != nil {
		testBeforePutBack()
	}
	return renameNewTo(dir, aside, dir, name)
}

// errElsewhere is an aside whose own folder is away: its record stays.
var errElsewhere = errors.New("is its disk connected?")

func (e *Engine) elsewhere(w Workspace, r string) error {
	return fmt.Errorf("%s is in a folder that is not there, or another one is in its place; %w Nothing syncs for this workspace until it is back. If it is not coming back, create a folder named %s in %s", filepath.Join(e.dir(w), filepath.FromSlash(r)), errElsewhere, rootGone, e.Root)
}

// recoverAsides puts back what a crash left moved aside: at its own path if that is free (the
// interrupted evict runs again if it is still due), else in Unsynced/ under its own name. One
// it cannot reach (its folder linked away), that is no file now, or that this disk cannot give
// its free path back safely (held) keeps its record and is no error here; forget reports it. While the sync root
// is not the one it was left in (rootHere), every record stays and that is an error. So does one
// not found while the workspace folder, or a folder it was in, is not the synced one, as when
// another took its place; one that cannot be told apart from it keeps the record too, with a
// note. With only, which is for when the records go next, those folders are
// not looked in at all.
func (e *Engine) recoverAsides(w Workspace, only bool) error {
	if asides, err := e.DB.Asides(w.ID); err != nil || len(asides) == 0 {
		return err
	}
	root, dir, err := e.openFolder(w)
	defer func() { closeAll(root, dir) }()
	if errors.Is(err, errLinked) || errors.Is(err, errNoFolder) {
		return nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return e.recoverIn(root, dir, w, only)
}

// recoverIn is recoverAsides in the open sync folder root and workspace folder dir; nil is a
// missing one.
func (e *Engine) recoverIn(root, dir *os.Root, w Workspace, only bool) error {
	asides, err := e.DB.Asides(w.ID)
	if err != nil || len(asides) == 0 {
		return err
	}
	if err := e.hold(); err != nil {
		return err
	}
	defer e.unmarkRoot(root)
	gone := isGone(root)
	only = only && !gone
	made := false // dir was made here where the synced one was missing, which it still is
	if id := e.DB.Get(madeKey(w.ID)); dir != nil && certain(id) {
		if made, err = is(dir, id); err != nil {
			return err
		}
	}
	sure, other := false, false // dir is the synced folder, so what is not in it is gone, or another one
	if want := e.DB.Get(folderKey(w.ID)); !gone && dir != nil && !made && certain(want) {
		if sure, err = is(dir, want); err != nil {
			return err
		}
		other = !sure
		for _, r := range asides {
			if only && other {
				return e.elsewhere(w, r)
			}
		}
	}
	var away error
	for ar, r := range asides {
		here := func() bool { return sure || !other && e.rootHere(root, dir, w, ar) }
		if only && !here() {
			away = e.elsewhere(w, r)
		} else if err := e.recoverAside(root, dir, w, ar, r, only, gone, made, sure, here); errors.Is(err, errElsewhere) {
			away = err // the others may still go back
		} else if err != nil {
			return err
		}
	}
	return away
}

func (e *Engine) recoverAside(root, dir *os.Root, w Workspace, ar, r string, only, gone, made, sure bool, here func() bool) error {
	err, other := fs.ErrNotExist, false // a folder above the aside is another one than was synced
	// The last folder there on the way to the aside is known to be the synced one. Only then does
	// a missing aside say that it is gone.
	known := sure || dir == nil
	var in *os.Root // the folder the aside is in, beside its real path
	if dir != nil {
		in, err = down(dir, path.Dir(ar), func(sub *os.Root, rel string) error {
			it, err := e.DB.ItemAt(w.ID, rel)
			if err != nil || gone || made {
				return err
			}
			if known = false; !syncedFolder(it) || !certain(syncedID(it)) {
				return nil
			}
			if known, err = is(sub, syncedID(it)); err != nil || known {
				return err
			}
			if other = true; only {
				return e.elsewhere(w, r)
			}
			return nil
		})
	}
	defer func() { closeAll(in) }()
	if errors.Is(err, errLinked) || errors.Is(err, errNoFolder) {
		return nil
	}
	if testBeforeRecover != nil {
		testBeforeRecover()
	}
	var fi fs.FileInfo
	if err == nil {
		fi, err = in.Lstat(path.Base(ar))
	}
	switch {
	case errors.Is(err, fs.ErrNotExist): // removed before the crash, or never moved
		// Asked after it was not found, so a disk pulled just before counts too.
		if other || !here() {
			return e.elsewhere(w, r)
		}
		if in == nil || made || !known {
			if only {
				return e.elsewhere(w, r) // its record is all that leads to it
			}
			// A wipe waits for a folder that is not there (absent), and so does this copy in it.
			if e.DB.Get(wipeKey) == wipeConfirmed {
				if it, err := e.DB.ItemAt(w.ID, r); err != nil || it != nil {
					return err
				}
			}
			// Its folder was deleted, is on a disk that is away, or was moved with no link left, or its disk
			// names no folder for certain and another may be in its place: say what the aside is. The
			// record stays for when the folder is back, and holds up nothing.
			issues, err := e.DB.Issues()
			if err == nil && !slices.ContainsFunc(issues, func(i Issue) bool { return i.Workspace == w.ID && i.Detail == asideGoneWhy(ar) }) {
				err = e.DB.AddIssue(w.ID, path.Join(w.Dir, r), "unsynced", asideGoneWhy(ar))
			}
			if err != nil || !gone {
				return err
			}
		}
	case errors.Is(err, errSwapped):
		return e.elsewhere(w, r)
	case err != nil:
		return err
	case !fi.Mode().IsRegular():
		return nil
	case !gone && !known && !e.sameAside(w, ar, fileID(in, path.Base(ar)), !other && here()):
		return e.elsewhere(w, r) // a copy of the one left aside, which can hold a newer edit
	case e.wasReplaced(root, in, w, ar, r):
	case e.hold() == nil && putBack(in, path.Base(ar), path.Base(r)) == nil:
		e.warn("%s was put back after an interrupted removal", r)
		err = e.DB.DropIssue(w.ID, path.Join(w.Dir, r), asideGoneWhy(ar))
	default:
		// With r free it is held instead: moved away, r would look deleted here.
		if err := e.keepAside(root, in, w, path.Base(ar), r, neverWhy, afterACrash, !free(in, path.Base(r))); errors.Is(err, errNoSafeMove) {
			return nil
		} else if err != nil {
			return err
		}
		err = e.DB.DropIssue(w.ID, path.Join(w.Dir, r), asideGoneWhy(ar))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return e.DB.DropAside(w.ID, ar)
}

// wasReplaced removes the aside at ar in the open folder in if it is still the synced copy that a
// download replaced, and the download, or whatever came after it, is at r or recorded there.
func (e *Engine) wasReplaced(root, in *os.Root, w Workspace, ar, r string) bool {
	digest := e.DB.Get(replacedKey(w.ID, ar))
	if digest == "" {
		return false
	}
	if _, err := in.Lstat(path.Base(r)); err != nil {
		if it, err := e.DB.ItemAt(w.ID, r); err != nil || it == nil || it.Digest == digest {
			return false
		}
	}
	same, err := (&remover{e: e, w: w, root: root}).discard(in, path.Base(ar), r, digest, neverWhy)
	return same && err == nil
}

// sameAside reports that the file with this ID is the one recorded at ar, wherever its folder is now.
// Where the disk names no file for certain, here has to do.
func (e *Engine) sameAside(w Workspace, ar, id string, here bool) bool {
	if want := e.DB.asideID(w.ID, ar); certain(want) && certain(id) {
		return id == want
	}
	return here
}

// asideGoneWhy is the note about the aside at ar while its folder is not there for certain.
func asideGoneWhy(ar string) string {
	return "its folder is gone or another one is in its place; if you moved it, this file is in it as " + path.Base(ar)
}

const (
	// rootMark is a file in the sync root with a random ID, there while an aside is recorded.
	// The record names the ID, so another folder at the root's path (an empty mount point, its
	// disk pulled; one made again) is not taken for the root the aside is in.
	rootMark = ".kydrive-root"
	// rootGone is a folder a person makes in the sync root to say that what is waited for, the old
	// root or a folder in it, is not coming back.
	rootGone = "kydrive-gone"
)

// testBeforeRecover, set only by tests, runs before each aside is looked for (a disk pulled).
var testBeforeRecover func()

// rootID reads the mark of the open sync folder, "" without one.
func rootID(root *os.Root) string {
	if root == nil {
		return ""
	}
	if fi, err := root.Lstat(rootMark); err != nil || !fi.Mode().IsRegular() || fi.Size() > 64 {
		return ""
	}
	b, _ := root.ReadFile(rootMark)
	return string(b)
}

// markRoot returns the ID of the open sync folder, marking it first if need be, or "" if it cannot be marked.
func markRoot(root *os.Root) string {
	if id := rootID(root); id != "" {
		return id
	}
	id := crand.Text()
	root.Remove(rootMark) // one a crash left empty
	f, err := root.OpenFile(rootMark, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ""
	}
	_, err = f.WriteString(id)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		root.Remove(rootMark)
		return ""
	}
	return id
}

// unmarkRoot removes the mark, and what a person said (unsay), once no aside is recorded for any workspace.
func (e *Engine) unmarkRoot(root *os.Root) {
	if n, err := e.DB.asideCount(); root == nil || err != nil || n > 0 {
		return
	}
	root.Remove(rootMark)
	e.unsay(root)
}

// unsay removes what a person said (rootGone) once no workspace folder is away, no workspace that goes
// has copies and no aside is recorded: it must not count for a folder that goes later.
func (e *Engine) unsay(root *os.Root) {
	if n, err := e.DB.asideCount(); err != nil || n > 0 || !isGone(root) {
		return
	}
	ws, err := e.DB.Bindings()
	leaving, lerr := e.DB.Leaving()
	if err != nil || lerr != nil {
		return
	}
	for _, w := range ws {
		in, dir, err := e.openFolder(w)
		away, err := e.away(w, in, dir, err)
		_, lost := e.DB.lostMark(w.ID)
		if err == nil && (lost || slices.ContainsFunc(leaving, func(l Workspace) bool { return l.ID == w.ID })) {
			away, err = e.hasCopies(w) // a folder in it can be
		}
		if closeAll(in, dir); err != nil || away {
			return // it answers for that one too
		}
	}
	root.Remove(rootGone) // only while empty
}

// settled is unsay in the sync folder that is there now.
func (e *Engine) settled() {
	if root, dir, _ := e.openFolder(Workspace{Dir: Unsynced}); root != nil {
		e.unsay(root)
		closeAll(root, dir)
	}
}

// isGone reports that a person said the old sync folder is not coming back.
func isGone(root *os.Root) bool {
	if root == nil {
		return false
	}
	fi, err := root.Lstat(rootGone)
	return err == nil && fi.IsDir()
}

// rootHere reports that the sync root is the one the aside at ar was left in, or that a person
// said that one is gone. Without an ID in the record the workspace folder has to do.
func (e *Engine) rootHere(root, dir *os.Root, w Workspace, ar string) bool {
	if isGone(root) {
		return true
	}
	if id := e.DB.asideRoot(w.ID, ar); id != "" {
		return rootID(root) == id
	}
	return dir != nil
}

// syncedFolder reports that it is the record of a folder a pass found.
func syncedFolder(it *Item) bool { return it != nil && it.Kind == "folder" && it.State == "synced" }

// syncedID is the folderID of the folder in it.
func syncedID(it *Item) string { return folderID(it.LocalInode, it.LocalCtime) }
