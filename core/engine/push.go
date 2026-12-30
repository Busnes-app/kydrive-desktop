package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

type entry struct {
	rel   string // slash-separated, relative to the workspace folder
	p     string
	fi    fs.FileInfo
	inode uint64
	ctime int64
	birth int64 // of a folder
}

func (n entry) dir() bool { return n.fi.IsDir() }

// scan lists the workspace folder's folders and regular files, parents first, skipping
// ignored names and symlinks.
func (e *Engine) scan(w Workspace) ([]entry, error) {
	out, leftovers, err := e.scanUnder(w, e.dir(w))
	if err != nil {
		return out, err
	}
	return out, e.scanAsides(w, out, leftovers)
}

// scanUnder only reads the folder top of the workspace; top itself is not listed. leftovers
// reports a file named like an aside that has no record.
func (e *Engine) scanUnder(w Workspace, top string) (out []entry, leftovers bool, err error) {
	root := e.dir(w)
	err = filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
		if err := e.canceled(); err != nil {
			return err
		}
		if testInScan != nil {
			testInScan(p)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil // what is below it is not listed: gone, or only out of sight (sight)
		}
		if err != nil {
			return err
		}
		if p == top {
			return nil
		}
		if strings.HasPrefix(d.Name(), asidePrefix) && d.Type().IsRegular() {
			// Recorded asides were put back before the scan; one left here has no record.
			rel, _ := filepath.Rel(root, p)
			if e.DB.Get(asideKey(w.ID, filepath.ToSlash(rel))) == "" {
				leftovers = true
			}
			return nil
		}
		if ignored(d.Name()) || !(d.IsDir() || d.Type().IsRegular()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil // gone since the folder was read
		}
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		n := entry{rel: filepath.ToSlash(rel), p: p, fi: fi, inode: inode(p, fi), ctime: ctime(p, fi)}
		if n.dir() {
			n.birth = birth(p, fi)
		}
		out = append(out, n)
		return nil
	})
	return out, leftovers, err
}

