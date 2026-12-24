package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type countedConn struct {
	net.Conn
	open   *atomic.Int32
	closed atomic.Bool
}

func (c *countedConn) Close() error {
	if !c.closed.Swap(true) {
		c.open.Add(-1)
	}
	return c.Conn.Close()
}

// Each question on a connection of its own leaves none behind, whatever the answer: the core asks
// again every pass while a removal is not confirmed.
func TestFreshLeavesNoConnection(t *testing.T) {
	p := newPinServer(t)
	leaf := p.leaf()
	p.use(leaf)
	pinned := p.client(NewMemoryPins(Pin{Leaf: pinOf(leaf), Floor: 1}))
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(401)
		io.WriteString(w, `{"error":"device_revoked","wipe":true}`)
	}))
	t.Cleanup(refusing.Close)
	for name, c := range map[string]*Client{"answered, pinned": pinned, "refused": {Base: refusing.URL, Token: "t", HTTP: &http.Client{Transport: &http.Transport{}}}} {
		t.Run(name, func(t *testing.T) {
			var open, dialed atomic.Int32
			c.HTTP.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				open.Add(1)
				dialed.Add(1)
				return &countedConn{Conn: conn, open: &open}, nil
			}
			for range 3 {
				if _, err := c.Fresh().Workspaces(ctx); (err != nil) != (name == "refused") {
					t.Fatal(err)
				}
			}
			for end := time.Now().Add(5 * time.Second); open.Load() > 0 && time.Now().Before(end); {
				time.Sleep(10 * time.Millisecond)
			}
			if open.Load() != 0 || dialed.Load() != 3 {
				t.Fatalf("%d of %d connections still open", open.Load(), dialed.Load())
			}
		})
	}
}
