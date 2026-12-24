// Package api is the KyDrive server's REST API as the sync core uses it. Request and response
// shapes follow the server; see core/API-ASSUMPTIONS.md for the parts not yet verified.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-desktop/core/brand"
)

type Workspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	Role string `json:"role"`
	Head int64  `json:"head"`
	// Vault is set for an encrypted workspace. This client has no vault support: its files
	// can be read only in the browser.
	Vault string `json:"vault"`
}

type Folder struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Parent    string `json:"parent"`
	Name      string `json:"name"`
}

type File struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Parent    string `json:"parent"`
	Name      string `json:"name"`
	Revision  int64  `json:"revision"`
	Size      int64  `json:"size"`
	Digest    string `json:"digest"` // hex SHA-256 of the content
	Mtime     string `json:"mtime"`  // RFC 3339 client mtime
}

type Change struct {
	Kind    string  `json:"kind"` // "file" or "folder"
	ID      string  `json:"id"`
	Removed bool    `json:"removed"`
	File    *File   `json:"file"`
	Folder  *Folder `json:"folder"`
}

type Changes struct {
	Changes []Change `json:"changes"`
	Next    int64    `json:"next"`
	More    bool     `json:"more"`
}

type Snapshot struct {
	Folders []Folder `json:"folders"`
	Files   []File   `json:"files"`
	Head    int64    `json:"head"`
	Next    string   `json:"next"` // empty on the last page
}

type Token struct {
	Issuer     string `json:"issuer"`
	Sub        string `json:"sub"`
	OrgID      string `json:"org_id"`
	Token      string `json:"token"`
	UserID     string `json:"user_id"` // immutable account identity; absent on older servers
	User       string `json:"user"`    // the account that approved the link
	DevicesURL string `json:"devices_url"`
	// Key is the signing key enrolled at link; the server issued Token bound to it.
	Key *SigningKey `json:"-"`
	// Pin is the leaf the redemption met and the server's identity key; zero without TLS.
	Pin Pin `json:"-"`
}

// Error is a non-2xx answer.
type Error struct {
	Status int
	Code   string `json:"error"`
	Kind   string `json:"code"` // names a refusal whose text is for people
	Wipe   bool   `json:"wipe"`
	// RetryAfter is the wait in seconds the answer names, or 0.
	RetryAfter int `json:"-"`
}

// Error repeats only KyDrive's own texts: it is shown, logged and stored, and anything between
// here and the server could have written another.
func (e *Error) Error() string {
	if slices.Contains(knownTexts, e.Code) {
		return fmt.Sprintf("server answered %d: %s", e.Status, e.Code)
	}
	return fmt.Sprintf("server answered %d", e.Status)
}

// knownTexts are KyDrive-server's answers to the calls made here (internal/api driveError,
// deviceAuth and internal/drive's conflicts).
var knownTexts = []string{
	"device_revoked", "Authentication required", "Invalid device credential", "Signed device credential required",
	workspaceDenied, cursorExpired, "Not found", "Invalid drive input", workspaceEncrypted, "This service stores only end-to-end encrypted files. Use the KyDrive app.",
	"The upload took too long; send it again", "Upload or workspace quota exceeded", "Request body too large", "Too many attempts",
	"revision conflict", "revision conflict: name exists", "revision conflict: name or file exists", "revision conflict: folder changed since head",
	"revision conflict: upload is completing", "revision conflict: upload already started", "revision conflict: upload incomplete",
	"Drive operation failed", "Internal server error",
}

// cursorExpired is the server's own answer to a change cursor older than it keeps.
const cursorExpired = "Change cursor expired; take a new snapshot"

// CursorExpired reports KyDrive's own JSON answer for an expired change cursor; a 410 from
// anything else (a proxy's page, another error) is not one.
func (e *Error) CursorExpired() bool { return e.Status == 410 && e.Code == cursorExpired }

