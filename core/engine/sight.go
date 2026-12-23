package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

// sight tells what a scan cannot, as a disk may be pulled out or put in while it runs, and
// another folder, an empty mount point for one, may be in the place of the one that was synced:
// whether an item is gone or only out of sight, and whether what is found belongs to the synced
// folder. What decides about the server is read through open folders (folder), each checked by
// its ID, so a folder that takes another's place meanwhile is never taken for it.
type sight struct {
	e       *Engine
	w       Workspace
	root    string                 // the workspace folder as the scan began (folderID)
	id      string                 // the one its records were last all found in; "" is not known
	items   []Item                 // every record
	seen    map[string]entry       // folders in the scan, by path
	folders map[string]Item        // synced folders by path
	lists   map[string]*folderList // read once each, by folder path

	replaced map[string]string // by path ("" is the workspace folder): the ID of a folder that is not the synced one
	waiting  map[string]bool   // those of them the user has not accepted: nothing in them is sent
	differs  map[string]Item   // by ID: what is missing from those, or changed in them
	unsure   map[string]bool   // by path: the items in replaced folders not known yet to be the same or not, or not sent, and every folder above them
	prints   map[string]string // by ID: the fingerprint of what is changed, not missing, in them
	written  []Item            // still being written in them
	again    []string          // by ID: changed since the user was asked about it, to be asked about anew
	restless []string          // by path: the same, but it keeps changing
}

// fingerprint tells whether a file is still what it was when the user was asked about it. Not
// by its ctime: looking at the file, as one does before answering, can set that.
func fingerprint(fi fs.FileInfo, inode uint64) string {
	return fmt.Sprintf("%d-%d-%d", fi.Size(), fi.ModTime().UnixNano(), inode)
}

type folderList struct {
	names map[string]fs.FileMode
	other bool // not the folder that was synced; of the workspace folder, deletes asks itself
}

// folderID names a folder by its inode or file ID and when it was made, since a disk can give a
// new folder the number of one just removed, and another disk can use the same one. "" is not
// known, as on a disk that has no such IDs. A variable for tests.
var folderID = func(id uint64, born int64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10) + "-" + strconv.FormatInt(born, 10)
}

func (e *Engine) sight(w Workspace, root string, items []Item, entries []entry) *sight {
	s := &sight{e: e, w: w, root: root, id: e.DB.Get(folderKey(w.ID)), items: items, seen: map[string]entry{}, folders: map[string]Item{}, lists: map[string]*folderList{}}
	for _, n := range entries {
		if n.dir() {
			s.seen[n.rel] = n
		}
	}
	for _, it := range items {
		if it.Kind == "folder" && it.State == "synced" {
			s.folders[it.Path] = it
		}
	}
	return s
}

func (s *sight) path(rel string) string { return filepath.Join(s.e.dir(s.w), filepath.FromSlash(rel)) }

// errAway is the workspace folder gone, or another one, since the scan began: it ends the push.
// errSwapped is the same of a folder in it, as when an app saves a document that is a folder:
// a new scan soon decides (Unsettled).
var (
	errAway    = fmt.Errorf("its folder went away during the pass, as when a disk is disconnected. Nothing is deleted from %s while it is away", brand.Name)
	errSwapped = errors.New("a folder was replaced during the pass")
)

// folder opens the folder at rel, "" being the workspace folder, one name after the other from
// the folder above it, and fails unless each is the one the scan saw. On a disk without folder
// IDs it only says that they are there.
func (s *sight) folder(rel string) (*os.Root, error) {
	r, err := os.OpenRoot(s.path(""))
	if err != nil {
		return nil, errAway
	}
	if id, born, err := opened(r); err != nil || folderID(id, born) != s.root {
		r.Close()
		return nil, errAway
	}
	if rel == "" {
		return r, nil
	}
	dir := ""
	for _, name := range strings.Split(rel, "/") {
		next, err := r.OpenRoot(name)
		r.Close()
		if err != nil {
			return nil, err
		}
		r, dir = next, path.Join(dir, name)
		if n, ok := s.seen[dir]; ok {
			if id, born, err := opened(r); err != nil || id != n.inode || born != n.birth {
				r.Close()
				return nil, errSwapped
			}
		}
	}
	return r, nil
}

