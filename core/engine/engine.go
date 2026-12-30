// Package engine keeps chosen KyDrive workspaces in folders under a local sync root. One pass
// (Sync) pulls the server's changes, then pushes local ones. No path deletes a local edit
// that never uploaded: such files are renamed to a conflict copy or moved to Unsynced/.
package engine

import (
	"cmp"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

var (
	ErrRevoked   = errors.New("this " + brand.Device + "'s link was revoked")
	ErrSignedOut = errors.New(brand.Name + " no longer accepts this " + brand.Device + "'s credentials")
	// ErrOrgNotActive ends nothing: every file and the link stay, and syncing goes on by itself.
	ErrOrgNotActive    = errors.New(brand.Name + " is not active for your organization. Your files stay on this " + brand.Device + ", and syncing goes on by itself when it is active again")
	ErrWipeUnconfirmed = errors.New("the server said that this " + brand.Device + "'s synced files are to be removed, but did not confirm it. Syncing has stopped, every file stays, and " + brand.Name + " asks again")
)

// Unsynced is the folder under the root that keeps edits the server never received.
const Unsynced = "Unsynced"

type Engine struct {
	Root     string
	Hold     func() error // nil, or fails while another app may use Root; asked before every operation
	Device   string       // names conflict copies
	DB       *DB
	API      *api.Client
	Settle   time.Duration // a local file uploads once unchanged this long
	CaseFold bool          // the file system ignores case (Windows, macOS)
	WinNames bool          // skip names Windows cannot hold
	Now      func() time.Time
	Context  context.Context // cancellation for local work, including a resumed wipe
	Memory   *Memory         // kept by the daemon across passes; nil in tests that need none
	Unread   bool            // the saved credential could not be read (yet), so API has none

	// Clock is monotonic time, for the lost-access count; nil counts from the process start.
	Clock func() time.Duration

	// plain holds, by ID, the workspaces this pass has checked for encryption (sync): every
	// request about files goes through one of them.
	plain map[string]*api.Plain
	// Unsettled is set by a pass that skipped a file still being written.
	Unsettled bool
	// leftFolder is set by an evict of a whole workspace that left a folder not known to be the synced one.
	leftFolder bool
}

// errOutside refuses a path that would leave the workspace folder.
var errOutside = errors.New("path leaves the workspace folder")

// errLinked refuses a path under a link (a folder moved elsewhere, a link left in its place).
var errLinked = errors.New("a folder above it is a link")

// dir is the workspace's folder under the root.
func (e *Engine) dir(w Workspace) string { return filepath.Join(e.Root, w.Dir) }

// abs resolves rel inside the workspace folder. It refuses a rel that is not local, and one
// with an ancestor that is a symlink or a Windows junction, so no server name or local link
// can lead outside.
func (e *Engine) abs(w Workspace, rel string) (string, error) {
	root := e.dir(w)
	if rel == "" {
		return root, nil
	}
	r := filepath.FromSlash(rel)
	if !filepath.IsLocal(w.Dir) || !filepath.IsLocal(r) || strings.ContainsRune(rel, '\\') {
		return "", errOutside
	}
	p := root
	for _, part := range strings.Split(filepath.Dir(r), string(filepath.Separator)) {
		if part == "." {
			break
		}
		p = filepath.Join(p, part)
		// A Windows junction (a folder moved to another disk) is irregular, not a symlink.
		if fi, err := os.Lstat(p); err == nil && fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return "", errLinked
		}
	}
	return filepath.Join(root, r), nil
}

func (e *Engine) warn(format string, a ...any) {
	message := strings.ReplaceAll(fmt.Sprintf(format, a...), e.Root, "<sync root>")
	if home, err := os.UserHomeDir(); err == nil {
		message = strings.ReplaceAll(message, home, "~")
	}
	e.DB.Log("warn", message)
}

// Choose sets the synced workspaces. A newly chosen one gets a folder named after it; one no
// longer chosen is evicted.
func (e *Engine) Choose(ctx context.Context, ids []string) error {
	if err := e.checkRoot(); err != nil {
		return err
	}
	e.Context = ctx
	check, err := e.API.Check(ctx, e.DB)
	if err != nil {
		return e.fail(err)
	}
	list := check.List
	current, err := e.DB.Workspaces()
	if err != nil {
		return err
	}
	// Refused before anything changes. One that syncs already may stay chosen: sealed keeps it.
	for _, s := range list {
		if !slices.Contains(ids, s.ID) || slices.ContainsFunc(current, func(w Workspace) bool { return w.ID == s.ID }) {
			continue
		}
		if _, err := check.Plain(s.ID); err != nil {
			return fmt.Errorf("%s was not chosen: %w", s.Name, err)
		}
	}
	// A leaving workspace chosen again keeps its folder and binding.
	leaving, err := e.DB.Leaving()
	if err != nil {
		return err
	}
	for _, w := range leaving {
		if slices.Contains(ids, w.ID) {
			if err := e.DB.ClearLeaving(w.ID); err != nil {
				return err
			}
			current = append(current, w)
		}
	}
	// Noted before anything goes: a removal cut short goes on, and nothing comes back.
	for _, w := range current {
		if !slices.Contains(ids, w.ID) {
			if err := e.DB.SetLeaving(w.ID, causeUnchoose); err != nil {
				return err
			}
		}
	}
	taken := []string{Unsynced}
	for _, w := range current {
		if !slices.Contains(ids, w.ID) {
			if err := e.leave(w, causeUnchoose); err != nil {
				if e.canceled() != nil {
					return e.canceled()
				}
				e.warn("%s is not removed from this %s yet; %s tries again: %v", w.Name, brand.Device, brand.Name, err)
			}
		}
	}
	// Leaving ones too: a folder name is taken while its binding stays, even gone from disk.
	kept, err := e.DB.Bindings()
	if err != nil {
		return err
	}
	for _, w := range kept {
		taken = append(taken, w.Dir)
	}
	// Retained files may belong to a previous account; a new workspace gets a fresh folder.
	entries, err := os.ReadDir(e.Root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		taken = append(taken, entry.Name())
	}
	slices.SortFunc(list, func(a, b api.Workspace) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	for _, s := range list {
		if !slices.Contains(ids, s.ID) || slices.ContainsFunc(current, func(w Workspace) bool { return w.ID == s.ID }) {
			continue
		}
		dir := folderName(s.Name)
		for i := 2; ; i++ {
			if err := e.canceled(); err != nil {
				return err
			}
			_, err := os.Lstat(filepath.Join(e.Root, dir))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if errors.Is(err, fs.ErrNotExist) && !slices.ContainsFunc(taken, func(t string) bool { return strings.EqualFold(t, dir) }) {
				break
			}
			dir = fitName(folderName(s.Name), fmt.Sprintf(" (%d)", i), "")
		}
		taken = append(taken, dir)
		if err := e.DB.PutWorkspace(Workspace{ID: s.ID, Name: s.Name, Dir: dir, Cursor: -1}); err != nil {
			return err
		}
		if err := e.DB.setReader(s.ID, s.Role == "reader"); err != nil {
			return err
		}
	}
	return nil
}

// missing reports that p is known not to exist.
func missing(p string) bool { _, err := os.Lstat(p); return errors.Is(err, fs.ErrNotExist) }

func folderName(name string) string {
	name = strings.Trim(strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`/\<>:"|?*`, r) {
			return '_'
		}
		return r
	}, name), " .")
	if name == "" || !windowsName(name) {
		return "Workspace"
	}
	return name
}

