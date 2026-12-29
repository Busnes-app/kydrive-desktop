package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

// errSnapshot asks for a full re-enumeration: the feed named a folder or parent this
// computer has never seen.
var errSnapshot = errors.New("unknown folder; snapshot needed")

// pull applies the workspace's change feed from its cursor up to head.
func (e *Engine) pull(ctx context.Context, w Workspace, head int64) error {
	// A head below the cursor is a server restored from an earlier state: its feed cannot say
	// what went, so a snapshot does. Not a restore (the cursor stays), so local edits are kept.
	// One cut off is taken again, wherever the head is by then.
	if head < w.Cursor || e.DB.Get(headBackKey(w.ID)) != "" {
		// Nothing this snapshot finds missing or different is deleted here (mayDelete): it is
		// kept in Unsynced/. What cannot go there yet keeps its mark for the retries.
		if err := e.DB.StartHeadBack(w.ID); err != nil {
			return err
		}
		if err := e.snapshot(ctx, w); err != nil {
			return err
		}
		return e.DB.EndHeadBack(w.ID)
	}
	if w.Cursor < 0 {
		return e.snapshot(ctx, w)
	}
	retries, err := e.DB.Retries(w.ID)
	if err != nil {
		return err
	}
	var tried []string
	for _, f := range retries {
		if err := e.canceled(); err != nil {
			return err
		}
		if !e.Memory.due(w.ID, f.ID) {
			continue
		}
		it, err := e.DB.Item(f.ID)
		if err != nil {
			return err
		}
		unanswered := e.unanswered
		if f.Name == "" {
			unanswered = e.unansweredIn
		}
		if wait, err := unanswered(w, it); err != nil {
			return err
		} else if wait {
			continue // not backed off: it goes on right after the answer
		}
		tried = append(tried, f.ID)
		switch {
		case f.Name == "": // a server removal that could not finish here
			if it == nil || it.Workspace != w.ID {
				err = e.DB.DropRetry(w.ID, f.ID)
			} else {
				err = e.removeLater(w, *it, e.remove(w, *it, causeFeed))
			}
		case f.Digest != "":
			err = e.retryLater(ctx, w, f, e.upsertFile(ctx, w, f))
		case it != nil && it.Kind == "folder":
			err = e.upsertFolder(w, api.Folder{ID: f.ID, Workspace: f.Workspace, Parent: f.Parent, Name: f.Name})
			if errors.Is(err, errSnapshot) {
				return e.snapshot(ctx, w)
			}
		default: // a folder move whose folder is gone here
			err = e.DB.DropRetry(w.ID, f.ID)
		}
		if err != nil && !errors.Is(err, errSnapshot) {
			// A pass the network ended still backs this retry off.
			return errors.Join(err, e.Memory.tried(ctx, e.DB, w.ID, tried))
		}
	}
	if err := e.Memory.tried(ctx, e.DB, w.ID, tried); err != nil {
		return err
	}
	for w.Cursor != head {
		ch, err := e.plain[w.ID].Changes(ctx, w.Cursor)
		if cursorExpired(err) {
			return e.snapshot(ctx, w)
		}
		if err != nil {
			return err
		}
		// Upserts parents first, removals last, so a move out of a removed folder survives.
		slices.SortStableFunc(ch.Changes, func(a, b api.Change) int { return rank(a) - rank(b) })
		for _, c := range ch.Changes {
			if err := e.canceled(); err != nil {
				return err
			}
			err := e.apply(ctx, w, c)
			if errors.Is(err, errSnapshot) {
				return e.snapshot(ctx, w)
			}
			if err != nil {
				return err
			}
		}
		if err := e.canceled(); err != nil {
			return err
		}
		w.Cursor = ch.Next
		if err := e.DB.PutWorkspace(w); err != nil {
			return err
		}
		if !ch.More {
			break
		}
	}
	return nil
}

// cursorExpired reports KyDrive's own answer that the feed no longer reaches back to the
// cursor. Any other 410 (a proxy's page) says nothing about the feed and is an error.
func cursorExpired(err error) bool {
	ae := (*api.Error)(nil)
	return errors.As(err, &ae) && ae.CursorExpired()
}

func rank(c api.Change) int {
	switch {
	case c.Removed:
		return 2
	case c.Kind == "folder":
		return 0
	}
	return 1
}

func (e *Engine) apply(ctx context.Context, w Workspace, c api.Change) error {
	switch {
	case c.Removed:
		if err := e.DB.DropRetry(w.ID, c.ID); err != nil {
			return err
		}
		it, err := e.DB.Item(c.ID)
		if err != nil || it == nil || it.Workspace != w.ID {
			return err
		}
		if wait, err := e.waitRemoval(w, it); err != nil || wait {
			return err
		}
		return e.removeLater(w, *it, e.remove(w, *it, causeFeed))
	case c.Kind == "folder" && c.Folder != nil:
		it, err := e.DB.Item(c.ID)
		if err != nil || it == nil {
			return cmpErr(err, errSnapshot)
		}
		if same, err := e.echo(w, it, c.Folder.Parent, c.Folder.Name, 0, ""); err != nil || same {
			return err
		}
		if !shown(it, w, c.Folder.Parent, c.Folder.Name, 0, "") {
			if wait, err := e.wait(w, it, folderRetry(*c.Folder)); err != nil || wait {
				return err
			}
		}
		return e.upsertFolder(w, *c.Folder)
	case c.File != nil:
		it, err := e.DB.Item(c.ID)
		if err != nil {
			return err
		}
		if same, err := e.echo(w, it, c.File.Parent, c.File.Name, c.File.Revision, c.File.Digest); err != nil || same {
			return err
		}
		if !shown(it, w, c.File.Parent, c.File.Name, c.File.Revision, c.File.Digest) {
			if wait, err := e.wait(w, it, *c.File); err != nil || wait {
				return err
			}
		}
		return e.retryLater(ctx, w, *c.File, e.upsertFile(ctx, w, *c.File))
	}
	return nil
}

