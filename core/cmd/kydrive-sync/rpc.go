package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/brand"
	"github.com/Busnes-app/kydrive-desktop/core/engine"
	"github.com/Busnes-app/kydrive-desktop/core/link"
)

// Core is the JSON-RPC service the shells call, as "Core.<Method>".
type Core struct {
	d   *daemon
	ctx context.Context
}

type Status struct {
	AccountID, User, OrgID string
	Version                string // this core's release, for a shell that bundles a newer one (Quit)
	Linked                 bool
	Server                 string
	DevicesURL             string // the account page where this computer can be revoked
	Root                   string
	State                  string
	Error                  string
	Paused                 bool
	LastSync               int64
	FilesWait              bool // a file removal waits for a folder that is not there; KeepFiles ends it
	Workspaces             []WorkspaceStatus
}

type WorkspaceStatus struct {
	ID, Name, Dir string
	HeldDeletes   int    // local deletes waiting for ConfirmDeletes
	HeldQuestion  string // names exactly those; ConfirmDeletes sends it back
	HeldReplaced  bool   // they are missing from, or changed in, folders that were replaced
	HeldMissing   bool   // the workspace folder itself is missing, as when its disk is not connected
	AccessCheck   bool   // access is being checked: nothing syncs, every file is kept
	Encrypted     bool   // it, or its whole server, is encrypted: nothing syncs, every file is kept
	Unplaced      int    // new files of the server's that this disk cannot take
	Unuploaded    int    // while AccessCheck or Encrypted: files added or edited here that have not uploaded
}

func (c *Core) Status(_ struct{}, out *Status) error {
	d := c.d
	d.mu.Lock()
	*out = Status{AccountID: d.db.Get("account_id"), User: d.db.Get("user"), OrgID: d.db.Get("org_id"), Version: version, Linked: d.token != "", Server: d.db.Get("server"), DevicesURL: d.db.Get("devices_url"), Root: d.root,
		State: d.state, Error: d.lastErr, Paused: d.db.Get("paused") != "", LastSync: d.lastSync}
	if d.filesWait != "" {
		out.Error, out.FilesWait = d.filesWait, true
	}
	d.mu.Unlock()
	ws, err := d.db.Workspaces()
	for _, w := range ws {
		checking, unuploaded := d.db.AccessCheck(w.ID)
		s := WorkspaceStatus{ID: w.ID, Name: w.Name, Dir: w.Dir, HeldDeletes: w.Deletes, AccessCheck: checking, Unuploaded: unuploaded}
		var perr error
		s.Unplaced, perr = d.db.Unplaced(w.ID)
		sealed, unsent, serr := d.db.Encrypted(w.ID)
		if err = errors.Join(err, perr, serr); sealed {
			// Nothing it was asked about can be sent.
			s.Encrypted, s.HeldDeletes, s.Unuploaded = true, 0, max(unsent, unuploaded)
		} else if w.Deletes > 0 {
			s.HeldQuestion, s.HeldReplaced, s.HeldMissing = w.Asked.ID, w.Asked.Folders != "", w.Asked.Root == engine.AskedGone
		}
		out.Workspaces = append(out.Workspaces, s)
	}
	return err
}

type LinkArgs struct {
	Server, Name string
	// SelfHosted: Server was typed into the form for someone's own server, which refuses the
	// hosted service's names.
	SelfHosted bool
}

// origin is the server in names.
func (in LinkArgs) origin() (string, error) {
	if in.SelfHosted {
		return selfHostedOrigin(in.Server)
	}
	return serverOrigin(in.Server)
}

// hostedDomain is Krotri's: people sign in there with a Krotri Account, never through the form
// for self-hosted servers, so nobody learns to type that password for an address they entered.
const hostedDomain = api.HostedDomain

