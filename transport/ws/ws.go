// Package ws is the WebSocket adapter for gundb, wire-compatible with the
// WebSocket transport of the JavaScript GUN (browser and Node).
//
// You rarely need it directly: a *gundb.DB is an http.Handler that upgrades
// to WebSocket, and gundb dials ws://, wss://, http:// and https:// peers
// with this package by default.
//
//	http.Handle("/gun", db)                                      // server
//	db := gundb.New(gundb.Options{Peers: []string{"ws://host:8765/gun"}}) // client
//
// Use Accept, Dialer and Listen when you need control over the upgrade or
// the dial (who may connect, headers, TLS), then hand the connection to
// db.Attach.
//
// It is built on github.com/lxzan/gws. In a browser (GOOS=js) only Dialer
// works, through the browser's own WebSocket.
package ws

import (
	"context"
	"crypto/tls"
	"net/http"
	"strings"

	"ella.to/gundb/transport"
)

// DefaultPath is the URL path GUN uses for its WebSocket endpoint.
const DefaultPath = "/gun"

// maxFrame caps the size of one frame, in either direction.
const maxFrame = 64 << 20

// Dialer connects to a GUN peer over WebSocket. The zero value is ready to use.
type Dialer struct {
	// Header is sent with the upgrade request, for example to authenticate
	// ("Authorization: Bearer ..."). Browsers send none.
	Header http.Header
	// TLSConfig is used for wss:// and https:// peers; nil uses the
	// defaults. Browsers use their own.
	TLSConfig *tls.Config
	// Compress offers to compress frames (permessage-deflate, each frame
	// on its own). The server decides; see AcceptOptions.Compress.
	Compress bool
}

// Dial connects to addr. http:// and https:// URLs are dialled as ws:// and
// wss://, like GUN's own peers option.
func (d Dialer) Dial(ctx context.Context, addr string) (transport.Conn, error) {
	c, _, err := d.DialHTTP(ctx, addr)
	return c, err
}

// AcceptOptions tunes AcceptWith.
type AcceptOptions struct {
	// Compress compresses frames (permessage-deflate, each frame on its
	// own) with peers that offer it, as browsers and GUN.js on Node do.
	// GUN's JSON shrinks to a third or less, for some CPU per frame.
	Compress bool
	// Authorize, if set, is asked before the upgrade; false refuses the
	// connection. Any origin is allowed otherwise, because GUN peers are
	// cross-origin by design: check r.Header.Get("Origin") here to
	// restrict that.
	Authorize func(r *http.Request) bool
}

// Accept upgrades an HTTP request to a WebSocket connection. Any origin is
// allowed because GUN peers are cross-origin by design; use AcceptWith
// and AcceptOptions.Authorize to restrict that.
func Accept(w http.ResponseWriter, r *http.Request) (transport.Conn, error) {
	return AcceptWith(w, r, AcceptOptions{})
}

// wsURL turns an http:// or https:// URL into the ws:// or wss:// one.
func wsURL(addr string) string {
	switch {
	case strings.HasPrefix(addr, "http://"):
		return "ws://" + strings.TrimPrefix(addr, "http://")
	case strings.HasPrefix(addr, "https://"):
		return "wss://" + strings.TrimPrefix(addr, "https://")
	}
	return addr
}