// echo reports a feed entry the record already holds while the local copy is missing: the
// server has nothing new (often this computer's own upload or folder coming back), so the
// missing copy is a local move or delete for the push to send. Pulling it back would undo it.
// A snapshot still restores missing copies. The server has shown the item, so it no longer
// waits (Item.HeadBack) and the push may send that move or delete.
func (e *Engine) echo(w Workspace, old *Item, parent, name string, rev int64, digest string) (bool, error) {
	if !shown(old, w, parent, name, rev, digest) {
		return false, nil
	}
	if p, err := e.abs(w, old.Path); err != nil || !missing(p) {
		return false, nil
	}
	if !old.HeadBack {
		return true, nil
	}
	old.HeadBack = false
	return true, e.DB.PutItem(*old)
}

// shown reports that the record it already is what the server shows.
func shown(it *Item, w Workspace, parent, name string, rev int64, digest string) bool {
	return it != nil && it.Workspace == w.ID && it.State == "synced" && it.Parent == parent && it.Name == name &&
		it.Revision == rev && it.Digest == digest
}

func folderRetry(f api.Folder) api.File {
	return api.File{ID: f.ID, Workspace: f.Workspace, Parent: f.Parent, Name: f.Name}
}

// wait keeps the server's change f of it in retries, and reports so, while it is in a replaced
// folder that the user has not answered about (unanswered).
func (e *Engine) wait(w Workspace, it *Item, f api.File) (bool, error) {
	wait, err := e.unanswered(w, it)
	if err == nil && wait {
		_, err = e.DB.AddRetry(w.ID, f)
	}
	return wait, err
}

// waitRemoval is wait for the removal of it, which takes all in it along.
func (e *Engine) waitRemoval(w Workspace, it *Item) (bool, error) {
	wait, err := e.unansweredIn(w, it)
	if err == nil && wait {
		_, err = e.DB.AddRetry(w.ID, api.File{ID: it.ID, Workspace: w.ID})
	}
	return wait, err
}

// waitSnapshot is wait for an item of a snapshot. One that restores leaves a missing copy the
// server shows as it was missing: the question is about it.
func (e *Engine) waitSnapshot(w Workspace, id string, f api.File) (bool, error) {
	it, err := e.DB.Item(id)
	if err != nil || it == nil {
		return false, err
	}
	if !shown(it, w, f.Parent, f.Name, f.Revision, f.Digest) {
		return e.wait(w, it, f)
	}
	if p, err := e.abs(w, it.Path); err != nil || !missing(p) {
		return false, nil
	}
	return e.unanswered(w, it)
}

// removeLater keeps a server removal that cannot finish here (a file open elsewhere, no
// permission) from stopping the pass: it waits in retries, marked by an empty name.
func (e *Engine) removeLater(w Workspace, it Item, err error) error {
	if e.canceled() != nil {
		return e.canceled()
	}
	if err == nil {
		return e.DB.DropRetry(it.Workspace, it.ID)
	}
	if isNotHeld(err) {
		return err
	}
	fresh, aerr := e.DB.AddRetry(w.ID, api.File{ID: it.ID, Workspace: w.ID})
	if fresh {
		e.warn("Could not remove %s, which was deleted on the server: %v", it.Path, err)
	}
	return aerr
}

// downloadOutage identifies failures needing a shared-API reachability probe.
// A digest mismatch remains a per-file retry (the server supplied all its bytes).
func downloadOutage(err error) bool {
	return errors.As(err, new(*url.Error)) || api.Status(err) >= 500 || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}

// retryLater keeps one file's local failure (a file open elsewhere, no permission, a name the
// file system refuses) from stopping the pass: the file waits in retries for the next pull.
// Server, network and cancellation errors still end the pass.
func (e *Engine) retryLater(ctx context.Context, w Workspace, f api.File, err error) error {
	if err == nil || errors.Is(err, errSnapshot) || ctx.Err() != nil || api.IsEncrypted(err) || isNotHeld(err) || api.Status(err) != 0 || downloadOutage(err) {
		return err
	}
	fresh, aerr := e.DB.AddRetry(w.ID, f)
	if fresh {
		e.warn("Could not sync %s: %v", f.Name, err)
	}
	return aerr
}

func cmpErr(err, otherwise error) error {
	if err != nil {
		return err
	}
	return otherwise
}