// selfHostedOrigin is serverOrigin for a typed address, without hostedDomain and all names
// under it, however they are spelled. A shell sends an international name in its ASCII form;
// another spelling is refused, since the HTTP client could still turn it into hostedDomain.
func selfHostedOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw != "" && !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	if u, err := url.Parse(raw); err == nil {
		host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
		if api.Hosted(host) {
			return "", errors.New("this address signs in with Krotri Account; use Krotri Account instead")
		}
		if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) {
			return "", errors.New("write the server's name in its ASCII form, which starts with xn--")
		}
	}
	return serverOrigin(raw)
}

// serverOrigin accepts https, or http only on a loopback host for development (loopbackHTTP).
func serverOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", errors.New("enter the " + brand.Name + " address, e.g. https://drive.example.com")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(loopbackHTTP && u.Scheme == "http" && (u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()))) {
		return "", errors.New(brand.Name + " must be reached over https")
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host, nil
}

// platform is the server's name for this OS.
func platform() string {
	if runtime.GOOS == "darwin" {
		return "macos"
	}
	return runtime.GOOS
}

// deviceName makes name fit the server's name rule and conflict-copy file names: no path
// separators or control characters, at most 100 bytes.
func deviceName(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case r == '/' || r == '\\':
			return '-'
		case unicode.IsControl(r) || unicode.In(r, unicode.Cf):
			return -1
		}
		return r
	}, name)
	for len(name) > 100 {
		_, n := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-n]
	}
	return cmp.Or(strings.TrimSpace(name), brand.Device)
}

// pending is a link waiting for the browser; CancelLink and Unlink end it.
type pending struct{ cancel context.CancelFunc }

// begin marks a link as waiting once ok allows it (called under d.mu), replacing one already
// waiting: a shell started again does not know of it and could not cancel it. end clears the mark.
func (c *Core) begin(ok func() error) (ctx context.Context, end func(), err error) {
	d := c.d
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := ok(); err != nil {
		return nil, nil, err
	}
	d.cancelLink()
	ctx, cancel := context.WithCancel(c.ctx)
	p := &pending{cancel}
	d.linking = p
	return ctx, func() {
		cancel()
		d.mu.Lock()
		if d.linking == p {
			d.linking = nil
		}
		d.mu.Unlock()
	}, nil
}

// cancelLink ends a link waiting for the browser. The caller holds d.mu.
func (d *daemon) cancelLink() {
	if d.linking != nil {
		d.linking.cancel()
		d.linking = nil
	}
}

func linkErr(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return errors.New("linking was cancelled")
	}
	return err
}

// Link pairs this computer through the browser; it returns once approved, or fails after
// ten minutes or CancelLink.
func (c *Core) Link(in LinkArgs, _ *struct{}) error {
	d := c.d
	server, err := in.origin()
	if err != nil {
		return err
	}
	d.mu.Lock()
	heldServer := d.db.Get("server")
	restore := heldServer != "" && (d.state == "revoked" || d.state == "signed_out")
	d.mu.Unlock()
	if restore {
		held, err := serverOrigin(heldServer)
		if err != nil || held != server {
			return errors.New("use this account's " + brand.Name + " server to restore its link")
		}
		return c.SignIn(struct{}{}, &struct{}{})
	}
	if d.db.Get("storage_id") != "" {
		return errors.New("use AddAccount to add an account, or SignIn to restore its link")
	}
	ctx, end, err := c.begin(func() error {
		if d.token != "" {
			return errors.New("already linked; unlink first")
		}
		return nil
	})
	if err != nil {
		return err
	}
	defer end()
	// A new link drops the old bindings, which an unfinished wipe still needs.
	if err := d.finishWipe(); err != nil {
		return err
	}
	// Told before the browser opens: this link would be refused after the approval.
	if err := d.finishRelease(); err != nil {
		return err
	}
	host, _ := os.Hostname()
	name := deviceName(cmp.Or(strings.TrimSpace(in.Name), host))
	tok, err := link.Link(ctx, link.Request{Server: server, Name: name, Platform: platform(), Open: d.open, HTTP: d.http})
	if err != nil {
		return linkErr(ctx, err)
	}
	// An approved link starts a new connection; retained files keep no old sync binding.
	unlock := d.lockWork()
	defer unlock()
	if err := d.stillWanted(ctx, server, tok); err != nil {
		return err
	}
	if d.prepareAccount != nil {
		if err := d.prepareAccount(server, tok); err != nil {
			d.revoke(server, tok)
			return err
		}
	}
	// Kept files must be back under their names first (a crash's asides), or this link fails.
	if err := d.engine().Release(); err != nil {
		d.revoke(server, tok)
		return releaseUnfinished(err)
	}
	return d.activate(server, name, tok)
}