// ConfirmDeletes answers the large-delete guard. Refusing re-downloads what was deleted; of what
// changed in a replaced folder both versions are kept (sight.refuse).
// Allowing is an answer to question (Asked.ID), so it covers what the user was shown and
// nothing that went missing since: to an older question it is refused.
func (e *Engine) ConfirmDeletes(workspace, question string, allow bool) error {
	ws, err := e.DB.Workspaces()
	if err != nil {
		return err
	}
	for _, w := range ws {
		if err := e.canceled(); err != nil {
			return err
		}
		if w.ID == workspace {
			if !allow {
				w.Deletes, w.Cursor = 0, -1
				end := e.DB.EndAsked
				if w.Asked.Folders != "" {
					end = e.DB.Refuse
				}
				return errors.Join(end(w.ID), e.DB.PutWorkspace(w))
			}
			if w.Deletes == 0 {
				return nil // nothing waits any more
			}
			if ok, err := e.DB.Allow(w.ID, question); ok || err != nil {
				return err
			}
			return fmt.Errorf("the files missing from %s are not the ones you were asked about any more. Nothing was sent to %s; look at the new question", w.Name, brand.Name)
		}
	}
	return fmt.Errorf("workspace %s is not synced", workspace)
}

// Sync runs one full pass over every chosen workspace: pull, then a scan and push.
func (e *Engine) Sync(ctx context.Context) error { return e.fail(e.sync(ctx, true)) }

// madePrefix names a folder until it is moved into its place. One that a crash left is empty.
const madePrefix = ".kydrive-new-"

// makeWorkspaceFolder makes the folder at p, where nothing may be, and returns its ID
// (folderID). The ID is read from the open folder under a name of its own, which is then moved
// into place without replacing anything, so it is never that of another folder that took the
// place meanwhile. It is "" where that cannot be told: a disk with no safe move, or no folder IDs.
func (e *Engine) makeWorkspaceFolder(p string) (string, error) {
	if err := os.MkdirAll(e.Root, 0o755); err != nil {
		return "", err
	}
	if err := e.hold(); err != nil { // the sync folder may be new too
		return "", err
	}
	left, err := os.ReadDir(e.Root)
	if err != nil {
		return "", err
	}
	for _, d := range left {
		if d.IsDir() && strings.HasPrefix(d.Name(), madePrefix) {
			os.Remove(filepath.Join(e.Root, d.Name())) // only if empty
		}
	}
	made := filepath.Join(e.Root, madePrefix+crand.Text())
	if err := os.Mkdir(made, 0o755); err != nil {
		return "", err
	}
	id, err := IDAt(made)
	if err == nil {
		err = renameNew(made, p)
	}
	if err != nil {
		os.Remove(made)
	}
	if errors.Is(err, errNoSafeMove) {
		return "", os.Mkdir(p, 0o755)
	}
	return id, err
}

// IDAt is the ID (folderID) of the folder at p. It is closed again: Windows moves no open one.
func IDAt(p string) (string, error) {
	r, err := os.OpenRoot(p)
	if err != nil {
		return "", err
	}
	defer r.Close()
	id, born, err := opened(r)
	return folderID(id, born), err
}

// testMade, set only by tests, runs once the workspace folder is made for confirmed deletes.
var testMade func()

// Poll pulls server changes only.
func (e *Engine) Poll(ctx context.Context) error { return e.fail(e.sync(ctx, false)) }

func (e *Engine) sync(ctx context.Context, local bool) error {
	if err := e.checkRoot(); err != nil {
		return err
	}
	e.Context = ctx
	check, err := e.API.Check(ctx, e.DB)
	if err != nil {
		return err
	}
	list := check.List
	e.plain = map[string]*api.Plain{}
	// Upgrade a previously linked computer using its existing device credential. Keep
	// the old refusal when an older server has no account route; other errors fail closed.
	if e.DB.Get("identity_checked") == "" {
		account, err := e.API.DeviceAccount(ctx)

		if err == nil {
			// Complete hosted claims are authoritative; local IDs belong to legacy servers.
			if held := e.DB.Get("user_id"); account.Issuer == "" && held != "" && held != account.UserID {
				return errors.New(brand.Name + " returned a different account identity")
			}
			if held := e.DB.Get("issuer"); held != "" && (held != account.Issuer || e.DB.Get("sub") != account.Sub || e.DB.Get("org_id") != account.OrgID) {
				return errors.New(brand.Name + " returned a different sign-in account")
			}
			if err := e.DB.SetConfig(map[string]string{"user_id": account.UserID, "user": account.User, "issuer": account.Issuer, "sub": account.Sub, "org_id": account.OrgID, "identity_checked": "1"}); err != nil {
				return err
			}
		} else if api.Status(err) != 404 {
			return err
		} else if err := e.DB.Set("identity_checked", "1"); err != nil {
			return err
		}

	} else {
		e.API.LearnIdentity(ctx)
	}
	ws, err := e.DB.Workspaces()
	if err != nil {
		return err
	}
	// A second list, read at most once a pass and only when a decision needs it.
	again := sync.OnceValues(func() ([]api.Workspace, error) { return e.API.Workspaces(ctx) })
	var failed error
	leaving, err := e.DB.Leaving()
	if err != nil {
		return err
	}
	for _, w := range leaving {
		if err := e.leave(w, e.DB.leavingCause(w.ID)); err != nil {
			if c := e.canceled(); c != nil {
				return c
			}
			failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
		}
	}
	for _, w := range ws {
		if err := e.canceled(); err != nil {
			return err
		}
		if err := e.checkRoot(); err != nil { // a pass can be long
			return err
		}
		// What a crash left moved aside is back before anything reads the folder.
		if err := e.recoverAsides(w, false); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
			continue
		}
		i := slices.IndexFunc(list, func(s api.Workspace) bool { return s.ID == w.ID })
		if i >= 0 {
			if err := e.DB.setReader(w.ID, list[i].Role == "reader"); err != nil {
				return err
			}
		}
		if _, marked := e.DB.lostMark(w.ID); i < 0 || marked {
			// Left out of the list, or suspected lost: access is checked before anything syncs.
			// A file that cannot go yet keeps the binding for the next pass, not the others.
			ok, err := e.checkAccess(ctx, w, i >= 0, again, local)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
			}
			if !ok {
				continue
			}
		}
		if e.plain[w.ID], err = check.Plain(w.ID); api.IsEncrypted(err) {
			if err := e.sealed(w, local); err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
			}
			continue
		} else if err != nil {
			return err
		}
		// The workspace folder moved elsewhere with a link (a Windows junction) left in its place:
		// nothing syncs through it, or what the scan cannot see would be trashed.
		if fi, err := os.Lstat(e.dir(w)); err == nil && fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			failed = errors.Join(failed, fmt.Errorf("%s: %s is a link; %s does not sync through links. Move the folder back to sync it", w.Name, e.dir(w), brand.Name))
			continue
		}
		if w.Cursor >= 0 && !(w.Asked.Allowed && w.Asked.Root == AskedGone) && list[i].Role != "reader" && missing(e.dir(w)) {
			// A pull would recreate the folder and the push then trash what is missing from it,
			// so the guard is armed first. Confirmed deletes still pull first: the server may
			// have new files in the folders about to be trashed.
			if !local {
				continue
			}
			if err := e.deletes(ctx, w, nil, true, &waits{}); api.IsEncrypted(err) {
				continue // found just now: the next pass says so, as below
			} else if err != nil {
				return err
			}
			if w, err = e.workspace(w.ID); err != nil {
				return err
			}
			if w.ID == "" || w.Deletes > 0 {
				continue // held for ConfirmDeletes
			}
		}
		if w.Asked.Allowed && w.Asked.Root == AskedGone && local {
			// The pull needs a folder. Only this one, made here, is covered by the answer about
			// the folder that was missing; one that someone else put there is asked about.
			id, err := e.makeWorkspaceFolder(e.dir(w))
			if err != nil && !errors.Is(err, fs.ErrExist) {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
				continue
			}
			if testMade != nil {
				testMade()
			}
			if id != "" {
				if err := e.DB.AskedIn(w.ID, id); err != nil {
					return err
				}
				w.Asked.Root = id // or the pull puts off what changed there (unanswered), and the push trashes it unseen
			}
		}
		w.reader = list[i].Role == "reader"
		err := e.pull(ctx, w, list[i].Head)
		if api.IsEncrypted(err) { // since this pass began
			if err := e.sealed(w, local); err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
			}
			continue
		}
		if refused(err) {
			if err := e.suspect(w, again, true); err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := e.placed(w); err != nil {
			return err
		}
		if !local {
			continue
		}
		if list[i].Role == "reader" {
			// A reader sends nothing; its local edits are listed so they are not lost unseen.
			if err := e.readerEdits(w); err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
			}
			continue
		}
		if w, err := e.workspace(w.ID); err != nil {
			return err
		} else if w.ID != "" {
			err := e.push(ctx, w)
			if api.IsEncrypted(err) {
				err = e.sealed(w, local)
			}
			if err != nil {
				if ctx.Err() != nil || api.Status(err) != 0 || errors.As(err, new(*url.Error)) {
					return err
				}
				// One workspace's local trouble (an unreadable folder) does not keep the others.
				failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
			}
		}
	}
	e.settled()
	return failed
}