// snapshot enumerates the whole workspace, applies it, removes what is gone and continues
// the feed from the snapshot's head. Only a snapshot asked for to restore (cursor -1: a new
// binding, an evict, refused deletes) brings back missing copies; one the feed forces (an
// unknown folder, 410) leaves them, as echo does, for the push to send as moves or deletes.
// A file waiting out a failed download's backoff is not fetched early.
func (e *Engine) snapshot(ctx context.Context, w Workspace) error {
	restore := w.Cursor < 0
	if missing(e.dir(w)) {
		// Not the synced folder, but no other either: what the server has goes into it.
		id, err := e.makeWorkspaceFolder(e.dir(w))
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := e.DB.Set(madeKey(w.ID), id); err != nil {
			return err
		}
	}
	retries, err := e.DB.Retries(w.ID)
	if err != nil {
		return err
	}
	waiting := map[string]api.File{}
	for _, f := range retries {
		if err := e.canceled(); err != nil {
			return err
		}
		waiting[f.ID] = f
	}
	// held is a feed echo: the record has it and its local copy is missing.
	held := func(id, parent, name string, rev int64, digest string) (bool, error) {
		if restore {
			return false, nil
		}
		it, err := e.DB.Item(id)
		if err != nil {
			return false, err
		}
		return e.echo(w, it, parent, name, rev, digest)
	}
	var folders []api.Folder
	var files []api.File
	head, after := int64(-1), ""
	for {
		s, err := e.plain[w.ID].Snapshot(ctx, after)
		if err != nil {
			return err
		}
		if head < 0 {
			head = s.Head
		}
		folders, files = append(folders, s.Folders...), append(files, s.Files...)
		if s.Next == "" {
			break
		}
		after = s.Next
	}
	seen := map[string]bool{"": true}
	for len(folders) > 0 {
		var later []api.Folder
		for _, f := range folders {
			if err := e.canceled(); err != nil {
				return err
			}
			if !seen[f.Parent] {
				later = append(later, f)
				continue
			}
			seen[f.ID] = true
			if h, err := held(f.ID, f.Parent, f.Name, 0, ""); err != nil || h {
				if err != nil {
					return err
				}
				continue
			}
			if wait, err := e.waitSnapshot(w, f.ID, folderRetry(f)); err != nil {
				return err
			} else if wait {
				continue
			}
			if err := e.upsertFolder(w, f); err != nil && !errors.Is(err, errSnapshot) {
				return err
			}
		}
		if len(later) == len(folders) {
			break // orphans: their parents are not in the snapshot
		}
		folders = later
	}
	slices.SortFunc(files, func(a, b api.File) int { return strings.Compare(a.Name, b.Name) })
	var tried []string
	for _, f := range files {
		if err := e.canceled(); err != nil {
			return err
		}
		if !seen[f.Parent] {
			continue
		}
		seen[f.ID] = true
		if r, ok := waiting[f.ID]; ok && r.Revision == f.Revision && r.Digest == f.Digest {
			if !e.Memory.due(w.ID, f.ID) {
				// Still backing off; it may have moved since, so the retry takes its new place.
				if _, err := e.DB.AddRetry(w.ID, f); err != nil {
					return err
				}
				continue
			}
			tried = append(tried, f.ID)
		}
		if h, err := held(f.ID, f.Parent, f.Name, f.Revision, f.Digest); err != nil || h {
			if err != nil {
				return err
			}
			continue
		}
		if wait, err := e.waitSnapshot(w, f.ID, f); err != nil {
			return err
		} else if wait {
			continue
		}
		if err := e.retryLater(ctx, w, f, e.upsertFile(ctx, w, f)); err != nil && !errors.Is(err, errSnapshot) {
			return errors.Join(err, e.Memory.tried(ctx, e.DB, w.ID, tried))
		}
	}
	if err := e.Memory.tried(ctx, e.DB, w.ID, tried); err != nil {
		return err
	}
	if retries, err = e.DB.Retries(w.ID); err != nil {
		return err
	}
	for _, f := range retries {
		if err := e.canceled(); err != nil {
			return err
		}
		if !seen[f.ID] {
			if err := e.DB.DropRetry(w.ID, f.ID); err != nil {
				return err
			}
		}
	}
	items, err := e.DB.Items(w.ID)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := e.canceled(); err != nil {
			return err
		}
		if seen[it.ID] {
			continue
		}
		if cur, err := e.DB.Item(it.ID); err != nil || cur == nil {
			continue // already gone with its folder
		}
		if wait, err := e.waitRemoval(w, &it); err != nil {
			return err
		} else if wait {
			continue
		}
		if err := e.removeLater(w, it, e.remove(w, it, causeSnapshot)); err != nil {
			return err
		}
	}
	if err := e.canceled(); err != nil {
		return err
	}
	w.Cursor = head
	return e.DB.PutWorkspace(w)
}

// place resolves where an item named name under parent goes locally. It returns skip, with a
// reason when the user should hear of it, if the item must not be synced here.
func (e *Engine) place(w Workspace, id, parent, name string) (rel string, skip bool, why string, err error) {
	// A name the server should never have sent gets a placeholder path that cannot touch
	// disk or collide with a real item.
	refused := ".kydrive-refused-" + id
	if !serverName(name) {
		return refused, true, fmt.Sprintf("the server sent the name %q, which is not a valid file name", name), nil
	}
	dir := ""
	if parent != "" {
		p, err := e.DB.Item(parent)
		if err != nil {
			return "", false, "", err
		}
		if p == nil || p.Workspace != w.ID || p.Kind != "folder" {
			return "", false, "", errSnapshot
		}
		if p.State == "skipped" {
			return path.Join(p.Path, name), true, "", nil
		}
		dir = p.Path
	}
	rel = path.Join(dir, name)
	switch {
	case ignored(name):
		return rel, true, "", nil
	case e.WinNames && !windowsName(name):
		return rel, true, "this name is not valid on Windows", nil
	case e.CaseFold:
		sib, err := e.DB.Siblings(w.ID, parent)
		if err != nil {
			return "", false, "", err
		}
		// The very same name is another item's record the server renamed or removed (occupied
		// waits for it), not a case twin.
		if slices.ContainsFunc(sib, func(s Item) bool {
			return s.ID != id && s.State != "skipped" && s.Name != name && strings.EqualFold(s.Name, name)
		}) {
			return rel, true, caseTwin, nil
		}
	}
	if e.WinNames && shortName(name) {
		// Windows opens REPORT~1.TXT as Report for 2026.txt: a new item with such a name is not
		// placed over something already here.
		if p, err := e.abs(w, rel); err == nil && !missing(p) {
			if a, err := e.alias(w, id, rel, p); err != nil || a {
				return rel, true, "on Windows this name can stand for another item here", err
			}
		}
	}
	if _, err := e.abs(w, rel); errors.Is(err, errLinked) {
		// The folder may come back: the item waits in retries, its record untouched.
		return rel, false, "", err
	} else if err != nil {
		return refused, true, fmt.Sprintf("%s would be written outside the workspace folder", rel), nil
	}
	return rel, false, "", nil
}