// activate stores a prepared approval and starts syncing. The caller holds d.work;
// manager callers also hold m.add and have checked identity ownership before mutation.
func (d *daemon) activate(server, name string, tok api.Token) error {
	committed := false
	defer func() {
		if !committed {
			d.revoke(server, tok)
		}
	}()
	id := accountID(server, tokenAccount(tok))
	slot := make([]byte, 32)
	if _, err := rand.Read(slot); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// A replacement must not overwrite an earlier cleanup marker.
	if err := d.finishCredentialMigrationLocked(); err != nil {
		return err
	}
	if err := os.MkdirAll(d.root, 0700); err != nil {
		return errors.New("could not create account sync folder")
	}
	old := d.credentialID()
	credential := "pending:" + hex.EncodeToString(slot)
	if id != "" {
		credential = "account:" + id
		if old != "" {
			credential += ":" + hex.EncodeToString(slot)
		}
	}
	// Before commit this marker owns the abandoned stage; afterward it owns the old item.
	if err := d.db.Set("credential_migration", credential); err != nil {
		return err
	}
	defer func() {
		if !committed {
			_ = d.finishCredentialMigrationLocked()
		}
	}()
	value, err := credentialValue(tok.Token, tok.Key, tok.Pin)
	if err == nil {
		err = ringNew(credential, value)
	}
	if err != nil {
		return errors.New("could not store the credential in the OS keyring: " + err.Error())
	}
	if err := d.db.SetConfig(map[string]string{"server": server, "device": name, "devices_url": tok.DevicesURL, "user": tok.User, "user_id": tok.UserID, "issuer": tok.Issuer, "sub": tok.Sub, "org_id": tok.OrgID, "account_id": id, "credential_slot": credential, "credential_migration": old, "identity_checked": ""}); err != nil {
		return err
	}
	committed = true
	d.token, d.key, d.pin, d.state, d.lastErr, d.backoff, d.credentialUnread = tok.Token, tok.Key, tok.Pin, "idle", "", 0, false
	d.orgStopped = false
	d.pins = nil
	// The committed session is authoritative; cleanup failures retain the retry marker.
	_ = d.finishCredentialMigrationLocked()
	d.trigger(true)
	return nil
}

// SignIn links this computer again to the server and account it syncs, keeping its workspaces,
// after KyDrive stopped accepting its credential. Another account is refused.
func (c *Core) SignIn(_ struct{}, _ *struct{}) error {
	d := c.d
	server, name := d.db.Get("server"), d.db.Get("device")
	var pins *api.Pins
	ctx, end, err := c.begin(func() error {
		if server == "" || (d.state != "signed_out" && d.state != "revoked") {
			return errors.New("this " + brand.Device + " is not signed out")
		}
		if d.credentialUnread {
			return errCredentialUnread
		}
		if d.pin.Leaf != "" { // with no pin yet (linked before pinning), trust on first use
			pins = d.session()
		}
		return nil
	})
	if err != nil {
		return err
	}
	defer end()
	// The bindings it keeps would be dropped by an unfinished wipe once syncing again.
	if err := d.finishWipe(); err != nil {
		return err
	}
	tok, err := link.Link(ctx, link.Request{Server: server, Name: name, Platform: platform(), Open: d.open, HTTP: d.http, Pins: pins})
	if errors.Is(err, api.ErrPinChanged) {
		return errSignInPin
	}
	if err != nil {
		return linkErr(ctx, err)
	}
	if err := d.sameAccount(tok); err != nil {
		d.revoke(server, tok)
		return err
	}
	if err := d.keepPin(&tok); err != nil {
		d.revoke(server, tok)
		return err
	}
	unlock := d.lockWork()
	defer unlock()
	if err := d.stillWanted(ctx, server, tok); err != nil {
		return err
	}
	if d.prepareAccount != nil {
		if err := d.prepareAccount(server, tok); err != nil {
			d.revoke(server, tok)
			return err
		}
	}
	// The bindings stay, but the server may have gone back to a backup since (engine.DB.SignedInAgain).
	if err := d.db.SignedInAgain(); err != nil {
		d.revoke(server, tok)
		return err
	}
	return d.activate(server, name, tok)
}

