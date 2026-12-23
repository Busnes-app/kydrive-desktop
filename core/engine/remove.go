package engine

import (
	crand "crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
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

// makeRoot is replaced only by tests, for a sync folder whose disk is away.
var makeRoot = os.MkdirAll

// errNoRoot is the sync folder away with what is to be removed from it.
var errNoRoot = errors.New("the sync folder is not there, as when its disk is disconnected; the synced files in it are removed when it is back")

// rootAway is errNoRoot while the sync folder is away with synced copies of w. One that can be made
// again, as a pass does, was deleted here, copies and all: a disk that is away leaves no place to
// make it in. (Where a disk is mounted at a folder of this user's, it does: that is not told apart.)
func (e *Engine) rootAway(w Workspace) error {
	if fi, err := os.Lstat(e.Root); err == nil && fi.IsDir() {
		return nil
	} else if copies, cerr := e.hasCopies(w); cerr != nil || !copies {
		return cerr
	} else if !errors.Is(err, fs.ErrNotExist) || makeRoot(e.Root, 0o755) != nil {
		return errNoRoot
	}
	return nil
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

// is reports that the open folder is the one with this ID.
func is(dir *os.Root, id string) (bool, error) {
	n, born, err := opened(dir)
	return err == nil && folderID(n, born) == id, err
}

// remover takes one folder or file of a workspace away: synced, unchanged copies are deleted if
// mayDelete(facts) says so, all else moves to Unsynced/.
type remover struct {
	e      *Engine
	w      Workspace
	root   *os.Root // the sync folder
	facts  deleteFacts
	why    string              // for what goes to Unsynced/
	asides map[string]string   // recorded ones that could not be put back
	whole  bool                // an evict of the whole workspace
	waits  *WipeWaits          // of a wipe: the folders it leaves. nil is an evict
	been   []beenIn            // each before those in it
	attrs  map[string][]string // by folder: its AppleDouble files, which go after the rest
	kept   map[string]bool     // folders that hold something that stays
}

// beenIn is a folder whose files are gone.
type beenIn struct {
	rel string
	fi  fs.FileInfo
}

// keep marks the folder at rel, and each above it, as not empty.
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
	r.been = append(r.been, beenIn{rel, fi})
	names, failed := namesIn(dir)
	if failed != nil {
		r.keep(rel)
	}
	for _, name := range names {
		if err := r.e.canceled(); err != nil {
			return err
		}
		if doubleIn(dir, name) {
			if r.attrs == nil {
				r.attrs = map[string][]string{}
			}
			r.attrs[rel] = append(r.attrs[rel], name)
			continue
		}
		if err := r.entry(dir, name, path.Join(rel, name)); err != nil {
			r.keep(rel)
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// doubleIn is appleDouble for name in the open folder dir.
func doubleIn(dir *os.Root, name string) bool {
	of := attributed(name)
	if of == "" {
		return false
	}
	if _, err := dir.Lstat(of); err != nil {
		return false
	}
	return regularIn(dir, name, isAttributes)
}

// leftAlone takes away the AppleDouble files in the open folder dir, at rel, whose file or folder
// is gone. macOS removes them with it on the disks that need them; one left alone (copied to
// another kind of disk) goes as any file. That can leave another alone (._._name), so it goes on
// until none goes. The others stay with their file, with its tags.
func (r *remover) leftAlone(dir *os.Root, rel string) error {
	var failed error
	for left, n := r.attrs[rel], -1; len(left) != n; {
		n = len(left)
		left = slices.DeleteFunc(left, func(name string) bool {
			if _, err := dir.Lstat(attributed(name)); !errors.Is(err, fs.ErrNotExist) {
				return false
			}
			if err := r.entry(dir, name, path.Join(rel, name)); err != nil {
				r.keep(rel)
				failed = errors.Join(failed, err)
			}
			return true
		})
	}
	return failed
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
			r.keep(path.Dir(rel))
			return nil
		}
	} else if !fi.IsDir() || isLink(fi) {
		return r.file(dir, name, rel, fi)
	} else if sub, err = enter(dir, name); err != nil {
		return err
	} else if other, err := r.other(sub, rel); err != nil || other {
		sub.Close()
		if other {
			r.e.warn("%s was left as it is: it is not the folder that was synced", path.Join(r.w.Dir, rel))
			r.keep(path.Dir(rel))
		}
		return err
	}
	defer sub.Close()
	return r.folder(sub, rel)
}

// other reports, when the whole workspace goes, that the open folder sub at rel is another one than
// was synced there. One without a recorded ID is taken for the synced one: what is deleted in it
// has the synced content. In a removal of the server's, unanswered has looked.
func (r *remover) other(sub *os.Root, rel string) (bool, error) {
	if !r.whole {
		return false, nil
	}
	want := r.e.folderOf(r.w)
	if rel != "" {
		it, err := r.e.DB.ItemAt(r.w.ID, rel)
		if err != nil || !syncedFolder(it) {
			return false, err
		}
		want = syncedID(it)
	}
	if want == "" {
		return false, nil
	}
	ok, err := is(sub, want)
	return err == nil && !ok, err
}

// file takes away the file name in the open folder dir, at rel.
func (r *remover) file(dir *os.Root, name, rel string, fi fs.FileInfo) error {
	e, w := r.e, r.w
	if r.waits != nil && (isLink(fi) || fi.Mode().IsRegular() && aliasIn(dir, name)) {
		return errLink(filepath.Join(dir.Name(), name))
	}
	for ar := range r.asides {
		if ar == rel || rel == "" || strings.HasPrefix(ar, rel+"/") {
			r.keep(path.Dir(rel))
			return nil // what stands between an aside and its record stays (forget says so)
		}
	}
	if strings.HasPrefix(name, ".kydrive-") && strings.HasSuffix(name, ".tmp") || osJunk(name) {
		return dir.Remove(name)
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
	aside := fmt.Sprintf("%s%d", asidePrefix, time.Now().UnixNano())
	ar := path.Join(path.Dir(rel), aside)
	// Without a mark (a full disk) the removal goes on: it may be what frees the space.
	if err := e.DB.PutAside(w.ID, ar, rel, markRoot(r.root)); err != nil {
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
	if e.same(dir, aside, it.Digest) {
		err = dir.Remove(aside)
	} else if err = r.unsynced(dir, aside, rel, why); err != nil && putBack(dir, aside, name) == nil {
		// Not kept: back under its own name, where the user left it.
		return errors.Join(err, e.DB.DropAside(w.ID, ar))
	}
	if err != nil {
		return err
	}
	return errors.Join(e.DB.DropTree(w.ID, rel), e.DB.DropAside(w.ID, ar))
}

func (r *remover) unsynced(dir *os.Root, name, rel, why string) error {
	if err := r.e.unsynced(r.root, dir, r.w, name, rel, why); err != nil {
		return err
	}
	return r.e.DB.DropTree(r.w.ID, rel)
}

// testBeforeSweep, set only by tests, runs once the files are gone, before their folders are.
var testBeforeSweep func()

// errLate is a file that came into a folder after a removal went through it.
var errLate = errors.New("something was saved there while its files were being removed; the rest goes later")

// sweep removes the folders in the open folder top, the first one gone through, that are empty
// now, each after those in it and with what is left alone in it. The removal is not done while
// one cannot go.
func (r *remover) sweep(top *os.Root) error {
	if testBeforeSweep != nil {
		testBeforeSweep()
	}
	if len(r.been) == 0 {
		return nil // not even the first could be looked at, which folder has said
	}
	var failed error
	for i, b := range slices.Backward(r.been) {
		if err := r.e.canceled(); err != nil {
			return err
		}
		below := "."
		if i > 0 {
			below = strings.TrimPrefix(b.rel, r.been[0].rel+"/")
		}
		if len(r.attrs[b.rel]) > 0 {
			in, err := down(top, below, nil)
			if err == nil {
				if now, serr := in.Stat("."); serr != nil || !os.SameFile(now, b.fi) {
					err = errors.Join(fmt.Errorf("%s: %w", in.Name(), errSwapped), serr)
				} else {
					err = r.leftAlone(in, b.rel)
				}
				in.Close()
			}
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				r.keep(b.rel)
				failed = errors.Join(failed, err)
			}
		}
		if i == 0 || r.kept[b.rel] {
			continue // the caller removes the first
		}
		in, err := down(top, path.Dir(below), nil)
		if err == nil {
			err = r.drop(in, path.Base(b.rel), b)
			in.Close()
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			r.keep(path.Dir(b.rel))
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// dropFolder is replaced only by tests, for a folder a disk is mounted at.
var dropFolder = removeFolder

// drop removes the folder name in the open folder in, if it is the one gone through and empty.
func (r *remover) drop(in *os.Root, name string, b beenIn) error {
	at := filepath.Join(in.Name(), name)
	if now, err := in.Lstat(name); err != nil {
		return err
	} else if !os.SameFile(now, b.fi) {
		return fmt.Errorf("%s: %w", at, errSwapped)
	}
	err := dropFolder(in, name)
	if err == nil {
		return nil
	}
	sub, oerr := enter(in, name)
	if oerr != nil {
		return errors.Join(err, oerr)
	}
	defer sub.Close()
	switch names, lerr := namesIn(sub); {
	case lerr != nil:
		return errors.Join(err, lerr)
	case len(names) > 0 && r.waits == nil:
		return fmt.Errorf("still there: %s", filepath.Join(at, strings.Join(names, ", ")))
	case len(names) > 0:
		return fmt.Errorf("%s: %w", at, errLate)
	case errors.Is(err, syscall.EBUSY) && r.waits == nil && b.rel == "":
		return nil
	case errors.Is(err, syscall.EBUSY) && r.waits != nil:
		r.keep(path.Dir(b.rel)) // a disk is mounted there: empty is all it can be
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

// same reports that the file name is a regular one with the content of digest.
func (e *Engine) same(dir *os.Root, name, digest string) bool {
	if fi, err := dir.Lstat(name); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, err := dir.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	return e.sameBytes(f, digest)
}

// unsynced moves the file name in the open folder dir to Unsynced/<workspace folder>/rel, in the
// open sync folder root, and lists it with why.
func (e *Engine) unsynced(root, dir *os.Root, w Workspace, name, rel, why string) error {
	// Unsynced/ is made by its path: not in another folder that has the sync folder's place.
	here := func() error {
		if a, err := root.Stat("."); err != nil {
			return err
		} else if b, err := os.Lstat(e.Root); err != nil || !os.SameFile(a, b) {
			return errAway
		}
		return nil
	}
	if err := here(); err != nil {
		return err
	}
	dst := path.Join(Unsynced, w.Dir, rel)
	p := filepath.Join(e.Root, filepath.FromSlash(dst))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	to, err := os.OpenRoot(filepath.Dir(p))
	if err != nil {
		return err
	}
	defer to.Close()
	if err := here(); err != nil {
		return err // it may be the other folder that is open now
	}
	for {
		p, err := freePath(p)
		if err != nil {
			return err
		}
		if err := renameNewTo(dir, name, to, filepath.Base(p)); errors.Is(err, fs.ErrExist) {
			continue // taken since freePath looked
		} else if err != nil {
			return err
		}
		return e.DB.AddIssue(w.ID, path.Join(path.Dir(dst), filepath.Base(p)), "unsynced", why)
	}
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
	return fmt.Errorf("the sync folder %s is not the one that holds %s; %w Nothing syncs for this workspace until it is back. If it is not coming back, create a folder named %s in %s", e.Root, path.Join(w.Dir, r), errElsewhere, rootGone, e.Root)
}

// recoverAsides puts back what a crash left moved aside: at its own path if that is free (the
// interrupted evict runs again if it is still due), else in Unsynced/ under its own name. One
// it cannot reach (its folder linked away), that is no file now, or that this disk cannot move
// safely (held) keeps its record and is no error here; forget reports it. While the sync root
// is not the one it was left in (rootHere), every record stays and that is an error. So does one
// not found while the workspace folder, or a folder it was in, is not the synced one, as when
// another took its place. With only, which is for when the records go next, those folders are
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
	defer e.unmarkRoot(root)
	gone := isGone(root)
	only = only && !gone
	sure, other := false, false // dir is the synced folder, so what is not in it is gone, or another one
	if want := e.DB.Get(folderKey(w.ID)); !gone && dir != nil && certain(want) {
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
		} else if err := e.recoverAside(root, dir, w, ar, r, only, gone, here); errors.Is(err, errElsewhere) {
			away = err // the others may still go back
		} else if err != nil {
			return err
		}
	}
	return away
}

func (e *Engine) recoverAside(root, dir *os.Root, w Workspace, ar, r string, only, gone bool, here func() bool) error {
	err, other := fs.ErrNotExist, false // a folder above the aside is another one than was synced
	var in *os.Root                     // the folder the aside is in, beside its real path
	if dir != nil {
		in, err = down(dir, path.Dir(ar), func(sub *os.Root, rel string) error {
			it, err := e.DB.ItemAt(w.ID, rel)
			if err != nil || gone || !syncedFolder(it) || !certain(syncedID(it)) {
				return err
			}
			if ok, err := is(sub, syncedID(it)); err != nil || ok {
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
		if in == nil {
			// Its folder was deleted, or moved with no link left: say what the aside is.
			if err := e.DB.AddIssue(w.ID, path.Join(w.Dir, r), "unsynced", "its folder is gone; if you moved it, this file is in it as "+path.Base(ar)); err != nil {
				return err
			}
		}
	case errors.Is(err, errSwapped):
		return e.elsewhere(w, r)
	case err != nil:
		return err
	case !fi.Mode().IsRegular():
		return nil
	case putBack(in, path.Base(ar), path.Base(r)) == nil:
		e.warn("%s was put back after an interrupted removal", r)
	default:
		if err := e.unsynced(root, in, w, path.Base(ar), r, neverWhy); errors.Is(err, errNoSafeMove) {
			return nil
		} else if err != nil {
			return err
		}
		e.warn("%s, interrupted while being removed, was kept in %s", r, Unsynced)
	}
	return e.DB.DropAside(w.ID, ar)
}

const (
	// rootMark is a file in the sync root with a random ID, there while an aside is recorded.
	// The record names the ID, so another folder at the root's path (an empty mount point, its
	// disk pulled; one made again) is not taken for the root the aside is in.
	rootMark = ".kydrive-root"
	// rootGone is a folder a person makes in the sync root to say that the old one is not
	// coming back.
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

// unmarkRoot removes the mark, and what a person said of the old root, once no aside is
// recorded for any workspace.
func (e *Engine) unmarkRoot(root *os.Root) {
	if n, err := e.DB.asideCount(); root == nil || err != nil || n > 0 {
		return
	}
	root.Remove(rootMark)
	if isGone(root) {
		root.Remove(rootGone) // only while empty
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
