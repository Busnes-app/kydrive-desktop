package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/api"

	_ "modernc.org/sqlite"
)

// Item is one server folder or file as last synced.
type Item struct {
	ID, Workspace, Kind, Parent, Name string
	Revision                          int64
	Digest                            string
	Size                              int64
	Mtime                             string // server mtime, RFC 3339
	Path                              string // relative to the workspace folder, slash-separated
	LocalSize                         int64
	LocalMtime                        int64 // UnixNano
	LocalInode                        uint64
	LocalCtime                        int64  // change time sampled before reading synced bytes; of a folder, when it was made (birth)
	State                             string // synced, stale (local copy not ours) or skipped
	// HeadBack: the server went back to an earlier state and has not shown this item since, so
	// a file is not deleted or replaced, only moved to Unsynced/ (mayDelete). A record made
	// from the server's own answer clears it.
	HeadBack bool
}

// Workspace is a chosen workspace and the folder under the sync root that holds it.
type Workspace struct {
	ID, Name, Dir string
	Cursor        int64 // change feed position; -1 means snapshot first
	Deletes       int   // local deletes held back by the large-delete guard
	Asked         Asked // what the user is asked about them, or has confirmed
	reader        bool  // the user may only read it, by the list of this pass; not stored
}

// Asked is the question of the large-delete guard: which items are missing, or changed in a
// folder that was replaced, and in which folders. A confirmation is for exactly those items
// (DB.AskedItems), as they were then, in exactly those folders.
type Asked struct {
	ID      string // made from the items and the folders; "" is no question
	Root    string // the workspace folder's ID (folderID), "" where it has none, or AskedGone
	Folders string // the replaced folders (JSON: ID by path, "" being the workspace folder), "" is none
	Allowed bool   // confirmed; kept until all of it is sent
	Refused bool   // refused, with replaced folders: what changed in them is put aside next
}

type Issue struct {
	ID                            int64
	Workspace, Path, Kind, Detail string
	Created                       int64
}

type Activity struct {
	ID      int64
	Created int64
	Level   string // info or warn
	Message string
}