// workspaceDenied is the server's own answer, with a 403, for a workspace this device may not
// read or that is gone. It is the same in every release with a change feed (0.4.3 on) and has
// no code of its own, so the text decides; a server that changed it would never settle lost
// access here.
const workspaceDenied = "Document access denied"

// WorkspaceDenied reports KyDrive's own refusal of a workspace, or of a download: of a file that
// is trashed, removed or out of reach. The server never answers its feed, a snapshot or a
// download 404, and a gateway may send JSON errors too, so nothing else is one.
func (e *Error) WorkspaceDenied() bool { return e.Status == 403 && e.Code == workspaceDenied }

// Revoked reports that this device was revoked; Wipe then says whether to remove its files.
func (e *Error) Revoked() bool { return e.Status == 401 && e.Code == "device_revoked" }

// OrgNotActive reports KyDrive's own answer that the account's organization is suspended or the
// app is turned off for it. It ends nothing: the link works again when the organization does.
func OrgNotActive(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == 403 && e.Kind == "org_not_active"
}

// Status is err's HTTP status, or 0 when err is not a server answer.
func Status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

type Client struct {
	Base  string // server origin, e.g. https://drive.example
	Token string
	Key   *SigningKey // signs every request Token makes; nil for a device linked before signing
	HTTP  *http.Client
	Pins  *Pins // the session's TLS pin; nil sends over system trust alone (linking)
}

// Fresh is c on connections of its own, each closed after its answer, with the same credential
// and pin.
func (c *Client) Fresh() *Client {
	f := *c
	if c.Pins != nil {
		f.Pins = &Pins{Store: c.Pins.Store, Now: c.Pins.Now}
	}
	base := http.Client{}
	if c.HTTP != nil {
		base = *c.HTTP
	}
	tr, ok := base.Transport.(*http.Transport)
	if base.Transport == nil {
		tr, ok = http.DefaultTransport.(*http.Transport)
	}
	if ok {
		tr = tr.Clone()
		tr.DisableKeepAlives = true // nobody closes this copy, so it keeps no connection
		base.Transport = tr
	}
	f.HTTP = &base
	return &f
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, header http.Header) (*http.Response, error) {
	var b []byte
	if body != nil {
		// Buffered: the signature covers the body's digest, a sized body is sent with a
		// Content-Length (the server needs one over 1 MiB, an upload chunk), and a rollover
		// retry sends it again.
		var err error
		if b, err = io.ReadAll(body); err != nil {
			return nil, err
		}
	}
	res, err := c.pinned(ctx, func(hc *http.Client) (*http.Response, error) {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Base, "/")+path, r)
		if err != nil {
			return nil, err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
			if c.Key != nil {
				if err := sign(req, c.Key, canonicalOrigin(c.Base), b); err != nil {
					return nil, err
				}
			}
		}
		return hc.Do(req)
	})
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		e := &Error{}
		json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(e)
		e.Status = res.StatusCode
		e.RetryAfter, _ = strconv.Atoi(res.Header.Get("Retry-After"))
		return nil, e
	}
	return res, nil
}

func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	h := http.Header{}
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
		h.Set("Content-Type", "application/json")
	}
	res, err := c.do(ctx, method, path, body, h)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, maxAnswer)).Decode(out)
}

// maxAnswer bounds a JSON answer: a full page (1000 changes) is about 1 MiB.
var maxAnswer int64 = 32 << 20

// Account is the account a device credential belongs to. User is its current username.
type Account struct {
	Issuer string `json:"issuer"`
	Sub    string `json:"sub"`
	OrgID  string `json:"org_id"`
	UserID string `json:"user_id"`
	User   string `json:"user"`
}

// validateAccount accepts the old local-account wire shape, or a complete
// KyIdentity pair. Partial hosted identity must never downgrade to a local ID.
func validateAccount(a Account) error {
	if a.Issuer == "" && a.Sub == "" && a.OrgID == "" {
		return nil
	}
	u, err := url.Parse(a.Issuer)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" || a.Sub == "" {
		return errors.New(brand.Name + " returned an incomplete account identity")
	}
	for _, v := range []string{a.Issuer, a.Sub, a.OrgID, a.UserID} {
		if len(v) > 2048 || strings.TrimSpace(v) != v || strings.ContainsAny(v, "\x00\r\n") {
			return errors.New(brand.Name + " returned an invalid account identity")
		}
	}
	return nil
}

