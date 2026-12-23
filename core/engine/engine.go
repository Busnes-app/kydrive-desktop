// Package engine keeps chosen KyDrive workspaces in folders under a local sync root. One pass
// (Sync) pulls the server's changes, then pushes local ones. No path deletes a local edit
// that never uploaded: such files are renamed to a conflict copy or moved to Unsynced/.
package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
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

	// Clock is monotonic time, for the lost-access count; nil counts from the process start.
	Clock func() time.Duration

	// Unsettled is set by a pass that skipped a file still being written.
	Unsettled bool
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
	list, err := e.API.Workspaces(ctx)
	if err != nil {
		return e.fail(err)
	}
	current, err := e.DB.Workspaces()
	if err != nil {
		return err
	}
	taken := []string{Unsynced}
	for _, w := range current {
		if !slices.Contains(ids, w.ID) {
			if err := e.evict(w, "", deleteFacts{Cause: causeUnchoose}); err != nil {
				if e.canceled() != nil {
					return e.canceled()
				}
				// What could not go stays on disk, no longer synced, rather than everything
				// already removed coming back with a snapshot.
				e.warn("Some files of %s could not be removed and were left in %s: %v", w.Name, w.Dir, err)
			}
			if err := e.DB.DropWorkspace(w.ID); err != nil {
				return err
			}
			continue
		}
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

// ConfirmDeletes answers the large-delete guard. Refusing re-downloads what was deleted.
func (e *Engine) ConfirmDeletes(workspace string, allow bool) error {
	ws, err := e.DB.Workspaces()
	if err != nil {
		return err
	}
	for _, w := range ws {
		if err := e.canceled(); err != nil {
			return err
		}
		if w.ID == workspace {
			if allow {
				w.AllowDeletes = true
			} else {
				w.Deletes, w.Cursor = 0, -1
			}
			return e.DB.PutWorkspace(w)
		}
	}
	return fmt.Errorf("workspace %s is not synced", workspace)
}

// Sync runs one full pass over every chosen workspace: pull, then a scan and push.
func (e *Engine) Sync(ctx context.Context) error { return e.fail(e.sync(ctx, true)) }

// Poll pulls server changes only.
func (e *Engine) Poll(ctx context.Context) error { return e.fail(e.sync(ctx, false)) }

func (e *Engine) sync(ctx context.Context, local bool) error {
	if err := e.checkRoot(); err != nil {
		return err
	}
	e.Context = ctx
	list, err := e.API.Workspaces(ctx)
	if err != nil {
		return err
	}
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
	for _, w := range ws {
		if err := e.canceled(); err != nil {
			return err
		}
		if err := e.checkRoot(); err != nil { // a pass can be long
			return err
		}
		i := slices.IndexFunc(list, func(s api.Workspace) bool { return s.ID == w.ID })
		if i >= 0 {
			why := ""
			if list[i].Vault != "" {
				why = sealed
			} else if list[i].Role == "reader" {
				why = "1"
			}
			if err := e.DB.setReader(w.ID, why); err != nil {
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
		// The workspace folder moved elsewhere with a link (a Windows junction) left in its place:
		// nothing syncs through it, or what the scan cannot see would be trashed.
		if fi, err := os.Lstat(e.dir(w)); err == nil && fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			failed = errors.Join(failed, fmt.Errorf("%s: %s is a link; %s does not sync through links. Move the folder back to sync it", w.Name, e.dir(w), brand.Name))
			continue
		}
		if w.Cursor >= 0 && !w.AllowDeletes && list[i].Role != "reader" && missing(e.dir(w)) {
			// A pull would recreate the folder and the push then trash what is missing from it,
			// so the guard is armed first. Confirmed deletes still pull first: the server may
			// have new files in the folders about to be trashed.
			if !local {
				continue
			}
			if err := e.deletes(ctx, w, nil, true, &waits{}); err != nil {
				return err
			}
			if w, err = e.workspace(w.ID); err != nil {
				return err
			}
			if w.ID == "" || w.Deletes > 0 {
				continue // held for ConfirmDeletes
			}
		}
		err := e.pull(ctx, w, list[i].Head)
		if refused(err) {
			if err := e.suspect(w, again, true); err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
			}
			continue
		}
		if err != nil {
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
			if err := e.push(ctx, w); err != nil {
				if ctx.Err() != nil || api.Status(err) != 0 || errors.As(err, new(*url.Error)) {
					return err
				}
				// One workspace's local trouble (an unreadable folder) does not keep the others.
				failed = errors.Join(failed, fmt.Errorf("%s: %w", w.Name, err))
			}
		}
	}
	return failed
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

// readerEdits lists files added or edited in a reader workspace, once each: they never upload.
func (e *Engine) readerEdits(w Workspace) error {
	err := e.edits(w, func(rel string) error {
		return e.DB.AddIssueOnce(w.ID, rel, "readonly", "read-only workspace; not uploaded")
	})
	if err != nil {
		return err
	}
	if _, err := e.DB.SetWaiting(w.ID, nil, ""); err != nil { // a reader has nothing to send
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
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Status != 401 {
		return err
	}
	if !ae.Revoked() {
		return ErrSignedOut
	}
	if ae.Wipe {
		if err := e.DB.Set(wipeKey, "1"); err != nil {
			return errors.Join(ErrRevoked, err)
		}
		if werr := e.ResumeWipe(); werr != nil {
			return errors.Join(ErrRevoked, werr)
		}
	} else {
		e.warn("This " + brand.Device + " was revoked; syncing stopped and files were kept")
	}
	return ErrRevoked
}

// Wipe evicts every workspace: unuploaded edits move to Unsynced/, the rest is deleted.
func (e *Engine) Wipe() error {
	if err := e.checkRoot(); err != nil {
		return err
	}
	ws, err := e.DB.Workspaces()
	if err != nil {
		return err
	}
	var failed error
	for _, w := range ws {
		if err := e.canceled(); err != nil {
			return err
		}
		if err := e.evict(w, "", deleteFacts{Cause: causeWipe, Wipe: e.DB.Get(wipeKey) != ""}); err != nil {
			failed = errors.Join(failed, err) // the other workspaces still go
			continue
		}
		if err := e.DB.DropWorkspace(w.ID); err != nil {
			return err
		}
	}
	return failed
}

// StartWipe records a wipe and runs it, so what cannot go yet is removed by a later ResumeWipe.
func (e *Engine) StartWipe() error {
	if err := e.DB.Set(wipeKey, "1"); err != nil {
		return err
	}
	return e.ResumeWipe()
}

// wipeKey marks a wipe the server asked for that has not finished; it survives a restart.
const wipeKey = "wipe"

// ResumeWipe finishes a pending wipe. It needs no credentials, so it runs after a revoke.
func (e *Engine) ResumeWipe() error {
	if e.DB.Get(wipeKey) == "" {
		return nil
	}
	if err := e.Wipe(); err != nil {
		return err
	}
	e.warn("This "+brand.Device+"'s synced files were removed; unuploaded edits are in %s", Unsynced)
	return e.DB.Set(wipeKey, "")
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
		_, err := e.API.Changes(ctx, w.ID, w.Cursor)
		if !cursorExpired(err) {
			return answerOf(err), err
		}
	}
	_, err := e.API.Snapshot(ctx, w.ID, "")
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
	if err := e.evict(w, "", f); err != nil {
		return err
	}
	e.Memory.uncount(w.ID)
	e.warn("Lost access to %s. Its synced files were removed; unuploaded edits are in %s", w.Name, path.Join(Unsynced, w.Dir))
	return e.DB.DropWorkspace(w.ID)
}

// evict removes rel and everything below it from disk, moving each file that is not a
// synced, unchanged copy to Unsynced/<workspace folder>/rel. Synced copies are deleted only
// when mayDelete(f) says so; otherwise they move to Unsynced/ too.
func (e *Engine) evict(w Workspace, rel string, f deleteFacts) error {
	top, err := e.abs(w, rel)
	if err != nil {
		e.warn("Kept %s on disk: %v", rel, err)
		return e.DB.DropTree(w.ID, rel)
	}
	if rel == "" {
		// Until it ends, a fresh snapshot restores what this evict removed, even after a crash.
		w.Cursor = -1
		if err := e.DB.PutWorkspace(w); err != nil {
			return err
		}
	}
	if err := e.clear(w, top, f); err != nil {
		return err
	}
	return e.DB.DropTree(w.ID, rel)
}

// clear is evict's work on disk: every file below top goes as evictFile decides, then the
// folders left empty.
func (e *Engine) clear(w Workspace, top string, f deleteFacts) error {
	var dirs []string
	var failed error
	err := filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
		if err := e.canceled(); err != nil {
			return err
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			// An unreadable folder does not keep the evict from its siblings.
			failed = errors.Join(failed, err)
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		// One file that cannot go (open elsewhere, no permission) does not keep the rest.
		failed = errors.Join(failed, e.evictFile(w, p, d, f, "never uploaded; kept here"))
		return nil
	})
	if err = errors.Join(err, failed); err != nil {
		return err
	}
	for _, d := range slices.Backward(dirs) {
		if err := e.canceled(); err != nil {
			return err
		}
		os.Remove(d)
	}
	return e.canceled()
}

const (
	headBackWhy = "not on the server since it went back to an earlier state; kept here"
	differsWhy  = "differs from the server's copy since it went back to an earlier state; kept here"
)

// evictFile is evict for the one file at p. A copy the server has not shown since it went back
// is kept, whatever the evict's own facts say of the head.
func (e *Engine) evictFile(w Workspace, p string, d fs.DirEntry, f deleteFacts, why string) error {
	r, _ := filepath.Rel(e.dir(w), p)
	r = filepath.ToSlash(r)
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if e.DB.Get(wipeKey) != "" && (fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 || finderAlias(p)) {
		return fmt.Errorf("%s is a link; restore the folder or remove the link before the wipe can finish", p)
	}
	if strings.HasPrefix(d.Name(), ".kydrive-") && strings.HasSuffix(d.Name(), ".tmp") || osJunk(d.Name()) {
		return os.Remove(p)
	}
	// Each file's record goes with it, so a partial evict leaves no record of a file that is
	// gone, which the next push would read as a local delete. After the user's own delete that
	// is what the next push must read, so the record stays.
	forget := func() error {
		if f.Cause == causeDeleted {
			return nil
		}
		return e.DB.DropTree(w.ID, r)
	}
	it, err := e.DB.ItemAt(w.ID, r)
	if err != nil {
		return err
	}
	if it != nil && it.HeadBack && !f.HeadBack {
		if f.HeadBack = true; !mayDelete(f) {
			why = headBackWhy
		}
	}
	if mayDelete(f) && it != nil && it.State == "synced" && fi.Mode().IsRegular() {
		// Moved aside first, the copy deleted is the one checked: an editor's save landing at
		// p after the check is never deleted.
		// Not a .tmp name: one left by a crash is kept like any unsynced file, never discarded.
		aside := filepath.Join(filepath.Dir(p), fmt.Sprintf(".kydrive-aside-%d", time.Now().UnixNano()))
		if err := os.Rename(p, aside); err != nil {
			return err
		}
		p = aside
		// Finish this one staged-file operation even if canceled; the next walk entry stops.
		// Hashed too: an edit written in place that kept the size and mtime is kept.
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && sameContent(p, it.Digest) {
			if err := os.Remove(p); err != nil {
				return err
			}
			return forget()
		}
	}
	dst := filepath.Join(e.Root, Unsynced, w.Dir, filepath.FromSlash(r))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if dst, err = moveFree(p, dst); err != nil {
		return err
	}
	if err := forget(); err != nil {
		return err
	}
	rd, _ := filepath.Rel(e.Root, dst)
	return e.DB.AddIssue(w.ID, filepath.ToSlash(rd), "unsynced", why)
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

// moveFree renames src to dst, or to the first name freePath finds free, and returns that name.
// Whatever takes the name meanwhile is not replaced: the next one is tried.
func moveFree(src, dst string) (string, error) {
	var err error
	for range 100 {
		p, ferr := freePath(dst)
		if ferr != nil {
			return "", ferr
		}
		if err = renameNew(src, p); err == nil {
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
	dst, err := moveFree(src, filepath.Join(filepath.Dir(src), name))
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
	h := sha256.New()
	if _, err := io.Copy(h, cancelReader{e.canceled, f}); err != nil {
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
	return l == ".ds_store" || l == "thumbs.db" || l == "desktop.ini" ||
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
	if e.Hold != nil {
		return e.Hold()
	}
	return nil
}
