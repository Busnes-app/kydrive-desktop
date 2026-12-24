package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// marks are kept in memory; fail makes Seal fail.
type marks struct {
	mu   sync.Mutex
	seen []string
	fail error
}

func (m *marks) Sealed(id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.seen, id), nil
}

func (m *marks) Seal(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail == nil {
		m.seen = append(m.seen, id)
	}
	return m.fail
}

// plainOf is workspace id, just checked.
func plainOf(c *Client, id string) *Plain {
	return &Plain{id, &Check{c: c, marks: &marks{}, at: time.Now()}}
}

const bound = `{"error":"This workspace is end-to-end encrypted"}`

// vaultServer has one workspace w. seen is each request with its body; on may answer one.
func vaultServer(t *testing.T, on func(w http.ResponseWriter, r *http.Request, body string) bool) (*Client, func() []string) {
	var mu sync.Mutex
	var seen []string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(b)))
		mu.Unlock()
		switch {
		case on(w, r, string(b)):
		case r.URL.Path == "/api/drive/workspaces":
			io.WriteString(w, `[{"id":"w","name":"Docs"}]`)
		case r.URL.Path == "/api/settings":
			io.WriteString(w, `{"theme":"x"}`)
		case r.Method == "PUT", r.Method == "DELETE":
			w.WriteHeader(204)
		default:
			io.WriteString(w, `{"id":"s1"}`)
		}
	})
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

func TestCheckMarksWhatIsEncrypted(t *testing.T) {
	answer := func(list, settings string, status int) func(http.ResponseWriter, *http.Request, string) bool {
		return func(w http.ResponseWriter, r *http.Request, _ string) bool {
			switch r.URL.Path {
			case "/api/drive/workspaces":
				io.WriteString(w, list)
			case "/api/settings":
				w.WriteHeader(status)
				io.WriteString(w, settings)
			default:
				return false
			}
			return true
		}
	}
	const plain, vault = `[{"id":"w"}]`, `[{"id":"w","vault":"v1"},{"id":"x"}]`
	for name, tc := range map[string]struct {
		list, settings string
		status         int
		fails          bool
		seen           []string
	}{
		"plain":                  {plain, `{}`, 200, false, nil},
		"a vault":                {vault, `{}`, 200, false, []string{"w"}},
		"the whole server":       {plain, `{"e2e_only":true}`, 200, false, []string{WholeServer}},
		"an old server's 404":    {plain, `{"e2e_only":true}`, 404, false, nil},
		"a proxy's 403":          {plain, `no`, 403, false, nil},
		"busy, so nothing known": {plain, `{}`, 503, true, nil},
		"429, nothing known":     {plain, `{}`, 429, true, nil},
		"a page, nothing known":  {plain, `<html>`, 200, true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := vaultServer(t, answer(tc.list, tc.settings, tc.status))
			m := &marks{}
			k, err := c.Check(t.Context(), m)
			if (err != nil) != tc.fails || !slices.Equal(m.seen, tc.seen) {
				t.Fatalf("%v, marked %q", err, m.seen)
			}
			if err != nil {
				return
			}
			if _, err := k.Plain("w"); IsEncrypted(err) != (tc.seen != nil) {
				t.Errorf("w: %v", err)
			}
			if _, err := k.Plain("x"); IsEncrypted(err) != slices.Contains(tc.seen, WholeServer) {
				t.Errorf("x: %v", err)
			}
		})
	}
	// A mark that cannot be stored stops everything.
	c, _ := vaultServer(t, answer(vault, `{}`, 200))
	if _, err := c.Check(t.Context(), &marks{fail: errors.New("disk full")}); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("an unkept mark: %v", err)
	}
}