// sameAccount refuses a sign-in as any account but the one recorded at link. An install
// with no immutable ID uses the legacy username check; with neither identity it is refused.
func (d *daemon) sameAccount(tok api.Token) error {
	if d.db.Get("issuer") != "" || d.db.Get("sub") != "" || d.db.Get("org_id") != "" {
		if accountID(d.db.Get("server"), tokenAccount(tok)) != accountID(d.db.Get("server"), d.account()) {
			return errors.New("sign in with the original KyIdentity account and organization")
		}
		return nil
	}
	if id := d.db.Get("user_id"); id != "" {
		if tok.UserID == id {
			return nil
		}
		return errors.New("the sign-in did not confirm the same " + brand.Name + " account; sign in with the original account, or unlink to use another account")
	}
	switch was := d.db.Get("user"); {
	case was == "":
		return errors.New("this " + brand.Device + " was linked before " + brand.Name + " recorded which account it syncs, so it cannot sign in again; unlink, then link it")
	case !strings.EqualFold(tok.User, was): // the server's usernames are unique regardless of case
		return fmt.Errorf("you signed in as %s, but this "+brand.Device+" syncs the files of %s; sign in as %s, or unlink to use another account", tok.User, was, was)
	}
	return nil
}

var errSignInPin = errors.New(brand.Name + "'s certificate changed and the server did not vouch for the new one, so this " + brand.Device + " cannot sign in again safely. Unlink, then link again: files stay on this " + brand.Device + ", but you choose its workspaces again")

// keepPin carries the pin this computer holds, rolled over if the server signed a renewal,
// into a sign-in's credential. The identity key is write-once: a reply with another is refused.
func (d *daemon) keepPin(tok *api.Token) error {
	d.mu.Lock()
	held := d.pin
	d.mu.Unlock()
	switch {
	case held.Leaf == "":
		return nil
	case tok.Pin.Leaf != held.Leaf:
		return errSignInPin
	case tok.Pin.IdentityKey != "" && held.IdentityKey != "" && tok.Pin.IdentityKey != held.IdentityKey:
		return errors.New("the server answered with a different identity key than the one this " + brand.Device + " trusts; something may be intercepting the connection. Sign in from a network you trust, or unlink and link again")
	case tok.Pin.IdentityKeyHybridID != "" && held.IdentityKeyHybridID != "" && tok.Pin.IdentityKeyHybridID != held.IdentityKeyHybridID:
		return errors.New("the server answered with a different identity key than the one this " + brand.Device + " trusts; something may be intercepting the connection. Sign in from a network you trust, or unlink and link again")
	}
	tok.Pin.Floor = held.Floor
	if held.IdentityKey != "" {
		if held.IdentityKeyHybridID == "" && tok.Pin.IdentityKey != held.IdentityKey {
			// Never adopt an unauthenticated hybrid ID onto an existing Ed25519 pin unless
			// token redemption proved the binding signature under held.IdentityKey.
			tok.Pin.IdentityKeyHybridID = ""
		}
		tok.Pin.IdentityKey = held.IdentityKey
	}
	if held.IdentityKeyHybridID != "" {
		tok.Pin.IdentityKeyHybridID = held.IdentityKeyHybridID
	}
	return nil
}