// alias reports that p, a short-shaped name, opens neither a record at rel (a reused name,
// which occupied handles) nor this item's own copy (a case-only rename).
func (e *Engine) alias(w Workspace, id, rel, p string) (bool, error) {
	if o, err := e.DB.ItemAt(w.ID, rel); err != nil || o != nil && o.State != "skipped" {
		return false, err
	}
	it, err := e.DB.Item(id)
	if err != nil || it == nil || it.Workspace != w.ID || it.State == "skipped" {
		return err == nil, err
	}
	own, err := e.abs(w, it.Path)
	if err != nil {
		return true, nil
	}
	a, aerr := os.Lstat(own)
	b, berr := os.Lstat(p)
	return aerr != nil || berr != nil || !os.SameFile(a, b), nil
}

// caseTwin is why an item is skipped beside a sibling whose name differs only in case.
const caseTwin = "another item here differs only in case"

// skipPlaced records an item this computer skips. A case twin waits in retries, since the
// other item may be on its way out (removed or renamed later in the pull); a synced copy of
// it stays where it is, recorded, until then. Any other item synced elsewhere here (the
// server renamed it into a name this computer cannot hold) leaves its old place as a server
// removal would; its copy would otherwise upload again as a new item.
func (e *Engine) skipPlaced(w Workspace, it Item, why string, f api.File) error {
	if err := e.canceled(); err != nil {
		return err
	}
	old, err := e.DB.Item(it.ID)
	if err != nil {
		return err
	}
	moved := old != nil && old.Workspace == w.ID && old.State != "skipped" && old.Path != it.Path
	if why == caseTwin {
		if _, err := e.DB.AddRetry(w.ID, f); err != nil {
			return err
		}
		if moved {
			return e.DB.AddIssueOnce(w.ID, it.Path, "skipped", why)
		}
	} else if moved {
		if err := e.remove(w, *old, causeMoved); err != nil {
			return e.removeLater(w, *old, err)
		}
	}
	return e.skip(w, it, why)
}

func (e *Engine) skip(w Workspace, it Item, why string) error {
	if err := e.canceled(); err != nil {
		return err
	}
	old, err := e.DB.Item(it.ID)
	if err != nil {
		return err
	}
	if why != "" && (old == nil || old.State != "skipped") {
		if err := e.DB.AddIssue(w.ID, it.Path, "skipped", why); err != nil {
			return err
		}
	}
	it.State = "skipped"
	// Another item's record holds the name (the server replaced a file with a folder of that
	// name, or the reverse, its removal later in the pull): this one takes a placeholder path
	// that never touches disk, so that record and its removal are not lost.
	if o, err := e.DB.ItemAt(w.ID, it.Path); err != nil {
		return err
	} else if o != nil && o.ID != it.ID {
		it.Path = "\x01blocked-" + it.ID // no server name holds a control character
	}
	return e.DB.PutItem(it)
}

// occupied reports that rel is still recorded as another file, which the server moved or
// removed: its own change, later in this pull or the next, frees the name. When that file
// itself waits in retries to move (two names swapped), an unchanged copy of it is evicted
// instead and downloads again in its new place; a changed one is announced and waited for.
func (e *Engine) occupied(w Workspace, id, rel string) (bool, error) {
	o, err := e.DB.ItemAt(w.ID, rel)
	if err != nil || o == nil || o.ID == id || o.State == "skipped" || o.Kind != "file" {
		return false, err
	}
	retries, err := e.DB.Retries(w.ID)
	if err != nil || !slices.ContainsFunc(retries, func(f api.File) bool {
		// A retry that puts it elsewhere (compared by path: an upload records the server's
		// new name before the local copy moves).
		dir := "."
		if p, _ := e.DB.Item(f.Parent); f.Parent != "" && p != nil {
			dir = p.Path
		}
		return f.ID == o.ID && f.Name != "" && path.Join(dir, f.Name) != o.Path
	}) {
		return true, err
	}
	p, err := e.abs(w, rel)
	if err != nil {
		return true, err
	}
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() || e.changed(*o, p, fi) || !e.sameContent(p, o.Digest) {
		return true, fmt.Errorf("%s has changes here and waits to move first", rel)
	}
	return false, e.evict(w, rel, deleteFacts{Cause: causeMoved})
}

// aside moves the folder recorded at rel to a placeholder name when that folder itself waits
// in retries to move elsewhere (two folders swapped names on the server). Its retry then
// moves it on from there, so the swap converges; nothing in it changes.
func (e *Engine) aside(w Workspace, rel string) (bool, error) {
	o, err := e.DB.ItemAt(w.ID, rel)
	if err != nil || o == nil || o.Kind != "folder" || o.State == "skipped" {
		return false, err
	}
	retries, err := e.DB.Retries(w.ID)
	if err != nil || !slices.ContainsFunc(retries, func(f api.File) bool { return f.ID == o.ID && f.Name != "" && f.Digest == "" }) {
		return false, err
	}
	return e.relocate(w, rel, ".kydrive-move-"+o.ID)
}

