package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/zalando/go-keyring"
)

// slowRing makes keyring writes wait for the returned function, as behind a password prompt.
func slowRing(t *testing.T) (answer func()) {
	set, wait := migrationSet, ringWait
	prompt := make(chan struct{})
	migrationSet = func(s, u, v string) error { <-prompt; return set(s, u, v) }
	ringWait = 50 * time.Millisecond
	answer = func() {
		close(prompt)
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			ring.mu.Lock()
			late := ring.late
			ring.mu.Unlock()
			if !late {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the late request never ended")
			}
		}
		migrationSet, ringWait = set, wait
	}
	return answer
}

func TestALateKeyringWriteIsUndone(t *testing.T) {
	keyring.MockInit()
	answer := slowRing(t)
	if err := ringNew("slot", "secret"); !errors.Is(err, errKeyringUnavailable) {
		t.Fatalf("a write that never ends: %v", err)
	}
	// Until it ends, nothing else is sent after it.
	for name, err := range map[string]error{"delete": ringDelete("slot"), "set": ringSet("slot", "newer")} {
		if !errors.Is(err, errKeyringUnavailable) {
			t.Errorf("%s beside a late write: %v", name, err)
		}
	}
	answer()
	if v, err := keyring.Get(keyringService, "slot"); !errors.Is(err, keyring.ErrNotFound) {
		t.Errorf("the late write stayed: %q %v", v, err)
	}
	if err := ringSet("slot", "newer"); err != nil {
		t.Errorf("after the late write: %v", err)
	}
}

// A link given up on while the keyring asked leaves no credential, whatever is answered later.
func TestALinkTheKeyringAnsweredTooLate(t *testing.T) {
	f := newAccountLinkFixture(t)
	answer := slowRing(t)
	err := f.core.AddAccount(LinkArgs{Server: f.server.URL}, &AccountStatus{})
	if err == nil {
		t.Fatal("linked without a stored credential")
	}
	answer()
	id := "account:" + accountID(f.server.URL, f.identity.Load().(api.Account))
	if _, err := keyring.Get(keyringService, id); !errors.Is(err, keyring.ErrNotFound) {
		t.Errorf("a credential nobody uses stayed: %v", err)
	}
	if err := f.core.AddAccount(LinkArgs{Server: f.server.URL}, &AccountStatus{}); err != nil {
		t.Errorf("again: %v", err)
	}
}

// A dismissed prompt answers like a stored item (go-keyring ignores the difference).
func TestAKeyringThatStoredNothingIsAnError(t *testing.T) {
	keyring.MockInit()
	set := migrationSet
	defer func() { migrationSet = set }()
	migrationSet = func(string, string, string) error { return nil }
	if err := storeCredential("slot", "kyd_1", nil, api.Pin{}); err == nil {
		t.Error("reported as stored")
	}
}

// What an unlink could not finish is said, and the keyring item is deleted later.
func TestAnUnlinkThatCouldNotFinishSaysSo(t *testing.T) {
	f := newAccountLinkFixture(t)
	if err := f.linkPrimary(); err != nil {
		t.Fatal(err)
	}
	slot := f.primary.credentialID()
	del := migrationDelete
	defer func() { migrationDelete = del }()
	migrationDelete = func(string, string) error { return errors.New("locked") }
	client := f.primary.http
	f.primary.http = &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("offline") }}}
	err := f.unlinkPrimary()
	f.primary.http = client
	if err == nil || !strings.Contains(err.Error(), "still lists this") || !strings.Contains(err.Error(), "keeps trying") {
		t.Fatalf("unlink: %v", err)
	}
	if f.primary.token != "" || f.primary.state != "unlinked" {
		t.Error("the credential is still in use")
	}
	f.primary.pass(t.Context(), false)
	if _, err := keyring.Get(keyringService, slot); err != nil {
		t.Fatal("the test did not keep the item")
	}
	migrationDelete = del
	f.primary.pass(t.Context(), false)
	if _, err := keyring.Get(keyringService, slot); !errors.Is(err, keyring.ErrNotFound) {
		t.Errorf("the credential stayed in the keyring: %v", err)
	}
	if err := f.linkPrimary(); err != nil {
		t.Errorf("linking again: %v", err)
	}
	if err := f.unlinkPrimary(); err != nil {
		t.Errorf("an ordinary unlink: %v", err)
	}
}
