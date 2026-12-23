package engine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

// errUnknown: whether a folder is the one that was synced cannot be told for certain.
var errUnknown = errors.New("this folder can't be recognised for certain")

// errLink is a link in the place of a file that a wipe is to remove.
func errLink(p string) error {
	return fmt.Errorf("%s is a link; put the file back there or remove the link before the wipe can finish", p)
}

// openSynced opens the sync folder and in it the folder of w, and fails unless that is the one
// its files were synced in: errAway for none, a link, a file or another one, errUnknown when that cannot
// be told. It never records which folder that is; only a pass does. Until the first pass has found
// every item, that is the folder the pass made itself (madeKey).
func (e *Engine) openSynced(w Workspace) (root, dir *os.Root, err error) {
	want := e.folderOf(w)
	root, dir, err = e.openFolder(w)
	ok := false
	if err == nil {
		ok, err = is(dir, want)
	}
	switch {
	case want == "" && !errors.Is(err, errLinked):
		err = errUnknown
	case err != nil:
		err = errAway
	case !certain(want):
		err = errUnknown
	case !ok:
		err = errAway
	default:
		return root, dir, nil
	}
	closeAll(root, dir)
	return nil, nil, err
}

// folderOf is the ID of the folder w was synced in, "" if none is recorded.
func (e *Engine) folderOf(w Workspace) string {
	if id := e.DB.Get(folderKey(w.ID)); id != "" {
		return id
	}
	return e.DB.Get(madeKey(w.ID))
}

// certain reports whether a folderID can tell a folder from every other. One without the time it
// was made cannot: two disks can use the same number.
func certain(id string) bool { return id != "" && !strings.HasSuffix(id, "-0") }

// synced is openSynced for the answer alone.
func (e *Engine) synced(w Workspace) error {
	root, dir, err := e.openSynced(w)
	closeAll(root, dir)
	return err
}

// enterSynced opens the folder name in the open folder dir, whose record is it. If one was synced
// there and that is another one, as when a disk mounted there is away, or a link or a file, or
// cannot be told, sub is nil and waits names it.
func enterSynced(dir *os.Root, name string, it *Item, waits *WipeWaits) (sub *os.Root, err error) {
	sub, err = enter(dir, name)
	if !syncedFolder(it) || err != nil && !errors.Is(err, errLinked) && !errors.Is(err, errNoFolder) {
		return sub, err
	}
	want, ok, p := syncedID(it), false, filepath.Join(dir.Name(), filepath.FromSlash(name))
	if err == nil {
		if ok, err = is(sub, want); err != nil {
			sub.Close()
			return nil, err
		}
	}
	switch {
	case err == nil && !certain(want):
		waits.Unsure = append(waits.Unsure, p)
	case !ok:
		waits.Folders = append(waits.Folders, p)
	default:
		return sub, nil
	}
	closeAll(sub)
	return nil, nil
}

// waitFor adds the folder of w to waits if err, of openSynced, leaves it to wait for. One that
// was never recorded, with no synced copy in it, is not waited for, nor one this wipe emptied.
func (e *Engine) waitFor(w Workspace, err error, waits *WipeWaits) error {
	switch {
	case errors.Is(err, errAway):
		if e.DB.Get(emptiedKey(w.ID)) == "" {
			waits.Folders = append(waits.Folders, e.dir(w))
		}
	case errors.Is(err, errUnknown):
		if e.DB.Get(folderKey(w.ID)) == "" && e.DB.Get(madeKey(w.ID)) == "" {
			if copies, err := e.hasCopies(w); err != nil || !copies {
				return err
			}
		}
		waits.Unsure = append(waits.Unsure, e.dir(w))
	default:
		return err
	}
	return nil
}

// waits says which folders of w a wipe would leave now. A folder in it that is not there at all
// was deleted or moved here, and is not waited for.
func (e *Engine) waits(w Workspace) (*WipeWaits, error) {
	waits := &WipeWaits{}
	root, dir, err := e.openSynced(w)
	if err != nil {
		return waits, e.waitFor(w, err, waits)
	}
	defer closeAll(root, dir)
	items, err := e.DB.Items(w.ID) // parents first
	if err != nil {
		return waits, err
	}
	var left []string
	for _, it := range items {
		if !syncedFolder(&it) || slices.ContainsFunc(left, func(p string) bool { return strings.HasPrefix(it.Path, p+"/") }) {
			continue
		}
		sub, err := enterSynced(dir, it.Path, &it, waits)
		if closeAll(sub); sub == nil && err == nil {
			left = append(left, it.Path)
		}
	}
	return waits, nil
}