// relocate moves the local copy of an item from one path to another. It refuses, leaving
// everything in place, when something already occupies the destination.
func (e *Engine) relocate(w Workspace, from, to string) (bool, error) {
	if err := e.canceled(); err != nil {
		return false, err
	}
	src, err := e.abs(w, from)
	if err != nil {
		return false, err
	}
	dst, err := e.abs(w, to)
	if err != nil {
		return false, err
	}
	if err := e.heldBelow(w, from); err != nil {
		return false, err
	}
	// Another item's record holds the destination until its own change moves it.
	if o, err := e.DB.ItemAt(w.ID, to); err != nil || o != nil && o.State != "skipped" {
		return false, err
	}
	sfi, serr := os.Lstat(src)
	rename := renameNew
	if dfi, err := os.Lstat(dst); err == nil {
		// Moved here first, and the server's answer to that was lost: it is in place already.
		if it, err := e.DB.ItemAt(w.ID, from); err != nil {
			return false, err
		} else if errors.Is(serr, fs.ErrNotExist) && it != nil && it.isAt(dst, dfi) {
			return true, e.DB.MoveTree(w.ID, from, to)
		}
		if serr != nil || !os.SameFile(sfi, dfi) {
			return false, nil
		}
		rename = os.Rename // a case-only rename on a case-insensitive file system finds src at dst
	}
	if err := e.hold(); err != nil {
		return false, err
	}
	if serr == nil {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return false, err
		}
		err := rename(src, dst)
		if errors.Is(err, errNoSafeMove) && sfi.IsDir() {
			err = os.Rename(src, dst) // of a folder it never replaces a file, nor a folder with something in it
		}
		if errors.Is(err, fs.ErrExist) {
			return false, nil // taken meanwhile
		} else if err != nil {
			return false, err
		}
	}
	return true, e.DB.MoveTree(w.ID, from, to)
}

// makeFolder makes the folder rel and those above it that are not there. One that was synced
// and is gone from a folder that is there was deleted here: the new one is recorded for it. That
// hides no question: what was in it is an ordinary delete with or without the server's new file
// (TestFolderDeletedHereAndMadeAgainByAPull), and many of them still wait for the user
// (TestManyDeletedFilesInAFolderMadeAgainByAPull).
func (e *Engine) makeFolder(w Workspace, rel string) error {
	if err := e.hold(); err != nil {
		return err
	}
	var absent []string
	for d := rel; d != "."; d = path.Dir(d) {
		if missing(filepath.Join(e.dir(w), filepath.FromSlash(d))) {
			absent = append(absent, d)
		}
	}
	if err := os.MkdirAll(filepath.Join(e.dir(w), filepath.FromSlash(rel)), 0o755); err != nil {
		return err
	}
	for _, d := range absent {
		syncDir(filepath.Dir(filepath.Join(e.dir(w), filepath.FromSlash(d)))) // it is recorded already, or its file will be
		it, err := e.DB.ItemAt(w.ID, d)
		if err != nil {
			return err
		}
		if it == nil || it.Kind != "folder" || it.State != "synced" {
			continue
		}
		p := filepath.Join(e.dir(w), filepath.FromSlash(d))
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		it.LocalInode, it.LocalCtime = inode(p, fi), birth(p, fi)
		if err := e.DB.PutItem(*it); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) upsertFolder(w Workspace, f api.Folder) error {
	if err := e.canceled(); err != nil {
		return err
	}
	rel, skip, why, err := e.place(w, f.ID, f.Parent, f.Name)
	if errors.Is(err, errLinked) {
		// A recorded folder waits in retries for the link to go; a new one is not placed.
		if old, err := e.DB.Item(f.ID); err != nil || old != nil && old.Workspace == w.ID && old.State != "skipped" {
			if err == nil {
				_, err = e.DB.AddRetry(w.ID, api.File{ID: f.ID, Workspace: f.Workspace, Parent: f.Parent, Name: f.Name})
			}
			return err
		}
		if _, err := e.DB.AddRetry(w.ID, api.File{ID: f.ID, Workspace: f.Workspace, Parent: f.Parent, Name: f.Name}); err != nil {
			return err
		}
		return e.skip(w, Item{ID: f.ID, Workspace: w.ID, Kind: "folder", Parent: f.Parent, Name: f.Name, Path: ".kydrive-refused-" + f.ID},
			rel+" is under a link")
	}
	if err != nil {
		return err
	}
	it := Item{ID: f.ID, Workspace: w.ID, Kind: "folder", Parent: f.Parent, Name: f.Name, Path: rel, State: "synced"}
	if skip {
		return e.skipPlaced(w, it, why, api.File{ID: f.ID, Workspace: f.Workspace, Parent: f.Parent, Name: f.Name})
	}
	old, err := e.DB.Item(f.ID)
	if err != nil {
		return err
	}
	if old != nil && old.State == "synced" {
		// A Finder alias in its place (moved to another disk): it and its files' records
		// wait, as for a link, wherever the server puts it.
		if src, err := e.abs(w, old.Path); err == nil && finderAlias(src) {
			_, err := e.DB.AddRetry(w.ID, api.File{ID: f.ID, Workspace: f.Workspace, Parent: f.Parent, Name: f.Name})
			return err
		}
	}
	if mine, err := e.ownMove(w, old, rel); err != nil {
		return err
	} else if mine {
		it.LocalInode, it.LocalCtime = old.LocalInode, old.LocalCtime
		return e.keep(it)
	}
	if old == nil {
		r, err := e.ownFolder(w, rel)
		if err != nil {
			return err
		}
		if p, err := e.abs(w, rel); r != nil && err == nil && missing(p) {
			it.LocalInode, it.LocalCtime = r.Inode, r.Ctime // moved or deleted here since
			return e.keep(it)
		}
	}
	if old != nil && old.State != "skipped" && old.Path != rel {
		ok, err := e.relocate(w, old.Path, rel)
		if err == nil && !ok {
			// Two folders swapped names: the one holding this name moves aside first.
			if ok, err = e.aside(w, rel); ok {
				ok, err = e.relocate(w, old.Path, rel)
			}
		}
		if isNotHeld(err) {
			return err
		}
		if !ok {
			// Refused locally (occupied, a file open inside, no permission): the folder stays
			// where it is and waits in retries, like a file. It must not stop the pass.
			fresh, aerr := e.DB.AddRetry(w.ID, api.File{ID: f.ID, Workspace: f.Workspace, Parent: f.Parent, Name: f.Name})
			if fresh {
				e.warn("Could not move %s to %s: %v", old.Path, rel, cmpErr(err, errors.New("something is already there")))
			}
			return aerr
		}
		if err != nil {
			return err
		}
	}
	p, err := e.abs(w, rel)
	if err != nil {
		return e.skip(w, it, err.Error())
	}
	if err := e.hold(); err != nil {
		return err
	}
	absent := missing(p)
	err = os.MkdirAll(p, 0o755)
	fi, lerr := os.Lstat(p)
	if err != nil || lerr != nil || !fi.IsDir() {
		// A file or a link has the name (MkdirAll follows a link to a folder). Tried again each
		// pull; the folder syncs once it is moved away.
		if _, err := e.DB.AddRetry(w.ID, api.File{ID: f.ID, Workspace: f.Workspace, Parent: f.Parent, Name: f.Name}); err != nil {
			return err
		}
		if old != nil && old.State == "synced" && old.Path == rel && lerr == nil && fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return nil // this folder, moved elsewhere with a link left: its record and its files' wait
		}
		return e.skip(w, it, "a local file or link has this name")
	}
	it.LocalInode, it.LocalCtime = inode(p, fi), birth(p, fi)
	if !absent && old != nil && old.State == "synced" && old.LocalInode != 0 {
		// Which folder its files were last all found in stays known: another one in its place,
		// as when its disk is away, is recorded only once it is seen whole (sight.record).
		it.LocalInode, it.LocalCtime = old.LocalInode, old.LocalCtime
	}
	if absent || old == nil || old.State == "skipped" {
		syncDir(filepath.Dir(p))
	}
	if old != nil && old.State == "skipped" {
		// No longer blocked: what was skipped below it comes with a snapshot.
		return cmpErr(e.keep(it), errSnapshot)
	}
	return e.keep(it)
}