type DB struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS config(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS workspaces(id TEXT PRIMARY KEY, name TEXT NOT NULL, dir TEXT NOT NULL UNIQUE, cursor INTEGER NOT NULL, deletes INTEGER NOT NULL DEFAULT 0, allow_deletes INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS items(id TEXT PRIMARY KEY, workspace TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('file','folder')), parent TEXT NOT NULL, name TEXT NOT NULL,
 revision INTEGER NOT NULL, digest TEXT NOT NULL, size INTEGER NOT NULL, mtime TEXT NOT NULL, path TEXT NOT NULL,
 local_size INTEGER NOT NULL, local_mtime INTEGER NOT NULL, local_inode INTEGER NOT NULL, local_ctime INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL, head_back INTEGER NOT NULL DEFAULT 0, UNIQUE(workspace, path));
CREATE TABLE IF NOT EXISTS questions(workspace TEXT PRIMARY KEY, question TEXT NOT NULL, root TEXT NOT NULL, folders TEXT NOT NULL DEFAULT '', answer INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS question_items(workspace TEXT NOT NULL, item TEXT NOT NULL, print TEXT NOT NULL DEFAULT '', PRIMARY KEY(workspace,item)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS items_parent ON items(workspace, parent);
CREATE TABLE IF NOT EXISTS issues(id INTEGER PRIMARY KEY, workspace TEXT NOT NULL, path TEXT NOT NULL, kind TEXT NOT NULL, detail TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS retries(id TEXT NOT NULL, workspace TEXT NOT NULL, file TEXT NOT NULL, PRIMARY KEY(workspace,id));
CREATE TABLE IF NOT EXISTS activity(id INTEGER PRIMARY KEY, created INTEGER NOT NULL, level TEXT NOT NULL, message TEXT NOT NULL);`

// asURI escapes what has a meaning of its own in SQLite's file: URI.
var asURI = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

func Open(path string) (*DB, error) {
	db, err := sql.Open("sqlite", "file:"+asURI.Replace(path)+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	for _, col := range []string{"local_ctime", "head_back"} { // added since the first release
		var has int
		if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('items') WHERE name=?`, col).Scan(&has); err != nil {
			db.Close()
			return nil, err
		}
		if has == 0 {
			if _, err := db.Exec(`ALTER TABLE items ADD COLUMN ` + col + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
				db.Close()
				return nil, err
			}
		}
	}
	var retryKeys int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('retries') WHERE pk>0`).Scan(&retryKeys); err != nil {
		db.Close()
		return nil, err
	}
	if retryKeys == 1 {
		tx, err := db.Begin()
		if err != nil {
			db.Close()
			return nil, err
		}
		_, err = tx.Exec(`ALTER TABLE retries RENAME TO retries_old;
CREATE TABLE retries(id TEXT NOT NULL,workspace TEXT NOT NULL,file TEXT NOT NULL,PRIMARY KEY(workspace,id));
INSERT INTO retries SELECT id,workspace,file FROM retries_old;
DROP TABLE retries_old;`)
		if err == nil {
			err = tx.Commit()
		} else {
			tx.Rollback()
		}
		if err != nil {
			db.Close()
			return nil, err
		}
	}
	return &DB{db}, nil
}

func (d *DB) Close() error { return d.db.Close() }

func (d *DB) Get(key string) string {
	var v string
	d.db.QueryRow(`SELECT value FROM config WHERE key=?`, key).Scan(&v)
	return v
}

func (d *DB) Set(key, value string) error {
	_, err := d.db.Exec(`INSERT INTO config(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// Workspaces lists the chosen workspaces.
func (d *DB) Workspaces() ([]Workspace, error) {
	return d.workspaces(`WHERE id NOT IN (SELECT substr(key,9) FROM config WHERE substr(key,1,8)='leaving:')`)
}

// Leaving lists unchosen workspaces whose binding stays until a copy a crash left aside is
// back under its name or in Unsynced/.
func (d *DB) Leaving() ([]Workspace, error) {
	return d.workspaces(`WHERE id IN (SELECT substr(key,9) FROM config WHERE substr(key,1,8)='leaving:')`)
}

// Bindings lists every workspace binding, chosen or leaving.
func (d *DB) Bindings() ([]Workspace, error) { return d.workspaces("") }

// leavingKey marks an unchosen workspace that is still leaving (Leaving).
func leavingKey(id string) string { return "leaving:" + id }

// SetLeaving marks workspace as leaving because of cause, which every retry decides by: lost
// access never becomes an unchoose, which needs fewer facts to delete (mayDelete). The lost
// access is decided by now, so its count goes.
func (d *DB) SetLeaving(workspace string, cause deleteCause) error {
	name := leavingCauses[cause]
	if name == "" {
		return fmt.Errorf("no workspace leaves because of cause %d", cause)
	}
	if err := d.Set(leavingKey(workspace), name); err != nil {
		return err
	}
	_, err := d.db.Exec(`DELETE FROM config WHERE key=?`, lostKey(workspace))
	return err
}

// ClearLeaving removes workspace's marks: it is chosen again, or gone.
func (d *DB) ClearLeaving(workspace string) error {
	_, err := d.db.Exec(`DELETE FROM config WHERE key IN (?,?)`, leavingKey(workspace), lostKey(workspace))
	return err
}

// leavingCause is why workspace is leaving; a record that names no known cause gives one for
// which mayDelete always says no.
func (d *DB) leavingCause(workspace string) deleteCause {
	v := d.Get(leavingKey(workspace))
	for cause, name := range leavingCauses {
		if name == v {
			return cause
		}
	}
	return causeCount
}

var leavingCauses = map[deleteCause]string{causeUnchoose: "unchoose", causeLost: "lost"}

func (d *DB) workspaces(where string) ([]Workspace, error) {
	rows, err := d.db.Query(`SELECT id,name,dir,cursor,deletes,COALESCE(question,''),COALESCE(root,''),COALESCE(folders,''),COALESCE(answer,0) FROM workspaces LEFT JOIN questions ON workspace=id ` + where + ` ORDER BY dir`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		var w Workspace
		var answer int
		if err := rows.Scan(&w.ID, &w.Name, &w.Dir, &w.Cursor, &w.Deletes, &w.Asked.ID, &w.Asked.Root, &w.Asked.Folders, &answer); err != nil {
			return nil, err
		}
		w.Asked.Allowed, w.Asked.Refused = answer == answerYes, answer == answerNo
		out = append(out, w)
	}
	return out, rows.Err()
}

// PutWorkspace records w, all but its question (Ask, Allow, Refuse, EndAsked).
func (d *DB) PutWorkspace(w Workspace) error {
	_, err := d.db.Exec(`INSERT INTO workspaces(id,name,dir,cursor,deletes) VALUES(?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET name=excluded.name, dir=excluded.dir, cursor=excluded.cursor, deletes=excluded.deletes`,
		w.ID, w.Name, w.Dir, w.Cursor, w.Deletes)
	return err
}

// The answers in questions; 0 is none yet.
const answerYes, answerNo = 1, 2

// Ask records that items, by ID, wait for the user's answer to question id: "" for one missing
// from the folder root, else what a changed one in the replaced folders was then (fingerprint).
// A confirmation given before is over. allow_deletes is an older release's confirmation, which
// was for any delete: it stays 0, so that one asks again.
func (d *DB) Ask(workspace, id, root, folders string, items map[string]string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR REPLACE INTO questions(workspace,question,root,folders) VALUES(?,?,?,?)`, workspace, id, root, folders); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM question_items WHERE workspace=?`, workspace); err != nil {
		return err
	}
	for it, print := range items {
		if _, err := tx.Exec(`INSERT INTO question_items(workspace,item,print) VALUES(?,?,?)`, workspace, it, print); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE workspaces SET deletes=?,allow_deletes=0 WHERE id=?`, len(items), workspace); err != nil {
		return err
	}
	return tx.Commit()
}

// Allow confirms question id, and reports whether that is the one asked.
func (d *DB) Allow(workspace, id string) (bool, error) {
	res, err := d.db.Exec(`UPDATE questions SET answer=? WHERE workspace=? AND question=?`, answerYes, workspace, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Refuse keeps the refusal of workspace's question until a push has acted on it.
func (d *DB) Refuse(workspace string) error {
	_, err := d.db.Exec(`UPDATE questions SET answer=? WHERE workspace=?`, answerNo, workspace)
	return err
}

// AskedIn moves workspace's question to the folder root.
func (d *DB) AskedIn(workspace, root string) error {
	_, err := d.db.Exec(`UPDATE questions SET root=? WHERE workspace=?`, root, workspace)
	return err
}

// EndAsked forgets workspace's question and any answer to it.
func (d *DB) EndAsked(workspace string) error {
	for _, q := range []string{`DELETE FROM questions WHERE workspace=?`, `DELETE FROM question_items WHERE workspace=?`, `UPDATE workspaces SET deletes=0,allow_deletes=0 WHERE id=?`} {
		if _, err := d.db.Exec(q, workspace); err != nil {
			return err
		}
	}
	return nil
}

// Unask takes items out of workspace's question, and so out of the answer to it.
func (d *DB) Unask(workspace string, items []string) error {
	for _, it := range items {
		if _, err := d.db.Exec(`DELETE FROM question_items WHERE workspace=? AND item=?`, workspace, it); err != nil {
			return err
		}
	}
	return nil
}

// AskedItems are the items in workspace's question, as given to Ask.
func (d *DB) AskedItems(workspace string) (map[string]string, error) {
	rows, err := d.db.Query(`SELECT item,print FROM question_items WHERE workspace=?`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, print string
		if err := rows.Scan(&id, &print); err != nil {
			return nil, err
		}
		out[id] = print
	}
	return out, rows.Err()
}

// DropWorkspace forgets a workspace and every item in it, all at once or not at all, but no
// aside: only Engine.forget calls it, once none is left.
func (d *DB) DropWorkspace(id string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	left, asked := leftKey(id, ""), requestKey(id, "")
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM items WHERE workspace=?`, []any{id}},
		{`DELETE FROM retries WHERE workspace=?`, []any{id}},
		{`DELETE FROM questions WHERE workspace=?`, []any{id}},
		{`DELETE FROM question_items WHERE workspace=?`, []any{id}},
		{`DELETE FROM issues WHERE workspace=? AND kind IN ('waiting',?)`, []any{id, unplacedKind}},
		// Which folder it was synced in, which in it a wipe left, a mark of leaving or of suspected
		// lost access, unanswered requests and an unfinished head-back snapshot go with the binding: a
		// later choice starts afresh.
		{`DELETE FROM config WHERE key IN (?,?,?,?,?,?,?)`, []any{folderKey(id), madeKey(id), readerKey(id), keptKey(id), leavingKey(id), lostKey(id), headBackKey(id)}},
		{`DELETE FROM config WHERE key=? OR substr(key,1,length(?)+1)=?||'/' OR substr(key,1,length(?))=?`, []any{left, left, left, asked, asked}},
		{`DELETE FROM config WHERE substr(key,1,length(?))=?`, []any{tempKey(id, ""), tempKey(id, "")}},
		{`DELETE FROM workspaces WHERE id=?`, []any{id}},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// folderKey holds, in config, the ID (folderID) of the folder in which workspace's records
// were last all found (sight).
func folderKey(workspace string) string { return "folder:" + workspace }

// Synced reports whether a pass has found the files of workspace in their folder.
func (d *DB) Synced(workspace string) bool { return d.Get(folderKey(workspace)) != "" }

// madeKey holds, in config, the ID of the workspace folder a snapshot made where none was, until
// it is taken for the synced one: the server's changes in it do not wait (Engine.unanswered).
func madeKey(workspace string) string { return "made:" + workspace }

// Asides lists workspace's recorded asides: the aside's path to the path it was moved from.
func (d *DB) Asides(workspace string) (map[string]string, error) {
	prefix := asideKey(workspace, "")
	rows, err := d.db.Query(`SELECT key,value FROM config WHERE substr(key,1,length(?))=?`, prefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		_, _, r := cutAside(v)
		out[k[len(prefix):]] = r
	}
	return out, rows.Err()
}

// PutAside records, before the move, that the file at r goes aside to rel in the sync root
// with the ID root ("" if it has none). id is the file's own ID (fileID).
func (d *DB) PutAside(workspace, rel, r, root, id string) error {
	return d.Set(asideKey(workspace, rel), root+" "+id+"\n"+r)
}

// cutAside splits an aside's record in the ID of its sync root, its own (each "" in a record
// from before there was one) and its real path.
func cutAside(v string) (root, id, r string) {
	ids, r, ok := strings.Cut(v, "\n")
	if !ok {
		return "", "", v
	}
	root, id, _ = strings.Cut(ids, " ")
	return root, id, r
}

// asideRoot is the ID of the sync root the aside at rel was left in, "" if it had none.
func (d *DB) asideRoot(workspace, rel string) string {
	root, _, _ := cutAside(d.Get(asideKey(workspace, rel)))
	return root
}

// asideID is the ID of the file set aside at rel, "" if its record has none.
func (d *DB) asideID(workspace, rel string) string {
	_, id, _ := cutAside(d.Get(asideKey(workspace, rel)))
	return id
}

// asideCount counts the asides recorded for all workspaces.
func (d *DB) asideCount() (n int, err error) {
	err = d.db.QueryRow(`SELECT count(*) FROM config WHERE substr(key,1,6)='aside:'`).Scan(&n)
	return n, err
}

// tempKey is the record of a temp file a download is in, by its name, which is random: its folder can move.
func tempKey(workspace, name string) string { return "temp:" + workspace + ":" + name }

func (d *DB) dropTemp(workspace, name string) error {
	_, err := d.db.Exec(`DELETE FROM config WHERE key=?`, tempKey(workspace, name))
	return err
}

// DropAside forgets the aside recorded at rel.
func (d *DB) DropAside(workspace, rel string) error {
	_, err := d.db.Exec(`DELETE FROM config WHERE key IN (?,?)`, asideKey(workspace, rel), replacedKey(workspace, rel))
	return err
}

// replacedKey names the content of the synced copy that a download replaces, while that is aside at
// rel: the server has it, so once the download has the name it is not kept.
func replacedKey(workspace, rel string) string { return "replaced:" + workspace + ":" + rel }

const itemCols = `id,workspace,kind,parent,name,revision,digest,size,mtime,path,local_size,local_mtime,local_inode,local_ctime,state,head_back`

func scanItems(rows *sql.Rows, err error) ([]Item, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var i Item
		if err := rows.Scan(&i.ID, &i.Workspace, &i.Kind, &i.Parent, &i.Name, &i.Revision, &i.Digest, &i.Size, &i.Mtime, &i.Path, &i.LocalSize, &i.LocalMtime, &i.LocalInode, &i.LocalCtime, &i.State, &i.HeadBack); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func one(items []Item, err error) (*Item, error) {
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return &items[0], nil
}

func (d *DB) Item(id string) (*Item, error) {
	return one(scanItems(d.db.Query(`SELECT `+itemCols+` FROM items WHERE id=?`, id)))
}

func (d *DB) ItemAt(workspace, path string) (*Item, error) {
	return one(scanItems(d.db.Query(`SELECT `+itemCols+` FROM items WHERE workspace=? AND path=?`, workspace, path)))
}

// Items lists a workspace's items, parents before children.
func (d *DB) Items(workspace string) ([]Item, error) {
	return scanItems(d.db.Query(`SELECT `+itemCols+` FROM items WHERE workspace=? ORDER BY path`, workspace))
}

func (d *DB) Siblings(workspace, parent string) ([]Item, error) {
	return scanItems(d.db.Query(`SELECT `+itemCols+` FROM items WHERE workspace=? AND parent=?`, workspace, parent))
}

func (d *DB) PutItem(i Item) error {
	_, err := d.db.Exec(`INSERT OR REPLACE INTO items(`+itemCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		i.ID, i.Workspace, i.Kind, i.Parent, i.Name, i.Revision, i.Digest, i.Size, i.Mtime, i.Path, i.LocalSize, i.LocalMtime, i.LocalInode, i.LocalCtime, i.State, i.HeadBack)
	return err
}

// readerKey says, in config, whether this account only reads workspace, as last listed: "1", or
// "0" if it may change it. Before any list has said so it is missing, and not known.
func readerKey(workspace string) string { return "reader:" + workspace }

func (d *DB) setReader(workspace string, on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	if d.Get(readerKey(workspace)) == v {
		return nil
	}
	return d.Set(readerKey(workspace), v)
}

// sealedPrefix marks, in config, what is encrypted (api.Marks). A mark outlives the binding of
// its workspace: only the end of the link takes it back (Unseal).
const sealedPrefix = "sealed:"

func (d *DB) Sealed(id string) (on bool, err error) {
	err = d.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM config WHERE key=?)`, sealedPrefix+id).Scan(&on)
	return on, err
}

func (d *DB) Seal(id string) error { return d.Set(sealedPrefix+id, "1") }

// Unseal forgets every mark, at the end of a link.
func (d *DB) Unseal() error {
	_, err := d.db.Exec(`DELETE FROM config WHERE substr(key,1,?)=?`, len(sealedPrefix), sealedPrefix)
	return err
}

// sealedNow reports that workspace, or the whole server, is marked.
func (d *DB) sealedNow(workspace string) (bool, error) {
	if on, err := d.Sealed(api.WholeServer); on || err != nil {
		return on, err
	}
	return d.Sealed(workspace)
}

// keptKey holds, in config, how many files added or edited here stay here because workspace is
// encrypted; it is there once the user was told (Engine.sealed).
func keptKey(workspace string) string { return "kept:" + workspace }

// Encrypted reports whether nothing of workspace syncs because it is encrypted, and how many
// files added or edited here stay here (as of its last full pass).
func (d *DB) Encrypted(workspace string) (on bool, unsent int, err error) {
	on, err = d.sealedNow(workspace)
	if on {
		unsent, _ = strconv.Atoi(d.Get(keptKey(workspace)))
	}
	return on, unsent, err
}

// headBackKey marks, in config, a head-back snapshot that has not finished.
func headBackKey(workspace string) string { return "headback:" + workspace }

// StartHeadBack records that the server went back to an earlier state: a snapshot is due until
// EndHeadBack, and every synced copy is unconfirmed until the server shows it (Item.HeadBack).
func (d *DB) StartHeadBack(workspace string) error {
	if err := d.Set(headBackKey(workspace), "1"); err != nil {
		return err
	}
	_, err := d.db.Exec(`UPDATE items SET head_back=1 WHERE workspace=? AND state='synced'`, workspace)
	return err
}

// SignedInAgain is StartHeadBack for every binding (a leaving one too, since it can be chosen
// again with its files and cursor), in one transaction, after this computer
// signs in again with its bindings kept. The server may have been restored from a backup
// meanwhile, and its head may be past the cursor again, so the cursor cannot tell: the next pass
// takes a snapshot that deletes and overwrites nothing, and a workspace the server no longer
// lists keeps its synced copies in Unsynced/ when its access is found gone. All or none are
// marked, so a crash in between never leaves one workspace to sync from its old cursor.
func (d *DB) SignedInAgain() error {
	ws, err := d.Bindings()
	if err != nil {
		return err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, w := range ws {
		if _, err := tx.Exec(`INSERT INTO config(key,value) VALUES(?,'1') ON CONFLICT(key) DO UPDATE SET value=excluded.value`, headBackKey(w.ID)); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE items SET head_back=1 WHERE workspace=? AND state='synced'`, w.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// EndHeadBack ends the snapshot. Copies it could not settle keep their mark.
func (d *DB) EndHeadBack(workspace string) error {
	_, err := d.db.Exec(`DELETE FROM config WHERE key=?`, headBackKey(workspace))
	return err
}

const under = `workspace=? AND (path=? OR substr(path,1,length(?)+1)=?||'/')`

// DropTree forgets the item at path and everything below it.
func (d *DB) DropTree(workspace, path string) error {
	_, err := d.db.Exec(`DELETE FROM items WHERE `+under, workspace, path, path, path)
	return err
}

// DropFiles forgets the files below path, not the folders.
func (d *DB) DropFiles(workspace, path string) error {
	_, err := d.db.Exec(`DELETE FROM items WHERE kind='file' AND `+under, workspace, path, path, path)
	return err
}

// HasFiles reports whether a file is recorded below path that was on this computer.
func (d *DB) HasFiles(workspace, path string) (has bool, err error) {
	err = d.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM items WHERE kind='file' AND state<>'skipped' AND `+under+`)`, workspace, path, path, path).Scan(&has)
	return has, err
}

// leftKey marks, in config, a folder that a wipe went into and has not removed; rel "" is for all of the workspace.
func leftKey(workspace, rel string) string { return path.Join("left:"+workspace, rel) }

// DropLeft forgets that mark at rel and below it.
func (d *DB) DropLeft(workspace, rel string) error {
	k := leftKey(workspace, rel)
	_, err := d.db.Exec(`DELETE FROM config WHERE key=? OR substr(key,1,length(?)+1)=?||'/'`, k, k, k)
	return err
}

// Tree lists the item at path and everything below it, parents first.
func (d *DB) Tree(workspace, path string) ([]Item, error) {
	return scanItems(d.db.Query(`SELECT `+itemCols+` FROM items WHERE `+under+` ORDER BY path`, workspace, path, path, path))
}

// MoveTree rewrites the paths of the item at from and everything below it.
// A skipped record there (a case twin, a refused name) gives way; its own change re-adds it.
func (d *DB) MoveTree(workspace, from, to string) error {
	if _, err := d.db.Exec(`DELETE FROM items WHERE state='skipped' AND `+under, workspace, to, to, to); err != nil {
		return err
	}
	_, err := d.db.Exec(`UPDATE items SET path=?||substr(path,length(?)+1) WHERE `+under, to, from, workspace, from, from, from)
	return err
}

// AddRetry remembers a download that failed, so the next pull tries it again. fresh is false
// when the file was already waiting, so a repeated failure need not be announced again.
func (d *DB) AddRetry(workspace string, f api.File) (fresh bool, err error) {
	b, err := json.Marshal(f)
	if err != nil {
		return false, err
	}
	res, err := d.db.Exec(`UPDATE retries SET file=? WHERE workspace=? AND id=?`, string(b), workspace, f.ID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return false, err
	}
	_, err = d.db.Exec(`INSERT INTO retries(id,workspace,file) VALUES(?,?,?)`, f.ID, workspace, string(b))
	return err == nil, err
}

func (d *DB) DropRetry(workspace, id string) error {
	_, err := d.db.Exec(`DELETE FROM retries WHERE workspace=? AND id=?`, workspace, id)
	return err
}

func (d *DB) Retries(workspace string) ([]api.File, error) {
	rows, err := d.db.Query(`SELECT file FROM retries WHERE workspace=?`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.File
	for rows.Next() {
		var s string
		var f api.File
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(s), &f) == nil {
			out = append(out, f)
		}
	}
	return out, rows.Err()
}

func (d *DB) AddIssue(workspace, path, kind, detail string) error {
	_, err := d.db.Exec(`INSERT INTO issues(workspace,path,kind,detail,created) VALUES(?,?,?,?,?)`, workspace, path, kind, detail, time.Now().Unix())
	return err
}

// DropIssue takes an issue that is settled off the list.
func (d *DB) DropIssue(workspace, path, detail string) error {
	_, err := d.db.Exec(`DELETE FROM issues WHERE workspace=? AND path=? AND detail=?`, workspace, path, detail)
	return err
}

// unplacedKind lists a new file of the server's that this disk cannot take (Engine.unplaced).
const unplacedKind = "unplaced"

// Unplaced counts those of workspace.
func (d *DB) Unplaced(workspace string) (n int, err error) {
	err = d.db.QueryRow(`SELECT count(*) FROM issues WHERE workspace=? AND kind=?`, workspace, unplacedKind).Scan(&n)
	return n, err
}

// SetUnplaced takes the listed ones that are not in still, by path, off the list.
func (d *DB) SetUnplaced(workspace string, still map[string]bool) error {
	issues, err := d.Issues()
	for _, i := range issues {
		if i.Workspace == workspace && i.Kind == unplacedKind && !still[i.Path] {
			err = errors.Join(err, d.DropIssue(workspace, i.Path, i.Detail))
		}
	}
	return err
}

// AddIssueOnce adds an issue unless the same one is already listed.
func (d *DB) AddIssueOnce(workspace, path, kind, detail string) error {
	_, err := d.db.Exec(`INSERT INTO issues(workspace,path,kind,detail,created) SELECT ?,?,?,?,?
		WHERE NOT EXISTS (SELECT 1 FROM issues WHERE workspace=? AND path=? AND kind=?)`,
		workspace, path, kind, detail, time.Now().Unix(), workspace, path, kind)
	return err
}

// SetWaiting makes waiting, a detail by path, the workspace's issues of kind waiting and returns
// the new ones; what no longer waits, or for another reason, leaves the list.
func (d *DB) SetWaiting(workspace string, waiting map[string]string) (added []string, err error) {
	rows, err := d.db.Query(`SELECT path,detail FROM issues WHERE workspace=? AND kind='waiting'`, workspace)
	if err != nil {
		return nil, err
	}
	listed := map[string]string{}
	for rows.Next() {
		var p, detail string
		if err := rows.Scan(&p, &detail); err != nil {
			rows.Close()
			return nil, err
		}
		listed[p] = detail
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for p, detail := range listed {
		if waiting[p] == detail {
			continue
		}
		if _, err := d.db.Exec(`DELETE FROM issues WHERE workspace=? AND kind='waiting' AND path=?`, workspace, p); err != nil {
			return nil, err
		}
	}
	for _, p := range slices.Sorted(maps.Keys(waiting)) {
		if listed[p] != waiting[p] {
			if err := d.AddIssue(workspace, p, "waiting", waiting[p]); err != nil {
				return added, err
			}
			added = append(added, p)
		}
	}
	return added, nil
}

func (d *DB) Issues() ([]Issue, error) {
	rows, err := d.db.Query(`SELECT id,workspace,path,kind,detail,created FROM issues ORDER BY id DESC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Issue
	for rows.Next() {
		var i Issue
		if err := rows.Scan(&i.ID, &i.Workspace, &i.Path, &i.Kind, &i.Detail, &i.Created); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func (d *DB) Log(level, message string) error {
	if _, err := d.db.Exec(`INSERT INTO activity(created,level,message) VALUES(?,?,?)`, time.Now().Unix(), level, message); err != nil {
		return err
	}
	_, err := d.db.Exec(`DELETE FROM activity WHERE id <= (SELECT max(id) FROM activity) - 1000`)
	return err
}

func (d *DB) Activity(after int64) ([]Activity, error) {
	rows, err := d.db.Query(`SELECT id,created,level,message FROM activity WHERE id>? ORDER BY id DESC LIMIT 200`, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Activity
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.ID, &a.Created, &a.Level, &a.Message); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SetConfig commits an account's non-secret metadata together.
func (d *DB) SetConfig(values map[string]string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, v := range values {
		if _, err := tx.Exec(`INSERT INTO config(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}
