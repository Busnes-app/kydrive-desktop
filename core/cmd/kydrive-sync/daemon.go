package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/rpc"
	"net/rpc/jsonrpc"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/brand"
	"github.com/Busnes-app/kydrive-desktop/core/engine"
	"github.com/zalando/go-keyring"
)

// keyringService names the OS keyring item; its user is the owned account credential slot (origin only until legacy migration).
const keyringService = brand.Keyring

const (
	pollEvery = 45 * time.Second
	scanEvery = 10 * time.Minute
	settle    = 3 * time.Second
)

type daemon struct {
	manager         *accountManager
	prepareAccount  func(string, api.Token) error
	dir, root, sock string
	db              *engine.DB
	http            *http.Client
	open            func(url string) error
	exit            func(code int) // os.Exit; Quit calls it

	lock             *os.File             // held for the daemon's life: one core per state directory
	rootMu           sync.Mutex           // guards rootLocks, leftLocks and ended
	rootLocks        map[string]*rootHold // by folder, held likewise: one app per sync folder
	leftLocks        []*rootHold          // of folders no longer at their path (letGo)
	ended            bool                 // closed: it takes no lock again
	memory           *engine.Memory       // retry backoff and announced failures, across passes
	work             sync.Mutex           // one engine operation at a time
	mu               sync.Mutex           // guards the fields below
	key              *api.SigningKey      // signs token's requests; nil for a computer linked before signing
	pin              api.Pin              // token's TLS pin, kept with it in the keyring
	pins             *api.Pins            // enforces pin for token's session
	credentialUnread bool                 // saved credential/pin unavailable: recover before reauthentication
	token,
	state, // unlinked, idle, syncing, revoked, signed_out or error
	lastErr string
	// filesWait says what a file removal waits for (engine.WipeWaits); "" is nothing.
	filesWait  string
	orgStopped bool // the account's organization is not active: asked again at retryAt
	lastSync   int64
	linking    *pending
	kick       chan bool // true asks for a local scan as well
	// While signed_out, the keyring is read again and the server retried at retryAt, each
	// failure doubling backoff. While orgStopped the server is asked at retryAt.
	retryAt    time.Time
	backoff    time.Duration
	passCancel context.CancelFunc // registered atomically before a pass releases mu
	controls   int                // controls waiting for work take priority over queued passes
}

func newDaemon(dir, root, sock string) (*daemon, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// It may have been there before, open to others; the database names every synced file.
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := engine.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		return nil, err
	}
	if err := db.Set("identity_checked", ""); err != nil {
		db.Close()
		return nil, err
	}
	d := &daemon{dir: dir, root: root, sock: sock, db: db, open: openBrowser, exit: os.Exit, kick: make(chan bool, 1), state: "unlinked", memory: engine.NewMemory(),
		http: &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSHandshakeTimeout: 30 * time.Second, ResponseHeaderTimeout: time.Minute, WriteBufferSize: 16 * 1024},
			// Never send a token or link verifier to a redirected origin or HTTP downgrade.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}
	if server := db.Get("server"); server != "" {
		if err := d.migrateCredential(); err != nil {
			if errors.Is(err, errKeyringUnavailable) {
				d.state, d.lastErr, d.credentialUnread = "signed_out", err.Error(), true
				return d, nil
			}
			db.Close()
			return nil, err
		}
		tok, key, pin, err := loadCredential(d.credentialID())
		if err != nil {
			d.state, d.lastErr, d.credentialUnread = "signed_out", errCredentialUnread.Error(), true
		} else {
			d.token, d.key, d.pin, d.state = tok, key, pin, "idle"
			if tok == "" {
				d.state = "revoked"
			}
		}
	}
	return d, nil
}

// lockedDaemon is newDaemon under the state lock, taken before anything is read: a second core
// would otherwise move or migrate what the first one uses. first runs in between.
func lockedDaemon(dir, root, sock string, first func() error) (*daemon, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lock, err := lockState(filepath.Join(dir, "lock"))
	if err != nil {
		return nil, err
	}
	if err = first(); err == nil {
		var d *daemon
		if d, err = newDaemon(dir, root, sock); err == nil {
			d.lock = lock
			return d, nil
		}
	}
	lock.Close()
	return nil, err
}

// close gives up the database, then every lock, as the end of the process would. Whoever takes
// a folder next finds nothing of this daemon still at work: its later operations fail.
func (d *daemon) close() error {
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	d.ended = true
	err := d.db.Close()
	for dir, f := range d.rootLocks {
		f.Close()
		delete(d.rootLocks, dir)
	}
	for _, h := range d.leftLocks {
		h.Close()
	}
	d.leftLocks = nil
	if d.lock != nil {
		d.lock.Close()
	}
	return err
}

