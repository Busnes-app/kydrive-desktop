package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

// The file browser of a shell: it lists the local tree with each item's sync state and changes
// only that tree, as a file manager would. The next push sends what changed. Every path goes
// through abs, and links are neither listed nor followed.

// Sync states of an Entry, from settled to stuck; a folder shows the last one found in it.
const (
	StateSynced   = "synced"
	StateDownload = "download" // on the server, still to be downloaded
	StateWaiting  = "waiting"  // added or changed here, not uploaded yet
	StateReadOnly = "readonly" // added or changed in a workspace this account only reads: stays here
	StateRefused  = "refused"  // its name cannot be synced
)

var stateOrder = []string{StateSynced, StateDownload, StateWaiting, StateReadOnly, StateRefused}

type Entry struct {
	Name, Path     string // Path is slash-separated, relative to the workspace folder
	ID             string // which item that is; every action on it sends this back (meant)
	Folder         bool
	Size, Modified int64 // Modified is in Unix seconds
	State          string
}

type Listing struct {
	ReadOnly bool // this account may only read the workspace
	Entries  []Entry
}

func (e *Engine) bound(id string) (Workspace, error) {
	if err := e.checkRoot(); err != nil {
		return Workspace{}, err
	}
	w, err := e.workspace(id)
	if err == nil && w.ID == "" {
		err = errors.New("this workspace is not kept on this " + brand.Device)
	}
	return w, err
}

// writable is bound for a change, refused where the server would refuse it.
func (e *Engine) writable(id string) (Workspace, error) {
	w, err := e.bound(id)
	if err == nil {
		var sealed bool
		if sealed, err = e.DB.sealedNow(id); sealed {
			err = errors.New("this workspace is encrypted, and this app cannot change encrypted files yet")
		} else if err == nil {
			switch _, lost := e.DB.lostMark(id); {
			case e.DB.Get(readerKey(id)) == "1":
				err = errors.New("you can only read this workspace")
			case lost || e.DB.Get(readerKey(id)) != "0": // also when the record cannot be read
				err = errors.New("whether you can change this workspace is not known right now; try again once it has synced")
			}
		}
	}
	return w, err
}

// itemID names what is at n: "<its folderID>/<its server ID>", either part empty if it is not
// known. inodes has the recorded items by their local number.
func itemID(n entry, it Item, inodes map[uint64]string) string {
	server := it.ID
	// An editor's save is a new file and still that item. Another recorded one that was moved here is not.
	if other, ok := inodes[n.inode]; it.State != "synced" || n.dir() != (it.Kind == "folder") || ok && other != it.ID {
		server = ""
	}
	return folderID(n.inode, birth(n.p, n.fi)) + "/" + server
}

func byInode(items []Item) map[uint64]string {
	out := map[uint64]string{}
	for _, it := range items {
		if it.LocalInode != 0 && it.State == "synced" {
			out[it.LocalInode] = it.ID
		}
	}
	return out
}

// meant fails unless the item at rel is the one a shell showed there as id; "" is none. A dialog can stay open for
// hours, and a pass can put another file or folder under the same name meanwhile.
func (e *Engine) meant(w Workspace, rel, id, p string, fi fs.FileInfo) error {
	items, err := e.DB.Items(w.ID)
	if err != nil {
		return err
	}
	var it Item
	if i := slices.IndexFunc(items, func(i Item) bool { return i.Path == rel }); i >= 0 {
		it = items[i]
	}
	now := itemID(entry{rel: rel, p: p, fi: fi, inode: inode(p, fi)}, it, byInode(items))
	local, server, _ := strings.Cut(id, "/")
	nowLocal, nowServer, _ := strings.Cut(now, "/")
	if id == now || local != "" && local == nowLocal || server != "" && server == nowServer {
		return nil
	}
	return errors.New("something else has the name " + path.Base(rel) + " now, so nothing was done; look at the folder again")
}

