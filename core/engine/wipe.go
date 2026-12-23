package engine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

// errUnknown: whether a folder is the one that was synced cannot be told for certain.
var errUnknown = errors.New("this folder can't be recognised for certain")

// errLink is a link in the place of what a wipe is to remove.
func errLink(p string) error {
	return fmt.Errorf("%s is a link; restore the folder or remove the link before the wipe can finish", p)
}

// openSynced opens the sync folder and in it the folder of w, and fails unless that is the one
// its files were synced in: errAway for none or another one, errUnknown when that cannot be told.
// It never records which folder that is; only a pass does. Until the first pass has found every
// item, that is the folder the pass made itself (madeKey).
func (e *Engine) openSynced(w Workspace) (root, dir *os.Root, err error) {
	defer func() {
		if err != nil {
			closeAll(root, dir)
			root, dir = nil, nil
		}
	}()
	want := e.DB.Get(folderKey(w.ID))
	if want == "" {
		want = e.DB.Get(madeKey(w.ID))
	}
	if want == "" {
		return nil, nil, errUnknown
	}
	if root, err = os.OpenRoot(e.Root); err != nil {
		return nil, nil, errAway
	}
	fi, err := root.Lstat(w.Dir)
	if err == nil && isLink(fi) {
		return root, nil, errLink(e.dir(w))
	} else if err != nil || !fi.IsDir() {
		return root, nil, errAway
	}
	if dir, err = root.OpenRoot(w.Dir); err != nil {
		return root, nil, errAway
	}
	id, born, err := opened(dir)
	if err != nil {
		return root, dir, errAway
	}
	switch got := folderID(id, born); {
	case !certain(got) || !certain(want):
		return root, dir, errUnknown
	case got != want:
		return root, dir, errAway
	}
	return root, dir, nil
}

// certain reports whether a folderID can tell a folder from every other. One without the time it
// was made cannot: two disks can use the same number.
func certain(id string) bool { return id != "" && !strings.HasSuffix(id, "-0") }

func isLink(fi fs.FileInfo) bool { return fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 }

func closeAll(rs ...*os.Root) {
	for _, r := range rs {
		if r != nil {
			r.Close()
		}
	}
}

// synced is openSynced for the answer alone.
func (e *Engine) synced(w Workspace) error {
	root, dir, err := e.openSynced(w)
	closeAll(root, dir)
	return err
}

// wipe removes the synced files of w from the folder they were synced in, and moves what never
// uploaded to Unsynced/. All that it removes it reaches through that folder, opened once and
// checked by its ID, so another folder that takes its place meanwhile is not touched.
func (e *Engine) wipe(w Workspace) error {
	if err := e.synced(w); err != nil {
		return err
	}
	if err := e.recoverAsides(w); err != nil {
		return err
	}
	asides, err := e.DB.Asides(w.ID)
	if err != nil {
		return err
	}
	// Until it ends, a fresh snapshot restores what this wipe removed, even after a crash.
	w.Cursor = -1
	if err := e.DB.PutWorkspace(w); err != nil {
		return err
	}
	root, dir, err := e.openSynced(w)
	if err != nil {
		return err
	}
	defer func() { closeAll(root, dir) }()
	defer func() {
		if n, err := e.DB.asideCount(); err == nil && n == 0 {
			root.Remove(rootMark)
		}
		e.unmarkRoot()
	}()
	r := &wiper{e: e, w: w, root: root, asides: asides}
	if err := r.folder(dir, ""); err != nil {
		return err
	}
	if len(asides) > 0 {
		return nil // the folder is still needed (forget says so)
	}
	// All that was synced there is gone. That goes on record before the folder goes, so a crash
	// in between leaves nothing to wait for.
	if err := e.DB.Emptied(w.ID); err != nil {
		return err
	}
	here, err := dir.Stat(".")
	dir.Close() // Windows removes no open one
	dir = nil
	if now, lerr := root.Lstat(w.Dir); err == nil && lerr == nil && os.SameFile(here, now) {
		root.Remove(w.Dir) // only while empty
	}
	return nil
}

// wiper is one wipe of one workspace folder.
type wiper struct {
	e      *Engine
	w      Workspace
	root   *os.Root          // the sync folder
	asides map[string]string // recorded ones that recoverAsides could not put back
}

// folder wipes the open folder dir, at rel in the workspace folder. What cannot go (open
// elsewhere, no permission) does not keep the rest.
func (r *wiper) folder(dir *os.Root, rel string) error {
	f, err := dir.Open(".")
	if err != nil {
		return err
	}
	found, err := f.ReadDir(-1)
	f.Close()
	failed := err
	for _, d := range found {
		if err := r.e.canceled(); err != nil {
			return err
		}
		name, at := d.Name(), path.Join(rel, d.Name())
		fi, err := dir.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err == nil && !fi.IsDir() {
			err = r.file(dir, name, at, fi)
		} else if err == nil {
			err = r.below(dir, name, at)
		}
		failed = errors.Join(failed, err)
	}
	return failed
}

