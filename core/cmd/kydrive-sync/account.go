package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/brand"
	"github.com/zalando/go-keyring"
)

// OS keyring boundary; tests inject availability failures without changing its store.
var errKeyringUnavailable = errors.New("OS keyring unavailable; unlock it and " + brand.Name + " will retry")

var migrationGet = keyring.Get
var migrationSet = keyring.Set
var migrationDelete = keyring.Delete

// Hash a length-delimited tuple, never a username or token. Legacy local IDs have
// their own namespace; they are not KyIdentity subjects.
func accountID(server string, a api.Account) string {
	origin, err := serverOrigin(server)
	if err != nil {
		return ""
	}
	server = origin // only the server origin; KyIdentity claims remain byte-for-byte
	namespace := "kyidentity"
	if a.Issuer == "" && a.Sub == "" && a.OrgID == "" {
		if a.UserID == "" {
			return ""
		}
		namespace, a.Issuer, a.Sub = "kydrive-local", server, a.UserID
	}
	if a.Issuer == "" || a.Sub == "" {
		return ""
	}
	b, _ := json.Marshal([]string{namespace, server, a.Issuer, a.Sub, a.OrgID})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func tokenAccount(t api.Token) api.Account {
	return api.Account{Issuer: t.Issuer, Sub: t.Sub, OrgID: t.OrgID, UserID: t.UserID, User: t.User}
}

func (d *daemon) account() api.Account {
	return api.Account{Issuer: d.db.Get("issuer"), Sub: d.db.Get("sub"), OrgID: d.db.Get("org_id"), UserID: d.db.Get("user_id"), User: d.db.Get("user")}
}

func (d *daemon) credentialID() string {
	if d.db.Get("server") == "" { // retained identity metadata no longer owns a credential
		return ""
	}
	if slot := d.db.Get("credential_slot"); slot != "" {
		return slot
	}
	if id := d.db.Get("account_id"); id != "" {
		return "account:" + id
	}
	return d.db.Get("server") // only an existing link whose identity is not known yet
}

// Reserve the new item, copy, commit the pointer, then remove the old item. A crash at any boundary
// leaves at least one credential and none that is not recorded, and retry never overwrites a
// different link.
// Caller owns d.work (or the daemon has not started).
func (d *daemon) migrateCredential() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.migrateCredentialLocked()
}
func (d *daemon) migrateCredentialLocked() error {
	server := d.db.Get("server")
	if server == "" {
		return nil
	}
	account := d.account()
	id := accountID(server, account)
	if id == "" && (account.Issuer != "" || account.Sub != "" || account.OrgID != "") {
		return errors.New("stored KyIdentity account identity is incomplete")
	}
	if id == "" { // identity-less primary links still retire their previous item
		return d.finishCredentialMigrationLocked()
	}
	old := d.credentialID()
	target := "account:" + id
	if old == target || (d.db.Get("account_id") == id && strings.HasPrefix(old, target+":")) {
		return d.finishCredentialMigrationLocked()
	}
	value, err := ringGet(old)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: could not read credential for migration", errKeyringUnavailable)
	}
	prior, err := ringGet(target)
	if err == nil && prior != value {
		return errors.New("this account already has a different device link")
	}
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("%w: could not read account credential", errKeyringUnavailable)
	}
	there := err == nil && d.db.Get("credential_migration") != target // not one a stopped attempt left
	// Preserve an earlier source marker before committing another identity migration.
	if err := d.finishCredentialMigrationLocked(); err != nil {
		return err
	}
	// Reserved before it is written: whatever becomes of the write, and however late, the place is
	// known, and the next attempt or start removes what is there while the pointer is not set to it.
	// So a late write needs no undoing of its own here (ringNew).
	if !there {
		if err := d.db.Set("credential_migration", target); err != nil {
			return err
		}
		if err := ringSet(target, value); err != nil {
			return fmt.Errorf("%w: could not migrate account credential", errKeyringUnavailable)
		}
	}
	if err := d.db.SetConfig(map[string]string{"credential_migration": old, "account_id": id, "credential_slot": target}); err != nil {
		return err
	}
	return d.migrateCredentialLocked()
}

// credentialLeft notes, in config, the item of an unlinked account that could not be deleted
// (forget), beside whatever credential_migration still names.
const credentialLeft = "credential_left"

// The marker was committed with the new credential pointer. Keep its old slot
// reserved until deletion and marker cleanup both succeed. Caller holds d.mu.
func (d *daemon) finishCredentialMigrationLocked() error {
	for _, key := range []string{"credential_migration", credentialLeft} {
		source := d.db.Get(key)
		if source == "" {
			continue
		}
		if source != d.credentialID() {
			if err := ringDelete(source); err != nil && !errors.Is(err, keyring.ErrNotFound) {
				return fmt.Errorf("%w: could not finish credential migration", errKeyringUnavailable)
			}
		}
		if err := d.db.Set(key, ""); err != nil {
			return err
		}
	}
	return nil
}

func validAccountID(id string) bool {
	b, err := hex.DecodeString(id)
	return err == nil && len(b) == 32 && strings.ToLower(id) == id
}
