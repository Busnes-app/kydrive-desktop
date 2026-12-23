package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

// sight tells a synced item that is gone from one that only cannot be seen: its disk was pulled
// out, an empty mount point is in its place, or a folder above it cannot be read. A scan alone
// cannot, since what it does not list may have gone out of sight while it ran.
type sight struct {
	e       *Engine
	w       Workspace
	root    string                 // the workspace folder as the scan began (folderID)
	id      string                 // the one its records were last all found in; "" is not known
	items   []Item                 // every record
	folders map[string]Item        // synced folders by path
	lists   map[string]*folderList // read once each, by folder path
}

type folderList struct {
	names map[string]fs.FileMode
	other bool // not the folder that was synced; of the workspace folder, deletes asks itself
}

// folderID names the folder at p: its inode or file ID, and when it was made, since a disk can
// give a new folder the number of one just removed, and another disk can use the same one. ""
// is not known, as on a disk that has no such IDs. A variable for tests.
var folderID = func(p string, fi fs.FileInfo) string {
	id := inode(p, fi)
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10) + "-" + strconv.FormatInt(birth(p, fi), 10)
}

func (e *Engine) sight(w Workspace, root string, items []Item) *sight {
	s := &sight{e: e, w: w, root: root, id: e.DB.Get(folderKey(w.ID)), items: items, folders: map[string]Item{}, lists: map[string]*folderList{}}
	for _, it := range items {
		if it.Kind == "folder" && it.State == "synced" {
			s.folders[it.Path] = it
		}
	}
	return s
}

func (s *sight) path(rel string) string { return filepath.Join(s.e.dir(s.w), filepath.FromSlash(rel)) }

// still fails unless the workspace folder is the one the scan began in. On a disk without
// folder IDs it only says that one is there.
func (s *sight) still() error {
	fi, err := os.Lstat(s.path(""))
	if err != nil || !fi.IsDir() || folderID(s.path(""), fi) != s.root {
		return fmt.Errorf("its folder went away during the pass, as when a disk is disconnected. Nothing is deleted from %s while it is away", brand.Name)
	}
	return nil
}

// list reads the folder at rel, "" being the workspace folder.
func (s *sight) list(rel string) (*folderList, error) {
	if l := s.lists[rel]; l != nil {
		return l, nil
	}
	fi, err := os.Lstat(s.path(rel))
	if err != nil {
		return nil, err
	}
	found, err := os.ReadDir(s.path(rel))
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
		l.other = otherFolder(s.folders[rel], inode(s.path(rel), fi), birth(s.path(rel), fi))
	}
	s.lists[rel] = l
	return l, nil
}

// gone reports whether nothing is at rel, by the listing of each folder above it, and whether
// one of those in the workspace is another folder than the one that was synced. A folder that cannot be read
// says nothing about what is in it, and is an error.
func (s *sight) gone(rel string) (gone, other bool, err error) {
	dir := ""
	for _, name := range strings.Split(rel, "/") {
		l, err := s.list(dir)
		if errors.Is(err, fs.ErrNotExist) && dir != "" {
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

// record keeps which folders hold the synced items. One that is new to it counts only when
// every record in it was in the scan, and is still there as the scan saw it: the scan may have
// read another folder that was in its place for a moment.
func (s *sight) record(entries []entry) error {
	if s.root == "" {
		return nil
	}
	fresh := map[string]bool{} // "" is the workspace folder
	if s.id != s.root {
		fresh[""] = true
	}
	at := make(map[string]entry, len(entries))
	for _, n := range entries {
		at[n.rel] = n
		if it, ok := s.folders[n.rel]; ok && n.dir() && n.inode != 0 && (it.LocalInode != n.inode || it.LocalCtime != n.birth) {
			fresh[n.rel] = true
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
		n, ok := at[it.Path]
		if !ok || n.dir() != (it.Kind == "folder") {
			return nil
		}
		fi, err := os.Lstat(n.p)
		if err != nil || inode(n.p, fi) != n.inode || n.dir() && birth(n.p, fi) != n.birth {
			return nil // a later pass records it
		}
	}
	if s.still() != nil {
		return nil
	}
	for rel := range fresh {
		if rel == "" {
			if err := s.e.DB.Set(folderKey(s.w.ID), s.root); err != nil {
				return err
			}
			continue
		}
		it := s.folders[rel]
		it.LocalInode, it.LocalCtime = at[rel].inode, at[rel].birth
		if err := s.e.DB.PutItem(it); err != nil {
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
	for ; p != "."; p = path.Dir(p) {
		if dirs[p] {
			return true
		}
	}
	return false
}