// stillWanted refuses an approval that arrived after CancelLink or Unlink, revoking it;
// otherwise the link is committed and nothing is left to cancel. The caller holds d.work,
// which Unlink takes after cancelling.
func (d *daemon) stillWanted(ctx context.Context, server string, tok api.Token) error {
	d.mu.Lock()
	cancelled := ctx.Err() != nil
	if !cancelled {
		d.linking = nil
	}
	d.mu.Unlock()
	if !cancelled {
		return nil
	}
	d.revoke(server, tok)
	return errors.New("linking was cancelled")
}

// revoke drops a credential the server issued but this computer will not use.
func (d *daemon) revoke(server string, tok api.Token) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := (&api.Client{Base: server, Token: tok.Token, Key: tok.Key, HTTP: d.http, Pins: &api.Pins{Store: api.NewMemoryPins(tok.Pin)}}).RevokeSelf(ctx); err != nil {
		log.Printf("link: the server did not revoke an unused link: %v", err)
	}
}

// CancelLink ends a link or sign-in waiting for approval in the browser. One already approved
// and being saved cannot be cancelled.
func (c *Core) CancelLink(_ struct{}, _ *struct{}) error {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	if c.d.linking == nil {
		return errors.New("no link is waiting for approval")
	}
	c.d.cancelLink()
	return nil
}

// finishWipe completes a wipe the server asked for, before anything drops its bindings.
func (d *daemon) finishWipe() error {
	unlock := d.lockWork()
	defer unlock()
	if err := d.engine().ResumeWipe(); err != nil {
		return wipeUnfinished(err)
	}
	return nil
}

// KeepFiles ends the wait of a file removal for a folder that is not coming back. Its files stay.
func (c *Core) KeepFiles(_ struct{}, _ *struct{}) error {
	unlock := c.d.lockWork()
	defer unlock()
	err := c.d.engine().KeepFiles()
	if err == nil || c.d.db.Get("wipe") == "" { // else it still waits, and needs its way out
		c.d.setFilesWait(nil)
	}
	c.d.trigger(true)
	return err
}

func wipeUnfinished(err error) error {
	if away := (*engine.WipeWaits)(nil); errors.As(err, &away) {
		do := "Connect the disk, or choose to keep the files"
		if len(away.Folders) == 0 {
			do = "Choose to keep the files to go on"
		}
		return errors.New("files from this " + brand.Device + "'s previous link are not all removed yet. " + away.Error() + ". " + do)
	}
	return errors.New("files from this " + brand.Device + "'s previous link are not all removed yet; close any app using them and try again: " + err.Error())
}

// finishRelease completes an unlink that keeps files, before a new link.
func (d *daemon) finishRelease() error {
	unlock := d.lockWork()
	defer unlock()
	if err := d.engine().ResumeRelease(); err != nil {
		return releaseUnfinished(err)
	}
	return nil
}

func releaseUnfinished(err error) error {
	return errors.New("files from this " + brand.Device + "'s previous link are not all back under their names yet; do this, then link again: " + err.Error())
}

