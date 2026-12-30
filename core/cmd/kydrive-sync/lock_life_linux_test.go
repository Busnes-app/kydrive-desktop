package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/engine"
	"github.com/zalando/go-keyring"
)

// otherApp tries to take a sync folder as another app would, without this package's daemon.
func otherApp(t *testing.T, root string) (*os.File, error) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(root, rootLock), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f, syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func held(t *testing.T, root, when string) {
	t.Helper()
	if f, err := otherApp(t, root); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Errorf("%s: another app could take the folder: %v", when, err)
		f.Close()
	}
}

func passes(t *testing.T, d *daemon, when string) {
	t.Helper()
	d.lastSync = 0
	d.pass(t.Context(), true)
	if d.state != "idle" || d.lastSync == 0 {
		t.Fatalf("%s: %s %q", when, d.state, d.lastErr)
	}
	held(t, d.root, when)
}

// The tests end a daemon with close where a user's core would be killed. This is what a killed
// process really leaves: nothing locked.
func TestAKilledCoreLeavesNoLock(t *testing.T) {
	if dir := os.Getenv("KYDRIVE_TEST_CORE"); dir != "" {
		d, err := lockedDaemon(filepath.Join(dir, "state"), filepath.Join(dir, "root"), filepath.Join(dir, "s"), func() error { return nil })
		if err == nil {
			_, err = d.listen()
		}
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout.WriteString("ready\n")
		select {}
	}
	keyring.MockInit()
	dir, err := os.MkdirTemp("", "kyd") // a short path for the socket
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestAKilledCoreLeavesNoLock$")
	child.Env = append(os.Environ(), "KYDRIVE_TEST_CORE="+dir)
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	if b := make([]byte, 6); true {
		if _, err := out.Read(b); err != nil || string(b) != "ready\n" {
			t.Fatalf("the core did not start: %q %v", b, err)
		}
	}
	start := func() (*daemon, error) {
		return lockedDaemon(filepath.Join(dir, "state"), root, filepath.Join(dir, "s"), func() error { return nil })
	}
	if _, err := start(); !errors.Is(err, errRunning) {
		t.Errorf("a second core on the same state: %v", err)
	}
	held(t, root, "while the core runs")
	child.Process.Signal(syscall.SIGKILL)
	child.Wait()
	d, err := start()
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	ln, err := d.listen()
	if err != nil {
		t.Fatalf("after the core was killed: %v", err)
	}
	ln.Close()
	held(t, root, "after the restart")
}