// scanAsides settles what a scan that found out says about asides.
func (e *Engine) scanAsides(w Workspace, out []entry, leftovers bool) error {
	moved, err := e.asidesAway(w)
	if err != nil {
		return err
	}
	found := e.found(w, moved)
	if leftovers {
		// What could not be read here waits for a later pass, and at the latest for forget.
		if err := e.keepLeftovers(w, found); err != nil && !errors.Is(err, errUnread) {
			return err // the record stays: nothing else says where the edit is
		}
	}
	if len(moved) > 0 { // or the user has given it a name since
		for _, n := range out {
			if !n.dir() {
				if err := found(folderID(n.inode, birth(n.p, n.fi))); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// found forgets the asides among moved (asidesAway) that are the file with this ID now, moved there with
// their folder. A copy of one has another ID, and leaves the record to the original.
func (e *Engine) found(w Workspace, moved map[string][]string) func(id string) error {
	return func(id string) error {
		var err error
		for _, ar := range moved[id] {
			err = errors.Join(err, e.DB.DropAside(w.ID, ar))
		}
		return err
	}
}

// asidesAway lists, by the ID of the file, the recorded asides of w that are not where they were.
func (e *Engine) asidesAway(w Workspace) (map[string][]string, error) {
	asides, err := e.DB.Asides(w.ID)
	out := map[string][]string{}
	for ar := range asides {
		if id := e.DB.asideID(w.ID, ar); certain(id) && missing(filepath.Join(e.dir(w), filepath.FromSlash(ar))) {
			out[id] = append(out[id], ar)
		}
	}
	return out, err
}

// testInScan, set only by tests, runs before each path the scan takes in (a disk pulled).
var testInScan func(p string)

// waits collects what a push leaves alone: an item the server has not shown since its head
// went back (Item.HeadBack), whose recorded revision may name other content there, and what
// was moved or made under a folder that waits. A pull settles them.
type waits struct {
	moved map[string]bool   // by item ID: moved here, the move not sent
	dirs  map[string]bool   // by local path: folders below which nothing is new on the server; true if listed
	paths []string          // to show as waiting
	held  map[string]string // by real path: an aside that cannot go back (Engine.held)
	old   map[string]string // folders whose delete an older server cannot check
	see   *sight            // of this pass; nil when the workspace folder is missing
}

const oldServerWhy = "waiting: it was deleted here, but this server is too old to check for a colleague's new files in it first. Update the server, or delete the folder in the web app"

const waitingWhy = "waiting: the server went back to an earlier state and this item is not settled with it yet; nothing is sent for it until then"

// holds reports that the entry n waits. it is its record, m the item moved to it, each nil
// when there is none.
func (ws *waits) holds(e *Engine, n entry, it, m *Item) bool {
	listed, under := ws.dirs[path.Dir(n.rel)]
	if !(it != nil && it.HeadBack || m != nil && m.HeadBack || it == nil && under) {
		return false
	}
	if m != nil {
		ws.moved[m.ID] = true
	}
	if !listed && (it == nil || !n.dir() && e.changed(*it, n.p, n.fi) && !(n.fi.Mode().IsRegular() && e.sameContent(n.p, it.Digest))) {
		ws.paths = append(ws.paths, n.rel)
		listed = true
	}
	if n.dir() {
		ws.dirs[n.rel] = listed
	}
	return true
}

// push sends local changes, parents first: moves, new folders, new files and versions, then
// deletes. What waits (waits) is neither sent nor deleted, and listed.
func (e *Engine) push(ctx context.Context, w Workspace) error {
	held, err := e.held(w)
	if err != nil {
		return err
	}
	ws := &waits{moved: map[string]bool{}, dirs: map[string]bool{}, old: map[string]string{}, held: held}
	if err := e.pushAll(ctx, w, ws); err != nil {
		return err
	}
	waiting := map[string]string{}
	for _, rel := range ws.paths {
		waiting[rel] = waitingWhy
	}
	if ws.see != nil {
		for _, rel := range ws.see.restless {
			waiting[rel] = restlessWhy
		}
	}
	maps.Copy(waiting, ws.old)
	maps.Copy(waiting, held)
	added, err := e.DB.SetWaiting(w.ID, waiting)
	for _, rel := range added {
		e.warn("%s in %s is %s", rel, w.Name, waiting[rel])
	}
	return err
}

func (e *Engine) pushAll(ctx context.Context, w Workspace, ws *waits) error {
	fi, err := os.Lstat(e.dir(w))
	if errors.Is(err, fs.ErrNotExist) {
		return e.deletes(ctx, w, nil, true, ws)
	}
	if err != nil {
		return err
	}
	root := folderID(inode(e.dir(w), fi), birth(e.dir(w), fi))
	entries, err := e.scan(w)
	if err != nil {
		return err
	}
	items, err := e.DB.Items(w.ID)
	if err != nil {
		return err
	}
	taken, err := e.taken(w, items, entries)
	if err != nil {
		return err
	}
	see := e.sight(w, root, items, entries)
	for _, it := range items {
		if taken[it.ID] && it.Kind == "folder" { // the synced one is known to be elsewhere, with all in it
			maps.DeleteFunc(see.folders, func(rel string, _ Item) bool { return rel == it.Path || strings.HasPrefix(rel, it.Path+"/") })
		}
	}
	ws.see = see
	if err := see.settle(entries, ws.held); err != nil {
		return err
	}
	if w.Asked.Refused {
		// The next pull brings back the server's version of what was put aside.
		if aside, err := see.refuse(entries); err != nil || aside {
			e.Unsettled = true
			return err
		}
	}
	gone, err := e.gone(w, entries, taken)
	if err != nil {
		return err
	}
	at, inodes := map[string]bool{}, map[uint64]bool{}
	for _, n := range entries {
		at[n.rel], inodes[n.inode] = n.dir(), true
	}
	for _, it := range items {
		if taken[it.ID] {
			if n := slices.IndexFunc(entries, func(n entry) bool { return n.rel == it.Path }); entries[n].inode == it.LocalInode {
				delete(inodes, it.LocalInode) // the number went to the new file
			}
		}
	}
	open, byPath, err := e.openRequests(w, at, taken)
	if err != nil {
		return err
	}
	later := map[string]string{} // what has the place of a taken item, and all in it: by path, the item's ID
	for _, n := range entries {
		if err := e.canceled(); err != nil {
			return err
		}
		it, err := e.DB.ItemAt(w.ID, n.rel)
		if err != nil {
			return err
		}
		if id, in := later[path.Dir(n.rel)]; in {
			later[n.rel] = id
			continue
		} else if it != nil && taken[it.ID] {
			later[n.rel] = it.ID // new, once the item's own record is off the name
			continue
		}
		var from *Item
		if m, ok := gone[n.inode]; it == nil && ok && n.dir() == (m.Kind == "folder") &&
			(n.dir() && !otherFolder(m, n.inode, n.birth) || !n.dir() && n.fi.Size() == m.LocalSize && n.fi.ModTime().UnixNano() == m.LocalMtime) {
			from = &m
		} else if it == nil {
			from = movedFrom(open, byPath, inodes, n)
		}
		if ws.holds(e, n, it, from) {
			continue
		}
		if see.waits(n.rel) || from != nil && see.waits(from.Path) {
			// In a folder that is not the synced one, or moved out of its place: the user is
			// asked first (deletes).
			if from != nil {
				ws.moved[from.ID] = true
			}
			continue
		}
		if it != nil && see.unsure[n.rel] && !n.dir() {
			continue // may have settled since: the next pass asks if it differs
		}
		if from != nil {
			err := see.still(above(n.rel))
			if errors.Is(err, errSwapped) {
				ws.moved[from.ID], e.Unsettled = true, true // no delete either
				continue
			}
			if err == nil {
				err = e.move(ctx, w, n, *from)
			}
			if err == nil {
				delete(taken, from.ID)
				if gone, err = e.gone(w, entries, taken); err != nil {
					return err
				}
				continue
			}
			if unclear(err) {
				// The server may have moved it, or still do. Sent again as new and deleted at its old
				// place, the file would become a second one: it stays the same item, and the next
				// pull tells, or the next push asks for the move again.
				ws.moved[from.ID] = true
				ws.old[n.rel] = movedWhy
				if n.dir() {
					ws.dirs[n.rel] = true
				}
				if api.Status(err) == 409 {
					if known, err := e.news(ctx, w, from.ID, "", ""); err != nil {
						return err
					} else if known {
						e.Unsettled = true
					}
					continue
				}
				if err := e.itemErr(w, n.rel, err); err != nil {
					return err
				}
				continue
			}
			if err := e.DB.answered(w.ID, from.ID, moveTo(n.rel)); err != nil {
				return err
			}
			// Not movable: it becomes a create here and a delete below.
			if err := e.itemErr(w, n.rel, err); err != nil {
				return err
			}
		}
		switch {
		case it != nil && it.State == "skipped":
		case n.dir() && it == nil:
			if err = see.still(n.rel); err == nil {
				err = e.addFolder(ctx, w, n)
			}
		case n.dir():
		case it != nil && it.Kind != "file":
		case it != nil && !e.changed(*it, n.p, n.fi):
		case unsettled(n.fi.ModTime(), e.Settle):
			e.Unsettled = true
		case it != nil && n.ctime != it.LocalCtime && n.fi.Size() == it.LocalSize && n.fi.ModTime().UnixNano() == it.LocalMtime && unsettled(time.Unix(0, n.ctime), e.Settle):
			e.Unsettled = true
		case it != nil && it.State == "synced" && n.fi.Size() == it.Size && e.sameCopy(it, n):
			// The synced content with new metadata (copied back from another disk): recorded
			// again, not uploaded again.
			err = e.DB.PutItem(*it)
		default:
			err = e.upload(ctx, w, see, n, it, ws)
			if err != nil && it != nil {
				see.unsettle(n.rel) // an answer stays until it is sent
			}
			if err != nil && from != nil {
				ws.moved[from.ID] = true // not deleted there before it is here
			}
		}
		if err := e.itemErr(w, n.rel, err); err != nil {
			return err
		}
	}
	for rel, id := range later {
		if taken[id] { // the server has not said yet
			ws.moved[id] = true
			if _, in := later[path.Dir(rel)]; !in {
				ws.old[rel] = sentWhy
			}
			continue
		}
		ws.moved[id], e.Unsettled = true, true // nor is what is recorded in it deleted before the next pass
	}
	if err := e.deletes(ctx, w, entries, false, ws); err != nil {
		return err
	}
	return e.DB.Unask(w.ID, see.again) // the next pass asks
}

// sameCopy reports a changed file whose content is still the synced one, recording its new
// metadata, read by the scan before the hash, in it: a write during the hash shows next pass.
func (e *Engine) sameCopy(it *Item, n entry) bool {
	if !e.sameContent(n.p, it.Digest) {
		return false
	}
	it.LocalSize, it.LocalMtime, it.LocalInode, it.LocalCtime = n.fi.Size(), n.fi.ModTime().UnixNano(), n.inode, n.ctime
	return true
}

// aliases is whether Finder aliases exist here (macOS); a variable for tests.
var aliases = runtime.GOOS == "darwin"

// finderAlias reports a Finder alias at p (isAlias).
func finderAlias(p string) bool {
	if !aliases {
		return false
	}
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		return false // never opened: a FIFO would block
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	return isAlias(f)
}

// unsettled reports a file written within settle. A future mtime (an archive from another
// time zone, a skewed clock) says nothing about writing, so it never waits.
func unsettled(mtime time.Time, settle time.Duration) bool {
	age := time.Since(mtime)
	return age >= 0 && age < settle
}

// itemErr keeps one item's failure from stopping the pass, unless the credentials or the
// network failed.
func (e *Engine) itemErr(w Workspace, rel string, err error) error {
	if err := e.canceled(); err != nil {
		return err
	}
	key := w.ID + "/" + rel
	if err == nil {
		e.Memory.clear(key)
		return nil
	}
	if api.Status(err) == 401 || api.OrgNotActive(err) || api.IsEncrypted(err) || isNotHeld(err) || errors.As(err, new(*url.Error)) || errors.Is(err, errAway) {
		return err
	}
	if errors.Is(err, errSwapped) {
		e.Unsettled = true
		return nil
	}
	if e.Memory.once(key) { // announced again only after it once succeeds
		e.warn("Could not sync %s: %v", rel, err)
	}
	return nil
}

// parentID finds the server folder holding rel; ok is false while that folder is not synced.
func (e *Engine) parentID(w Workspace, rel string) (string, bool, error) {
	dir := path.Dir(rel)
	if dir == "." {
		return "", true, nil
	}
	it, err := e.DB.ItemAt(w.ID, dir)
	if err != nil || it == nil || it.Kind != "folder" || it.State != "synced" {
		return "", false, err
	}
	return it.ID, true, nil
}

// serverName mirrors the server's name rule, so a refused name is listed instead of retried.
func serverName(name string) bool {
	if name == "" || len(name) > 255 || strings.TrimSpace(name) != name || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if r == '/' || r == '\\' || unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return false
		}
	}
	return true
}

func (e *Engine) placeable(w Workspace, rel string) (string, bool, error) {
	if !serverName(path.Base(rel)) {
		return "", false, e.DB.AddIssue(w.ID, rel, "skipped", brand.Name+" does not accept this name")
	}
	return e.parentID(w, rel)
}

func (e *Engine) addFolder(ctx context.Context, w Workspace, n entry) error {
	if ok, err := e.unreported(w, n.rel); !ok || err != nil {
		return err
	}
	pid, ok, err := e.placeable(w, n.rel)
	if !ok || err != nil {
		return err
	}
	before, err := e.DB.requests(w.ID, newOne(n.rel))
	if err != nil {
		return err
	}
	if err := e.DB.request(w.ID, newOne(n.rel), request{Do: doFolder, Inode: n.inode, Ctime: n.birth}); err != nil {
		return err
	}
	f, err := e.plain[w.ID].AddFolder(ctx, pid, path.Base(n.rel))
	if api.Status(err) == 409 {
		if len(before) == 0 {
			if err := e.DB.setRequests(w.ID, newOne(n.rel), nil); err != nil { // somebody else's
				return err
			}
			if due, err := e.nameDue(w, pid, path.Base(n.rel)); err != nil || !due {
				return err
			}
			e.Unsettled = true // what is in it goes with the next pass
			return e.conflict(w, n.rel)
		}
		return nil // the server has one; the next pull adopts this folder
	}
	if err != nil {
		return err
	}
	if err := e.DB.setRequests(w.ID, newOne(n.rel), nil); err != nil {
		return err
	}
	return e.DB.PutItem(Item{ID: f.ID, Workspace: w.ID, Kind: "folder", Parent: pid, Name: path.Base(n.rel), Path: n.rel, LocalInode: n.inode, LocalCtime: n.birth, State: "synced"})
}

// unreported is false for a path already listed as refused, so it is not listed every pass.
func (e *Engine) unreported(w Workspace, rel string) (bool, error) {
	if serverName(path.Base(rel)) {
		return true, nil
	}
	issues, err := e.DB.Issues()
	for _, i := range issues {
		if i.Workspace == w.ID && i.Path == rel && i.Kind == "skipped" {
			return false, err
		}
	}
	return true, err
}

// upload sends a new file (it nil) or a new version of it, read from the folders the scan saw.
// A refusal keeps both copies.
func (e *Engine) upload(ctx context.Context, w Workspace, see *sight, n entry, it *Item, ws *waits) error {
	if ok, err := e.unreported(w, n.rel); !ok || err != nil {
		return err
	}
	u := api.Upload{}
	if it != nil {
		u.File, u.Revision = it.ID, it.Revision
	} else {
		pid, ok, err := e.placeable(w, n.rel)
		if !ok || err != nil {
			return err
		}
		u.Parent, u.Name = pid, path.Base(n.rel)
	}
	f, err := see.open(n.rel)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	id, ct := openedIdentity(f, fi)
	if it != nil && see.inReplaced(n.rel) && fingerprint(fi, id) != fingerprint(n.fi, n.inode) {
		f.Close()
		return errSwapped // not what the user was asked about: the next pass compares it anew
	}
	u.Size, u.Mtime = fi.Size(), fi.ModTime()
	r, key := newReading(f), cmp.Or(u.File, newOne(n.rel))
	u.Sent = func() error {
		digest, err := r.digest(u.Size)
		if err != nil {
			return err
		}
		return e.DB.request(w.ID, key, request{Do: doSend, Digest: digest, Size: fi.Size(), Mtime: fi.ModTime().UnixNano(), Inode: id})
	}
	sf, err := e.plain[w.ID].Upload(ctx, u, r)
	f.Close()
	if api.Status(err) == 409 {
		return e.refused(ctx, w, u, n.rel, ws)
	}
	if err != nil {
		return err
	}
	if err := e.sendAnswered(w, sf.ID, n.rel); err != nil {
		return err
	}
	item := fileItem(w, sf, n.rel)
	item.LocalSize, item.LocalMtime, item.LocalInode = fi.Size(), fi.ModTime().UnixNano(), id
	item.LocalCtime = ct
	return e.DB.PutItem(item)
}

// refused looks for the reason of a conflict that an upload met. What the server shows is the next
// pull's to take in: the version or file this computer sent before, or somebody else's, which it
// puts beside this one. If a pull already showed the item that has the name, and it waits here for
// the name to be free, this file gets another. Else the server is still busy, and the file waits.
func (e *Engine) refused(ctx context.Context, w Workspace, u api.Upload, rel string, ws *waits) error {
	shown, err := e.news(ctx, w, u.File, u.Parent, u.Name)
	if err != nil {
		return err
	}
	if shown {
		e.Unsettled = true
		return nil
	}
	if u.File == "" {
		if due, err := e.nameDue(w, u.Parent, u.Name); err != nil {
			return err
		} else if due {
			return e.conflict(w, rel)
		}
	}
	ws.old[rel] = sentWhy
	return nil
}

// nameDue reports that a pull has shown an item with this name, which waits here to take it.
func (e *Engine) nameDue(w Workspace, parent, name string) (bool, error) {
	due, err := e.DB.Retries(w.ID)
	return slices.ContainsFunc(due, func(f api.File) bool { return f.Parent == parent && strings.EqualFold(f.Name, name) }), err
}

// gone maps the inode or file ID of each synced item whose path vanished, or is taken, to that item.
func (e *Engine) gone(w Workspace, entries []entry, taken map[string]bool) (map[uint64]Item, error) {
	items, err := e.DB.Items(w.ID)
	if err != nil {
		return nil, err
	}
	at := map[string]bool{}
	for _, n := range entries {
		if err := e.canceled(); err != nil {
			return nil, err
		}
		at[n.rel] = n.dir()
	}
	out := map[uint64]Item{}
	for _, it := range items {
		if err := e.canceled(); err != nil {
			return nil, err
		}
		if dir, ok := at[it.Path]; it.State == "synced" && it.LocalInode != 0 && (!ok || dir != (it.Kind == "folder") || taken[it.ID]) {
			out[it.LocalInode] = it
		}
	}
	return out, nil
}

// move sends a local move or rename of m to n's path.
func (e *Engine) move(ctx context.Context, w Workspace, n entry, m Item) error {
	pid, ok := "", false
	fresh, err := e.unreported(w, n.rel)
	if fresh && err == nil {
		pid, ok, err = e.placeable(w, n.rel)
	}
	if err != nil || !ok {
		return cmpErr(err, errors.New("its folder is not synced yet, or its name is not accepted"))
	}
	name := path.Base(n.rel)
	if err := e.DB.request(w.ID, m.ID, request{Do: doMove, Path: n.rel}); err != nil {
		return err
	}
	if m.Kind == "folder" {
		_, err = e.plain[w.ID].MoveFolder(ctx, m.ID, pid, name)
	} else {
		var f api.File
		f, err = e.plain[w.ID].MoveFile(ctx, m.ID, m.Revision, pid, name)
		m.Revision = f.Revision
	}
	if err != nil {
		return err
	}
	if err := e.DB.MoveTree(w.ID, m.Path, n.rel); err != nil {
		return err
	}
	m.Path, m.Parent, m.Name = n.rel, pid, name
	if m.Kind == "file" {
		e.sameCopy(&m, n) // the rename gave it a new change time; an edit is left for the next pass
	}
	return errors.Join(e.DB.PutItem(m), e.DB.answered(w.ID, m.ID, moveTo(n.rel)))
}

// deletes trashes synced items that vanished locally. A pass that would remove more than half
// of a workspace and more than 20 items, or the whole workspace folder, waits for the user, as
// does any delete seen in another folder than the one that was synced. What is only not seen,
// because its disk went or its folder cannot be read, is not a delete (sight). What changed in
// a replaced folder is asked about with it (sight.settle). A confirmation covers the items the
// user was asked about, in the folders they were missing from (Asked); whatever else is missing
// is judged as if there were none, and when it has to wait, all of it is asked anew.
// An item that waits is not trashed, nor is a folder it is recorded in, which would take it
// along; the rest of that folder goes one by one.
func (e *Engine) deletes(ctx context.Context, w Workspace, entries []entry, folderGone bool, ws *waits) error {
	at := map[string]bool{}
	for _, n := range entries {
		if err := e.canceled(); err != nil {
			return err
		}
		at[n.rel] = n.dir()
	}
	items, err := e.DB.Items(w.ID)
	if err != nil {
		return err
	}
	stays := map[string]bool{} // by recorded path: what waits and every folder above it
	for _, it := range items {
		if it.HeadBack || ws.moved[it.ID] || ws.held[it.Path] != "" {
			for p := it.Path; p != "." && !stays[p]; p = path.Dir(p) {
				stays[p] = true
			}
		}
	}
	under := func(dirs []string, p string) bool {
		return slices.ContainsFunc(dirs, func(d string) bool { return strings.HasPrefix(p, d+"/") })
	}
	var top []Item
	var aliased, moved, listed []string
	var count, total, rest int // rest is what no confirmation covers
	var all []Item
	see := ws.see
	if folderGone {
		see = e.sight(w, AskedGone, items, nil)
	}
	changed := maps.Clone(see.differs) // less what is missing
	covered := map[string]string{}
	if w.Asked.Allowed { // in these folders: see.asked
		if covered, err = e.DB.AskedItems(w.ID); err != nil {
			return err
		}
	}
	elsewhere, other := false, false // other is of the item last added to top
	for _, it := range items {
		if err := e.canceled(); err != nil {
			return err
		}
		if it.State == "skipped" {
			continue
		}
		total++
		dir, ok := at[it.Path]
		if ws.moved[it.ID] && it.Kind == "folder" {
			moved = append(moved, it.Path) // also if another has its place by now
			continue
		}
		if it.State != "synced" || (ok && dir == (it.Kind == "folder")) {
			continue
		}
		if under(aliased, it.Path) {
			continue
		}
		if under(moved, it.Path) {
			continue
		}
		if ws.moved[it.ID] {
			moved = append(moved, it.Path) // not deleted: its new place waits, with all in it
			continue
		}
		if ok && it.Kind == "folder" && finderAlias(filepath.Join(e.dir(w), filepath.FromSlash(it.Path))) {
			// A Finder alias in its place (the folder moved to another disk, Option-Command
			// dragged back): a link, not a delete, nor is anything recorded below it.
			aliased = append(aliased, it.Path)
			if err := e.DB.AddIssueOnce(w.ID, it.Path, "skipped", "a link or special file is in its place; not synced"); err != nil {
				return err
			}
			continue
		}
		if !ok && !folderGone {
			// Not listed but not missing: a link or special file took its place (a folder moved
			// to another disk, a link left behind), or a link above it. Not a local delete.
			p, err := e.abs(w, it.Path)
			if err != nil {
				continue
			}
			// A regular file or folder answering here is a case variant on a case-insensitive
			// disk (Budget.xlsx deleted, budget.xlsx saved): that is a delete.
			if fi, err := os.Lstat(p); err == nil && !fi.Mode().IsRegular() && !fi.IsDir() {
				if err := e.DB.AddIssueOnce(w.ID, it.Path, "skipped", "a link or special file is in its place; not synced"); err != nil {
					return err
				}
				continue
			}
		}
		if stays[it.Path] {
			if !under(listed, it.Path) {
				listed = append(listed, it.Path)
			}
			continue
		}
		if len(top) == 0 || !strings.HasPrefix(it.Path, top[len(top)-1].Path+"/") {
			other = false
			if !ok && !folderGone {
				gone, o, err := see.gone(it.Path)
				if err != nil {
					return err
				}
				if !gone { // back since the scan, as while an app saves it: the next scan decides
					e.Unsettled = true
					continue
				}
				other = o
			}
			top = append(top, it)
		}
		count++
		all = append(all, it)
		delete(changed, it.ID)
		// One that was there, changed, when the user was asked is not covered.
		if print, ok := covered[it.ID]; !ok || print != "" || !see.asked(above(it.Path)) {
			rest++
			elsewhere = elsewhere || other
		}
	}
	if count > 0 && !folderGone {
		// Asked last: everything above was found missing while the folder scanned was still there.
		if err := see.still(""); err != nil {
			return err
		}
		// Synced before folders were recorded, or on a disk without folder IDs: it may be another.
		elsewhere = elsewhere || see.id == "" || see.id != see.root
	}
	ws.paths = append(ws.paths, listed...)
	if err := e.canceled(); err != nil {
		return err
	}
	for _, it := range items {
		if _, ok := changed[it.ID]; ok {
			all = append(all, it)
		}
	}
	if same, err := see.stillAsked(all); same || err != nil {
		return err
	}
	if len(all) == 0 {
		if !folderGone {
			if err := see.record(); err != nil {
				return err
			}
			open, err := see.adoptAccepted()
			if err != nil {
				return err
			}
			if open {
				w.Deletes = 0
				return e.DB.PutWorkspace(w)
			}
		}
		if w.Deletes == 0 && w.Asked.ID == "" {
			return nil
		}
		// What was held came back: the guard applies afresh to the next deletes.
		return e.DB.EndAsked(w.ID)
	}
	// Once held, deletes stay held until confirmed or gone: files added on the server since
	// must not dilute them below the threshold.
	unanswered := w.Deletes > 0 && !w.Asked.Allowed
	if len(changed) > 0 || rest > 0 && (folderGone || elsewhere || unanswered || (rest > 20 && rest*2 > total-(count-rest))) {
		folders := see.asking(all)
		const connect = "If it is on a disk that is not connected, connect it."
		switch {
		case len(changed) > 0:
			e.warn("%d items of %s are missing or changed on this "+brand.Device+", and its folder, or one in it, is not the one that was synced. %s Confirm only to use what is here: %s then deletes what is missing and takes over what changed", len(all), w.Name, connect, brand.Name)
		case elsewhere && (see.id == "" || see.root == ""):
			e.warn("%d items of %s are missing on this "+brand.Device+", and %s cannot tell whether its folder is the one that was synced. %s Confirm only to delete them from %s too", count, w.Name, brand.Name, connect, brand.Name)
		case elsewhere:
			e.warn("%d items of %s are missing on this "+brand.Device+", and its folder, or one in it, is not the one that was synced. %s Confirm only to delete them from %s too", count, w.Name, connect, brand.Name)
		case folderGone:
			e.warn("The folder of %s is missing on this "+brand.Device+", with %d items. %s Confirm only to delete them from %s too", w.Name, count, connect, brand.Name)
		default:
			e.warn("%d items were deleted from %s on this "+brand.Device+". Confirm to delete them from %s too", count, w.Name, brand.Name)
		}
		asked := map[string]string{}
		for _, it := range all {
			asked[it.ID] = see.prints[it.ID]
		}
		return e.DB.Ask(w.ID, questionID(see.root, folders, asked), see.root, folders, asked)
	}
	busy, err := e.changedUnder(ctx, w, items, top)
	if err != nil {
		return err
	}
	for _, it := range top {
		if err := e.canceled(); err != nil {
			return err
		}
		if busy[it.ID] {
			continue
		}
		// Asked again before each request: the disk may have gone, or come back, meanwhile.
		if !folderGone {
			if back, err := see.back(it); errors.Is(err, errSwapped) {
				e.Unsettled = true
				return nil
			} else if err != nil {
				return err
			} else if back {
				e.Unsettled = true
				busy[it.ID] = true // its record stays, and the next scan decides
				continue
			}
		} else if !missing(e.dir(w)) {
			e.Unsettled = true
			return nil
		}
		if err := e.DB.request(w.ID, it.ID, request{Do: doTrash}); err != nil {
			return err
		}
		if it.Kind == "folder" {
			err = e.plain[w.ID].TrashFolder(ctx, it.ID, w.Cursor)
		} else {
			err = e.plain[w.ID].TrashFile(ctx, it.ID, it.Revision)
		}
		if !unclear(err) || api.Status(err) == 409 { // a 409 to a delete is about what changed there
			if err := e.DB.answered(w.ID, it.ID, isDo(doTrash)); err != nil {
				return err
			}
		}
		switch s := api.Status(err); {
		case errors.Is(err, api.ErrNoFolderCondition):
			busy[it.ID] = true
			ws.old[it.Path] = oldServerWhy
		case err == nil || s == 404:
			if err := e.DB.DropTree(w.ID, it.Path); err != nil {
				return err
			}
		case s == 409:
			if it.Kind == "folder" {
				busy[it.ID] = true // preserve its synced record and confirmation; pull again before deciding
				continue
			}
			// Changed on the server since; its version comes back with the next pull.
			it.State = "stale"
			if err := e.DB.PutItem(it); err != nil {
				return err
			}
		case s == 0 || s == 401 || api.OrgNotActive(err):
			return err
		case s >= 500:
			// It may be done, or not yet: asked again next pass, still confirmed.
			busy[it.ID] = true
			if err := e.itemErr(w, it.Path, err); err != nil {
				return err
			}
		default:
			e.warn("%s refused to delete %s: %v", brand.Name, it.Path, err)
			w.Cursor = -1 // a fresh snapshot restores it
		}
	}
	// A confirmed delete that waits stays confirmed, as does a folder with an item that does.
	w.Deletes = 0
	if len(busy) == 0 {
		open, err := see.adoptAccepted()
		if err != nil {
			return err
		}
		if !open {
			if err := e.DB.EndAsked(w.ID); err != nil {
				return err
			}
		}
	}
	return e.DB.PutWorkspace(w)
}

// AskedGone is Asked.Root when the workspace folder itself was missing. Once that is confirmed,
// the folder the pass makes for its pull takes its place there (DB.AskedIn).
const AskedGone = "gone"

// questionID names the question about items, as given to DB.Ask (Asked.ID).
func questionID(root, folders string, items map[string]string) string {
	var all []string
	for id, print := range items {
		all = append(all, id+" "+print)
	}
	slices.Sort(all)
	sum := sha256.Sum256([]byte(root + "\n" + folders + "\n" + strings.Join(all, "\n")))
	return hex.EncodeToString(sum[:16])
}

// changedUnder lists the folders about to be trashed that changed on the server since the
// pull: the server trashes a folder with everything in it, so a file a colleague added during
// the push would go too. Such a folder waits for the next pass, whose pull brings the change.
func (e *Engine) changedUnder(ctx context.Context, w Workspace, items, top []Item) (map[string]bool, error) {
	under := map[string]string{} // an item, or a folder created since, -> the folder to trash
	for _, t := range top {
		if err := e.canceled(); err != nil {
			return nil, err
		}
		if t.Kind != "folder" {
			continue
		}
		under[t.ID] = t.ID
		for _, it := range items {
			if err := e.canceled(); err != nil {
				return nil, err
			}
			if strings.HasPrefix(it.Path, t.Path+"/") {
				under[it.ID] = t.ID
			}
		}
	}
	busy := map[string]bool{}
	for after := w.Cursor; len(under) > 0; {
		ch, err := e.plain[w.ID].Changes(ctx, after)
		if cursorExpired(err) {
			for _, t := range under {
				if err := e.canceled(); err != nil {
					return nil, err
				}
				busy[t] = true // the next pull snapshots
			}
			break
		}
		if err != nil {
			return nil, err
		}
		for _, c := range ch.Changes {
			if err := e.canceled(); err != nil {
				return nil, err
			}
			parent := ""
			if c.File != nil {
				parent = c.File.Parent
			} else if c.Folder != nil {
				parent = c.Folder.Parent
			}
			t, ok := under[c.ID]
			if !ok {
				t, ok = under[parent]
			}
			if ok {
				busy[t] = true
				under[c.ID] = t
			}
		}
		if !ch.More {
			break
		}
		after = ch.Next
	}
	return busy, nil
}