const sealedWhy = "stays on this " + brand.Device + ": its workspace is encrypted, and this app cannot send files there yet. To use the file elsewhere, copy it out of this folder"

// sealed is the pass of a workspace that was chosen and is encrypted now, or whose server is: no
// request about its files is made and nothing on the disk changes. What was added or edited here
// is counted and listed until this app can sync it, or it is copied elsewhere and removed.
func (e *Engine) sealed(w Workspace, local bool) error {
	first := e.DB.Get(keptKey(w.ID)) == ""
	if !local && !first {
		return nil
	}
	waiting, err := e.held(w)
	if err != nil {
		return err
	}
	n := 0
	if err := e.edits(w, func(rel string) error { n++; waiting[rel] = sealedWhy; return nil }); err != nil {
		return err
	}
	if _, err := e.DB.SetWaiting(w.ID, waiting); err != nil {
		return err
	}
	if err := e.DB.Set(keptKey(w.ID), strconv.Itoa(n)); err != nil {
		return err
	}
	if first {
		e.warn("%s is encrypted now, and this app cannot sync encrypted files yet. Its files stay on this %s, and nothing is sent or received. Added or edited here and not sent: %d", w.Name, brand.Device, n)
	}
	return nil
}

// EncryptedName names a workspace here that is encrypted now, "" if none is.
func (e *Engine) EncryptedName() (string, error) {
	ws, err := e.DB.Bindings()
	for _, w := range ws {
		if on, serr := e.DB.sealedNow(w.ID); on || serr != nil {
			return w.Name, serr
		}
	}
	return "", err
}

// edits calls each with every file added or edited here since the last sync.
func (e *Engine) edits(w Workspace, each func(rel string) error) error {
	entries, err := e.scan(w)
	if err != nil {
		return err
	}
	for _, n := range entries {
		if err := e.canceled(); err != nil {
			return err
		}
		if n.dir() {
			continue
		}
		it, err := e.DB.ItemAt(w.ID, n.rel)
		if err != nil {
			return err
		}
		if it != nil && (it.State == "skipped" || it.Kind != "file" || !e.changed(*it, n.p, n.fi)) {
			continue
		}
		if it != nil && it.State == "synced" && n.fi.Size() == it.Size && e.sameCopy(it, n) {
			if err := e.DB.PutItem(*it); err != nil {
				return err
			}
			continue
		}
		if err := e.canceled(); err != nil {
			return err
		}
		if err := each(n.rel); err != nil {
			return err
		}
	}
	return e.canceled()
}

// recordFolders records which folder holds a reader's synced files, as a push does.
func (e *Engine) recordFolders(w Workspace, held map[string]string) error {
	root, err := IDAt(e.dir(w))
	if err != nil {
		return nil // gone, or cannot be read: a later pass records it
	}
	entries, err := e.scan(w)
	if err != nil {
		return err
	}
	items, err := e.DB.Items(w.ID)
	if err != nil {
		return err
	}
	see := e.sight(w, root, items, entries)
	if err := errors.Join(see.settle(entries, held), see.record()); err != nil && !errors.Is(err, errAway) {
		return err
	}
	return nil
}

// readerEdits lists files added or edited in a reader workspace, once each: they never upload.
func (e *Engine) readerEdits(w Workspace) error {
	err := e.edits(w, func(rel string) error {
		return e.DB.AddIssueOnce(w.ID, rel, "readonly", "read-only workspace; not uploaded")
	})
	if err != nil {
		return err
	}
	held, err := e.held(w)
	if err != nil {
		return err
	}
	if _, err := e.DB.SetWaiting(w.ID, held); err != nil { // nothing else: a reader has nothing to send
		return err
	}
	if err := e.recordFolders(w, held); err != nil {
		return err
	}
	// A synced copy deleted here comes back with a restore snapshot: kept as a pending
	// delete, it would trash the file on the server once the user can edit.
	if w, err = e.workspace(w.ID); err != nil || w.ID == "" {
		return err
	}
	items, err := e.DB.Items(w.ID)
	if err != nil {
		return err
	}
	retries, err := e.DB.Retries(w.ID)
	if err != nil {
		return err
	}
	waiting := make(map[string]bool, len(retries))
	for _, f := range retries {
		if err := e.canceled(); err != nil {
			return err
		}
		waiting[f.ID] = true
	}
	for _, it := range items {
		if err := e.canceled(); err != nil {
			return err
		}
		// One waiting in retries (a download backing off) comes with its retry instead.
		if waiting[it.ID] {
			continue
		}
		if p, err := e.abs(w, it.Path); err == nil && it.State == "synced" && missing(p) {
			if err := e.canceled(); err != nil {
				return err
			}
			w.Cursor = -1
			return e.DB.PutWorkspace(w)
		}
	}
	return e.canceled()
}

// workspace re-reads a chosen workspace; ID is empty once it is gone.
func (e *Engine) workspace(id string) (Workspace, error) {
	ws, err := e.DB.Workspaces()
	if i := slices.IndexFunc(ws, func(x Workspace) bool { return x.ID == id }); i >= 0 {
		return ws[i], err
	}
	return Workspace{}, err
}

// fail turns a revoked or refused credential, or a certificate change the server did not
// vouch for, into ErrRevoked or ErrSignedOut, wiping first
// when the server says so.
func (e *Engine) fail(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, api.ErrPinChanged) {
		return errors.Join(ErrSignedOut, err)
	}
	if api.OrgNotActive(err) {
		return ErrOrgNotActive
	}
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Status != 401 {
		return err
	}
	if !ae.Revoked() {
		return ErrSignedOut
	}
	if ae.Wipe {
		if err := e.confirmWipe(); err != nil {
			return err
		}
		if werr := e.StartWipe(); werr != nil {
			return errors.Join(ErrRevoked, werr)
		}
	} else {
		e.warn("This " + brand.Device + " was revoked; syncing stopped and files were kept")
	}
	return ErrRevoked
}

// confirmWipe asks again, by two routes on new connections, before files are removed: only the
// server's own answer on both, revoked with a wipe, confirms it. Anything else (no answer, a
// proxy's page, another verdict) keeps every file, and the next pass asks again.
func (e *Engine) confirmWipe() error {
	ctx := e.Context
	if ctx == nil {
		ctx = context.Background()
	}
	for _, ask := range []func(*api.Client) error{
		func(c *api.Client) error { _, err := c.DeviceAccount(ctx); return err },
		func(c *api.Client) error { _, err := c.Workspaces(ctx); return err },
	} {
		var ae *api.Error
		if err := ask(e.API.Fresh()); !errors.As(err, &ae) || !ae.Revoked() || !ae.Wipe {
			if c := e.canceled(); c != nil {
				return c
			}
			return ErrWipeUnconfirmed
		}
	}
	return nil
}

// hasCopies reports whether a synced copy of w is still recorded; forget waits for its asides.
func (e *Engine) hasCopies(w Workspace) (bool, error) {
	items, err := e.DB.Items(w.ID)
	return slices.ContainsFunc(items, func(it Item) bool { return it.Kind == "file" && it.State == "synced" }), err
}

func (w *WipeWaits) add(more *WipeWaits) {
	w.Folders, w.Unsure = append(w.Folders, more.Folders...), append(w.Unsure, more.Unsure...)
}

func (w *WipeWaits) orNil() error {
	if len(w.Folders)+len(w.Unsure) == 0 {
		return nil
	}
	return w
}