func (e *Engine) upsertFile(ctx context.Context, w Workspace, f api.File) error {
	if err := e.canceled(); err != nil {
		return err
	}
	rel, skip, why, err := e.place(w, f.ID, f.Parent, f.Name)
	if err != nil {
		return err
	}
	old, err := e.DB.Item(f.ID)
	if err != nil {
		return err
	}
	// A record from another workspace (a file moved between two chosen ones) names a path in
	// that workspace, not this one: the file downloads fresh here.
	if old != nil && old.Workspace != w.ID {
		if source, err := e.workspace(old.Workspace); err != nil {
			return err
		} else if source.ID != "" {
			if err := e.remove(source, *old, causeMoved); err != nil {
				return err
			}
		}
		old = nil
	}
	// Skipping also replaces the global identity, so reconcile its old workspace first.
	if skip {
		return e.skipPlaced(w, fileItem(w, f, rel), why, f)
	}
	if old != nil && old.State == "skipped" {
		old = nil
	}
	if wait, err := e.occupied(w, f.ID, rel); err != nil || wait {
		if err == nil {
			_, err = e.DB.AddRetry(w.ID, f) // the other item's own change frees the name
		}
		return err // announced once by retryLater
	}
	if mine, err := e.ownMove(w, old, rel); err != nil {
		return err
	} else if mine {
		old.Path = rel
		if p, err := e.abs(w, rel); err == nil && missing(p) && f.Digest == old.Digest {
			it := fileItem(w, f, rel) // moved on, or deleted here: the push says so
			it.LocalSize, it.LocalMtime, it.LocalInode, it.LocalCtime = old.LocalSize, old.LocalMtime, old.LocalInode, old.LocalCtime
			return e.keep(it)
		}
	}
	if old != nil && old.Path != rel {
		ok, err := e.relocate(w, old.Path, rel)
		if err == nil && !ok {
			err = fmt.Errorf("could not move it from %s: something is already there", old.Path)
		}
		if err != nil {
			return err // retried on the next pull
		}
		old.Path = rel
	}
	p, err := e.abs(w, rel)
	if err != nil {
		return e.skip(w, fileItem(w, f, rel), err.Error())
	}
	fi, err := os.Lstat(p)
	if err == nil && !fi.Mode().IsRegular() || err == nil && e.sameContent(p, f.Digest) {
		if err := e.sendAnswered(w, f.ID, rel); err != nil { // nothing happened here since
			return err
		}
	} else if err == nil || errors.Is(err, fs.ErrNotExist) {
		if mine, err := e.ownSend(w, f, rel, old); mine || err != nil {
			return err
		}
	}
	if err == nil {
		id, ct := inode(p, fi), ctime(p, fi)
		replaced := deleteFacts{Cause: causeReplaced, HeadBack: old != nil && old.HeadBack}
		switch {
		case !fi.Mode().IsRegular():
			// A folder, link or special file (never opened: a FIFO would block) has the name.
			// Tried again each pull; the file syncs once it is moved away.
			if _, err := e.DB.AddRetry(w.ID, f); err != nil {
				return err
			}
			return e.skip(w, fileItem(w, f, rel), "a local folder or link has this name")
		case old != nil && old.State == "synced" && old.Revision == f.Revision && old.Digest == f.Digest:
			// The server has nothing newer (often this computer's own upload coming back); a
			// local change since is a pending upload, not a conflict.
			it := fileItem(w, f, rel)
			it.LocalSize, it.LocalMtime, it.LocalInode, it.LocalCtime = old.LocalSize, old.LocalMtime, old.LocalInode, old.LocalCtime
			return e.keep(it)
		case old != nil && old.State == "synced" && f.Digest != old.Digest && !mayDelete(replaced):
			// The server went back to an earlier state: the copy here is not overwritten with
			// its version, whatever the revisions say, but kept in Unsynced/ with a notice.
			if err := e.evictFile(w, rel, replaced, differsWhy); err != nil {
				return err
			}
			e.warn("%s on the server differs from the copy here since it went back to an earlier state; the copy here was kept in %s", rel, path.Join(Unsynced, w.Dir))
		case old != nil && old.State == "synced" && e.sameContent(p, old.Digest):
			// The synced copy, by content: an edit written in place that kept the size and
			// mtime is not replaced, and a copy back from another disk (new file IDs) is.
		case e.sameContent(p, f.Digest):
			// fi and the file ID were read before hashing: a change during the hash shows later.
			return e.record(w, f, rel, fi, id, ct)
		default:
			// A local edit the server has not seen meets a server version this computer
			// has not seen: keep both.
			if err := e.conflict(w, rel); err != nil {
				return err
			}
		}
	}
	return e.download(ctx, w, f, rel)
}

