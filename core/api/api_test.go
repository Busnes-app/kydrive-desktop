package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func client(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{Base: srv.URL, Token: "kyd_secret", HTTP: srv.Client()}
}

func TestBearerAndWorkspaces(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer kyd_secret" || r.URL.Path != "/api/drive/workspaces" {
			http.Error(w, "bad", 400)
			return
		}
		io.WriteString(w, `[{"id":"w1","name":"Docs","kind":"shared","role":"editor","head":7}]`)
	})
	ws, err := c.Workspaces(context.Background())
	if err != nil || len(ws) != 1 || ws[0].Head != 7 || ws[0].Name != "Docs" {
		t.Fatalf("got %+v, %v", ws, err)
	}
}

func TestErrors(t *testing.T) {
	for _, tc := range []struct {
		status        int
		body          string
		revoked, wipe bool
	}{
		{401, `{"error":"device_revoked","wipe":true}`, true, true},
		{401, `{"error":"device_revoked","wipe":false}`, true, false},
		{401, `{"error":"Authentication required"}`, false, false},
		{410, `{"error":"Gone"}`, false, false},
	} {
		c := client(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		})
		_, err := plainOf(c, "w1").Changes(context.Background(), 3)
		var e *Error
		if !errors.As(err, &e) || e.Status != tc.status || e.Revoked() != tc.revoked || e.Wipe != tc.wipe {
			t.Errorf("%d %s: got %#v", tc.status, tc.body, err)
		}
	}
}

func TestChangesDecodes(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/drive/workspaces/w1/changes" || r.URL.Query().Get("after") != "3" {
			http.Error(w, "bad", 400)
			return
		}
		io.WriteString(w, `{"changes":[{"kind":"file","id":"f1","removed":false,"file":{"id":"f1","name":"a","revision":2,"digest":"ab","mtime":"2026-10-18T10:00:00Z"}},{"kind":"folder","id":"d1","removed":true}],"next":9,"more":true}`)
	})
	ch, err := plainOf(c, "w1").Changes(context.Background(), 3)
	if err != nil || ch.Next != 9 || !ch.More || len(ch.Changes) != 2 || ch.Changes[0].File.Revision != 2 || !ch.Changes[1].Removed {
		t.Fatalf("got %+v, %v", ch, err)
	}
}

func TestDownloadChecksDigest(t *testing.T) {
	body := []byte("hello")
	sum := sha256.Sum256(body)
	c := client(t, func(w http.ResponseWriter, r *http.Request) { w.Write(body) })
	var buf bytes.Buffer
	if err := plainOf(c, "w1").Download(context.Background(), File{ID: "f1", Size: 5, Digest: hex.EncodeToString(sum[:])}, &buf); err != nil || buf.String() != "hello" {
		t.Fatalf("good digest: %q, %v", buf.String(), err)
	}
	if err := plainOf(c, "w1").Download(context.Background(), File{ID: "f1", Size: 5, Digest: strings.Repeat("0", 64)}, io.Discard); err == nil {
		t.Fatal("a wrong digest was accepted")
	}
	if err := plainOf(c, "w1").Download(context.Background(), File{ID: "f1", Size: 5}, io.Discard); err == nil {
		t.Fatal("a missing digest was accepted")
	}
}