// WipeCan reports, before anything is removed, the folders a wipe would leave (WipeWaits).
func (e *Engine) WipeCan() error {
	ws, err := e.DB.Bindings()
	if err != nil {
		return err
	}
	away := &WipeWaits{}
	for _, w := range ws {
		waits, err := e.waits(w)
		if err != nil {
			return err
		}
		away.add(waits)
	}
	return away.orNil()
}

// Wipe removes the synced files of every workspace, leaving ones too, and moves unuploaded edits
// to Unsynced/. A folder that is not the synced one, or that cannot be recognised, is left as it
// is and waited for (WipeWaits), however little is recorded in it; its workspace stays bound.
func (e *Engine) Wipe() error {
	ws, err := e.DB.Bindings()
	if err != nil {
		return err
	}
	var failed error
	away := &WipeWaits{}
	for _, w := range ws {
		if err := e.canceled(); err != nil {
			return err
		}
		waits, err := e.wipe(w)
		if err == nil && waits.orNil() == nil {
			err = e.unbind(w)
		}
		failed = errors.Join(failed, err) // the other workspaces still go
		away.add(waits)
	}
	return errors.Join(failed, away.orNil())
}

// StartWipe records a wipe, which the server has confirmed or the person chosen, and runs it, so
// what cannot go yet is removed by a later ResumeWipe.
func (e *Engine) StartWipe() error {
	// It takes over from an unfinished release, which would forget bindings it still needs.
	if err := e.DB.SetConfig(map[string]string{wipeKey: wipeConfirmed, releaseKey: ""}); err != nil {
		return err
	}
	return e.ResumeWipe()
}

// wipeKey marks a wipe that has not finished; it survives a restart. Its value is wipeConfirmed;
// a release up to 0.7.3 wrote "1", after a single answer of the server (dropOldWipe).
// waitKey is since when it has waited for a folder (WipeWaits), in Unix seconds.
const (
	wipeKey       = "wipe"
	wipeConfirmed = "confirmed"
	waitKey       = "wipe_waits"
)

// waitAtMost is how long a wipe waits for a folder; after that its files stay (KeepFiles).
const waitAtMost = 365 * 24 * time.Hour

// ResumeWipe finishes a pending wipe. It needs no credentials, so it runs after a revoke.
func (e *Engine) ResumeWipe() error {
	switch e.DB.Get(wipeKey) {
	case "":
		return nil
	case wipeConfirmed:
	default:
		return e.dropOldWipe()
	}
	if err := e.Wipe(); err != nil {
		var away *WipeWaits
		if !errors.As(err, &away) {
			return err
		}
		since, _ := strconv.ParseInt(e.DB.Get(waitKey), 10, 64)
		if since == 0 {
			e.warn("%v", away)
			return errors.Join(err, e.DB.Set(waitKey, strconv.FormatInt(time.Now().Unix(), 10)))
		}
		if time.Since(time.Unix(since, 0)) < waitAtMost {
			return err
		}
		return e.KeepFiles()
	}
	e.warn("This "+brand.Device+"'s synced files were removed; unuploaded edits are in %s", Unsynced)
	return e.DB.SetConfig(map[string]string{wipeKey: "", waitKey: ""})
}

// dropOldWipe ends a wipe that an older release recorded: nothing confirmed it, so what is left of
// the files stays. With a credential, or one that cannot be read now, that is all: the server
// decides at the next request, and a wipe it still wants is confirmed then (confirmWipe). Without
// one the server can't be asked, so the bindings go too, as in an unlink that keeps files.
func (e *Engine) dropOldWipe() error {
	if e.API.Token != "" || e.Unread {
		return e.DB.SetConfig(map[string]string{wipeKey: "", waitKey: ""})
	}
	if err := e.DB.SetConfig(map[string]string{wipeKey: "", waitKey: "", releaseKey: "1"}); err != nil {
		return err
	}
	e.warn("An earlier version of %s had begun to remove this %s's synced files. That was never confirmed, so the files that are left stay where they are", brand.Name, brand.Device)
	return e.ResumeRelease()
}

// KeepFiles ends a wipe's wait for folders that are not coming back: their files stay where they
// are, no longer synced, and what this computer knew of them is forgotten. A copy left aside there
// keeps its record until it has its name back, as in an unlink that keeps files (Release).
func (e *Engine) KeepFiles() error {
	if e.DB.Get(wipeKey) != wipeConfirmed {
		return nil
	}
	ws, err := e.DB.Bindings()
	if err != nil {
		return err
	}
	left, release := 0, ""
	var failed error
	for _, w := range ws {
		waits, err := e.waits(w)
		if err == nil && waits.orNil() != nil && e.synced(w) == nil {
			// Only a folder in it waits: the rest goes first.
			if waits, err = e.wipe(w); err == nil && waits.orNil() == nil {
				err = e.unbind(w)
			}
		}
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		} else if waits.orNil() == nil {
			left++ // back meanwhile, or a file in it cannot go yet: the wipe goes on
			continue
		}
		if asides, err := e.DB.Asides(w.ID); err != nil {
			return err
		} else if len(asides) > 0 {
			release = "1"
			continue
		}
		if err := e.forget(w); err != nil {
			return err
		}
		e.warn("The files in %s were not removed and stay where they are; %s has forgotten them", strings.Join(append(waits.Folders, waits.Unsure...), " and "), brand.Name)
	}
	if failed != nil {
		return failed // the wait, and so its year, goes on
	}
	if left > 0 {
		return e.DB.Set(waitKey, "")
	}
	if err := e.DB.SetConfig(map[string]string{wipeKey: "", waitKey: "", releaseKey: release}); err != nil {
		return err
	}
	return e.ResumeRelease()
}

// LostAfter is how long a workspace must stay lost, counted as below, before its synced copies
// are removed. Until then it is only suspected lost: it neither pulls nor pushes, and every
// file stays. A revoke, with or without wipe, and an unchoose act at once.
const LostAfter = 15 * time.Minute

// lostSpread bounds a random wait added to LostAfter for each suspicion, so the computers that
// lost the same workspace do not all ask at once.
const lostSpread = 2 * time.Minute

// countCap is the most one pass adds to the count: a poll interval (45 s) and some. Time
// asleep, a core that was not running and a clock set forward never count for more.
const countCap = 90 * time.Second

// lostKey holds, in config, the lostMark of a workspace suspected lost. It survives a restart
// and goes with the binding (DropWorkspace).
func lostKey(id string) string { return "lost:" + id }

// lostMark is how long a workspace has been counted lost. The count is of monotonic time
// between passes that found it lost, never the wall clock, so setting the clock changes nothing.
type lostMark struct {
	Counted    time.Duration `json:"counted"`
	Spread     time.Duration `json:"spread"`     // this suspicion's random part of the wait
	Unuploaded int           `json:"unuploaded"` // files added or edited here, for the status
}

// lostMark reads workspace id's mark; one that cannot be read counts from zero.
func (d *DB) lostMark(id string) (m lostMark, marked bool) {
	v := d.Get(lostKey(id))
	if v == "" {
		return m, false
	}
	json.Unmarshal([]byte(v), &m)
	return m, true
}

func (d *DB) putMark(id string, m lostMark) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return d.Set(lostKey(id), string(b))
}

// AccessCheck reports whether workspace id is paused while its access is checked, and how many
// files added or edited here wait to upload (as of its last full pass).
func (d *DB) AccessCheck(id string) (checking bool, unuploaded int) {
	m, marked := d.lostMark(id)
	return marked, m.Unuploaded
}

func (e *Engine) clock() time.Duration {
	if e.Clock != nil {
		return e.Clock()
	}
	return time.Since(started)
}

var started = time.Now()

// refused reports KyDrive's own refusal of a workspace; a proxy's page, a gateway's JSON error
// or any other failure is not one.
func refused(err error) bool {
	ae := (*api.Error)(nil)
	return errors.As(err, &ae) && ae.WorkspaceDenied()
}

// errStillListed reports a workspace that refuses its feed while the server still lists it.
var errStillListed = errors.New("the server refused this workspace but still lists it; syncing it is paused while access is checked")