// opened is the inode or file ID of the open folder r, and when it was made.
func opened(r *os.Root) (uint64, int64, error) { return openedAt(r, ".") }

func openedAt(r *os.Root, name string) (uint64, int64, error) {
	f, err := r.Open(name)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	id, _ := openedIdentity(f, fi)
	return id, openedBirth(f, fi), nil
}

// still fails unless the folder at rel is the one the scan saw, and every one above it.
func (s *sight) still(rel string) error {
	r, err := s.folder(rel)
	if err != nil {
		return err
	}
	return r.Close()
}

// back reports whether it, missing in the scan, is there again right before the server is told, as
// when an app saves it. It fails as still does for the folders above it that the scan saw; one it did
// not see was gone.
func (s *sight) back(it Item) (bool, error) {
	d := above(it.Path)
	for d != "" && s.seen[d].fi == nil {
		d = above(d)
	}
	r, err := s.folder(d)
	if err != nil {
		return false, err
	}
	defer r.Close()
	name, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(it.Path, d), "/"), "/")
	if _, err := r.Lstat(name); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	// Something answers to the name: read the folders again, as it can be a case variant (Budget.xlsx
	// deleted, budget.xlsx saved), and that, or a file in the place of a folder, is a delete.
	clear(s.lists)
	gone, _, err := s.gone(it.Path)
	if gone || err != nil {
		return false, err
	}
	l := s.lists[above(it.Path)]
	if l == nil {
		return true, nil
	}
	mode, ok := l.names[path.Base(it.Path)]
	return !ok || !mode.IsRegular() && !mode.IsDir() || mode.IsDir() == (it.Kind == "folder"), nil
}

// open opens the file at rel, in the folders the scan saw.
func (s *sight) open(rel string) (*os.File, error) {
	r, err := s.folder(above(rel))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.Open(path.Base(rel))
}

// list reads the folder at rel, "" being the workspace folder: which one it is and what is in
// it, both from the folder once opened.
func (s *sight) list(rel string) (*folderList, error) {
	if l := s.lists[rel]; l != nil {
		return l, nil
	}
	r, err := s.folder(rel)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := r.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if testInList != nil {
		testInList(rel)
	}
	found, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	l := &folderList{names: map[string]fs.FileMode{}}
	for _, d := range found {
		l.names[d.Name()] = d.Type()
	}
	if rel != "" {
		// It can be the mount point of a disk that is not there, also with files in it: a pull
		// may have put them there. An app that saves a document as a new folder looks the same.
		id, _ := openedIdentity(f, fi)
		l.other = otherFolder(s.folders[rel], id, openedBirth(f, fi))
	}
	s.lists[rel] = l
	return l, nil
}

// testInList, set only by tests, runs once list knows which folder it reads.
var testInList func(rel string)

// gone reports whether nothing is at rel, by the listing of each folder above it, and whether
// one of those in the workspace is another folder than the one that was synced. A folder that
// cannot be read says nothing about what is in it, and is an error.
func (s *sight) gone(rel string) (gone, other bool, err error) {
	dir := ""
	for _, name := range strings.Split(rel, "/") {
		l, err := s.list(dir)
		if dir != "" && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, errSwapped)) {
			return false, other, nil // listed a moment ago
		}
		if err != nil {
			return false, other, err
		}
		other = other || l.other
		mode, ok := l.names[name]
		if !ok || mode.IsRegular() && path.Join(dir, name) != rel {
			return true, other, nil
		}
		dir = path.Join(dir, name)
		if !mode.IsDir() {
			break
		}
	}
	return false, other, nil
}