func fileItem(w Workspace, f api.File, rel string) Item {
	return Item{ID: f.ID, Workspace: w.ID, Kind: "file", Parent: f.Parent, Name: f.Name, Revision: f.Revision, Digest: f.Digest, Size: f.Size, Mtime: f.Mtime, Path: rel, State: "synced"}
}

// record stores f as synced with the local file, as fi and its file ID found it, as its copy.
func (e *Engine) record(w Workspace, f api.File, rel string, fi fs.FileInfo, id uint64, ct int64) error {
	it := fileItem(w, f, rel)
	it.LocalSize, it.LocalMtime, it.LocalInode, it.LocalCtime = fi.Size(), fi.ModTime().UnixNano(), id, ct
	return e.keep(it)
}

// keep stores an item that needs no download or move, ending any retry of it.
func (e *Engine) keep(it Item) error {
	if err := e.DB.DropRetry(it.Workspace, it.ID); err != nil {
		return err
	}
	return e.DB.PutItem(it)
}

// download fetches f into a temporary file beside its destination, checks it against the
// server's digest, and renames it into place only if the destination is still free or still
// the unchanged copy of f, and mayDelete lets f replace that copy.
func (e *Engine) download(ctx context.Context, w Workspace, f api.File, rel string) error {
	p, err := e.abs(w, rel)
	if err != nil {
		return err
	}
	if err := e.makeFolder(w, path.Dir(rel)); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".kydrive-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := e.ownTemp(w, tmp.Name(), f.Digest); err != nil {
		tmp.Close()
		return err
	}
	defer e.DB.dropTemp(w.ID, filepath.Base(tmp.Name()))
	if missing(p) {
		if err := e.canPlace(w, tmp.Name()); errors.Is(err, errNoSafeMove) {
			tmp.Close()
			return e.unplaced(w, f, rel)
		} else if err != nil {
			tmp.Close()
			return err
		}
	}
	err = e.plain[w.ID].Download(ctx, f, tmp)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	ae := (*api.Error)(nil)
	if errors.As(err, &ae) && ae.Revoked() || api.OrgNotActive(err) || api.IsEncrypted(err) {
		return err // about the account or the workspace, not this file: the pass ends, and a later one downloads it
	}
	// Only KyDrive's own refusal, which it gives for a trashed file too, means gone; the feed says
	// so next. After any other answer the file stays due.
	if ae != nil && ae.WorkspaceDenied() {
		return e.DB.DropRetry(w.ID, f.ID)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		fresh, aerr := e.DB.AddRetry(w.ID, f)
		if downloadOutage(err) {
			// A broken single download must not starve unrelated sync. Probe the shared
			// API before treating a transport-shaped failure as a whole-server outage.
			if _, probe := e.API.Workspaces(ctx); probe != nil {
				return errors.Join(probe, aerr)
			}
			if e.Memory.once(w.ID + "/download-network") {
				e.warn("Some files of %s could not be downloaded; %s will retry: %v", w.Name, brand.Name, err)
			}
			return aerr
		}
		if fresh {
			e.warn("Download of %s failed: %v", rel, err)
		}
		return aerr
	}
	e.Memory.clear(w.ID + "/download-network")
	mtime, err := time.Parse(time.RFC3339, f.Mtime)
	if err != nil {
		mtime = time.Now()
	}
	if err := os.Chtimes(tmp.Name(), mtime, mtime); err != nil {
		return err
	}
	// On macOS an older mtime takes the birth time back with it, which is half of the file's ID.
	if err := e.ownTemp(w, tmp.Name(), f.Digest); err != nil {
		return err
	}
	// The verified copy as it is now; the rename below keeps its size, mtime and file ID.
	tfi, err := os.Lstat(tmp.Name())
	if err != nil {
		return err
	}
	id, ct := inode(tmp.Name(), tfi), ctime(tmp.Name(), tfi)
	done := func() error {
		syncDir(filepath.Dir(p))
		return e.record(w, f, rel, tfi, id, ct)
	}
	if fi, err := os.Lstat(p); err == nil {
		old, err := e.DB.Item(f.ID)
		if err != nil {
			return err
		}
		// Never opened unless a regular file: a FIFO put there would block the hash.
		if old == nil || old.Path != rel || old.State != "synced" || !fi.Mode().IsRegular() {
			_, err := e.DB.AddRetry(w.ID, f) // changed meanwhile; the next pass decides again
			return err
		}
		if f.Digest != old.Digest && !mayDelete(deleteFacts{Cause: causeReplaced, HeadBack: old.HeadBack}) {
			_, err := e.DB.AddRetry(w.ID, f) // back meanwhile; the next pass keeps it in Unsynced/
			return err
		}
		if err := e.replace(w, rel, tmp.Name(), old.Digest, done); errors.Is(err, errChanged) && !isNotHeld(err) {
			_, err := e.DB.AddRetry(w.ID, f)
			return err
		} else {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := e.hold(); err != nil { // the download was long
		return err
	}
	if err := placeNew(tmp.Name(), p); errors.Is(err, errNoSafeMove) {
		return e.unplaced(w, f, rel)
	} else if errors.Is(err, fs.ErrExist) {
		_, err := e.DB.AddRetry(w.ID, f) // taken meanwhile; the next pass decides again
		return err
	} else if err != nil {
		return err
	}
	return done()
}

// ownTemp records the temp file at p as this app's, for content of digest: a removal finds it by that
// after a crash (remover.temp).
func (e *Engine) ownTemp(w Workspace, p, digest string) error {
	dir, err := os.OpenRoot(filepath.Dir(p))
	if err != nil {
		return err
	}
	defer dir.Close()
	return e.DB.Set(tempKey(w.ID, filepath.Base(p)), fileID(dir, filepath.Base(p))+"/"+digest)
}

// placeNew gives tmp, a finished copy this app made, the free name p in one step: by a rename that
// refuses a taken name, or on a disk without one by a hard link, which refuses it too (the caller
// removes tmp). So p never holds half a file, not even after a crash, and nothing is replaced. A
// disk that can do neither leaves p as it is (errNoSafeMove).
func placeNew(tmp, p string) error {
	fi, err := os.Lstat(tmp)
	if err != nil {
		return err
	}
	if err = renameNew(tmp, p); errors.Is(err, errNoSafeMove) {
		if lerr := linkNew(tmp, p); lerr == nil || errors.Is(lerr, fs.ErrExist) {
			err = lerr
		}
	}
	if err != nil {
		// A network disk can do it and say no, when its answer was lost and it was asked again.
		if now, lerr := os.Lstat(p); lerr == nil && os.SameFile(now, fi) {
			return nil
		}
		if errors.Is(err, fs.ErrExist) {
			return fs.ErrExist
		}
	}
	return err
}

// linkNew is replaced only by tests, for a disk without hard links.
var linkNew = os.Link

const unplacedWhy = "not downloaded: this disk has no way to give a new file its name in one step (as exFAT and FAT on a Mac), and without one half a file could be sent as yours. Files already here still sync. To get the new ones, move the sync folder to another disk"

// canPlace probes, once a finished download could not get its name in this workspace, whether
// the disk can do it now, so that nothing is downloaded again for nothing. tmp is empty.
func (e *Engine) canPlace(w Workspace, tmp string) error {
	if !e.Memory.has(w.ID + "/unplaced") {
		return nil
	}
	probe := strings.TrimSuffix(tmp, ".tmp") + "-probe.tmp"
	defer os.Remove(probe)
	if err := placeNew(tmp, probe); err != nil {
		return err
	}
	e.Memory.clear(w.ID + "/unplaced")
	if !missing(tmp) {
		return nil
	}
	return renameNew(probe, tmp)
}

// unplaced keeps f for later and lists it: this disk cannot give it its name (errNoSafeMove).
func (e *Engine) unplaced(w Workspace, f api.File, rel string) error {
	if _, err := e.DB.AddRetry(w.ID, f); err != nil {
		return err
	}
	if e.Memory.once(w.ID + "/unplaced") {
		e.warn("New files of %s cannot be stored in its folder and are listed as %s", w.Name, unplacedWhy)
	}
	return e.DB.AddIssueOnce(w.ID, rel, unplacedKind, unplacedWhy)
}

// placed takes off that list what has arrived, moved or gone from the server since.
func (e *Engine) placed(w Workspace) error {
	n, err := e.DB.Unplaced(w.ID)
	if err != nil || n == 0 {
		return err
	}
	retries, err := e.DB.Retries(w.ID)
	if err != nil {
		return err
	}
	still := map[string]bool{}
	for _, f := range retries {
		dir := ""
		if p, err := e.DB.Item(f.Parent); err != nil {
			return err
		} else if p != nil {
			dir = p.Path
		}
		if f.Digest != "" {
			still[path.Join(dir, f.Name)] = true
		}
	}
	return e.DB.SetUnplaced(w.ID, still)
}

// isAt reports that the file or folder at p, as fi, is the one recorded for it, moved there. A
// move changes the ctime of a file, so only its ID counts; what changed in it, the next scan sees.
func (it Item) isAt(p string, fi fs.FileInfo) bool {
	id := inode(p, fi)
	if it.LocalInode == 0 || fi.IsDir() != (it.Kind == "folder") {
		return false
	}
	return it.LocalInode == id && (!fi.IsDir() || !otherFolder(it, id, birth(p, fi)))
}

// syncDir makes a new name in dir survive a power cut. The record of a download or a new folder
// is written after it: a record without its file reads as deleted here, and would be deleted on
// the server. Best effort: some file systems, and Windows, cannot sync a folder.
var syncDir = func(dir string) {
	if f, err := os.Open(dir); err == nil {
		f.Sync()
		f.Close()
	}
}

// remove applies a server-side removal: synced copies go, unuploaded edits move to Unsynced/.
func (e *Engine) remove(w Workspace, it Item, cause deleteCause) error {
	if it.State == "skipped" {
		return e.DB.DropTree(w.ID, it.Path)
	}
	if cause == causeFeed || cause == causeSnapshot {
		if mine, err := e.ownTrash(w, it); mine || err != nil {
			return err
		}
	}
	if err := e.evict(w, it.Path, deleteFacts{Cause: cause}); err != nil {
		return err
	}
	if it.HeadBack {
		e.warn("%s is not on the server since it went back to an earlier state; it was kept in %s", it.Path, Unsynced)
	}
	return nil
}