// suspect handles a first sign that access to w is gone: the pass's list left it out, or the
// server refused its feed. A second list must leave it out too; then it is marked, which
// pauses it and starts the count.
func (e *Engine) suspect(w Workspace, again func() ([]api.Workspace, error), refusal bool) error {
	list, err := again()
	if err != nil {
		return err // nothing is decided without a second answer
	}
	if slices.ContainsFunc(list, func(s api.Workspace) bool { return s.ID == w.ID }) {
		// Listed again: it syncs next pass. A refusal of a listed workspace is reported.
		if refusal {
			return errStillListed
		}
		return nil
	}
	m := lostMark{Spread: rand.N(lostSpread), Unuploaded: e.unuploaded(w)}
	if err := e.DB.putMark(w.ID, m); err != nil {
		return err
	}
	e.Memory.uncount(w.ID)
	e.Memory.since(w.ID, e.clock())
	e.warn("%s is no longer listed by the server. Its syncing is paused and its files are kept while access is checked; if access stays gone for %d minutes, its synced copies are removed", w.Name, int(LostAfter/time.Minute))
	return nil
}

// checkAccess decides about a workspace the pass's list left out or that is suspected lost; ok
// means it is not suspected (any longer) and syncs this pass. Whether its copies go is
// mayDelete's alone.
func (e *Engine) checkAccess(ctx context.Context, w Workspace, listed bool, again func() ([]api.Workspace, error), local bool) (ok bool, err error) {
	m, marked := e.DB.lostMark(w.ID)
	if !marked {
		return false, e.suspect(w, again, false)
	}
	f := deleteFacts{Cause: causeLost, First: listAbsent}
	if listed {
		f.First = listListed
		// Only a successful request to the workspace itself ends a suspicion, never a list.
		answer, err := e.probe(ctx, w)
		if answer == probeOK {
			return true, e.regained(w)
		}
		if answer != probeRefused {
			return false, err
		}
	}
	if d, ok := e.Memory.since(w.ID, e.clock()); ok {
		m.Counted += min(max(d, 0), countCap)
	}
	if local {
		m.Unuploaded = e.unuploaded(w)
	}
	f.Counted = m.Counted >= LostAfter+m.Spread
	// later keeps mark and files, and asks again after a random spread, not every pass.
	later := func(err error) (bool, error) {
		m.Spread += rand.N(lostSpread)
		return false, errors.Join(err, e.DB.putMark(w.ID, m))
	}
	switch {
	case !f.Counted:
		if err := e.DB.putMark(w.ID, m); err != nil {
			return false, err
		}
		if listed {
			return false, errStillListed
		}
		return false, nil
	case listed:
		return later(errStillListed) // a list that names it removes nothing
	}
	// The bound: the second list, then the workspace itself, then the account.
	list, err := again()
	if err != nil {
		return later(err)
	}
	if slices.ContainsFunc(list, func(s api.Workspace) bool { return s.ID == w.ID }) {
		return later(nil)
	}
	f.Second = listAbsent
	f.Probe, err = e.probe(ctx, w)
	switch f.Probe {
	case probeOK:
		// The workspace answers: its files stay, and the list is asked afresh next pass.
		return false, errors.Join(e.DB.putMark(w.ID, m), e.regained(w))
	case probeOther:
		return later(err)
	}
	f.Identity, err = e.identity(ctx)
	if !mayDelete(f) {
		return later(err)
	}
	// The count is kept, so that a removal that fails part way is tried again next pass.
	if err := e.DB.putMark(w.ID, m); err != nil {
		return false, err
	}
	return false, e.lose(w, f)
}

// probe asks the workspace itself, signed in: its feed from the cursor, or the first page of
// its snapshot. Only KyDrive's own 410 (the cursor too old) leads to the snapshot; a 410 is
// never itself an answer.
func (e *Engine) probe(ctx context.Context, w Workspace) (probeAnswer, error) {
	if w.Cursor >= 0 {
		err := e.API.Probe(ctx, w.ID, w.Cursor)
		if !cursorExpired(err) {
			return answerOf(err), err
		}
	}
	err := e.API.Probe(ctx, w.ID, -1)
	return answerOf(err), err
}

func answerOf(err error) probeAnswer {
	switch {
	case err == nil:
		return probeOK
	case refused(err):
		return probeRefused
	}
	return probeOther
}

var errOtherAccount = errors.New(brand.Name + " named a different account than this " + brand.Device + "'s; its files are kept")

// identity asks the server which account this computer is signed in as and compares it with
// the recorded one: the hosted issuer, sub and org, or (none recorded) the local user ID.
// What is not recorded yet is learned from a successful answer, and matches from the next ask.
func (e *Engine) identity(ctx context.Context) (identity, error) {
	a, err := e.API.DeviceAccount(ctx)
	if err != nil {
		return identityUnknown, fmt.Errorf("%s could not confirm this "+brand.Device+"'s account, so its files are kept: %w", brand.Name, err)
	}
	issuer, uid := e.DB.Get("issuer"), e.DB.Get("user_id")
	switch {
	case issuer != "":
		if a.Issuer == issuer && a.Sub == e.DB.Get("sub") && a.OrgID == e.DB.Get("org_id") {
			return identitySame, nil
		}
		return identityDifferent, errOtherAccount
	case uid != "" && a.UserID != "" && a.UserID != uid:
		return identityDifferent, errOtherAccount
	case uid != "" && a.UserID == uid:
		if a.Issuer != "" && a.Sub != "" {
			if err := e.DB.SetConfig(map[string]string{"issuer": a.Issuer, "sub": a.Sub, "org_id": a.OrgID}); err != nil {
				return identityUnknown, err
			}
		}
		return identitySame, nil
	}
	learn := map[string]string{}
	if a.Issuer != "" && a.Sub != "" {
		learn["issuer"], learn["sub"], learn["org_id"] = a.Issuer, a.Sub, a.OrgID
	}
	if uid == "" && a.UserID != "" {
		learn["user_id"] = a.UserID
	}
	if err := e.DB.SetConfig(learn); err != nil {
		return identityUnknown, err
	}
	return identityUnknown, errors.New(brand.Name + " has not confirmed this " + brand.Device + "'s account before; its files are kept until it does")
}

// unuploaded counts files added or edited here since the last sync, for the status.
func (e *Engine) unuploaded(w Workspace) int {
	n := 0
	e.edits(w, func(string) error { n++; return nil })
	return n
}

// regained clears the mark of a workspace that answered again.
func (e *Engine) regained(w Workspace) error {
	e.Memory.uncount(w.ID)
	if err := e.DB.Set(lostKey(w.ID), ""); err != nil {
		return err
	}
	e.warn("%s answered the server's access check; its files are kept and its syncing resumes", w.Name)
	return nil
}

func (e *Engine) lose(w Workspace, f deleteFacts) error {
	if !mayDelete(f) {
		return errors.New("lost access is not confirmed; its files are kept")
	}
	e.leftFolder = false
	if err := e.evict(w, "", f); err != nil {
		return err
	}
	e.Memory.uncount(w.ID)
	if e.leftFolder { // which one was said
		e.warn("Lost access to %s. It no longer syncs", w.Name)
	} else {
		e.warn("Lost access to %s. Its synced files were removed; unuploaded edits are in %s", w.Name, path.Join(Unsynced, w.Dir))
	}
	if err := e.forget(w); err != nil {
		return errors.Join(err, e.DB.SetLeaving(w.ID, causeLost))
	}
	return nil
}