var (
	errEnded    = errors.New("this " + brand.Core + " has ended")
	errRunning  = errors.New("another " + brand.Core + " is already running")
	errRootUsed = errors.New("another app is already syncing the " + brand.Name + " folder")
	errRootLock = errors.New("the " + brand.Name + " folder cannot be locked against other apps, so it is not synced")
)

// listen opens the socket in an owner-only directory, refusing to replace a live core. The
// state lock comes first: two cores started together can both find no socket. After an error
// the daemon is closed.
func (d *daemon) listen() (ln net.Listener, err error) {
	defer func() {
		if err != nil {
			d.close()
		}
	}()
	if d.lock == nil {
		if d.lock, err = lockState(filepath.Join(d.dir, "lock")); err != nil {
			return nil, err
		}
	}
	for _, dir := range []string{d.root, d.root + " Accounts"} {
		if err := d.holdRoot(dir); err != nil {
			return nil, err
		}
	}
	dir := filepath.Dir(d.sock)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	if c, err := net.DialTimeout("unix", d.sock, time.Second); err == nil {
		c.Close()
		return nil, errRunning
	}
	os.Remove(d.sock)
	ln, err = net.Listen("unix", d.sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(d.sock, 0o600); err != nil && runtime.GOOS != "windows" {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

func (d *daemon) serve(ctx context.Context, ln net.Listener) {
	srv := rpc.NewServer()
	if d.manager != nil {
		srv.RegisterName("Core", &AccountsCore{m: d.manager})
	} else {
		srv.RegisterName("Core", &Core{d: d, ctx: ctx})
	}
	var delay time.Duration
	for {
		c, err := ln.Accept()
		if err != nil {
			var temporary net.Error
			if !errors.As(err, &temporary) || !temporary.Temporary() {
				return
			}
			delay = min(max(2*delay, 5*time.Millisecond), time.Second)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		delay = 0
		go srv.ServeCodec(jsonrpc.NewServerCodec(c))
	}
}

func call(sock, method string, params []byte, out any) error {
	c, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		return fmt.Errorf(brand.Core+" is not running: %w", err)
	}
	cl := jsonrpc.NewClient(c)
	defer cl.Close()
	return cl.Call("Core."+method, jsonRaw(params), out)
}

type jsonRaw []byte

func (r jsonRaw) MarshalJSON() ([]byte, error) { return r, nil }

func (d *daemon) trigger(local bool) {
	select {
	case d.kick <- local:
	default:
	}
}

// engine builds an engine for one operation. The caller must not hold d.mu.
func (d *daemon) engine() *engine.Engine {
	d.mu.Lock()
	token, key, pins, unread := d.token, d.key, d.session(), d.credentialUnread
	d.mu.Unlock()
	return &engine.Engine{Root: d.root, Device: d.db.Get("device"), DB: d.db, Settle: settle, Now: time.Now, Memory: d.memory, Unread: unread,
		Hold:     func() error { return d.holdRoot(d.root) },
		API:      &api.Client{Base: d.db.Get("server"), Token: token, Key: key, HTTP: d.http, Pins: pins},
		CaseFold: runtime.GOOS == "windows" || runtime.GOOS == "darwin", WinNames: runtime.GOOS == "windows"}
}

// run polls every 45 s and right after a wake or network change, and scans locally at start,
// every 10 minutes and after file system events.
func (d *daemon) run(ctx context.Context) {
	go d.watch(ctx)
	poll, scan, probe := time.NewTicker(pollEvery), time.NewTicker(scanEvery), time.NewTicker(5*time.Second)
	defer poll.Stop()
	defer scan.Stop()
	defer probe.Stop()
	wall, addrs := time.Now().Round(0), netPrint()
	d.pass(ctx, true)
	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
			d.pass(ctx, false)
		case <-scan.C:
			d.pass(ctx, true)
		case local := <-d.kick:
			d.pass(ctx, local)
		case now := <-probe.C:
			// Suspend stops the monotonic clock but not the wall clock.
			now = now.Round(0)
			woke := now.Sub(wall) > 15*time.Second
			wall = now
			if a := netPrint(); woke || a != addrs {
				addrs = a
				d.pass(ctx, false)
			}
		}
	}
}

// netPrint fingerprints the machine's addresses, which change with the network.
func netPrint() string {
	addrs, _ := net.InterfaceAddrs()
	var s []string
	for _, a := range addrs {
		s = append(s, a.String())
	}
	slices.Sort(s)
	return strings.Join(s, ",")
}

// setFilesWait keeps for Status what err says a file removal waits for, if it does.
func (d *daemon) setFilesWait(err error) {
	var away *engine.WipeWaits
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.filesWait = ""; errors.As(err, &away) {
		d.filesWait = away.Error()
	}
}

// lockWork cancels the current pass and reserves the next engine operation for a control.
// Queued passes yield until every waiting control has acquired the work lock.
func (d *daemon) lockWork() func() {
	d.mu.Lock()
	d.controls++
	if d.passCancel != nil {
		d.passCancel()
	}
	d.mu.Unlock()
	d.work.Lock()
	d.mu.Lock()
	d.controls--
	d.mu.Unlock()
	return d.work.Unlock
}

func (d *daemon) pass(ctx context.Context, local bool) {
	d.work.Lock()
	defer d.work.Unlock()
	d.mu.Lock()
	if d.controls > 0 {
		d.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	d.passCancel = cancel
	d.mu.Unlock()
	defer func() { cancel(); d.mu.Lock(); d.passCancel = nil; d.mu.Unlock() }()
	d.letGo()
	// Again each time: the folder may be new, or not the one that was locked.
	if err := d.holdRoot(d.root); err != nil {
		d.mu.Lock()
		if d.token != "" && d.db.Get("paused") == "" && d.state != "revoked" && d.state != "signed_out" {
			d.state, d.lastErr = "error", err.Error()
		}
		d.mu.Unlock()
		return
	}
	e := d.engine()
	e.Context = ctx
	// A wipe the server asked for continues even after the credential is gone.
	err := e.ResumeWipe()
	d.setFilesWait(err)
	if err != nil {
		log.Print("wipe unfinished; see account status")
	}
	// So does an unlink that keeps files, until every file is back under its name.
	if err := e.ResumeRelease(); err != nil {
		log.Print("unlink unfinished: ", err)
	}
	retried := d.retry()
	d.mu.Lock()
	waits := d.orgStopped && time.Now().Before(d.retryAt)
	if d.token == "" || d.db.Get("paused") != "" || d.state == "revoked" || d.state == "signed_out" || waits {
		d.mu.Unlock()
		return
	}
	d.state = "syncing"
	d.mu.Unlock()

	// Made before it is locked, so that nothing is ever downloaded into an unlocked folder. One
	// that held synced files and is gone may come back, with its disk: the engine asks for it.
	if ws, err := d.db.Workspaces(); err == nil && !slices.ContainsFunc(ws, func(w engine.Workspace) bool { return d.db.Synced(w.ID) }) {
		if err := os.MkdirAll(d.root, 0o700); err != nil {
			log.Print("could not create the sync folder") // the engine reports what follows from it
		}
	}
	e = d.engine() // retry may have recovered a credential from the keyring
	e.Context = ctx
	if local {
		err = e.Sync(ctx)
	} else {
		err = e.Poll(ctx)
	}
	if e.Unsettled {
		time.AfterFunc(settle+time.Second, func() { d.trigger(true) })
	}

	if err == nil {
		err = d.migrateCredential()
	}
	d.setFilesWait(err)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.orgStopped = errors.Is(err, engine.ErrOrgNotActive)
	switch {
	case d.orgStopped:
		d.state, d.lastErr = "error", err.Error()
		d.backoff = min(max(2*d.backoff, pollEvery), 30*time.Minute)
		d.retryAt = time.Now().Add(d.backoff)
	case errors.Is(err, engine.ErrRevoked):
		d.state, d.lastErr = "revoked", err.Error()
		if d.filesWait != "" { // which Status shows while it lasts
			d.lastErr = engine.ErrRevoked.Error()
		}
		if err := d.retireRevokedCredential(); err != nil {
			d.lastErr = errCredentialUnread.Error()
		}
	case errors.Is(err, engine.ErrSignedOut), errors.Is(err, errKeyringUnavailable):
		d.state, d.lastErr = "signed_out", err.Error()
		d.backoff = min(max(2*d.backoff, pollEvery), 30*time.Minute)
		d.retryAt = time.Now().Add(d.backoff)
		if !retried {
			msg := brand.Name + " refused this " + brand.Device + "'s credentials; syncing stopped until you sign in again"
			if errors.Is(err, api.ErrPinChanged) {
				msg = api.ErrPinChanged.Error()
			} else if errors.Is(err, errKeyringUnavailable) {
				msg = errKeyringUnavailable.Error()
			}
			d.db.Log("warn", msg)
		}
	case errors.Is(err, context.Canceled):
		d.state, d.lastErr = "idle", ""
	case err != nil:
		d.state, d.lastErr = "error", err.Error()
		log.Print("sync failed; see account status")
	default:
		d.state, d.lastErr, d.lastSync, d.backoff = "idle", "", time.Now().Unix(), 0
	}
}

// retry, once a signed-out core's backoff has passed, reads the keyring again (it may have
// been locked, or the credential restored) so the pass tries the server with it. The caller
// holds d.work.
func (d *daemon) retry() bool {
	d.mu.Lock()
	if d.state == "revoked" && d.credentialUnread {
		if err := d.retireRevokedCredential(); err == nil {
			d.lastErr = engine.ErrRevoked.Error()
		}
	}
	if d.state != "signed_out" { // a known session (or explicit unlink) can finish cleanup independently
		_ = d.finishCredentialMigrationLocked()
	}
	due := d.state == "signed_out" && d.linking == nil && d.db.Get("paused") == "" && !time.Now().Before(d.retryAt)
	d.mu.Unlock()
	if !due {
		return false
	}
	// Complete migration before recovering a token, including unfinished cleanup.
	migrationErr := d.migrateCredential()
	var tok string
	var key *api.SigningKey
	var pin api.Pin
	err := migrationErr
	if err == nil {
		tok, key, pin, err = loadCredential(d.credentialID())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state != "signed_out" {
		return false
	}
	if err != nil {
		if migrationErr != nil {
			d.lastErr = migrationErr.Error()
			if !errors.Is(migrationErr, errKeyringUnavailable) {
				d.state = "error" // identity/credential conflicts never fall back to the old item
				return false
			}
		}
		d.backoff = min(max(2*d.backoff, pollEvery), 30*time.Minute)
		d.retryAt = time.Now().Add(d.backoff)
		return false
	}
	d.token, d.key, d.pin, d.state, d.credentialUnread = tok, key, pin, "syncing", false
	if tok == "" {
		d.state = "revoked"
	}
	return true
}

// session is the pin enforcer for d.token, new for each credential. The caller holds d.mu.
func (d *daemon) session() *api.Pins {
	if d.token == "" && d.state != "revoked" {
		return nil
	}
	if d.pins == nil || d.pins.Store.(*sessionPins).token != d.token {
		d.pins = &api.Pins{Store: &sessionPins{d: d, token: d.token}}
	}
	return d.pins
}

// sessionPins is d's pin for one token. Once that token is gone (unlink, revoke, a new link)
// Current fails, so its requests send nothing, and Replace writes nothing.
type sessionPins struct {
	d     *daemon
	token string
}

var errSessionEnded = errors.New("this " + brand.Device + "'s " + brand.Name + " session has ended")

func (s *sessionPins) Current() (api.Pin, error) {
	s.d.mu.Lock()
	defer s.d.mu.Unlock()
	if s.d.pins == nil || s.d.pins.Store != s || s.d.token != s.token || (s.token == "" && s.d.state != "revoked") {
		return api.Pin{}, errSessionEnded
	}
	return s.d.pin, nil
}

func (s *sessionPins) Replace(old, new api.Pin) bool {
	d := s.d
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pins == nil || d.pins.Store != s || d.token != s.token || d.pin != old || (s.token == "" && d.state != "revoked") {
		return false
	}
	if err := storeCredential(d.credentialID(), d.token, d.key, new); err != nil {
		log.Printf("keyring: %v", err)
		return false
	}
	d.pin = new
	return true
}

// Revocation destroys the token and signing key, retaining only the pin for owner-bound
// reauthentication. Caller holds d.mu; a failed write is retried before reauthentication.
func (d *daemon) retireRevokedCredential() error {
	d.token, d.key, d.pins = "", nil, nil
	err := storeCredential(d.credentialID(), "", nil, d.pin)
	d.credentialUnread = err != nil
	return err
}

// forget deletes the credential and its signing key from the keyring; left reports that it is
// still there, for a later pass to delete. The caller holds d.mu.
func (d *daemon) forget() (left bool) {
	if id := d.credentialID(); id != "" {
		if err := ringDelete(id); err != nil && !errors.Is(err, keyring.ErrNotFound) {
			log.Printf("keyring: %v", err)
			left = true
			// The next pass tries again (finishCredentialMigrationLocked).
			if err := d.db.Set(credentialLeft, id); err != nil {
				log.Print("could not note the credential to delete")
			}
		}
	}
	d.token, d.key, d.pin, d.pins, d.credentialUnread = "", nil, api.Pin{}, nil, false
	return left
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}