// emptiedKey marks, in config, a workspace folder that a wipe has emptied and removes next, so a
// crash in between leaves nothing to wait for.
func emptiedKey(workspace string) string { return "emptied:" + workspace }

// wipe removes the synced files of w from the folder they were synced in, and moves what never
// uploaded to Unsynced/. What it leaves to wait for is in waits; without an error, the rest is gone.
// Something saved in a folder meanwhile is gone through too, but a program that keeps saving there
// does not keep the wipe busy: the next one goes on.
func (e *Engine) wipe(w Workspace) (waits *WipeWaits, err error) {
	for range 3 {
		if waits, err = e.wipeOnce(w); !errors.Is(err, errLate) && !errors.Is(err, errSwapped) {
			break
		}
	}
	if err == nil && waits.orNil() == nil {
		for _, p := range waits.mounts {
			e.warn("%s is empty now, but the folder itself stays: a disk is mounted there", p)
		}
	}
	if err != nil && e.canceled() == nil && errors.Is(e.synced(w), errAway) {
		waits = &WipeWaits{} // its disk went away meanwhile
		err = e.waitFor(w, errAway, waits)
	}
	return waits, err
}

func (e *Engine) wipeOnce(w Workspace) (*WipeWaits, error) {
	waits := &WipeWaits{}
	root, dir, err := e.openSynced(w)
	if err != nil {
		return waits, e.waitFor(w, err, waits)
	}
	defer func() { closeAll(root, dir) }()
	defer e.unmarkRoot(root)
	if err := e.recoverIn(root, dir, w, true); err != nil && !errors.Is(err, errElsewhere) {
		return waits, err
	}
	r := &remover{e: e, w: w, root: root, waits: waits, why: neverWhy, facts: deleteFacts{Cause: causeWipe, Wipe: e.DB.Get(wipeKey) == wipeConfirmed}}
	if r.asides, err = e.DB.Asides(w.ID); err != nil {
		return waits, err
	}
	err = r.folder(dir, "")
	if c := e.canceled(); c != nil {
		return waits, c
	}
	if err = errors.Join(err, r.sweep(dir)); err != nil || r.kept[""] {
		return waits, err
	}
	if names, err := namesIn(dir); err != nil {
		return waits, err
	} else if len(names) > 0 {
		return waits, fmt.Errorf("%s: %w", e.dir(w), errLate)
	}
	if err := e.DB.Set(emptiedKey(w.ID), "1"); err != nil {
		return waits, err
	}
	dir.Close() // Windows removes no open one
	dir = nil
	// Another folder in its place meanwhile is not removed for it.
	if err := r.drop(root, w.Dir, r.been[0]); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errSwapped) {
		return waits, errors.Join(err, e.DB.Set(emptiedKey(w.ID), ""))
	}
	return waits, nil
}

func aliasIn(dir *os.Root, name string) bool { return aliases && regularIn(dir, name, isAlias) }

// regularIn is regular for name in the open folder dir.
func regularIn(dir *os.Root, name string, is func(*os.File) bool) bool {
	if fi, err := dir.Lstat(name); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, err := dir.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	return is(f)
}

// isAlias reports a Finder alias: a bookmark file, which starts "book\0\0\0\0mark".
func isAlias(f *os.File) bool {
	b := make([]byte, 12)
	_, err := io.ReadFull(f, b)
	return err == nil && string(b) == "book\x00\x00\x00\x00mark"
}

// WipeWaits is a wipe that leaves folders as they are.
type WipeWaits struct {
	Folders []string // not the folders that were synced, as when a disk is disconnected; the wipe goes on when they are back
	Unsure  []string // it cannot be told whether they are
	mounts  []string // emptied, but a disk is mounted there, so they stay; nothing waits for them
}

func (w *WipeWaits) Error() string {
	var s []string
	if len(w.Folders) > 0 {
		s = append(s, fmt.Sprintf("The synced files in %s are to be removed from this computer, but that is not the folder %s synced, as when a disk is disconnected, or a link or a file is in its place. They are removed when it is back; nothing there now is touched", strings.Join(w.Folders, " and "), brand.Name))
	}
	for _, p := range w.Unsure {
		s = append(s, p+": this folder can't be recognised for certain, so its files were not removed. Delete them yourself")
	}
	return strings.Join(s, ". ")
}