// evict removes rel and everything below it from disk, moving each file that is not a
// synced, unchanged copy to Unsynced/<workspace folder>/rel. Synced copies are deleted only
// when mayDelete(f) says so; otherwise they move to Unsynced/ too.
func (e *Engine) evict(w Workspace, rel string, f deleteFacts) error {
	if err := e.hold(); err != nil {
		return err
	}
	if _, err := e.abs(w, rel); err != nil {
		e.warn("Kept %s on disk: %v", rel, err)
		return e.DB.DropTree(w.ID, rel)
	}
	open := e.openFolder
	if rel == "" {
		open = e.openLeaving
		// An aside that moved with its folder is not waited for. What cannot be read is left to forget.
		if moved, err := e.asidesAway(w); err != nil {
			return err
		} else if len(moved) > 0 {
			if err := e.keepLeftovers(w, e.found(w, moved)); err != nil && !errors.Is(err, errUnread) {
				return err
			}
		}
	}
	root, dir, err := open(w)
	defer func() { closeAll(root, dir) }()
	// Without its folder nothing is there to remove; a link in its place goes itself.
	linked := errors.Is(err, errLinked) || errors.Is(err, errNoFolder)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && (rel != "" || root == nil || !linked) {
		return err
	}
	if !linked {
		// The whole workspace is forgotten next. Else a scan still finds what is left aside elsewhere.
		if err := e.recoverIn(root, dir, w, rel == ""); err != nil {
			return err
		}
	}
	r := &remover{e: e, w: w, root: root, facts: f, why: neverWhy, whole: rel == ""}
	if f.Cause == causeUnchoose && f.Sealed {
		r.why = sealedKeptWhy
	}
	if r.asides, err = e.DB.Asides(w.ID); err != nil {
		return err
	}
	if rel == "" {
		if !isGone(root) {
			items, err := e.DB.Items(w.ID)
			if err != nil {
				return err
			}
			r.folders = recorded(items)
		}
		// Until it ends, a fresh snapshot restores what this evict removed, even after a crash.
		w.Cursor = -1
		if err := e.DB.PutWorkspace(w); err != nil {
			return err
		}
	}
	defer e.unmarkRoot(root)
	if err := e.canceled(); err != nil {
		return err
	}
	in, name := root, w.Dir // rel is name in the open folder in
	if rel != "" && dir != nil {
		check := func(sub *os.Root, at string) error {
			_, err := e.stranger(w, sub, at)
			return err
		}
		if err := check(dir, ""); err != nil {
			return err
		}
		in, err = down(dir, path.Dir(rel), check)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		defer func() { closeAll(in) }()
		name = path.Base(rel)
	}
	if in != nil && (rel == "" || dir != nil) {
		if err := r.entry(in, name, rel); err != nil {
			return err
		}
		if r.whole && dir != nil && len(r.been) == 0 {
			if _, err := in.Lstat(name); err != nil {
				return went(e.dir(w), err) // it was there just now
			}
		}
		if err := r.away(); err != nil {
			return err
		}
	}
	if err := e.heldBelow(w, rel); err != nil {
		return err // the folder stays recorded, or the push would add it to the server again
	}
	if len(r.been) > 0 {
		top, err := enter(in, name)
		if err == nil {
			if err = r.sweep(top); err == nil && r.whole {
				err = r.late(top)
			}
			top.Close()
			if err != nil {
				return err
			}
		} else if r.whole {
			return went(e.dir(w), err)
		}
		if err := e.canceled(); err != nil {
			return err
		}
		if !r.kept[rel] {
			closeAll(dir) // Windows removes no open one
			dir = nil
			if err := r.drop(in, name, r.been[0]); err != nil && (r.whole || isNotHeld(err)) {
				return went(e.dir(w), err)
			}
		}
	}
	if err := e.canceled(); err != nil {
		return err
	}
	return r.forget(rel)
}

// evictFile takes the one file at rel away as evict does, with why for Unsynced/.
func (e *Engine) evictFile(w Workspace, rel string, f deleteFacts, why string) error {
	root, dir, err := e.openFolder(w)
	defer func() { closeAll(root, dir) }()
	if err != nil {
		return err
	}
	in, err := down(dir, path.Dir(rel), nil)
	if err != nil {
		return err
	}
	defer in.Close()
	defer e.unmarkRoot(root)
	return (&remover{e: e, w: w, root: root, facts: f, why: why}).entry(in, path.Base(rel), rel)
}

const (
	neverWhy    = "never uploaded; kept here"
	headBackWhy = "not on the server since it went back to an earlier state; kept here"
	// The server takes no plain file there, and can have had to drop those it had.
	sealedKeptWhy = "its workspace is encrypted, so the server may have no copy; kept here"
	differsWhy    = "differs from the server's copy since it went back to an earlier state; kept here"
)

// errNoSafeMove: the file system has no rename that refuses an existing destination (renameNew).
var errNoSafeMove = errors.New("no safe move on this file system")

// held says, by real path, what the person can do about each recorded aside that is still there
// after recoverAsides: on a disk without a safe move it keeps its hidden name and every byte.
// Its real path is not a local delete, and nothing else in the workspace waits for it. A file
// at the real path meanwhile (the server's newer version, a new save) is an ordinary one, and the next
// pass then moves the aside to Unsynced/ (keepAside).
func (e *Engine) held(w Workspace) (map[string]string, error) {
	asides, err := e.DB.Asides(w.ID)
	if err != nil {
		return nil, err
	}
	hidden := map[string][]string{} // by real path: every aside of it, as names in its folder
	for _, ar := range slices.Sorted(maps.Keys(asides)) {
		p, err := e.asidePath(w, ar)
		if err != nil {
			continue
		}
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		hidden[asides[ar]] = append(hidden[asides[ar]], path.Base(ar))
	}
	out := map[string]string{}
	for r, names := range hidden {
		// An aside is always beside its real path.
		dir, name, all := filepath.Join(e.dir(w), filepath.FromSlash(path.Dir(r))), path.Base(r), strings.Join(names, " and ")
		switch free := missing(filepath.Join(dir, name)); {
		case free && len(names) == 1:
			out[r] = fmt.Sprintf("waiting: in the folder %s, the file %s is now called %s, because this disk cannot rename it back safely. That name is hidden: show hidden files, then rename it to %s. Nothing is sent for it until then", dir, name, all, name)
		case free:
			out[r] = fmt.Sprintf("waiting: the folder %s holds %d copies of %s, now called %s, because this disk cannot rename them back safely. Those names are hidden: show hidden files and compare them, then rename the one you want to %s and give each other one another name to keep it, or delete it. Nothing is sent for it until then", dir, len(names), name, all, name)
		case len(names) == 1:
			out[r] = fmt.Sprintf("waiting: the folder %s holds a second copy of %s, called %s, because this disk cannot move it safely. That name is hidden: show hidden files and compare it with %s, then give it another name to keep both, or delete it", dir, name, all, name)
		default:
			out[r] = fmt.Sprintf("waiting: the folder %s holds %d more copies of %s, called %s, because this disk cannot move them safely. Those names are hidden: show hidden files and compare them with %s, then give each another name to keep it, or delete it", dir, len(names), name, all, name)
		}
	}
	return out, nil
}

// heldBelow is an error while a held aside is in a folder below rel: moved or removed with its
// folder, the aside would lose its record.
func (e *Engine) heldBelow(w Workspace, rel string) error {
	held, err := e.held(w)
	for _, r := range slices.Sorted(maps.Keys(held)) {
		if strings.HasPrefix(r, rel+"/") {
			return fmt.Errorf("%s is %s", r, held[r])
		}
	}
	return err
}

// testBeforePutBack, set only by tests, runs between the check that a real path is free and
// the put back (a file saved there meanwhile).
var testBeforePutBack func()

// sniffExt names the extension of the content type of the file name in the open folder dir, or "" when
// it cannot be told.
func sniffExt(dir *os.Root, name string) string {
	f, err := dir.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	return sniff(f)
}

func sniff(f io.Reader) string {
	b := make([]byte, 512)
	n, _ := io.ReadFull(f, b)
	t, _, _ := strings.Cut(http.DetectContentType(b[:n]), ";")
	return map[string]string{
		"application/pdf": ".pdf", "image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif",
		"image/webp": ".webp", "image/bmp": ".bmp", "application/zip": ".zip",
		"application/x-gzip": ".gz", "video/mp4": ".mp4", "audio/mpeg": ".mp3",
		"audio/wave": ".wav", "text/html": ".html", "text/xml": ".xml", "text/plain": ".txt",
	}[t]
}