// DeviceAccount is unavailable (404) on older servers. A malformed success is not an old server.
func (c *Client) DeviceAccount(ctx context.Context) (Account, error) {
	var out struct {
		Account
		IdentityKey          string `json:"identity_key"`
		IdentityKeyHybrid    string `json:"identity_key_hybrid"`
		IdentityKeyHybridSig string `json:"identity_key_hybrid_sig"`
	}
	res, err := c.do(ctx, "GET", "/api/drive/device", nil, nil)
	if err != nil {
		return out.Account, err
	}
	defer res.Body.Close()
	if err := json.NewDecoder(io.LimitReader(res.Body, 16384)).Decode(&out); err != nil {
		return out.Account, err
	}
	if c.Pins != nil {
		c.Pins.learn(res, out.IdentityKey, out.IdentityKeyHybrid, out.IdentityKeyHybridSig)
	}
	if (out.UserID == "" && out.Sub == "") || out.User == "" {
		return out.Account, errors.New(brand.Name + " did not confirm this " + brand.Device + "'s account identity")
	}
	if err := validateAccount(out.Account); err != nil {
		return out.Account, err
	}
	return out.Account, nil
}

// LearnIdentity asks for the server's identity key, once per Pins, when the session is pinned
// without one (a computer linked before pinning).
func (c *Client) LearnIdentity(ctx context.Context) {
	if c.Pins != nil && c.Pins.wantIdentity() {
		c.DeviceAccount(ctx)
	}
}

func (c *Client) Workspaces(ctx context.Context) ([]Workspace, error) {
	var out []Workspace
	return out, c.call(ctx, "GET", "/api/drive/workspaces", nil, &out)
}

// encryptedOnly reports that the server stores only end-to-end encrypted files, as the hosted
// service does: it refuses every upload and download this client can make. A refusal here is an
// older server or a proxy, and says nothing; no clear answer is an error.
func (c *Client) encryptedOnly(ctx context.Context) (bool, error) {
	var out struct {
		EncryptedOnly bool `json:"e2e_only"`
	}
	err := c.call(ctx, "GET", "/api/settings", nil, &out)
	if s := Status(err); s >= 400 && s < 500 && s != http.StatusRequestTimeout && s != http.StatusTooManyRequests {
		return false, nil
	}
	return out.EncryptedOnly, err
}

// Download writes f's content to w and fails unless it matches f.Size and f.Digest.
func (p *Plain) Download(ctx context.Context, f File, w io.Writer) error {
	if len(f.Digest) != 64 {
		return fmt.Errorf("file %s has no digest", f.ID)
	}
	var res *http.Response
	err := p.ask(ctx, false, func() (err error) {
		res, err = p.k.c.do(ctx, "GET", "/api/drive/files/"+url.PathEscape(f.ID)+"/download", nil, nil)
		return err
	})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(res.Body, f.Size+1))
	if err != nil {
		return err
	}
	if n != f.Size || hex.EncodeToString(h.Sum(nil)) != f.Digest {
		return fmt.Errorf("file %s: content does not match its digest", f.ID)
	}
	return nil
}

// Upload describes a new file (File empty) or a new version of File at Revision.
type Upload struct {
	Parent, Name, File string
	Revision           int64
	Size               int64
	Mtime              time.Time
	Sent               func() error // if not nil, runs once everything is sent, before the server is asked to save it
}

// chunkSize stays under the server's 64 MiB chunk limit.
var chunkSize int64 = 8 << 20

