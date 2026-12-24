package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Marks is what this computer has seen as encrypted on the server it is linked to: a workspace
// by its ID, or the WholeServer. Nothing takes a mark back while the link lasts.
type Marks interface {
	Sealed(id string) (bool, error)
	Seal(id string) error
}

// WholeServer is the mark of a server that stores only encrypted files.
const WholeServer = ""

// Encrypted reports that this app can neither read nor write a workspace, or anything on the
// Server, because it is encrypted. It says nothing about the connection, and trying again
// changes nothing.
type Encrypted struct{ Server bool }

func (e *Encrypted) Error() string {
	if e.Server {
		return "this server stores only encrypted files, and this app cannot sync those yet"
	}
	return "this workspace is encrypted, and this app cannot sync encrypted files yet"
}

// IsEncrypted reports whether err is an Encrypted.
func IsEncrypted(err error) bool { return errors.As(err, new(*Encrypted)) }

// HostedDomain is Krotri's: it stores only encrypted files, whatever one of its servers answers.
const HostedDomain = "krotri.app"

// Hosted reports whether host is HostedDomain or a name under it.
func Hosted(host string) bool {
	host = strings.TrimRight(strings.ToLower(host), ".")
	return host == HostedDomain || strings.HasSuffix(host, "."+HostedDomain)
}

// Check is what the server said about its workspaces, and which of them are encrypted.
type Check struct {
	List  []Workspace
	c     *Client
	marks Marks
	at    time.Time
}

// askAgain is how old a Check may be when a name or content is about to be sent; else the server
// is asked again first. A variable for tests.
var askAgain = 10 * time.Second

// Check asks the server for its workspaces and whether it stores encrypted files only, and
// marks what is encrypted. Without a clear answer, or if a mark cannot be stored, it fails.
func (c *Client) Check(ctx context.Context, marks Marks) (*Check, error) {
	k := &Check{c: c, marks: marks}
	return k, k.ask(ctx)
}

func (k *Check) ask(ctx context.Context) error {
	list, err := k.c.Workspaces(ctx) // first: a revoked device or a stopped organization shows here
	if err != nil {
		return err
	}
	for _, w := range list {
		if w.Vault != "" {
			if err := k.seal(w.ID); err != nil {
				return err
			}
		}
	}
	whole, err := k.marks.Sealed(WholeServer)
	if err != nil {
		return err
	}
	if !whole {
		if u, uerr := url.Parse(k.c.Base); uerr == nil && Hosted(u.Hostname()) {
			whole = true
		} else if whole, err = k.c.encryptedOnly(ctx); err != nil {
			return err
		}
		if whole {
			if err := k.seal(WholeServer); err != nil {
				return err
			}
		}
	}
	k.List, k.at = list, time.Now()
	return nil
}

func (k *Check) seal(id string) error {
	if on, err := k.marks.Sealed(id); on || err != nil {
		return err
	}
	if err := k.marks.Seal(id); err != nil {
		return fmt.Errorf("could not note what is encrypted, so nothing is sent: %w", err)
	}
	return nil
}

// refuse is Encrypted if the workspace, or the whole server, is marked.
func (k *Check) refuse(id string) error {
	for _, m := range []string{WholeServer, id} {
		if on, err := k.marks.Sealed(m); err != nil {
			return err
		} else if on {
			return &Encrypted{Server: m == WholeServer}
		}
	}
	return nil
}

// Plain is a workspace whose names and files the server may read. Every request about its
// files is a method of it, so one that did not ask first does not compile: only Check.Plain
// makes one.
type Plain struct {
	id string
	k  *Check
}

// Plain gives workspace id for use, or Encrypted.
func (k *Check) Plain(id string) (*Plain, error) {
	if err := k.refuse(id); err != nil {
		return nil, err
	}
	return &Plain{id, k}, nil
}

var errUnchecked = errors.New("this workspace was not checked for encryption")

// ask runs one request. The marks are read again before it, and before one that sends a name or
// content (sends) an old check is made again. The server's own refusal of plain files is marked,
// and is Encrypted too.
func (p *Plain) ask(ctx context.Context, sends bool, request func() error) error {
	if p == nil {
		return errUnchecked
	}
	if sends && time.Since(p.k.at) >= askAgain {
		if err := p.k.ask(ctx); err != nil {
			return err
		}
	}
	if err := p.k.refuse(p.id); err != nil {
		return err
	}
	err := request()
	e := (*Error)(nil)
	if !errors.As(err, &e) || !e.encrypted() {
		return err
	}
	server := e.Status == http.StatusForbidden
	id := p.id
	if server {
		id = WholeServer
	}
	if err := p.k.seal(id); err != nil {
		return err
	}
	return &Encrypted{Server: server}
}

// encrypted reports KyDrive's own refusal of plain files: of a whole server (its code), or of
// one workspace (its text, there is no code).
func (e *Error) encrypted() bool {
	return e.Status == http.StatusForbidden && e.Kind == "e2e_only" ||
		e.Status == http.StatusConflict && e.Code == workspaceEncrypted
}

const workspaceEncrypted = "This workspace is end-to-end encrypted"

func (p *Plain) call(ctx context.Context, sends bool, method, path string, in, out any) error {
	return p.ask(ctx, sends, func() error { return p.k.c.call(ctx, method, path, in, out) })
}

func (p *Plain) workspace() string {
	if p == nil { // ask refuses it
		return ""
	}
	return "/api/drive/workspaces/" + url.PathEscape(p.id)
}

// Changes reads the workspace's change feed after seq; a 410 means re-snapshot.
func (p *Plain) Changes(ctx context.Context, after int64) (Changes, error) {
	var out Changes
	q := url.Values{"after": {strconv.FormatInt(after, 10)}, "limit": {"1000"}}
	return out, p.call(ctx, false, "GET", p.workspace()+"/changes?"+q.Encode(), nil, &out)
}

// Snapshot reads one page of the workspace's live folders and files after the item ID after.
func (p *Plain) Snapshot(ctx context.Context, after string) (Snapshot, error) {
	var out Snapshot
	q := url.Values{"after": {after}, "limit": {"1000"}}
	return out, p.call(ctx, false, "GET", p.workspace()+"/snapshot?"+q.Encode(), nil, &out)
}

// Probe asks only whether workspace still answers this account, by its feed from after, or for
// a negative after by the first page of its snapshot. It gives none of what the answer names,
// so it needs no check.
func (c *Client) Probe(ctx context.Context, workspace string, after int64) error {
	what := "/changes?" + url.Values{"after": {strconv.FormatInt(after, 10)}, "limit": {"1"}}.Encode()
	if after < 0 {
		what = "/snapshot?" + url.Values{"after": {""}, "limit": {"1"}}.Encode()
	}
	return c.call(ctx, "GET", "/api/drive/workspaces/"+url.PathEscape(workspace)+what, nil, &struct{}{})
}
