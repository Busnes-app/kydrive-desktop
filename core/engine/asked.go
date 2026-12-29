package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/api"
)

// What the server is asked to do is written down before it is asked. An answer can be lost, or
// come from a proxy while the server still works, and the program can end before it. So the
// server's work can show up at any later pull. It is then known as this computer's own: what
// happened to the item here since is newer, nothing here is touched for it, and the push sends
// on what is here. Neither a second file nor a conflict comes of it.

type request struct {
	Do     string
	Path   string `json:",omitempty"` // of a move: where to
	Digest string `json:",omitempty"` // of a send
	// Of a send or a new folder: the local one it was read from. Ctime is a folder's only, as
	// Item.LocalCtime.
	Size, Mtime int64  `json:",omitempty"`
	Inode       uint64 `json:",omitempty"`
	Ctime       int64  `json:",omitempty"`
	At          int64  // when, in Unix seconds
}

const (
	doMove   = "move"
	doSend   = "send"   // a new file or a new version
	doFolder = "folder" // a new one
	doTrash  = "trash"
)

// lateFor is how long after a request its work can still show up, once a pull has not shown it.
const lateFor = time.Hour

const requestPrefix = "asked:" // + workspace + ":" + item ID, or "/" + path of a new one

func newOne(rel string) string { return "/" + rel }

func requestKey(workspace, id string) string { return requestPrefix + workspace + ":" + id }

// requests are those sent for the item id, or for a new one (newOne), with no answer yet.
func (d *DB) requests(workspace, id string) (out []request, err error) {
	if v := d.Get(requestKey(workspace, id)); v != "" {
		err = json.Unmarshal([]byte(v), &out)
	}
	return out, err
}

func (d *DB) setRequests(workspace, id string, all []request) error {
	key := requestKey(workspace, id)
	if len(all) == 0 {
		_, err := d.db.Exec(`DELETE FROM config WHERE key=?`, key)
		return err
	}
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return d.Set(key, string(b))
}

func (r request) like(o request) bool {
	return r.Do == o.Do && r.Path == o.Path && r.Digest == o.Digest
}

// request notes r before it is sent.
func (d *DB) request(workspace, id string, r request) error {
	all, err := d.requests(workspace, id)
	if err != nil {
		return err
	}
	r.At = time.Now().Unix()
	return d.setRequests(workspace, id, append(slices.DeleteFunc(all, r.like), r))
}

// answered forgets the requests that done picks.
func (d *DB) answered(workspace, id string, done func(request) bool) error {
	all, err := d.requests(workspace, id)
	if err != nil || len(all) == 0 {
		return err
	}
	n := len(all)
	if all = slices.DeleteFunc(all, done); len(all) == n {
		return nil
	}
	return d.setRequests(workspace, id, all)
}

func isDo(do string) func(request) bool { return func(r request) bool { return r.Do == do } }

func moveTo(rel string) func(request) bool {
	return func(r request) bool { return r.Do == doMove && r.Path == rel }
}

// allRequests lists them by item ID or newOne.
func (d *DB) allRequests(workspace string) (map[string][]request, error) {
	prefix := requestKey(workspace, "")
	rows, err := d.db.Query(`SELECT substr(key,length(?)+1),value FROM config WHERE substr(key,1,length(?))=?`, prefix, prefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]request{}
	for rows.Next() {
		var id, v string
		if err := rows.Scan(&id, &v); err != nil {
			return nil, err
		}
		var all []request
		if err := json.Unmarshal([]byte(v), &all); err != nil {
			return nil, err
		}
		out[id] = all
	}
	return out, rows.Err()
}