// otherFolder reports whether the folder with this inode or file ID, made at born, is another
// one than it was recorded for. A disk that does not say when a folder was made has only the ID.
func otherFolder(it Item, id uint64, born int64) bool {
	return it.LocalInode != 0 && (it.LocalInode != id || it.LocalCtime != 0 && born != 0 && it.LocalCtime != born)
}

// settle looks at every folder that is not the synced one. One that has all that was synced in
// it, with the same content, is a copy of it (a folder copied back, a new disk) and is the
// synced one from here on. In any other, nothing is sent until the user has accepted it
// (Asked): what is in it may be older than what the server has, or no part of it. What differs
// that the question did not name is asked about anew, with the folder. One it did name that
// changed since is held back alone, until all else is sent and it is left alone for a while:
// then it is asked about too. held is what waits for something else than the user, by path.
func (s *sight) settle(entries []entry, held map[string]string) error {
	s.replaced, s.waiting, s.differs, s.unsure = map[string]string{}, map[string]bool{}, map[string]Item{}, map[string]bool{}
	s.prints = map[string]string{}
	if s.root != "" && s.id != "" && s.id != s.root {
		s.replaced[""] = s.root
	}
	for rel, n := range s.seen {
		if it, ok := s.folders[rel]; ok && otherFolder(it, n.inode, n.birth) {
			s.replaced[rel] = folderID(n.inode, n.birth)
		}
	}
	if len(s.replaced) == 0 {
		return nil
	}
	at := make(map[string]entry, len(entries))
	for _, n := range entries {
		at[n.rel] = n
	}
	whole := map[string]bool{}
	for rel := range s.replaced {
		whole[rel] = true
	}
	for _, it := range s.items {
		if err := s.e.canceled(); err != nil {
			return err
		}
		if it.State != "synced" || !s.inReplaced(it.Path) {
			continue
		}
		n, ok := at[it.Path]
		if ok && n.dir() == (it.Kind == "folder") {
			same, err := s.same(it, n)
			if err != nil {
				return err
			}
			if same {
				continue
			}
			if !n.dir() {
				s.prints[it.ID] = fingerprint(n.fi, n.inode)
			}
		}
		for d := it.Path; d != ""; {
			d = above(d)
			delete(whole, d)
		}
		written := ok && !n.dir() && unsettled(n.fi.ModTime(), s.e.Settle)
		if !written && !it.HeadBack && held[it.Path] == "" {
			s.differs[it.ID] = it
			continue
		}
		if written { // asked about when it is done
			s.e.Unsettled, s.written = true, append(s.written, it)
		}
		s.unsettle(it.Path)
	}
	for rel := range whole {
		if err := s.adopt(rel); err != nil {
			return err
		}
	}
	for rel := range s.replaced {
		if !s.w.Asked.Allowed || !s.asked(rel) {
			s.waiting[rel] = true
		}
	}
	if s.w.Asked.Allowed && len(s.differs)+len(s.written) > 0 {
		asked, err := s.e.DB.AskedItems(s.w.ID)
		if err != nil {
			return err
		}
		for id, it := range s.differs {
			_, covered := asked[id]
			for d := it.Path; d != "" && !covered; {
				d = above(d)
				if _, ok := s.replaced[d]; ok {
					s.waiting[d] = true
				}
			}
		}
		for id, it := range s.differs {
			if s.prints[id] == "" || s.prints[id] == asked[id] || s.waits(it.Path) {
				continue
			}
			s.unsettle(it.Path)
			s.e.Unsettled = true
			if unsettled(at[it.Path].fi.ModTime(), restlessFor*s.e.Settle) {
				s.restless = append(s.restless, it.Path)
			} else {
				s.again = append(s.again, id)
			}
		}
		for _, it := range s.written {
			if _, ok := asked[it.ID]; ok {
				s.restless = append(s.restless, it.Path)
			}
		}
	}
	for id, it := range s.differs {
		if !s.waits(it.Path) {
			delete(s.differs, id)
		}
	}
	return nil
}

// restlessFor is how many times Engine.Settle a file that changed after the user was asked about
// it must be left alone before they are asked again: a program that saves every few seconds
// would otherwise bring the question back each time.
const restlessFor = 10