// A second core must not read, migrate or change anything the first one uses.
func TestASecondCoreTouchesNothing(t *testing.T) {
	keyring.MockInit()
	dir := t.TempDir()
	none := func() error { return nil }
	d, err := lockedDaemon(dir, filepath.Join(dir, "root"), "", none)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.db.Set("identity_checked", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := lockedDaemon(dir, filepath.Join(dir, "root"), "", func() error { t.Error("state was moved"); return nil }); !errors.Is(err, errRunning) {
		t.Errorf("second core: %v", err)
	}
	if d.db.Get("identity_checked") != "1" {
		t.Error("the second core changed the first one's database")
	}
	d.close()
	// One that could not start leaves the state free.
	if _, err := lockedDaemon(dir, filepath.Join(dir, "root"), "", func() error { return errDamaged }); !errors.Is(err, errDamaged) {
		t.Error(err)
	}
	if d, err = lockedDaemon(dir, filepath.Join(dir, "root"), "", none); err != nil {
		t.Fatalf("after a start that failed: %v", err)
	}
	d.close()
}

// Within one running core an account can go and come back. Its folder stays this app's at
// every moment, and no lock of an earlier daemon is in its way.
func TestFolderLockFollowsTheAccount(t *testing.T) {
	type acc struct {
		AccountID   string
		RemoveFiles bool
	}
	for _, files := range []bool{false, true} {
		f := newAccountLinkFixture(t)
		var a AccountStatus
		if err := f.core.AddAccount(LinkArgs{Server: f.server.URL}, &a); err != nil {
			t.Fatal(err)
		}
		d := f.core.m.accounts[a.ID]
		passes(t, d, "added")
		if err := f.core.RemoveAccount(acc{a.ID, files}, &struct{}{}); err != nil {
			t.Fatal(err)
		}
		held(t, d.root, "removed")
		d.pass(t.Context(), true)
		held(t, d.root, "a pass after the removal")
		var again AccountStatus
		if err := f.core.AddAccount(LinkArgs{Server: f.server.URL}, &again); err != nil {
			t.Fatal(err)
		}
		if again.Root != a.Root || f.core.m.accounts[a.ID] != d || len(f.core.m.accounts) != 1 {
			t.Fatal("the account came back beside its old daemon")
		}
		passes(t, d, "added again")

		// Revoked on the server, then linked again.
		f.revoked.Store(d.token, true)
		d.pass(t.Context(), true)
		if d.state != "revoked" {
			t.Fatalf("not revoked: %s", d.state)
		}
		held(t, d.root, "revoked")
		if err := f.core.SignIn(struct{ AccountID string }{a.ID}, &struct{}{}); err != nil {
			t.Fatal(err)
		}
		passes(t, d, "linked again")
		d.close()
		other, err := otherApp(t, d.root)
		if err != nil {
			t.Errorf("the lock outlived its daemon: %v", err)
		}
		other.Close() // free again, and still not for the closed one
		d.lastSync = 0
		d.pass(t.Context(), true)
		if d.lastSync != 0 || !errors.Is(d.holdRoot(d.root), errEnded) {
			t.Error("a closed daemon took the folder again")
		}
	}
}

// The same folder syncs with another server after the change.
func TestFolderLockSurvivesAChangeOfServer(t *testing.T) {
	f, g := newAccountLinkFixture(t), newAccountLinkFixture(t)
	if err := f.linkPrimary(); err != nil {
		t.Fatal(err)
	}
	passes(t, f.primary, "first server")
	if err := f.unlinkPrimary(); err != nil {
		t.Fatal(err)
	}
	held(t, f.primary.root, "between two servers")
	f.primary.http = g.primary.http
	f.server = g.server
	if err := f.linkPrimary(); err != nil {
		t.Fatal(err)
	}
	if f.primary.db.Get("server") != g.server.URL {
		t.Fatal("the server did not change")
	}
	passes(t, f.primary, "second server")
}

// An account whose start failed keeps nothing: not its folder, and not the way to add it.
func TestAFailedAccountLeavesNoLock(t *testing.T) {
	f := newAccountLinkFixture(t)
	id := accountID(f.server.URL, f.identity.Load().(api.Account))
	blocked := filepath.Join(f.primary.dir, "accounts", id)
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.core.AddAccount(LinkArgs{Server: f.server.URL}, &AccountStatus{}); err == nil {
		t.Fatal("the account was added over another folder")
	}
	root := accountRoot(f.primary.root, id)
	other, err := otherApp(t, root)
	if err != nil {
		t.Errorf("the failed account still holds its folder: %v", err)
	}
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	var a AccountStatus
	if err := f.core.AddAccount(LinkArgs{Server: f.server.URL}, &a); err != nil {
		t.Fatal(err)
	}
	// The other app has the folder now, so nothing syncs until it lets go.
	d := f.core.m.accounts[a.ID]
	d.pass(t.Context(), true)
	if d.lastSync != 0 || d.lastErr != errRootUsed.Error() {
		t.Errorf("synced beside another app: %s %q", d.state, d.lastErr)
	}
	other.Close()
	passes(t, d, "after the other app")

	// A core that cannot open its socket lets go of everything too.
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "root"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	bad, err := newDaemon(filepath.Join(dir, "state"), filepath.Join(dir, "root"), filepath.Join(dir, "file", "s"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bad.listen(); err == nil {
		t.Fatal("listened under a file")
	}
	if _, err := otherApp(t, filepath.Join(dir, "root")); err != nil {
		t.Errorf("a core that did not start holds the folder: %v", err)
	}
	if l, err := lockState(filepath.Join(dir, "state", "lock")); err != nil {
		t.Errorf("a core that did not start holds the state: %v", err)
	} else {
		l.Close()
	}
}

// One account of several that cannot start ends the start, and the others keep nothing open.
func TestAStartThatFailsClosesEveryAccount(t *testing.T) {
	keyring.MockInit()
	dir := t.TempDir()
	d, err := newDaemon(dir, filepath.Join(dir, "root"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	for _, id := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
		a, err := newDaemon(filepath.Join(dir, "accounts", id), filepath.Join(dir, "x"), "")
		if err != nil {
			t.Fatal(err)
		}
		if id[0] == 'a' {
			err = a.db.Set("storage_id", id)
		}
		if err = errors.Join(err, a.close()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := newAccountManager(t.Context(), d); err == nil {
		t.Fatal("started with a damaged account")
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if p, _ := os.Readlink("/proc/self/fd/" + fd.Name()); strings.HasPrefix(p, filepath.Join(dir, "accounts")) {
			t.Errorf("still open: %s", p)
		}
	}
}

// Everything the window can ask for that touches files needs the folder, not only a pass.
func TestNothingTouchesAnotherAppsFolder(t *testing.T) {
	f := newAccountLinkFixture(t)
	if err := f.linkPrimary(); err != nil {
		t.Fatal(err)
	}
	d := f.primary
	c := &Core{d: d, ctx: t.Context()}
	if err := d.db.PutWorkspace(engine.Workspace{ID: "docs", Name: "Docs", Dir: "Docs", Cursor: 10}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(d.root, "Docs", "Sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	file, source := filepath.Join(d.root, "Docs", "a.txt"), filepath.Join(t.TempDir(), "new.txt")
	for _, p := range []string{file, source} {
		if err := os.WriteFile(p, []byte("text"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	synced(t, d, "docs", "Docs")
	other, err := otherApp(t, d.root)
	if err != nil {
		t.Fatal(err)
	}
	for name, do := range map[string]func() error{
		"Choose":     func() error { return c.Choose(struct{ IDs []string }{}, nil) },
		"MoveFile":   func() error { return c.MoveFile(MoveArgs{"docs", "a.txt", "", "b.txt"}, nil) },
		"DeleteFile": func() error { return c.DeleteFile(FileArgs{"docs", "a.txt", ""}, nil) },
		"AddFile":    func() error { return c.AddFile(AddArgs{"docs", "", source}, nil) },
	} {
		if err := do(); !errors.Is(err, errRootUsed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Unlinking still works; the files wait for the folder.
	err = c.Unlink(struct{ RemoveFiles bool }{true}, nil)
	if err == nil || !strings.Contains(err.Error(), "not all removed yet") || d.token != "" || d.state != "unlinked" {
		t.Errorf("unlink: %v, %s", err, d.state)
	}
	if err := c.KeepFiles(struct{}{}, nil); err != nil && !errors.Is(err, errRootUsed) {
		t.Errorf("KeepFiles: %v", err)
	}
	d.pass(t.Context(), true)
	if b, err := os.ReadFile(file); err != nil || string(b) != "text" {
		t.Fatalf("a file in another app's folder changed: %v", err)
	}
	if all, _ := os.ReadDir(filepath.Join(d.root, "Docs")); len(all) != 2 {
		t.Errorf("Docs has %d entries", len(all))
	}
	other.Close()
	d.pass(t.Context(), true)
	if _, err := os.Stat(file); err == nil || d.db.Get("wipe") != "" {
		t.Error("the removal did not go on once the folder was free")
	}
}

// A folder that is made only now is locked before the first request about its contents.
func TestANewFolderIsLockedBeforeItIsFilled(t *testing.T) {
	keyring.MockInit()
	root := filepath.Join(t.TempDir(), "KyDrive")
	asked := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/drive/workspaces" {
			asked = true
			held(t, root, "at the first request")
		}
		if r.URL.Path == "/api/settings" {
			w.Write([]byte("{}"))
			return
		}
		w.Write([]byte("[]"))
	}))
	defer srv.Close()
	d, err := newDaemon(t.TempDir(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if err := d.db.SetConfig(map[string]string{"server": srv.URL, "identity_checked": "1"}); err != nil {
		t.Fatal(err)
	}
	d.pass(t.Context(), true)
	if _, err := os.Stat(root); err == nil {
		t.Error("an unlinked core made the folder")
	}
	d.token, d.state = "t", "idle"
	d.pass(t.Context(), true)
	if !asked {
		t.Fatalf("no pass ran: %s %q", d.state, d.lastErr)
	}
}

// A sync folder that held synced files and is gone, as with its disk, is not made anew: it could
// not be moved back.
func TestAMissingSyncedFolderIsNotMadeAnew(t *testing.T) {
	f := newAccountLinkFixture(t)
	if err := f.linkPrimary(); err != nil {
		t.Fatal(err)
	}
	d := f.primary
	boundAway(t, d)
	if err := os.RemoveAll(d.root); err != nil {
		t.Fatal(err)
	}
	d.pass(t.Context(), true)
	if _, err := os.Stat(d.root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("made again: %v", err)
	}
}