// taken are the items, by ID, whose recorded path something else has here by now, a new file or
// folder: the server was asked to move the item, has not shown that, and the item is elsewhere here.
// It is if its own file or folder is; or, for a file that an editor saved anew, if that is nowhere
// and a new file is where the move was to.
func (e *Engine) taken(w Workspace, items []Item, entries []entry) (map[string]bool, error) {
	all, err := e.DB.allRequests(w.ID)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	at, elsewhere := map[string]entry{}, map[uint64]entry{}
	for _, n := range entries {
		at[n.rel], elsewhere[n.inode] = n, n
	}
	recorded := map[string]bool{}
	for _, it := range items {
		recorded[it.Path] = true
	}
	out := map[string]bool{}
	for _, it := range items {
		n, ok := at[it.Path]
		if !ok || it.State != "synced" || it.LocalInode == 0 || n.dir() != (it.Kind == "folder") {
			continue
		}
		// A new file can have got the number of one that was deleted, so for a file it says nothing alone.
		if n.dir() && !otherFolder(it, n.inode, n.birth) || !n.dir() && n.inode == it.LocalInode && n.fi.Size() == it.LocalSize && n.fi.ModTime().UnixNano() == it.LocalMtime {
			continue
		}
		m, found := elsewhere[it.LocalInode]
		found = found && m.rel != it.Path && m.dir() == n.dir() && (!m.dir() || !otherFolder(it, m.inode, m.birth))
		for _, r := range all[it.ID] {
			to, there := at[r.Path]
			if r.Do == doMove && r.Path != it.Path && (found || there && !n.dir() && !to.dir() && !recorded[r.Path]) {
				out[it.ID] = true
			}
		}
	}
	return out, nil
}