// Unlink revokes this device on the server (best effort) and forgets the credential. Local
// files stay unless RemoveFiles, which still keeps unuploaded edits in Unsynced/.
func (c *Core) Unlink(in struct{ RemoveFiles bool }, _ *struct{}) error {
	d := c.d
	d.mu.Lock()
	d.cancelLink()
	d.mu.Unlock()
	unlock := d.lockWork()
	defer unlock()
	// Unlink drops the bindings, which an unfinished wipe still needs.
	if err := d.engine().ResumeWipe(); err != nil {
		return wipeUnfinished(err)
	}
	// The person is here to choose, so this removal does not begin by waiting for a disk.
	if in.RemoveFiles {
		away := (*engine.WipeWaits)(nil)
		if err := d.engine().WipeCan(); errors.As(err, &away) && len(away.Folders) == 0 {
			return fmt.Errorf("not unlinked: %s can't recognise %s for certain, so it would not remove the files in it. Unlink and keep the files, and delete them yourself", brand.Name, strings.Join(away.Unsure, " and "))
		} else if away != nil {
			return fmt.Errorf("not unlinked: %s is missing or is not the folder %s synced, as when a disk is disconnected. Connect the disk, or unlink and keep the files. If you deleted or moved the folder, let %s sync first", strings.Join(away.Folders, " and "), brand.Name, brand.Name)
		} else if err != nil {
			return err
		}
		if name, err := d.engine().EncryptedName(); err != nil {
			return err
		} else if name != "" {
			return fmt.Errorf("not unlinked: %s is encrypted, so the server may have no copy of its files that this app put here. Unlink and keep the files, and delete them yourself", name)
		}
	}
	var untold, wiped, kept error
	if e := d.engine(); e.API.Token != "" {
		ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
		if err := e.API.RevokeSelf(ctx); err != nil {
			log.Printf("unlink: the server did not revoke this "+brand.Device+": %v", err)
			untold = errors.New("unlinked, but the server could not be told and still lists this " + brand.Device + "; remove it there in the browser, under your linked devices")
		}
		cancel()
	}
	if in.RemoveFiles {
		// Recorded first, like a wipe the server asks for: a file that cannot go yet (open
		// elsewhere) is removed by a later pass, and Link waits for it.
		if err := d.engine().StartWipe(); errors.As(err, new(*engine.WipeWaits)) {
			wiped = errors.New("unlinked. " + err.Error())
		} else if err != nil {
			wiped = errors.New("unlinked, but files from this " + brand.Device + " are not all removed yet; " + brand.Name + " removes them once no app is using them, and linking waits until then: " + err.Error())
		}
	} else if err := d.engine().StartRelease(); err != nil {
		wiped = errors.New("unlinked, but some files are not back under their names yet, and linking waits until then: " + err.Error())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	identity := d.db.Get("account_id")
	if id := accountID(d.db.Get("server"), d.account()); id != "" {
		identity = id
	}
	// Delete through the original pointer before retaining the canonical identity.
	if d.forget() {
		kept = errors.New("unlinked, but the OS keyring did not delete the saved sign-in yet; " + brand.Name + " keeps trying")
	}
	d.state, d.lastErr = "unlinked", ""
	return errors.Join(untold, wiped, kept, d.db.Unseal(), d.db.SetConfig(map[string]string{"server": "", "devices_url": "", "user": "", "account_id": identity}))
}

type Choice struct {
	ID, Name, Kind, Role string
	Chosen               bool
	Encrypted            bool // its files are readable only in the browser; not supported here
}

// Workspaces lists what can be chosen, and every chosen one, also while the server does not list it
// (its access is being checked): Choose removes whatever a shell does not send back.
func (c *Core) Workspaces(_ struct{}, out *[]Choice) error {
	d := c.d
	check, err := d.engine().API.Check(c.ctx, d.db)
	if err != nil {
		return err
	}
	ws, err := d.db.Workspaces()
	*out = []Choice{}
	for _, s := range check.List {
		_, refused := check.Plain(s.ID)
		chosen := slices.ContainsFunc(ws, func(w engine.Workspace) bool { return w.ID == s.ID })
		*out = append(*out, Choice{ID: s.ID, Name: s.Name, Kind: s.Kind, Role: s.Role, Chosen: chosen, Encrypted: refused != nil})
	}
	for _, w := range ws {
		if !slices.ContainsFunc(*out, func(c Choice) bool { return c.ID == w.ID }) {
			_, refused := check.Plain(w.ID)
			*out = append(*out, Choice{ID: w.ID, Name: w.Name, Chosen: true, Encrypted: refused != nil})
		}
	}
	return err
}

// Choose sets the synced workspaces; one dropped from the list is removed from this computer,
// keeping unuploaded edits in Unsynced/.
func (c *Core) Choose(in struct{ IDs []string }, _ *struct{}) error {
	d := c.d
	unlock := d.lockWork()
	err := d.engine().Choose(c.ctx, in.IDs)
	unlock()
	d.trigger(true)
	return err
}

func (c *Core) Pause(in struct{ Paused bool }, _ *struct{}) error {
	v := ""
	if in.Paused {
		v = "1"
		unlock := c.d.lockWork()
		defer unlock()
	}
	if err := c.d.db.Set("paused", v); err != nil {
		return err
	}
	if !in.Paused {
		c.d.trigger(true)
	}
	return nil
}

// Conflicts lists conflict copies, skipped names and files kept in Unsynced/.
func (c *Core) Conflicts(_ struct{}, out *[]engine.Issue) error {
	issues, err := c.d.db.Issues()
	*out = append([]engine.Issue{}, issues...)
	return err
}

func (c *Core) Activity(in struct{ After int64 }, out *[]engine.Activity) error {
	a, err := c.d.db.Activity(in.After)
	*out = append([]engine.Activity{}, a...)
	return err
}

// ConfirmDeletes answers the large-delete guard for a workspace. Allow needs the Question the
// user was shown (WorkspaceStatus.HeldQuestion).
func (c *Core) ConfirmDeletes(in struct {
	Workspace string
	Question  string
	Allow     bool
}, _ *struct{}) error {
	d := c.d
	unlock := d.lockWork()
	err := d.engine().ConfirmDeletes(in.Workspace, in.Question, in.Allow)
	unlock()
	d.trigger(true)
	return err
}

// FileArgs name an item of a chosen workspace by its path in it, slash-separated, and by the ID that
// Files gave with it: another item can have the path by now. Files itself needs no Item.
type FileArgs struct{ Workspace, Path, Item string }

// Files lists a folder of a chosen workspace as it is on this device, with sync states.
func (c *Core) Files(in FileArgs, out *engine.Listing) error {
	list, err := c.d.engine().List(in.Workspace, in.Path)
	*out = list
	return err
}

// FilePath answers where a synced file is, for the shell to open or share, and whether another app
// may be given it to edit.
func (c *Core) FilePath(in FileArgs, out *engine.Local) error {
	p, err := c.d.engine().File(in.Workspace, in.Path, in.Item)
	*out = p
	return err
}

type MoveArgs struct{ Workspace, Path, Item, To string }

// MoveFile renames or moves a file or folder within its workspace.
func (c *Core) MoveFile(in MoveArgs, _ *struct{}) error {
	d := c.d
	unlock := d.lockWork()
	err := d.engine().Move(in.Workspace, in.Path, in.Item, in.To)
	unlock()
	d.trigger(true)
	return err
}

// DeleteFile deletes a file or folder here; the next pass moves it to the server's trash.
func (c *Core) DeleteFile(in FileArgs, _ *struct{}) error {
	d := c.d
	unlock := d.lockWork()
	err := d.engine().Delete(c.ctx, in.Workspace, in.Path, in.Item)
	unlock()
	d.trigger(true)
	return err
}

type AddArgs struct{ Workspace, Path, Source string }

// AddFile copies the file at Source into the folder Path. It takes no work lock: a long copy
// must not stop syncing, and the scan ignores it until it is complete.
func (c *Core) AddFile(in AddArgs, _ *struct{}) error {
	err := c.d.engine().Add(c.ctx, in.Workspace, in.Path, in.Source)
	c.d.trigger(true)
	return err
}

// Quit ends this core so that a shell bundling a newer one can start it after an upgrade. It is
// refused while a pass or a link is under way (the shell asks again later), and holds the work
// lock until the exit so nothing starts meanwhile.
func (c *Core) Quit(_ struct{}, _ *struct{}) error {
	d := c.d
	if !d.work.TryLock() {
		return errors.New(brand.Name + " is syncing; try again shortly")
	}
	d.mu.Lock()
	busy := d.linking != nil
	d.mu.Unlock()
	if busy {
		d.work.Unlock()
		return errors.New("a link is waiting for approval in the browser")
	}
	log.Printf("quitting: a shell asked for its newer core")
	go func() {
		time.Sleep(200 * time.Millisecond) // the answer reaches the shell first
		d.db.Close()
		d.exit(0)
	}()
	return nil
}
