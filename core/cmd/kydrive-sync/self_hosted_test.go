package main

import (
	"strings"
	"testing"
)

// The form for someone's own server never leads to Krotri's, however the name is written, and
// takes the names that only look like it: they are other people's servers.
func TestSelfHostedOrigin(t *testing.T) {
	for _, in := range []string{"https://krotri.app", "krotri.app", "drive.krotri.app", "https://drive.krotri.app/", "HTTPS://Drive.KROTRI.App",
		" https://drive.krotri.app ", "https://drive.krotri.app.", "https://krotri.app..", "https://krotri.app:443", "https://drive.krotri.app:8443", "krotri.app:443",
		"https://user@krotri.app", "https://me:pw@drive.krotri.app/x?y#z", "http://krotri.app", "https://a.b.staging.krotri.app"} {
		if got, err := selfHostedOrigin(in); err == nil || !strings.Contains(err.Error(), "Krotri Account") {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	// Spellings an HTTP client may turn into krotri.app; a shell sends the ASCII form.
	for _, in := range []string{"https://ｋrotri.app", "https://krotri。app", "https://krotri.ａpp", "https://krotri.app\u200b", "https://%EF%BD%8Brotri.app"} {
		if got, err := selfHostedOrigin(in); err == nil {
			t.Errorf("%q: accepted as %q", in, got)
		}
	}
	for in, want := range map[string]string{
		"https://drive.example.com":   "https://drive.example.com",
		"Drive.Example.com:443":       "https://drive.example.com",
		"drive.example.com:8443":      "https://drive.example.com:8443",
		"https://krotri.app.example":  "https://krotri.app.example",
		"https://notkrotri.app":       "https://notkrotri.app",
		"https://drive-krotri.app":    "https://drive-krotri.app",
		"https://krotri.apps":         "https://krotri.apps",
		"https://krotri.com":          "https://krotri.com",
		"https://xn--rotri-txe.app":   "https://xn--rotri-txe.app",
		"https://krotri.app.xn--p1ai": "https://krotri.app.xn--p1ai",
		"https://[2001:db8::1]:8443":  "https://[2001:db8::1]:8443",
	} {
		if got, err := selfHostedOrigin(in); err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "http://drive.example.com", "https://", "https://user@drive.example.com", "https://drive.example.com/path", "ftp://drive.example.com",
		`https://krotri.app\@drive.example.com`, "https://krotri%2eapp"} {
		if got, err := selfHostedOrigin(in); err == nil {
			t.Errorf("%q: accepted as %q", in, got)
		}
	}
	// The hosted link itself is untouched.
	if got, err := (LinkArgs{Server: "https://drive.krotri.app"}).origin(); err != nil || got != "https://drive.krotri.app" {
		t.Errorf("%q, %v", got, err)
	}
}

// Refused before the browser opens or a request goes out, for a first and for an added account.
func TestSelfHostedLinkRefusesKrotri(t *testing.T) {
	d, ctl := start(t, server(t))
	d.open = func(string) error { t.Error("opened the browser"); return nil }
	var out struct{}
	err := ctl("Link", map[string]any{"Server": "https://drive.krotri.app", "SelfHosted": true}, &out)
	if err == nil || !strings.Contains(err.Error(), "Krotri Account") {
		t.Fatalf("got %v", err)
	}
	m, err := newAccountManager(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&AccountsCore{m}).AddAccount(LinkArgs{Server: "drive.krotri.app.", SelfHosted: true}, &AccountStatus{}); err == nil || !strings.Contains(err.Error(), "Krotri Account") {
		t.Fatalf("got %v", err)
	}
}