// Upload sends r through a resumable session. A failed chunk resumes from the server's
// offset; five failures in a row give up. If the workspace turns out to be encrypted meanwhile,
// nothing more is sent and what the server has of it is dropped.
func (p *Plain) Upload(ctx context.Context, u Upload, r io.ReaderAt) (File, error) {
	var s struct {
		ID       string `json:"id"`
		Received int64  `json:"received"`
	}
	start := map[string]any{"parent": u.Parent, "name": u.Name, "file": u.File, "revision": u.Revision, "size": u.Size, "mtime": u.Mtime.UTC().Format(time.RFC3339)}
	if err := p.call(ctx, true, "POST", p.workspace()+"/upload-sessions", start, &s); err != nil {
		return File{}, err
	}
	path := "/api/drive/upload-sessions/" + url.PathEscape(s.ID)
	f, err := func() (File, error) {
		for off, fails := int64(0), 0; off < u.Size; {
			end := min(off+chunkSize, u.Size)
			h := http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", off, end-1, u.Size)}}
			err := p.ask(ctx, true, func() error {
				res, err := p.k.c.do(ctx, "PUT", path, io.NewSectionReader(r, off, end-off), h)
				if err == nil {
					res.Body.Close()
				}
				return err
			})
			if err == nil {
				off = end
				fails = 0
				continue
			}
			if ctx.Err() != nil || IsEncrypted(err) || (Status(err) != 0 && Status(err) != 409 && Status(err) < 500) {
				return File{}, err
			}
			if fails++; fails == 5 {
				return File{}, err
			}
			if err := p.call(ctx, false, "GET", path, nil, &s); err != nil {
				return File{}, err
			}
			if s.Received < 0 || s.Received > u.Size {
				return File{}, fmt.Errorf("the server answered an impossible upload offset")
			}
			off = s.Received
		}
		if u.Sent != nil {
			if err := u.Sent(); err != nil {
				return File{}, err
			}
		}
		return p.complete(ctx, path)
	}()
	if IsEncrypted(err) {
		p.k.c.call(ctx, "DELETE", path, nil, nil) // if this fails, the session expires on the server
	}
	return f, err
}

// completeTries bounds complete, which holds up the pass while it waits; second is for tests.
const completeTries = 5

var second = time.Second

// savedNothing are the texts of KyDrive's own 503 to a completion: it saved nothing and still
// holds the bytes. Two of them come without a code. Whoever answers for it (a proxy in front)
// does not know that, whatever its page or its Retry-After says.
var savedNothing = []string{
	"KyDrive is temporarily unavailable; try again",
	"Server busy completing uploads; retry",
	"Storage grant is being refreshed; try again shortly",
}

// complete saves a fully sent upload. After KyDrive's own 503 (savedNothing) only this step is
// sent again, after the wait it names. After the last such answer it cancels session, which the
// next upload would not use. After any other failure it leaves session alone: the file may be
// saved, or still being saved.
func (p *Plain) complete(ctx context.Context, session string) (File, error) {
	for try := 1; ; try++ {
		var f File
		err := p.call(ctx, true, "POST", session+"/complete", nil, &f)
		var e *Error
		if !errors.As(err, &e) || e.Status != http.StatusServiceUnavailable || e.RetryAfter <= 0 || !slices.Contains(savedNothing, e.Code) {
			return f, err
		}
		if try == completeTries {
			p.k.c.call(ctx, "DELETE", session, nil, nil) // if this fails, the session expires on the server
			return f, err
		}
		select {
		case <-ctx.Done():
			return f, err
		case <-time.After(time.Duration(min(e.RetryAfter, 30)) * second):
		}
	}
}

func (p *Plain) AddFolder(ctx context.Context, parent, name string) (Folder, error) {
	var f Folder
	return f, p.call(ctx, true, "POST", p.workspace()+"/folders", map[string]string{"parent": parent, "name": name}, &f)
}