const restlessWhy = "waiting: it changed after you were asked about its folder. You are asked again once nothing has changed it for a while; until then it is not sent"

// unsettle keeps the replaced folders the item at p is in from being taken for the synced ones.
func (s *sight) unsettle(p string) {
	s.unsure[""] = true
	for ; p != ""; p = above(p) {
		s.unsure[p] = true
	}
}

// stillAsked reports whether the open question is about items, what is missing or changed now.
// That one of them changed again, or is being written, makes no new question: the answer will
// not cover it (settle).
func (s *sight) stillAsked(items []Item) (bool, error) {
	if s.w.Asked.ID == "" || s.w.Asked.Allowed || s.w.Asked.Root != s.root {
		return false, nil
	}
	asked, err := s.e.DB.AskedItems(s.w.ID)
	if err != nil {
		return false, err
	}
	items = slices.Clip(items)
	for _, it := range s.written {
		if _, ok := asked[it.ID]; ok {
			items = append(items, it)
		}
	}
	for _, it := range items {
		if _, ok := asked[it.ID]; !ok {
			return false, nil
		}
	}
	return len(items) == len(asked) && s.w.Deletes == len(asked) && s.asking(items) == s.w.Asked.Folders, nil
}

// inReplaced reports whether the item at p is in a replaced folder; that folder itself is not.
func (s *sight) inReplaced(p string) bool {
	for p != "" {
		p = above(p)
		if _, ok := s.replaced[p]; ok {
			return true
		}
	}
	return false
}

// same reports whether the entry n still is the item it, unchanged, in the folders the scan saw.
// One only its metadata of which changed is recorded again, so it is read once.
func (s *sight) same(it Item, n entry) (bool, error) {
	if n.dir() {
		err := s.still(n.rel)
		if errors.Is(err, errAway) {
			return false, err
		}
		return err == nil, nil
	}
	f, err := s.open(n.rel)
	if err != nil {
		if errors.Is(err, errAway) {
			return false, err
		}
		return false, nil // cannot be read: not known to be the same
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false, nil
	}
	id, ct := openedIdentity(f, fi)
	if ct != 0 && id == it.LocalInode && ct == it.LocalCtime && fi.Size() == it.LocalSize && fi.ModTime().UnixNano() == it.LocalMtime {
		return true, nil
	}
	if fi.Size() != it.Size || !s.e.sameBytes(f, it.Digest) {
		return false, s.e.canceled()
	}
	it.LocalSize, it.LocalMtime, it.LocalInode, it.LocalCtime = fi.Size(), fi.ModTime().UnixNano(), id, ct
	return true, s.e.DB.PutItem(it)
}

// adopt records the replaced folder at rel as the synced one.
func (s *sight) adopt(rel string) error {
	if err := s.still(rel); err != nil {
		if errors.Is(err, errAway) {
			return err
		}
		s.e.Unsettled = true
		return nil
	}
	delete(s.replaced, rel)
	if rel == "" {
		s.id = s.root
		return s.e.DB.SetConfig(map[string]string{folderKey(s.w.ID): s.root, madeKey(s.w.ID): ""})
	}
	it := s.folders[rel]
	it.LocalInode, it.LocalCtime = s.seen[rel].inode, s.seen[rel].birth
	s.folders[rel] = it
	return s.e.DB.PutItem(it)
}

// adoptAccepted records the replaced folders the user accepted, once all in them was sent. One
// with an item not known yet to be the same stays as it is, as does the answer: open.
func (s *sight) adoptAccepted() (open bool, err error) {
	for rel := range s.replaced {
		if in(s.waiting, rel) {
			continue
		}
		if s.unsure[rel] {
			open = true
		} else if err := s.adopt(rel); err != nil {
			return false, err
		}
	}
	return open, nil
}

