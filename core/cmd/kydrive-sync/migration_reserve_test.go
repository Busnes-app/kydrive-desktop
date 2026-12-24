package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/zalando/go-keyring"
)

// A credential is copied to its new place in the keyring in four steps: the place is noted, the
// item is written, the pointer goes to it, the old item goes. Each can fail before or after it
// did its work, or come late, and the process can end there. The next start always finds one
// credential that works, and in the end nothing is in the keyring that nobody knows of.
func TestEveryCopyOfACredentialIsKnown(t *testing.T) {
	a := api.Account{Issuer: "https://identity.example", Sub: "person", OrgID: "one", UserID: "local", User: "person"}
	const old = "https://drive.example"
	target := "account:" + accountID(old, a)
	no := errors.New("keyring says no")
	for name, c := range map[string]struct {
		set    func(set func(s, u, v string) error, s, u, v string) error
		refuse string // the key of the database entry that cannot be written
		value  string // with this value; "" is any
		late   bool
	}{
		"the place cannot be noted": {refuse: "credential_migration", value: target},
		"the write fails":           {set: func(_ func(s, u, v string) error, _, _, _ string) error { return no }},
		"the write works and says no": {set: func(set func(s, u, v string) error, s, u, v string) error {
			return errors.Join(set(s, u, v), no)
		}},
		"the write says yes and does nothing": {set: func(func(s, u, v string) error, string, string, string) error { return nil }},
		"the write is late":                   {late: true},
		"the pointer cannot be set":           {refuse: "credential_slot"},
		"the old one cannot be forgotten":     {refuse: "credential_migration", value: ""},
	} {
		for _, killed := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", and the process ends", false: ""}[killed], func(t *testing.T) {
				keyring.MockInit()
				dir := t.TempDir()
				open := func() *daemon {
					d, err := newDaemon(dir, filepath.Join(dir, "root"), "")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { d.close() })
					return d
				}
				d := open()
				if err := d.db.SetConfig(map[string]string{"server": old, "issuer": a.Issuer, "sub": a.Sub, "org_id": a.OrgID, "user_id": a.UserID, "user": a.User}); err != nil {
					t.Fatal(err)
				}
				if err := storeCredential(old, "kyd_kept", nil, api.Pin{}); err != nil {
					t.Fatal(err)
				}
				raw, err := sql.Open("sqlite", filepath.Join(dir, "state.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				if c.refuse != "" {
					for _, on := range []string{"INSERT", "UPDATE"} {
						q := `CREATE TRIGGER no_` + on + ` BEFORE ` + on + ` ON config WHEN NEW.key='` + c.refuse + `' AND NEW.value='` + c.value + `' BEGIN SELECT RAISE(ABORT,'no'); END`
						if c.refuse == "credential_slot" {
							q = `CREATE TRIGGER no_` + on + ` BEFORE ` + on + ` ON config WHEN NEW.key='credential_slot' BEGIN SELECT RAISE(ABORT,'no'); END`
						}
						if _, err := raw.Exec(q); err != nil {
							t.Fatal(err)
						}
					}
				}
				set := migrationSet
				defer func() { migrationSet = set }()
				if c.set != nil {
					migrationSet = func(s, u, v string) error { return c.set(set, s, u, v) }
				}
				answer := func() {}
				if c.late {
					answer = slowRing(t)
				}
				if err := d.migrateCredential(); err == nil {
					t.Fatal("nothing failed")
				}
				// Whatever is in the keyring now, or comes late, is noted.
				_, there := keyring.Get(keyringService, target)
				if known := d.credentialID() == target || d.db.Get("credential_migration") == target; !known && (there == nil || c.late) {
					t.Error("a credential nobody knows of")
				}
				if v, err := keyring.Get(keyringService, d.credentialID()); err != nil || v == "" {
					t.Errorf("no credential where the account looks: %v", err)
				}
				if killed {
					d.close()
				}
				answer()
				migrationSet = set
				for _, on := range []string{"INSERT", "UPDATE"} {
					if _, err := raw.Exec(`DROP TRIGGER IF EXISTS no_` + on); err != nil {
						t.Fatal(err)
					}
				}
				if killed {
					d = open()
				}
				if err := d.migrateCredential(); err != nil {
					t.Fatal(err)
				}
				if d.credentialID() != target || d.db.Get("credential_migration") != "" {
					t.Errorf("points to %q, still to do %q", d.credentialID(), d.db.Get("credential_migration"))
				}
				if _, err := keyring.Get(keyringService, target); err != nil {
					t.Errorf("the credential is lost: %v", err)
				}
				if _, err := keyring.Get(keyringService, old); !errors.Is(err, keyring.ErrNotFound) {
					t.Errorf("the old one stayed: %v", err)
				}
			})
		}
	}
}

// Unlinked while the late copy still runs, or right after it: nothing stays in the keyring.
func TestALateCopyGoesWithItsAccount(t *testing.T) {
	for _, running := range []bool{false, true} {
		f := newAccountLinkFixture(t)
		if err := f.linkPrimary(); err != nil {
			t.Fatal(err)
		}
		d := f.primary
		target := d.credentialID()
		value, err := keyring.Get(keyringService, target)
		if err != nil {
			t.Fatal(err)
		}
		// As linked by an older version.
		if err := errors.Join(keyring.Set(keyringService, "older", value), keyring.Delete(keyringService, target),
			d.db.SetConfig(map[string]string{"credential_slot": "older", "account_id": ""})); err != nil {
			t.Fatal(err)
		}
		answer := slowRing(t)
		if err := d.migrateCredential(); err == nil {
			t.Fatal("not late")
		}
		if !running {
			answer()
		}
		if err := f.unlinkPrimary(); (err != nil) != running {
			t.Errorf("still running: %v; unlink: %v", running, err)
		}
		if running {
			answer()
		}
		d.pass(t.Context(), false)
		for _, slot := range []string{target, "older"} {
			if _, err := keyring.Get(keyringService, slot); !errors.Is(err, keyring.ErrNotFound) {
				t.Errorf("still running: %v; %s stayed: %v", running, slot, err)
			}
		}
	}
}