// MoveFile moves a file of this workspace within it.
func (p *Plain) MoveFile(ctx context.Context, id string, revision int64, parent, name string) (File, error) {
	if p == nil {
		return File{}, errUnchecked
	}
	var f File
	in := map[string]any{"revision": revision, "workspace": p.id, "parent": parent, "name": name}
	return f, p.call(ctx, true, "PUT", "/api/drive/files/"+url.PathEscape(id)+"/location", in, &f)
}

func (p *Plain) MoveFolder(ctx context.Context, id, parent, name string) (Folder, error) {
	var f Folder
	return f, p.call(ctx, true, "PUT", "/api/drive/folders/"+url.PathEscape(id)+"/location", map[string]string{"parent": parent, "name": name}, &f)
}

func (p *Plain) TrashFile(ctx context.Context, id string, revision int64) error {
	return p.call(ctx, true, "PUT", "/api/drive/files/"+url.PathEscape(id)+"/trash", map[string]any{"revision": revision, "trashed": true}, nil)
}

// ErrNoFolderCondition is a server too old to refuse the delete of a folder that changed since head.
var ErrNoFolderCondition = errors.New("this version of " + brand.Name + " cannot check a folder before it deletes it")

// TrashFolder moves the folder to the trash if nothing in its workspace changed since head. Nothing is
// ever sent without that condition.
func (p *Plain) TrashFolder(ctx context.Context, id string, head int64) error {
	err := p.call(ctx, true, "PUT", "/api/drive/folders/"+url.PathEscape(id)+"/trash", map[string]any{"trashed": true, "head": head}, nil)
	if Status(err) != http.StatusBadRequest {
		return err
	}
	// Old servers reject unknown JSON fields. Only a missing device-account route tells them.
	if _, probe := p.k.c.DeviceAccount(ctx); Status(probe) != http.StatusNotFound {
		if probe != nil {
			return probe
		}
		return err
	}
	return ErrNoFolderCondition
}

// RevokeSelf revokes this device on the server without a wipe. An already revoked device
// counts as done.
func (c *Client) RevokeSelf(ctx context.Context) error {
	err := c.call(ctx, "DELETE", "/api/devices/self", nil, nil)
	var e *Error
	if errors.As(err, &e) && e.Revoked() {
		return nil
	}
	return err
}

// Redeem exchanges a link code and its PKCE verifier for a device token bound to key.
func (c *Client) Redeem(ctx context.Context, code, verifier string, key *SigningKey) (Token, error) {
	pub, err := key.PublicKeyBytes()
	if err != nil {
		return Token{}, err
	}
	form := url.Values{"code": {code}, "verifier": {verifier}, "publicKey": {base64.StdEncoding.EncodeToString(pub)}}
	h := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
	res, err := c.do(ctx, "POST", "/api/devices/token", strings.NewReader(form.Encode()), h)
	if err != nil {
		return Token{}, err
	}
	defer res.Body.Close()
	var t struct {
		Token
		IdentityKey          string `json:"identity_key"`
		IdentityKeyHybrid    string `json:"identity_key_hybrid"`
		IdentityKeyHybridSig string `json:"identity_key_hybrid_sig"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 16384)).Decode(&t); err != nil || !strings.HasPrefix(t.Token.Token, "kyd_") {
		return Token{}, fmt.Errorf("token exchange returned no device token")
	}
	if err := validateAccount(Account{Issuer: t.Issuer, Sub: t.Sub, OrgID: t.OrgID, UserID: t.UserID, User: t.User}); err != nil {
		return Token{}, err
	}
	t.Key = key
	// Trust on first use: the leaf this redemption met, from now on.
	if leaf := leafPin(res); leaf != "" {
		t.Pin = Pin{Leaf: leaf, Floor: time.Now().Unix()}
		if ed := identityKey(t.IdentityKey); ed != nil {
			t.Pin.IdentityKey = t.IdentityKey
			if id := verifiedHybridIdentityKeyID(t.IdentityKeyHybrid, t.IdentityKeyHybridSig, ed); id != "" {
				t.Pin.IdentityKeyHybridID = id
			}
		}
	}
	return t.Token, nil
}