// unanswered reports whether it is in a replaced folder that the user has not answered about.
// What the server changes on it waits then (wait): applied, it would hide from settle that the
// folder is another one, and all else in that would be sent. A reader sends nothing and is not
// asked.
func (e *Engine) unanswered(w Workspace, it *Item) (bool, error) {
	if w.reader || it == nil || it.Workspace != w.ID || it.State != "synced" {
		return false, nil
	}
	s := &sight{e: e, w: w, id: e.DB.Get(folderKey(w.ID)), replaced: map[string]string{}}
	for d := it.Path; d != ""; {
		d = above(d)
		p := s.path(d)
		fi, err := os.Lstat(p)
		if err != nil {
			continue // gone: not another one
		}
		id, born := inode(p, fi), birth(p, fi)
		if d == "" {
			if s.root = folderID(id, born); s.root != "" && s.id != "" && s.id != s.root && s.root != e.DB.Get(madeKey(w.ID)) {
				s.replaced[""] = s.root
			}
			break
		}
		if f, err := e.DB.ItemAt(w.ID, d); err != nil {
			return false, err
		} else if f != nil && f.Kind == "folder" && f.State == "synced" && otherFolder(*f, id, born) {
			s.replaced[d] = folderID(id, born)
		}
	}
	return len(s.replaced) > 0 && !((w.Asked.Allowed || w.Asked.Refused) && s.asked(above(it.Path))), nil
}

// unansweredIn is unanswered for a removal of it: also of the folder it is, and of each synced one in it.
func (e *Engine) unansweredIn(w Workspace, it *Item) (bool, error) {
	if wait, err := e.unanswered(w, it); err != nil || wait || w.reader || it == nil || it.Workspace != w.ID || !syncedFolder(it) {
		return wait, err
	}
	items, err := e.DB.Items(w.ID)
	if err != nil {
		return false, err
	}
	for _, f := range items {
		if !syncedFolder(&f) || f.Path != it.Path && !strings.HasPrefix(f.Path, it.Path+"/") {
			continue
		}
		f.Path += "/." // anything in it
		if wait, err := e.unanswered(w, &f); err != nil || wait {
			return wait, err
		}
	}
	return false, nil
}

// stranger reports that the open folder dir at rel, "" being the workspace folder, is another one than
// was synced there: unanswered for what a removal has opened, as another can have taken the place since
// that looked. It is errSwapped until the user has answered about it; only a reader, who is never
// asked, gets true.
func (e *Engine) stranger(w Workspace, dir *os.Root, rel string) (bool, error) {
	n, born, err := opened(dir)
	if err != nil {
		return false, err
	}
	id, asked := folderID(n, born), map[string]string{}
	if rel == "" {
		if want := e.DB.Get(folderKey(w.ID)); id == "" || want == "" || id == want || id == e.DB.Get(madeKey(w.ID)) {
			return false, nil
		}
		asked[""] = w.Asked.Root
	} else if it, err := e.DB.ItemAt(w.ID, rel); err != nil || !syncedFolder(it) || !otherFolder(*it, n, born) {
		return false, err
	} else if w.Asked.Folders != "" {
		if err := json.Unmarshal([]byte(w.Asked.Folders), &asked); err != nil {
			return false, err
		}
	}
	switch {
	case w.reader:
		return true, nil
	case w.Asked.ID != "" && (w.Asked.Allowed || w.Asked.Refused) && asked[rel] == id:
		return false, nil
	}
	return false, fmt.Errorf("%s: %w", path.Join(w.Dir, rel), errSwapped)
}

// above is the path of the folder p is in, "" being the workspace folder.
func above(p string) string {
	if d := path.Dir(p); d != "." {
		return d
	}
	return ""
}

// waits reports that nothing at rel is sent: it is in a replaced folder the user has not
// accepted.
func (s *sight) waits(rel string) bool { return in(s.waiting, above(rel)) }