// openRequests are the items with requests that are not at their recorded path here (at, or taken),
// by ID, and by the path a move was asked for. A pull has just been: what it did not show for lateFor
// is forgotten, as is what was asked for an item that is gone.
func (e *Engine) openRequests(w Workspace, at, taken map[string]bool) (byID, byPath map[string]Item, err error) {
	all, err := e.DB.allRequests(w.ID)
	if err != nil {
		return nil, nil, err
	}
	byID, byPath = map[string]Item{}, map[string]Item{}
	for id, rs := range all {
		var it *Item
		if !strings.HasPrefix(id, "/") {
			if it, err = e.DB.Item(id); err != nil {
				return nil, nil, err
			}
			if it != nil && (it.Workspace != w.ID || it.State != "synced") {
				it = nil
			}
		}
		if it != nil {
			if _, here := at[it.Path]; !here || taken[id] {
				byID[id] = *it
				for _, r := range rs {
					if r.Do == doMove {
						byPath[r.Path] = *it
					}
				}
			}
		}
		err := e.DB.answered(w.ID, id, func(r request) bool {
			return it == nil && !strings.HasPrefix(id, "/") || time.Since(time.Unix(r.At, 0)) > lateFor
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return byID, byPath, nil
}

// movedFrom is the item that the unrecorded file n is although it was edited since a request for
// it: the same file wherever it is now, or, if an editor put a new file in its place, the one at
// the path a move was asked for. inodes are those of all entries.
func movedFrom(byID, byPath map[string]Item, inodes map[uint64]bool, n entry) *Item {
	if n.dir() {
		return nil // edits do not change what tells a folder
	}
	for _, it := range byID {
		if it.Kind == "file" && it.LocalInode != 0 && it.LocalInode == n.inode {
			return &it
		}
	}
	if it, ok := byPath[n.rel]; ok && it.Kind == "file" && !inodes[it.LocalInode] {
		return &it
	}
	return nil
}

// unclear reports an answer that does not say what the server did or will do: none that can be
// read, its own or a proxy's error, a request to wait, or a conflict, which can be with its own
// late work on an earlier request.
func unclear(err error) bool {
	s := api.Status(err)
	return s == 0 || s == 408 || s == 409 || s == 425 || s == 429 || s >= 500
}

const (
	movedWhy = "waiting: it was moved or renamed here, and the server has not confirmed that yet. If this stays, something else has that name on the server: give this another name"
	sentWhy  = "waiting: the server is still busy with this file or its folder"
)

// news looks at what the server did after the last pull: whether it has changed the item id, or
// has something named name in the folder parent. The next pull takes it in.
func (e *Engine) news(ctx context.Context, w Workspace, id, parent, name string) (bool, error) {
	for after := w.Cursor; ; {
		ch, err := e.plain[w.ID].Changes(ctx, after)
		if cursorExpired(err) {
			return true, nil
		} else if err != nil {
			return false, err
		}
		for _, c := range ch.Changes {
			if id != "" && c.ID == id || name != "" && (c.File != nil && c.File.Parent == parent && strings.EqualFold(c.File.Name, name) ||
				c.Folder != nil && c.Folder.Parent == parent && strings.EqualFold(c.Folder.Name, name)) {
				return true, nil
			}
		}
		if !ch.More || ch.Next == after {
			return false, nil
		}
		after = ch.Next
	}
}

// ownMove takes in that the server shows the item old at rel if this computer asked for that:
// its record goes there, and nothing here moves.
func (e *Engine) ownMove(w Workspace, old *Item, rel string) (bool, error) {
	if old == nil || old.State != "synced" || old.HeadBack || old.Path == rel {
		return false, nil
	}
	all, err := e.DB.requests(w.ID, old.ID)
	if err != nil || !slices.ContainsFunc(all, moveTo(rel)) {
		return false, err
	}
	// Something else recorded there moves first, as in relocate.
	if o, err := e.DB.ItemAt(w.ID, rel); err != nil || o != nil && o.State != "skipped" {
		return false, err
	}
	if err := e.DB.MoveTree(w.ID, old.Path, rel); err != nil {
		return true, err
	}
	if p, err := e.abs(w, rel); err != nil || missing(p) {
		return true, nil // the request stays noted: it is how an edited file is known (movedFrom)
	}
	return true, e.DB.answered(w.ID, old.ID, moveTo(rel))
}

// ownSend takes in f, which the server shows at rel, if it is what this computer sent.
func (e *Engine) ownSend(w Workspace, f api.File, rel string, old *Item) (bool, error) {
	if old != nil && old.HeadBack {
		return false, nil
	}
	for _, id := range []string{f.ID, newOne(rel)} {
		all, err := e.DB.requests(w.ID, id)
		if err != nil {
			return false, err
		}
		i := slices.IndexFunc(all, func(r request) bool { return r.Do == doSend && r.Digest == f.Digest })
		if i < 0 {
			if old != nil && old.Revision == f.Revision {
				continue // the version before it: what was sent may still come
			}
			if err := e.DB.answered(w.ID, id, isDo(doSend)); err != nil {
				return false, err
			}
			continue
		}
		it := fileItem(w, f, rel)
		// Without a change time the next push compares the content.
		it.LocalSize, it.LocalMtime, it.LocalInode = all[i].Size, all[i].Mtime, all[i].Inode
		return true, errors.Join(e.keep(it), e.sendAnswered(w, f.ID, rel))
	}
	return false, nil
}

// sendAnswered forgets what was sent as the file: the server takes no other on top of what it
// had then.
func (e *Engine) sendAnswered(w Workspace, id, rel string) error {
	return errors.Join(e.DB.answered(w.ID, id, isDo(doSend)), e.DB.answered(w.ID, newOne(rel), isDo(doSend)))
}

// ownFolder is the request that made the new folder the server shows at rel, nil if none did.
func (e *Engine) ownFolder(w Workspace, rel string) (*request, error) {
	all, err := e.DB.requests(w.ID, newOne(rel))
	i := slices.IndexFunc(all, isDo(doFolder))
	if err != nil || i < 0 {
		return nil, err
	}
	return &all[i], e.DB.answered(w.ID, newOne(rel), isDo(doFolder))
}

// ownTrash takes in that it is gone on the server if this computer deleted it there: whatever
// has its name here by now is new.
func (e *Engine) ownTrash(w Workspace, it Item) (bool, error) {
	all, err := e.DB.requests(w.ID, it.ID)
	if err != nil || !slices.ContainsFunc(all, isDo(doTrash)) {
		return false, err
	}
	return true, errors.Join(e.DB.DropTree(w.ID, it.Path), e.DB.setRequests(w.ID, it.ID, nil))
}

// reading hashes what is read from r, in whatever pieces and however often.
type reading struct {
	r io.ReaderAt
	h hash.Hash
	n int64
}

func newReading(r io.ReaderAt) *reading { return &reading{r: r, h: sha256.New()} }

func (s *reading) ReadAt(p []byte, off int64) (int, error) {
	n, err := s.r.ReadAt(p, off)
	if off <= s.n && off+int64(n) > s.n {
		s.h.Write(p[s.n-off : n])
		s.n = off + int64(n)
	}
	return n, err
}

func (s *reading) digest(size int64) (string, error) {
	if s.n != size {
		return "", fmt.Errorf("read %d of %d bytes", s.n, size)
	}
	return hex.EncodeToString(s.h.Sum(nil)), nil
}