// forget is the only way a binding goes: once no recorded aside is left to recover. Until
// then binding and records stay, since without its record a copy would keep an ignored name
// for good, and the error says what the person can do, including giving the copy up.
func (e *Engine) forget(w Workspace) error {
	if err := e.hold(); err != nil {
		return err
	}
	// First what has no record at its place: one moved with its folder still has it at the old one.
	moved, err := e.asidesAway(w)
	if err != nil {
		return err
	}
	if err := e.keepLeftovers(w, e.found(w, moved)); err != nil {
		return err
	}
	if err := e.recoverAsides(w, true); err != nil {
		return err
	}
	if err := e.unbind(w); err != nil {
		return err
	}
	e.settled()
	return nil
}

// testBeforeLeftovers, set only by tests, runs once the workspace folder is open (another takes its
// place).
var testBeforeLeftovers func()

// keepLeftovers moves every file named like an aside but without a record at its place (left by a core
// that kept none, or moved with its folder) to Unsynced/ (keepLeftover), and then calls moved, if not
// nil, with its fileID. The folder of w is walked as opened, and so is each one in it, unless it is
// another one than was synced there: what is in that is not ours.
// Folders that cannot be read are passed over and are an errUnread at the end: one may hold such a file.
func (e *Engine) keepLeftovers(w Workspace, moved func(id string) error) error {
	root, dir, err := e.openFolder(w)
	defer func() { closeAll(root, dir) }()
	if errors.Is(err, errLinked) || errors.Is(err, errNoFolder) || errors.Is(err, fs.ErrNotExist) {
		return nil // recoverAsides says what to do about it
	} else if err != nil {
		return unread(e.dir(w), err)
	}
	if want := e.folderOf(w); certain(want) {
		if ok, err := is(dir, want); err != nil || !ok {
			return err
		}
	}
	if testBeforeLeftovers != nil {
		testBeforeLeftovers()
	}
	var missed error
	miss := func(at string, err error) {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			missed = errors.Join(missed, unread(at, err))
		}
	}
	var walk func(dir *os.Root, rel string) error
	walk = func(dir *os.Root, rel string) error {
		names, err := namesIn(dir)
		miss(dir.Name(), err)
		for _, name := range names {
			if err := e.canceled(); err != nil {
				return err
			}
			at := path.Join(rel, name)
			fi, err := dir.Lstat(name)
			switch {
			case err != nil:
				miss(filepath.Join(dir.Name(), name), err)
			case isLink(fi):
			case fi.IsDir():
				if sub, err := enter(dir, name); err != nil {
					miss(filepath.Join(dir.Name(), name), err)
				} else if other, err := e.otherAt(w, sub, at); err != nil || other {
					sub.Close()
					miss(filepath.Join(dir.Name(), name), err)
				} else {
					err = walk(sub, at)
					if sub.Close(); err != nil {
						return err
					}
				}
			case fi.Mode().IsRegular() && strings.HasPrefix(name, asidePrefix) && e.DB.Get(asideKey(w.ID, at)) == "":
				id := fileID(dir, name)
				if err := e.keepLeftover(w, root, dir, name, at); err != nil {
					return fmt.Errorf("an edit in %s that an interrupted removal left under a hidden name could not be moved to %s: %w", w.Dir, Unsynced, err)
				}
				if moved != nil {
					if err := moved(id); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if err := walk(dir, ""); err != nil {
		return err
	}
	return missed
}

// otherAt reports that the open folder sub at rel is another one than the pass recorded there.
func (e *Engine) otherAt(w Workspace, sub *os.Root, rel string) (bool, error) {
	it, err := e.DB.ItemAt(w.ID, rel)
	if err != nil || !syncedFolder(it) {
		return false, err
	}
	id, born, err := opened(sub)
	return err == nil && otherFolder(*it, id, born), err
}

// errUnread is a folder or file keepLeftovers could not look at.
var errUnread = errors.New("could not be looked at, and may hold an edit an interrupted removal left under a hidden name")

func unread(at string, err error) error {
	return fmt.Errorf("%s %w: %w. Make it readable, or move it out of the folder", at, errUnread, err)
}

// keepLeftover moves the file name in the open folder dir, at rel, to Unsynced/<workspace folder>/<its
// folder>/recovered-<n>, with its type's extension when its content tells it, and lists it: it may hold
// the only copy of an edit.
func (e *Engine) keepLeftover(w Workspace, root, dir *os.Root, name, rel string) error {
	if err := e.hold(); err != nil {
		return err
	}
	in := path.Join(Unsynced, w.Dir, path.Dir(rel))
	to, err := e.openUnsynced(root, in)
	if err != nil {
		return err
	}
	defer to.Close()
	ext := sniffExt(dir, name)
	for n := 1; ; n++ {
		base := fmt.Sprintf("recovered-%d%s", n, ext)
		if err := renameNewTo(dir, name, to, base); errors.Is(err, fs.ErrExist) {
			continue
		} else if err != nil {
			return err
		}
		e.warn("%s, left by an interrupted removal, was kept as %s", rel, path.Join(in, base))
		return e.DB.AddIssue(w.ID, path.Join(in, base), "unsynced", "left by an interrupted removal; its name is unknown; kept here")
	}
}

// unbind drops the binding of w, unless an aside is still recorded.
func (e *Engine) unbind(w Workspace) error {
	waiting, err := e.DB.Asides(w.ID)
	if err != nil {
		return err
	}
	held, err := e.held(w)
	if err != nil {
		return err
	}
	for _, ar := range slices.Sorted(maps.Keys(waiting)) {
		file, aside := path.Join(w.Dir, waiting[ar]), path.Join(w.Dir, ar)
		if held[waiting[ar]] != "" {
			return fmt.Errorf("%s is %s", file, held[waiting[ar]])
		}
		if _, err := e.asidePath(w, ar); err != nil {
			return fmt.Errorf("%s was interrupted while being removed, and a link or file now stands in place of a folder above it: put the folder back there. If it is not coming back, delete that link or file and create a folder named %s in %s", file, rootGone, e.Root)
		}
		return fmt.Errorf("%s was interrupted while being removed, and something else now has the name %s: move that away, or delete it", file, aside)
	}
	return e.DB.DropWorkspace(w.ID)
}

// leave evicts a workspace that is going because of cause, and forgets it. What an unchoose
// could not remove stays on disk, no longer synced, rather than everything already removed
// coming back with a snapshot; but while its folder or one in it is away (errNotThere), something was saved
// meanwhile (errLate), its folder went away meanwhile (errWent) or an aside is unrecovered the binding stays, marked
// leaving with its cause, and each pass tries again. Such a retry has no facts but the cause,
// so after lost access it deletes no synced copy: what is left goes to Unsynced/.
func (e *Engine) leave(w Workspace, cause deleteCause) error {
	sealed, err := e.DB.sealedNow(w.ID)
	if err != nil {
		return err
	}
	err = e.evict(w, "", deleteFacts{Cause: cause, Sealed: sealed})
	if c := e.canceled(); err != nil && c != nil {
		return c
	}
	if err != nil && cause != causeUnchoose {
		return err // still marked: nothing of it stays behind
	}
	if err != nil { // its disk may have gone meanwhile too
		root, dir, away := e.openLeaving(w)
		if closeAll(root, dir); !errors.Is(away, errNotThere) {
			away = nil
		}
		if away == nil && (errors.Is(err, errLate) || errors.Is(err, errWent) || errors.Is(err, errNotThere)) {
			away = err
		}
		if away != nil {
			return errors.Join(away, e.DB.SetLeaving(w.ID, cause))
		}
	}
	if ferr := e.forget(w); ferr != nil {
		return errors.Join(ferr, e.DB.SetLeaving(w.ID, cause))
	}
	if err != nil {
		e.warn("Some files of %s could not be removed and were left in %s: %v", w.Name, w.Dir, err)
	}
	return nil
}

// Release forgets every binding and keeps the files where they are (an unlink that keeps
// them, a new link). One with an unrecovered aside stays, not marked leaving: a leaving
// workspace is evicted.
func (e *Engine) Release() error {
	ws, err := e.DB.Bindings()
	if err != nil {
		return err
	}
	var failed error
	for _, w := range ws {
		failed = errors.Join(failed, e.forget(w))
	}
	if failed != nil {
		return failed
	}
	return e.DB.Set(releaseKey, "")
}

// releaseKey marks an unlink that keeps files and has not forgotten every binding yet; it
// survives a restart.
const releaseKey = "release"

// StartRelease records a release and runs it, so what waits is finished by a later
// ResumeRelease, without another link.
func (e *Engine) StartRelease() error {
	if err := e.DB.Set(releaseKey, "1"); err != nil {
		return err
	}
	return e.ResumeRelease()
}

// ResumeRelease finishes a pending release. It needs no credentials.
func (e *Engine) ResumeRelease() error {
	if e.DB.Get(releaseKey) == "" {
		return nil
	}
	return e.Release()
}

// testAfterAside, set only by tests, runs right after a copy is moved aside (a crash there).
var testAfterAside func()

// asidePrefix names a synced copy an evict moved aside to check it before deleting it.
const asidePrefix = ".kydrive-aside-"

// asideKey records, in config, the path an aside at rel was moved from, before the move.
func asideKey(workspace, rel string) string { return "aside:" + workspace + ":" + rel }

// asidePath resolves an aside's path, or fails while a link or a file stands in place of a
// folder above it, the sync root and the workspace folder included.
func (e *Engine) asidePath(w Workspace, ar string) (string, error) {
	p, err := e.abs(w, ar)
	if err != nil {
		return "", err
	}
	root := filepath.Clean(e.Root)
	for d := filepath.Dir(p); ; d = filepath.Dir(d) {
		if fi, err := os.Lstat(d); err == nil && !fi.IsDir() {
			return "", errLinked
		}
		if d == root || d == filepath.Dir(d) {
			return p, nil
		}
	}
}

// changed reports whether the local file differs from what the last sync left.
func (e *Engine) changed(it Item, p string, fi fs.FileInfo) bool {
	return it.State != "synced" || fi.Size() != it.LocalSize || fi.ModTime().UnixNano() != it.LocalMtime || inode(p, fi) != it.LocalInode || it.LocalCtime == 0 || ctime(p, fi) != it.LocalCtime
}

// maxName is the longest file name in bytes: the limit on Linux and macOS and the server's, and
// within Windows' 255 UTF-16 units.
const maxName = 255

// splitName splits name into stem and extension; a dotfile is all stem.
func splitName(name string) (stem, ext string) {
	ext = filepath.Ext(name)
	if stem = strings.TrimSuffix(name, ext); stem == "" {
		return name, ""
	}
	return stem, ext
}

// fitName joins stem, suffix and ext, shortening stem (at a rune boundary) so the result fits
// maxName. An extension too long to keep becomes part of the stem.
func fitName(stem, suffix, ext string) string {
	if len(suffix)+len(ext) >= maxName {
		stem, ext = stem+ext, ""
	}
	for len(stem)+len(suffix)+len(ext) > maxName {
		_, n := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-n]
	}
	return stem + suffix + ext
}

// freePath returns p, or p with " (2)", " (3)"… before its extension if p exists. Any error
// other than not-existing (a name too long, no permission) is returned, never retried.
func freePath(p string) (string, error) {
	dir, name := filepath.Split(p)
	stem, ext := splitName(name)
	for i := 2; ; i++ {
		_, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return p, nil
		}
		if err != nil {
			return "", err
		}
		p = filepath.Join(dir, fitName(stem, fmt.Sprintf(" (%d)", i), ext))
	}
}

// moveFree moves src to dst with move, which replaces nothing, or to the first name freePath finds free, and returns that name.
// Whatever takes the name meanwhile is not replaced: the next one is tried.
func moveFree(src, dst string, move func(src, dst string) error) (string, error) {
	var err error
	for range 100 {
		p, ferr := freePath(dst)
		if ferr != nil {
			return "", ferr
		}
		if err = move(src, p); err == nil {
			return p, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	return "", err
}

// conflict renames the local file at rel to a conflict copy, which the next push uploads as
// a new file, and lists it.
func (e *Engine) conflict(w Workspace, rel string) error {
	if err := e.canceled(); err != nil {
		return err
	}
	stem, ext := splitName(path.Base(rel))
	device := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"|?*`, r) {
			return '-'
		}
		return r
	}, e.Device)
	name := fitName(stem, fmt.Sprintf(" (conflict from %s %s)", device, e.Now().Format("2006-01-02")), ext)
	src, err := e.abs(w, rel)
	if err != nil {
		return err
	}
	if err := e.hold(); err != nil {
		return err
	}
	dst, err := moveFree(src, filepath.Join(filepath.Dir(src), name), renameNew)
	if err != nil {
		return err
	}
	r, _ := filepath.Rel(e.dir(w), dst)
	e.warn("%s was edited here and on the server; your copy is %s", rel, filepath.Base(dst))
	return e.DB.AddIssue(w.ID, filepath.ToSlash(r), "conflict", "edited here and on the server; both kept")
}