// asked reports whether the question was about the folder at rel as it is now, and about each
// one above it: the same folders were replaced, by the same ones.
func (s *sight) asked(rel string) bool {
	if s.w.Asked.ID == "" || s.w.Asked.Root != s.root {
		return false
	}
	asked := map[string]string{}
	if s.w.Asked.Folders != "" && json.Unmarshal([]byte(s.w.Asked.Folders), &asked) != nil {
		return false
	}
	for d := rel; d != ""; d = above(d) {
		if asked[d] != s.replaced[d] {
			return false
		}
	}
	return true
}

// asking is the replaced folders that items are in, as Asked.Folders.
func (s *sight) asking(items []Item) string {
	in := map[string]string{}
	for _, it := range items {
		for d := it.Path; d != ""; {
			d = above(d)
			if id, ok := s.replaced[d]; ok {
				in[d] = id
			}
		}
	}
	if len(in) == 0 {
		return ""
	}
	b, _ := json.Marshal(in) // sorted by path
	return string(b)
}

// refuse acts on a refusal: what the server has of an item changed in a folder the question was
// about comes back, and the changed one stays beside it as a conflict copy. What was missing
// the pull has brought back. It reports whether anything was put aside.
func (s *sight) refuse(entries []entry) (bool, error) {
	at := map[string]bool{}
	for _, n := range entries {
		at[n.rel] = !n.dir()
	}
	done := false
	for _, it := range s.differs {
		if it.Kind != "file" || !at[it.Path] || !s.asked(above(it.Path)) {
			continue
		}
		err := s.still(above(it.Path))
		if err == nil && !done {
			// First, so a crash after this still brings it back.
			s.w.Cursor = -1
			err = s.e.DB.PutWorkspace(s.w)
		}
		if err == nil {
			err = s.e.conflict(s.w, it.Path)
		}
		if err != nil {
			if err := s.e.itemErr(s.w, it.Path, err); err != nil {
				return done, err
			}
			continue
		}
		done, it.State = true, "stale"
		if err := s.e.DB.PutItem(it); err != nil {
			return done, err
		}
	}
	return done, nil
}

// record keeps which folders hold the synced items where that is not known yet: after an
// upgrade, or on a disk that did not say. A folder counts once every item in it is seen there. The
// sync folder that the workspace folder is in goes with it (rootKey).
func (s *sight) record() error {
	if s.root == "" {
		return nil
	}
	if err := s.recordFound(); err != nil || s.id != s.root {
		return err
	}
	root, dir, err := s.e.openFolder(s.w)
	defer func() { closeAll(root, dir) }()
	if err != nil {
		return nil // a later pass records it
	}
	at := s.e.rootAt(root)
	if same, err := is(dir, s.id); err != nil || !same || at == "" || at == s.e.DB.Get(rootKey(s.w.ID)) {
		return nil
	}
	return s.e.DB.Set(rootKey(s.w.ID), at)
}

func (s *sight) recordFound() error {
	fresh := map[string]bool{} // "" is the workspace folder
	if s.id == "" {
		fresh[""] = true
	}
	for rel, n := range s.seen {
		if it, ok := s.folders[rel]; ok && n.inode != 0 && s.replaced[rel] == "" && (it.LocalInode != n.inode || it.LocalCtime != n.birth) {
			fresh[rel] = true
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	for _, it := range s.items {
		if err := s.e.canceled(); err != nil {
			return err
		}
		if it.State != "synced" || !in(fresh, it.Path) {
			continue
		}
		l, err := s.list(above(it.Path))
		if err != nil {
			return nil // a later pass records it
		}
		mode, ok := l.names[path.Base(it.Path)]
		if !ok || !mode.IsRegular() && !mode.IsDir() || mode.IsDir() != (it.Kind == "folder") {
			return nil // or a link to it, on another disk
		}
	}
	for rel := range fresh {
		if err := s.adopt(rel); err != nil {
			return err
		}
	}
	return nil
}

// in reports whether p is one of dirs or below one; "" is above everything.
func in(dirs map[string]bool, p string) bool {
	if dirs[""] {
		return true
	}
	for ; p != ""; p = above(p) {
		if dirs[p] {
			return true
		}
	}
	return false
}
