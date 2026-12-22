// Package link pairs this computer with a KyDrive account: a loopback redirect plus PKCE
// (RFC 8252), approved by the user in their browser.
package link

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/api"
	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

var timeout = 10 * time.Minute

// answerGrace bounds how long Link waits, after the token exchange, for the browser's answer
// to finish.
const answerGrace = 2 * time.Second

// testServing and testAnswer, set only by tests, see the callback server once made, and run
// in its handler after the code is handed over, before the answer is written.
var (
	testServing func(*http.Server)
	testAnswer  func(*http.Request)
)

type Request struct {
	Server   string // KyDrive origin
	Name     string // device name shown on the approval page
	Platform string
	Open     func(url string) error // opens the system browser
	HTTP     *http.Client
	Pins     *api.Pins // signing in again: only the pinned leaf or a successor its identity key signed
}

func random() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Link opens the approval page and waits up to ten minutes for the browser to come back to
// the loopback listener with a code, which it exchanges for a device token bound to a new
// ML-DSA-65+Ed25519 hybrid signing key (falling back to P-256 when linking against an older
// server that only accepts P-256 device keys).
func Link(ctx context.Context, r Request) (api.Token, error) {
	c := &api.Client{Base: r.Server, HTTP: r.HTTP, Pins: r.Pins}
	// Credential-free, before the browser: a held pin refuses an unvouched leaf up front.
	if r.Pins != nil {
		if err := c.Reach(ctx); err != nil {
			return api.Token{}, err
		}
	}
	key, err := api.GenerateSigningKey()
	if err != nil {
		return api.Token{}, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return api.Token{}, err
	}
	defer ln.Close()
	verifier, state := random(), random()
	sum := sha256.Sum256([]byte(verifier))
	redirect := fmt.Sprintf("http://%s/cb", ln.Addr())
	codes := make(chan string, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		got := req.URL.Query().Get("state")
		if req.URL.Path != "/cb" || subtle.ConstantTimeCompare([]byte(got), []byte(state)) != 1 || req.URL.Query().Get("code") == "" {
			http.Error(w, "This is not the link request this "+brand.Device+" started.", 400)
			return
		}
		select {
		case codes <- req.URL.Query().Get("code"):
			if testAnswer != nil {
				testAnswer(req)
			}
			io.WriteString(w, brand.Name+" is linked. You can close this window.")
		default:
			http.Error(w, "This link request was already answered.", 400)
		}
	})}
	if testServing != nil {
		testServing(srv)
	}
	go srv.Serve(ln)
	// The browser's answer finishes before the listener goes, on every return: a shutdown
	// waits for a handler still writing, briefly, then a close cuts whatever is left.
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), answerGrace)
		defer cancel()
		if srv.Shutdown(ctx) != nil {
			srv.Close()
		}
	}()

	q := url.Values{"redirect": {redirect}, "challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "state": {state}, "name": {r.Name}, "platform": {r.Platform}}
	if err := r.Open(strings.TrimRight(r.Server, "/") + "/link?" + q.Encode()); err != nil {
		return api.Token{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case code := <-codes:
		tok, err := c.Redeem(ctx, code, verifier, key)
		if err != nil && api.Status(err) == http.StatusBadRequest {
			// Pre-Wave-2 KyDrive servers reject non-P-256 publicKey with 400 before spending
			// the one-time code, so fall back once to a P-256 key.
			p256Key, kerr := api.GenerateP256SigningKey()
			if kerr != nil {
				return api.Token{}, kerr
			}
			return c.Redeem(ctx, code, verifier, p256Key)
		}
		return tok, err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return api.Token{}, errors.New("linking timed out; start it again")
		}
		return api.Token{}, ctx.Err()
	}
}