// inside resolves rel and returns what is there now, refusing a link in its own place too.
func (e *Engine) inside(w Workspace, rel string) (string, fs.FileInfo, error) {
	p, err := e.abs(w, rel)
	if err != nil {
		return "", nil, err
	}
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, errors.New("it is no longer on this " + brand.Device)
	}
	if err != nil {
		return "", nil, err
	}
	if !fi.IsDir() && !fi.Mode().IsRegular() {
		return "", nil, errLinked
	}
	return p, fi, nil
}

func (e *Engine) folder(w Workspace, rel string) (string, error) {
	p, fi, err := e.inside(w, rel)
	if err == nil && !fi.IsDir() {
		err = errors.New("that is not a folder")
	}
	return p, err
}

// syncable refuses a new name that would stay on this device.
func syncable(name string) error {
	if !serverName(name) || ignored(name) || strings.HasPrefix(name, ".kydrive-") {
		return errors.New(brand.Name + " does not accept this name")
	}
	return nil
}

// List lists the folder rel of a chosen workspace ("" is its top), names in order.
func (e *Engine) List(id, rel string) (Listing, error) {
	w, err := e.bound(id)
	if err != nil {
		return Listing{}, err
	}
	_, denied := e.writable(id)
	out := Listing{ReadOnly: denied != nil, Entries: []Entry{}}
	if rel == "" && missing(e.dir(w)) {
		return out, nil // chosen, and the first pass has not made it yet
	}
	top, err := e.folder(w, rel)
	if err != nil {
		return Listing{}, err
	}
	found, _, err := e.scanUnder(w, top)
	if err != nil {
		return Listing{}, err
	}
	items, err := e.DB.Items(id)
	if err != nil {
		return Listing{}, err
	}
	record, folders := make(map[string]Item, len(items)), map[string]string{"": ""}
	for _, it := range items {
		record[it.Path] = it
		if it.Kind == "folder" {
			folders[it.ID] = it.Path
		}
	}
	inodes, at := byInode(items), map[string]int{}
	// note raises the state of the direct child of rel that p is or is in.
	note := func(p, state string) {
		if rel != "" {
			p = strings.TrimPrefix(p, rel+"/")
		}
		name, _, _ := strings.Cut(p, "/")
		if i, ok := at[name]; ok && slices.Index(stateOrder, state) > slices.Index(stateOrder, out.Entries[i].State) {
			out.Entries[i].State = state
		}
	}
	for _, n := range found { // parents first
		if path.Dir(n.rel) == path.Clean(rel) {
			at[path.Base(n.rel)] = len(out.Entries)
			x := Entry{Name: path.Base(n.rel), Path: n.rel, Folder: n.dir(), Modified: n.fi.ModTime().Unix(), State: StateSynced}
			x.ID = itemID(n, record[n.rel], inodes)
			if !n.dir() {
				x.Size = n.fi.Size()
			}
			out.Entries = append(out.Entries, x)
		}
		it, known := record[n.rel]
		settled := known && it.State == "synced" && !it.HeadBack && n.dir() == (it.Kind == "folder")
		switch {
		case settled && (n.dir() || !e.changed(it, n.p, n.fi)):
		case !serverName(path.Base(n.rel)) || known && it.State == "skipped":
			note(n.rel, StateRefused)
		case out.ReadOnly:
			note(n.rel, StateReadOnly)
		default:
			note(n.rel, StateWaiting)
		}
	}
	retries, err := e.DB.Retries(id)
	if err != nil {
		return Listing{}, err
	}
	for _, f := range retries {
		dir, known := folders[f.Parent]
		p := path.Join(dir, f.Name)
		if f.Digest == "" || !known || !serverName(f.Name) || rel != "" && !strings.HasPrefix(p, rel+"/") {
			continue
		}
		if _, here := at[f.Name]; !here && path.Dir(p) == path.Clean(rel) {
			at[f.Name] = len(out.Entries)
			out.Entries = append(out.Entries, Entry{Name: f.Name, Path: p, Size: f.Size, State: StateDownload})
			continue
		}
		note(p, StateDownload)
	}
	slices.SortFunc(out.Entries, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Local is one local file, for a shell to open or share.
type Local struct {
	Path     string
	Writable bool // as last known, at the moment of the answer: another app may be given it to edit
}

// File finds the file at rel, shown as item. A shell may show a folder for hours, so what the file may be opened
// for is said here, not in List.
func (e *Engine) File(id, rel, item string) (Local, error) {
	w, err := e.bound(id)
	if err != nil {
		return Local{}, err
	}
	p, fi, err := e.inside(w, rel)
	if err == nil && fi.IsDir() {
		err = errors.New("that is a folder")
	}
	if err == nil {
		err = e.meant(w, rel, item, p, fi)
	}
	if err != nil {
		return Local{}, err
	}
	_, denied := e.writable(id)
	return Local{Path: p, Writable: denied == nil}, nil
}

// Move renames the item at from, shown as item, to to within its workspace; nothing there is replaced.
func (e *Engine) Move(id, from, item, to string) error {
	w, err := e.writable(id)
	if err != nil {
		return err
	}
	if from == "" || to == "" {
		return errOutside
	}
	src, fi, err := e.inside(w, from)
	if err != nil {
		return err
	}
	if err := e.meant(w, from, item, src, fi); err != nil {
		return err
	}
	if err := syncable(path.Base(to)); err != nil {
		return err
	}
	if strings.HasPrefix(to, from+"/") {
		return errors.New("a folder cannot move into itself")
	}
	parent := path.Dir(to)
	if parent == "." {
		parent = ""
	}
	if _, err := e.folder(w, parent); err != nil {
		return err
	}
	dst, err := e.abs(w, to)
	if err != nil {
		return err
	}
	if err := e.hold(); err != nil {
		return err
	}
	if err = renameNew(src, dst); errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("there is already something named %s there", path.Base(to))
	}
	return err
}

// Delete removes the item at rel, shown as item, from this device; the next push moves it to the server's
// trash. Anything that never uploaded moves to Unsynced/ instead of going (mayDelete).
func (e *Engine) Delete(ctx context.Context, id, rel, item string) error {
	w, err := e.writable(id)
	if err != nil {
		return err
	}
	if rel == "" {
		return errOutside
	}
	p, fi, err := e.inside(w, rel)
	if err != nil {
		return err
	}
	if err := e.meant(w, rel, item, p, fi); err != nil {
		return err
	}
	e.Context = ctx
	return e.evict(w, rel, deleteFacts{Cause: causeDeleted})
}

// testBeforeAdd, set only by tests, runs once the copy is whole, before it gets its name.
var testBeforeAdd func()

// Add copies the file at source into the folder rel of a workspace under its own name, or a
// numbered one if that is taken. The copy appears complete or not at all.
func (e *Engine) Add(ctx context.Context, id, rel, source string) error {
	w, err := e.writable(id)
	if err != nil {
		return err
	}
	// A missing workspace folder is not made here: made again, what was synced in it would
	// look deleted without the large-delete guard's question.
	dir, err := e.folder(w, rel)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(source); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return errors.New("only a file can be added")
	}
	name := filepath.Base(source)
	if err := syncable(name); err != nil {
		return err
	}
	src, err := os.Open(source)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := e.hold(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".kydrive-*.tmp") // a name the scan ignores
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	// Its own context, not the engine's: a pass may be running, and Pause must still end that.
	_, err = io.Copy(tmp, cancelReader{ctx.Err, src})
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if testBeforeAdd != nil {
		testBeforeAdd()
	}
	// No lock against a running pass, which would wait for a long copy: the scan does not see the
	// copy until it has its name, and that is one step that replaces nothing, as when a file
	// manager moves one here. But what allowed it may have changed during the copy.
	if _, err := e.writable(id); err != nil {
		return err
	}
	if now, err := e.folder(w, rel); err != nil || now != dir {
		return cmpErr(err, errors.New("its folder was moved meanwhile"))
	}
	if err := e.hold(); err != nil {
		return err
	}
	_, err = moveFree(tmp.Name(), filepath.Join(dir, name), placeNew)
	if errors.Is(err, errNoSafeMove) {
		return errors.New(name + " was not added: this disk has no way to give a new file its name in one step. Copy it into the folder with your file manager")
	}
	if err == nil {
		syncDir(dir) // "added" must survive a power cut
	}
	return err
}