// The hosted service is taken for encrypted whatever it answers, and is not asked.
func TestHostedIsEncrypted(t *testing.T) {
	for host, want := range map[string]bool{"krotri.app": true, "drive.krotri.app": true, "DRIVE.Krotri.App.": true, "drive.staging.krotri.app": true,
		"notkrotri.app": false, "krotri.app.example.com": false, "": false} {
		if Hosted(host) != want {
			t.Errorf("%q", host)
		}
	}
	c, _ := vaultServer(t, func(http.ResponseWriter, *http.Request, string) bool { return false })
	to, _ := url.Parse(c.Base)
	c.Base = "https://drive.krotri.app"
	c.HTTP = &http.Client{Transport: redirectTo{to}}
	k, err := c.Check(t.Context(), &marks{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Plain("w"); !IsEncrypted(err) {
		t.Errorf("%v", err)
	}
}

type redirectTo struct{ to *url.URL }

func (d redirectTo) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = d.to.Scheme, d.to.Host
	return http.DefaultTransport.RoundTrip(r)
}

// Every request about files asks the marks first, and one that was never checked sends nothing.
func TestNoRequestWithoutACheck(t *testing.T) {
	c, seen := vaultServer(t, func(http.ResponseWriter, *http.Request, string) bool { return false })
	requests := map[string]func(p *Plain) error{
		"changes":  func(p *Plain) error { _, err := p.Changes(t.Context(), 0); return err },
		"snapshot": func(p *Plain) error { _, err := p.Snapshot(t.Context(), ""); return err },
		"download": func(p *Plain) error {
			return p.Download(t.Context(), File{ID: "f", Digest: strings.Repeat("0", 64)}, io.Discard)
		},
		"upload": func(p *Plain) error {
			_, err := p.Upload(t.Context(), Upload{Name: "secret", Size: 1}, strings.NewReader("x"))
			return err
		},
		"add folder":   func(p *Plain) error { _, err := p.AddFolder(t.Context(), "", "secret"); return err },
		"move file":    func(p *Plain) error { _, err := p.MoveFile(t.Context(), "f", 1, "", "secret"); return err },
		"move folder":  func(p *Plain) error { _, err := p.MoveFolder(t.Context(), "d", "", "secret"); return err },
		"trash file":   func(p *Plain) error { return p.TrashFile(t.Context(), "f", 1) },
		"trash folder": func(p *Plain) error { return p.TrashFolder(t.Context(), "d", 1) },
	}
	for name, ask := range requests {
		for _, mark := range []string{"w", WholeServer} {
			p := plainOf(c, "w")
			p.k.marks.Seal(mark)
			if err := ask(p); !IsEncrypted(err) {
				t.Errorf("%s with %q marked: %v", name, mark, err)
			}
		}
		if err := ask(nil); !errors.Is(err, errUnchecked) {
			t.Errorf("%s unchecked: %v", name, err)
		}
	}
	if got := seen(); len(got) != 0 {
		t.Errorf("sent %q", got)
	}
	// The server's own refusal is marked, whichever request meets it; a proxy's is not.
	for _, tc := range []struct {
		status int
		body   string
		mark   []string
	}{
		{409, bound, []string{"w"}},
		{403, `{"error":"This service stores only end-to-end encrypted files. Use the KyDrive app.","code":"e2e_only"}`, []string{WholeServer}},
		{409, `{"error":"revision conflict"}`, nil},
		{403, bound, nil},
		{403, `{"error":"Document access denied"}`, nil},
	} {
		for name, ask := range requests {
			c, _ := vaultServer(t, func(w http.ResponseWriter, r *http.Request, _ string) bool {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
				return true
			})
			p := plainOf(c, "w")
			if err := ask(p); IsEncrypted(err) != (tc.mark != nil) || !slices.Equal(p.k.marks.(*marks).seen, tc.mark) {
				t.Errorf("%s, %d %s: %v, marked %q", name, tc.status, tc.body, err, p.k.marks.(*marks).seen)
			}
		}
	}
}

// A workspace that becomes encrypted during a long upload gets no further byte of it: the next
// chunk asks first. The server's own refusal of a chunk ends it too, without a retry.
func TestEncryptedDuringAnUpload(t *testing.T) {
	defer func(n int64, d time.Duration) { chunkSize, askAgain = n, d }(chunkSize, askAgain)
	chunkSize = 4
	for _, tc := range []struct {
		name  string
		again time.Duration
		on    string // what the server does once the second chunk is there
		want  []string
	}{
		{"asked before each chunk", 0, "list", []string{"PUT aaaa", "PUT bbbb", "DELETE"}},
		{"the whole server", 0, "settings", []string{"PUT aaaa", "PUT bbbb", "DELETE"}},
		{"asked not long ago, refused", time.Hour, "refuse", []string{"PUT aaaa", "PUT bbbb", "PUT cccc", "DELETE"}},
		{"never", 0, "", []string{"PUT aaaa", "PUT bbbb", "PUT cccc", "PUT dddd", "POST complete"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			askAgain = tc.again
			var now bool
			c, seen := vaultServer(t, func(w http.ResponseWriter, r *http.Request, body string) bool {
				switch {
				case now && tc.on == "list" && r.URL.Path == "/api/drive/workspaces":
					io.WriteString(w, `[{"id":"w","vault":"v"}]`)
				case now && tc.on == "settings" && r.URL.Path == "/api/settings":
					io.WriteString(w, `{"e2e_only":true}`)
				case now && tc.on == "refuse" && r.Method == "PUT":
					w.WriteHeader(409)
					io.WriteString(w, bound)
				default:
					now = now || r.Method == "PUT" && body == "bbbb"
					return false
				}
				return true
			})
			_, err := plainOf(c, "w").Upload(context.Background(), Upload{Name: "a", Size: 16}, strings.NewReader("aaaabbbbccccdddd"))
			if IsEncrypted(err) != (tc.on != "") {
				t.Fatal(err)
			}
			var got []string
			for _, s := range seen() {
				if f := strings.Fields(s); strings.Contains(f[1], "/upload-sessions/") {
					s = f[0]
					if len(f) > 2 {
						s += " " + f[2]
					} else if strings.HasSuffix(f[1], "/complete") {
						s += " complete"
					}
					got = append(got, s)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("sent %q", got)
			}
		})
	}
}
