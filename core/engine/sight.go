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
	folders map[string]Item        // synced folders by path
	lists   map[string]*folderList // read once each, by folder path
}

type folderList struct {
	names map[string]fs.FileMode
	other bool // not the folder that was synced
}

// folderID names the folder at p: its inode or file ID, and when it was made, since a disk can
// give a new folder the number of one just removed, and another disk can use the same one. ""
// is not known.
func folderID(p string, fi fs.FileInfo) string {
	id := inode(p, fi)
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10) + "-" + strconv.FormatInt(birth(p, fi), 10)
}

func (e *Engine) sight(w Workspace, root string, items []Item) *sight {
	s := &sight{e: e, w: w, root: root, id: e.DB.Get(folderKey(w.ID)), folders: map[string]Item{}, lists: map[string]*folderList{}}
	for _, it := range items {
		if it.Kind == "folder" && it.State == "synced" {
			s.folders[it.Path] = it
		}
	}
	return s
}

func (s *sight) path(rel string) string { return filepath.Join(s.e.dir(s.w), filepath.FromSlash(rel)) }

// still fails unless the workspace folder is the one the scan began in.
func (s *sight) still() error {
	fi, err := os.Lstat(s.path(""))
	if err != nil || s.root == "" || folderID(s.path(""), fi) != s.root {
		return fmt.Errorf("its folder went away while it was read, as when a disk is disconnected. Nothing was deleted from %s", brand.Name)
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
	empty := true
	for _, d := range found {
		l.names[d.Name()] = d.Type()
		empty = empty && ignored(d.Name())
	}
	if rel == "" {
		l.other = s.id != "" && s.id != folderID(s.path(""), fi)
	} else if it := s.folders[rel]; it.LocalInode != 0 && it.LocalInode != inode(s.path(rel), fi) {
		// Another folder with other files in it is how some apps save a document that is a
		// folder. An empty one can be the mount point of a disk that is not there.
		l.other = empty
	}
	s.lists[rel] = l
	return l, nil
}

// gone reports whether nothing is at rel, by the listing of each folder above it, and whether
// one of those is another folder than the one that was synced. A folder that cannot be read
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

// record keeps which folders hold the synced items, after a scan that missed none of them.
func (s *sight) record(entries []entry) error {
	if s.root != "" && s.id != s.root {
		if err := s.e.DB.Set(folderKey(s.w.ID), s.root); err != nil {
			return err
		}
	}
	for _, n := range entries {
		if it, ok := s.folders[n.rel]; ok && n.dir() && n.inode != 0 && it.LocalInode != n.inode {
			it.LocalInode = n.inode
			if err := s.e.DB.PutItem(it); err != nil {
				return err
			}
		}
	}
	return nil
}