// below wipes the folder name in dir, and removes it if it is empty then. Another folder in the
// place of a synced one, such as an empty mount point or another disk, keeps what is in it.
func (r *wiper) below(dir *os.Root, name, rel string) error {
	it, err := r.e.DB.ItemAt(r.w.ID, rel)
	if err != nil {
		return err
	}
	sub, err := dir.OpenRoot(name)
	if err != nil {
		return err
	}
	defer func() { closeAll(sub) }()
	if it != nil && it.Kind == "folder" && it.State == "synced" {
		id, born, err := opened(sub)
		if err != nil {
			return err
		}
		if id == 0 || born == 0 || id != it.LocalInode || born != it.LocalCtime {
			r.e.warn("%s: this folder is not certain to be the one that was synced, so its files were not removed. Delete them yourself", sub.Name())
			return nil
		}
	}
	if err := r.folder(sub, rel); err != nil {
		return err
	}
	sub.Close() // Windows removes no open one
	sub = nil
	dir.Remove(name)
	return nil
}

// file is evictFile for a wipe, within the open folder dir.
func (r *wiper) file(dir *os.Root, name, rel string, fi fs.FileInfo) error {
	e, w := r.e, r.w
	if isLink(fi) || fi.Mode().IsRegular() && aliasIn(dir, name) {
		return errLink(filepath.Join(dir.Name(), name))
	}
	for ar := range r.asides {
		if ar == rel || strings.HasPrefix(ar, rel+"/") {
			return nil // what stands between an aside and its record stays (forget says so)
		}
	}
	if strings.HasPrefix(name, ".kydrive-") && strings.HasSuffix(name, ".tmp") || osJunk(name) {
		return dir.Remove(name)
	}
	it, err := e.DB.ItemAt(w.ID, rel)
	if err != nil {
		return err
	}
	facts := deleteFacts{Cause: causeWipe, Wipe: e.DB.Get(wipeKey) == wipeConfirmed, HeadBack: it != nil && it.HeadBack}
	if !mayDelete(facts) || it == nil || it.State != "synced" || !fi.Mode().IsRegular() || !r.untouched(dir, name, *it) {
		return r.unsynced(dir, name, rel)
	}
	// Aside first, its real path recorded before: see evictFile.
	aside := fmt.Sprintf("%s%d", asidePrefix, time.Now().UnixNano())
	ar := path.Join(path.Dir(rel), aside)
	mark := e.markRoot()
	if b, err := r.root.ReadFile(rootMark); mark != "" && (err != nil || string(b) != mark) {
		return errAway
	}
	if err := e.DB.PutAside(w.ID, ar, rel, mark); err != nil {
		return err
	}
	if err := dir.Rename(name, aside); err != nil {
		return errors.Join(err, e.DB.DropAside(w.ID, ar))
	}
	if testAfterAside != nil {
		testAfterAside()
	}
	if r.same(dir, aside, it.Digest) {
		err = dir.Remove(aside)
	} else if err = r.unsynced(dir, aside, rel); err != nil && renameNewIn(dir, aside, name) == nil {
		// Not kept: back under its own name, where the user left it.
		return errors.Join(err, e.DB.DropAside(w.ID, ar))
	}
	if err != nil {
		return err
	}
	return errors.Join(e.DB.DropTree(w.ID, rel), e.DB.DropAside(w.ID, ar))
}

// untouched reports that the file is as the last sync left it, or at least its content is.
func (r *wiper) untouched(dir *os.Root, name string, it Item) bool {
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
		r.e.sameBytes(f, it.Digest)
}

// same reports that the file name is a regular one with the content of digest.
func (r *wiper) same(dir *os.Root, name, digest string) bool {
	if fi, err := dir.Lstat(name); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, err := dir.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	return r.e.sameBytes(f, digest)
}

// unsynced moves the file name to Unsynced/ under rel, and forgets its record.
func (r *wiper) unsynced(dir *os.Root, name, rel string) error {
	// Unsynced/ is found by its path: not in another folder that has the sync folder's place.
	if a, err := r.root.Stat("."); err != nil {
		return err
	} else if b, err := os.Stat(r.e.Root); err != nil || !os.SameFile(a, b) {
		return errAway
	}
	if err := r.e.keepUnsynced(r.w, rel, neverWhy, func(dst string) error { return renameNewFrom(dir, name, dst) }); err != nil {
		return err
	}
	return r.e.DB.DropTree(r.w.ID, rel)
}

func aliasIn(dir *os.Root, name string) bool {
	if !aliases {
		return false
	}
	f, err := dir.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	return isAlias(f)
}

// isAlias reports a Finder alias: a bookmark file, which starts "book\0\0\0\0mark".
func isAlias(f io.Reader) bool {
	b := make([]byte, 12)
	_, err := io.ReadFull(f, b)
	return err == nil && string(b) == "book\x00\x00\x00\x00mark"
}

// WipeWaits is a wipe that leaves folders as they are.
type WipeWaits struct {
	Folders []string // not the folders that were synced, as when a disk is disconnected; the wipe goes on when they are back
	Unsure  []string // it cannot be told whether they are
}

func (w *WipeWaits) Error() string {
	var s []string
	if len(w.Folders) > 0 {
		s = append(s, fmt.Sprintf("The synced files in %s are to be removed from this computer, but that is not the folder %s synced, as when a disk is disconnected. They are removed when it is back; nothing there now is touched", strings.Join(w.Folders, " and "), brand.Name))
	}
	for _, p := range w.Unsure {
		s = append(s, p+": this folder can't be recognised for certain, so its files were not removed. Delete them yourself")
	}
	return strings.Join(s, ". ")
}