// An upload resumes from the server's offset after the connection drops mid-chunk.
func TestUploadSurvivesDroppedConnection(t *testing.T) {
	defer func(n int64) { chunkSize = n }(chunkSize)
	chunkSize = 4
	var mu sync.Mutex
	var got []byte
	dropped := false
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/drive/workspaces/w1/upload-sessions":
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"mtime":"2026-10-18T10:00:00Z"`) || !strings.Contains(string(b), `"revision":3`) {
				http.Error(w, string(b), 400)
				return
			}
			io.WriteString(w, `{"id":"s1","size":10,"received":0}`)
		case r.Method == "PUT" && r.URL.Path == "/api/drive/upload-sessions/s1":
			if len(got) == 4 && !dropped {
				dropped = true
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close()
				return
			}
			var start, end, total int64
			if _, err := fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total); err != nil || start != int64(len(got)) || total != 10 {
				w.Header().Set("Upload-Offset", strconv.Itoa(len(got)))
				http.Error(w, "conflict", 409)
				return
			}
			b, _ := io.ReadAll(r.Body)
			got = append(got, b...)
			w.Header().Set("Upload-Offset", strconv.Itoa(len(got)))
			w.WriteHeader(204)
		case r.Method == "GET" && r.URL.Path == "/api/drive/upload-sessions/s1":
			io.WriteString(w, `{"id":"s1","size":10,"received":`+strconv.Itoa(len(got))+`}`)
		case r.Method == "POST" && r.URL.Path == "/api/drive/upload-sessions/s1/complete":
			io.WriteString(w, `{"id":"f1","revision":4,"size":10}`)
		default:
			http.Error(w, r.Method+" "+r.URL.Path, 404)
		}
	})
	data := []byte("0123456789")
	mtime := time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC)
	f, err := plainOf(c, "w1").Upload(context.Background(), Upload{File: "f1", Revision: 3, Size: 10, Mtime: mtime}, bytes.NewReader(data))
	if err != nil || f.Revision != 4 || string(got) != string(data) || !dropped {
		t.Fatalf("got %+v %q dropped=%v: %v", f, got, dropped, err)
	}
}

// The server's own busy answer at the last step is waited out with the bytes kept; any other
// answer stands, since the file may have been saved.
func TestCompletionIsRetriedWhileTheServerIsBusy(t *testing.T) {
	defer func(d time.Duration) { second = d }(second)
	second = time.Millisecond
	type answer struct {
		status int
		wait   string
		body   string
	}
	const text = `{"error":"Server busy completing uploads; retry"}`
	busy := answer{503, "7", text}
	held := answer{503, "5", `{"error":"KyDrive is temporarily unavailable; try again","code":"unavailable"}`}
	grant := answer{503, "10", `{"error":"Storage grant is being refreshed; try again shortly"}`}
	for name, c := range map[string]struct {
		answers []answer // then 200
		posts   int
		status  int
	}{
		"busy twice":       {[]answer{busy, busy}, 3, 0},
		"busy for good":    {[]answer{busy, busy, busy, busy, busy, busy}, completeTries, 503},
		"each reason":      {[]answer{busy, held, grant}, 4, 0},
		"no wait named":    {[]answer{{503, "", text}}, 1, 503},
		"a date":           {[]answer{{503, "Wed, 23 Dec 2026 00:00:00 GMT", text}}, 1, 503},
		"a gateway error":  {[]answer{{502, "7", text}}, 1, 502},
		"a refusal":        {[]answer{{409, "7", text}}, 1, 409},
		"busy, then a 500": {[]answer{busy, {500, "7", text}}, 2, 500},
		// A proxy in front can answer so after the file was saved: neither sent again nor cancelled.
		"a proxy's page":            {[]answer{{503, "7", "<html><h1>503 Service Unavailable</h1></html>"}}, 1, 503},
		"a proxy's JSON":            {[]answer{{503, "7", `{"code":"unavailable","message":"no healthy upstream"}`}}, 1, 503},
		"busy, then a proxy's page": {[]answer{busy, busy, busy, busy, {503, "7", "<html></html>"}}, 5, 503},
	} {
		t.Run(name, func(t *testing.T) {
			var seen []string // the client sends one request at a time
			cl := client(t, func(w http.ResponseWriter, r *http.Request) {
				seen = append(seen, r.Method)
				switch {
				case r.Method == "PUT":
					w.WriteHeader(204)
				case r.Method == "DELETE":
					if r.URL.Path != "/api/drive/upload-sessions/s1" {
						t.Errorf("deleted %s", r.URL.Path)
					}
					http.Error(w, "gone wrong", 500) // changes nothing: the answer stays 503
				case strings.HasSuffix(r.URL.Path, "/upload-sessions"):
					io.WriteString(w, `{"id":"s1"}`)
				default:
					if n := len(seen) - 3; n < len(c.answers) {
						w.Header().Set("Retry-After", c.answers[n].wait)
						http.Error(w, c.answers[n].body, c.answers[n].status)
						return
					}
					io.WriteString(w, `{"id":"f1","revision":1,"size":5}`)
				}
			})
			f, err := plainOf(cl, "w1").Upload(t.Context(), Upload{Name: "a", Size: 5}, strings.NewReader("hello"))
			if Status(err) != c.status || (err == nil) != (f.ID == "f1") {
				t.Errorf("%+v, %v, want status %d", f, err, c.status)
			}
			want := append([]string{"POST", "PUT"}, slices.Repeat([]string{"POST"}, c.posts)...)
			if name == "busy for good" {
				want = append(want, "DELETE")
			}
			if !slices.Equal(seen, want) {
				t.Errorf("sent %v, want %v", seen, want)
			}
		})
	}
	t.Run("the pass is stopped", func(t *testing.T) {
		second = time.Hour
		ctx, cancel := context.WithCancel(t.Context())
		cl := client(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			http.Error(w, text, 503)
			time.AfterFunc(50*time.Millisecond, cancel)
		})
		if _, err := plainOf(cl, "w1").complete(ctx, "/x"); err == nil {
			t.Error("completed")
		}
	})
}

func TestRedeem(t *testing.T) {
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	hybrid, err := GenerateSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		key  *SigningKey
	}{
		{"hybrid", hybrid},
		{"p256", SigningKeyFromP256(p256)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub, err := tc.key.PublicKeyBytes()
			if err != nil {
				t.Fatal(err)
			}
			wantPub := base64.StdEncoding.EncodeToString(pub)
			c := client(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/api/devices/token" || r.Header.Get("Authorization") != "" ||
					r.FormValue("code") != "c1" || r.FormValue("verifier") != "v1" || r.FormValue("publicKey") != wantPub {
					http.Error(w, "bad", 400)
					return
				}
				io.WriteString(w, `{"token":"kyd_new","devices_url":"https://drive/account"}`)
			})
			c.Token = ""
			tok, err := c.Redeem(context.Background(), "c1", "v1", tc.key)
			if err != nil || tok.Token != "kyd_new" || tok.DevicesURL != "https://drive/account" || tok.Key != tc.key {
				t.Fatalf("got %+v, %v", tok, err)
			}
		})
	}
}

func TestRevokeSelf(t *testing.T) {
	calls := 0
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "DELETE" || r.URL.Path != "/api/devices/self" || r.Header.Get("Authorization") != "Bearer kyd_secret" {
			http.Error(w, "bad", 400)
			return
		}
		if calls++; calls == 1 {
			w.WriteHeader(204)
			return
		}
		w.WriteHeader(401)
		io.WriteString(w, `{"error":"device_revoked","wipe":false}`)
	})
	// A second call finds the device already revoked, which is the same outcome.
	for range 2 {
		if err := c.RevokeSelf(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// Text that is not KyDrive's own (a proxy's, a changed server's) must not reach the window, the
// notices or the state database through an error.
func TestUnknownServerTextIsNotRepeated(t *testing.T) {
	answer := func(status int, text string) string {
		c := client(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"error":%q}`, text)
		})
		_, err := c.Workspaces(context.Background())
		if err == nil {
			t.Fatal("no error")
		}
		return err.Error()
	}
	if got := answer(500, "Call +1 555 0100 to restore your files"); got != "server answered 500" {
		t.Errorf("unknown text: %q", got)
	}
	if got := answer(413, "Upload or workspace quota exceeded"); got != "server answered 413: Upload or workspace quota exceeded" {
		t.Errorf("KyDrive's own text: %q", got)
	}
}

func TestAnswerSizeIsLimited(t *testing.T) {
	old := maxAnswer
	maxAnswer = 1000
	defer func() { maxAnswer = old }()
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"id":"w1","name":"`+strings.Repeat("a", 2000)+`"}]`)
	})
	if ws, err := c.Workspaces(context.Background()); err == nil {
		t.Fatalf("read %d bytes past the limit", len(ws[0].Name))
	}
}

// A server that answers an offset outside the file, or never moves on, must not keep an upload
// running or make it read outside the file.
func TestUploadRefusesAnImpossibleOffset(t *testing.T) {
	for _, received := range []int64{-1, 11} {
		c := client(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case "PUT":
				w.WriteHeader(409)
			case "GET":
				fmt.Fprintf(w, `{"id":"s","received":%d}`, received)
			default:
				if strings.HasSuffix(r.URL.Path, "/complete") {
					t.Error("completed an upload the server cannot have")
				}
				io.WriteString(w, `{"id":"s"}`)
			}
		})
		if _, err := plainOf(c, "w1").Upload(context.Background(), Upload{Name: "a", Size: 10}, strings.NewReader("0123456789")); err == nil || !strings.Contains(err.Error(), "offset") {
			t.Errorf("received %d: %v", received, err)
		}
	}
}