func sameContent(p, digest string) bool { return (&Engine{}).sameContent(p, digest) }

func (e *Engine) canceled() error {
	if e.Context != nil {
		return e.Context.Err()
	}
	return nil
}

type cancelReader struct {
	canceled func() error
	r        io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.canceled(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func (e *Engine) sameContent(p, digest string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	return e.sameBytes(f, digest)
}

func (e *Engine) sameBytes(r io.Reader, digest string) bool {
	h := sha256.New()
	if _, err := io.Copy(h, cancelReader{e.canceled, r}); err != nil {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == digest
}

// ignored names are never uploaded, and never downloaded either, so that ignoring them
// locally cannot read as a delete.
// osJunk names files the system writes on its own: an evict deletes them, never keeping them as
// unuploaded work.
func osJunk(name string) bool {
	l := strings.ToLower(name)
	return l == ".ds_store" || l == "thumbs.db" || l == "desktop.ini"
}

func ignored(name string) bool {
	l := strings.ToLower(name)
	return l == ".ds_store" || l == "thumbs.db" || l == "desktop.ini" || strings.HasPrefix(name, asidePrefix) ||
		strings.HasPrefix(name, "~$") || strings.HasPrefix(name, ".~lock.") || strings.HasSuffix(l, ".tmp")
}

// shortName reports a name shaped like a Windows short (8.3) name, such as REPORT~1.TXT.
func shortName(name string) bool {
	stem, ext := splitName(name)
	i := strings.LastIndex(stem, "~")
	return i > 0 && i < len(stem)-1 && len(stem) <= 8 && len(ext) <= 4 && strings.Trim(stem[i+1:], "0123456789") == ""
}

// windowsName reports whether Windows can hold name.
func windowsName(name string) bool {
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") || strings.ContainsAny(name, `<>:"|?*`) {
		return false
	}
	for _, r := range name {
		if r < 32 {
			return false
		}
	}
	stem, _, _ := strings.Cut(strings.ToUpper(name), ".")
	switch strings.TrimRight(stem, " ") {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9",
		"COM¹", "COM²", "COM³", "LPT¹", "LPT²", "LPT³", "CONIN$", "CONOUT$":
		return false
	}
	return true
}

// A relocated account root must not redirect sync or a wipe into another account.
func (e *Engine) checkRoot() error {
	if fi, err := os.Lstat(e.Root); err == nil {
		if fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return errLinked
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return errors.New("cannot inspect account sync folder")
	}
	return e.hold()
}

// hold fails while another app may use Root (Hold). Each removal, and whatever forgets a
// workspace, asks it too: they also run without a pass. So does every step right before it
// changes something in Root: a pass is long, and the folder can be replaced in the middle of it.
func (e *Engine) hold() error {
	if e.Hold != nil {
		if err := e.Hold(); err != nil {
			return notHeld{err}
		}
	}
	return nil
}

// notHeld ends a pass; it is not about the one file it came for.
type notHeld struct{ error }

func (n notHeld) Unwrap() error { return n.error }

func isNotHeld(err error) bool { return errors.As(err, new(notHeld)) }
