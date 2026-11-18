//go:build !js

package ws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/lxzan/gws"

	"ella.to/gundb/transport"
)

// DialHTTP is Dial that also returns the server's answer to the upgrade
// request, when there was one: on a refusal it says why (401, 404, ...).
func (d Dialer) DialHTTP(ctx context.Context, addr string) (transport.Conn, *http.Response, error) {
	timeout := 10 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if timeout = time.Until(deadline); timeout <= 0 {
			return nil, nil, context.DeadlineExceeded
		}
	}
	opt := &gws.ClientOption{
		Addr:                wsURL(addr),
		RequestHeader:       d.Header,
		HandshakeTimeout:    timeout,
		ReadMaxPayloadSize:  maxFrame,
		WriteMaxPayloadSize: maxFrame,
		PermessageDeflate:   gws.PermessageDeflate{Enabled: d.Compress},
	}
	if d.TLSConfig != nil {
		opt.TlsConfig = d.TLSConfig.Clone() // gws sets its ServerName
	}
	// gws takes no context: dial with ours, and close the connection if
	// ctx ends during the handshake.
	cd := &ctxDialer{ctx: ctx}
	opt.NewDialer = func() (gws.Dialer, error) { return cd, nil }
	s := newSession()
	opt.NewSession = func() gws.SessionStorage { return s }
	stop := context.AfterFunc(ctx, cd.abort)
	c, resp, err := gws.NewClient(events{}, opt)
	stop()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, resp, err
	}
	return &Conn{ws: c, remote: addr, s: s}, resp, nil
}

// ctxDialer dials with a context, and can close what it dialled.
type ctxDialer struct {
	ctx  context.Context
	mu   sync.Mutex
	conn net.Conn
}

func (d *ctxDialer) Dial(network, addr string) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(d.ctx, network, addr)
	if err == nil {
		d.mu.Lock()
		d.conn = c
		d.mu.Unlock()
	}
	return c, err
}

func (d *ctxDialer) abort() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn != nil {
		d.conn.Close()
	}
}

// AcceptWith is Accept with options.
func AcceptWith(w http.ResponseWriter, r *http.Request, o AcceptOptions) (transport.Conn, error) {
	if o.Authorize != nil && !o.Authorize(r) {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return nil, errors.New("ws: connection not authorized")
	}
	u := upgrader()
	if o.Compress {
		u = compressingUpgrader()
	}
	// Hijacked here rather than by gws, to read with the buffer net/http
	// already has, which it keeps for as long as the handler runs: gws
	// would take a second one from its pool. Bytes net/http has buffered
	// are kept too.
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("ws: the ResponseWriter cannot be hijacked")
	}
	netConn, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	// It reads through net/http's wrapper of the socket, which locks on
	// every read: point it at the socket itself, keeping what it holds.
	br := brw.Reader
	if n := br.Buffered(); n > 0 {
		held, _ := br.Peek(n)
		br.Reset(io.MultiReader(bytes.NewReader(bytes.Clone(held)), netConn))
	} else {
		br.Reset(netConn)
	}
	c, err := u.UpgradeFromConn(netConn, br, r)
	if err != nil {
		return nil, err
	}
	return &Conn{ws: c, remote: r.RemoteAddr, s: c.Session().(*session)}, nil
}

// The upgraders are shared by every connection; only their options differ.
var (
	upgrader            = sync.OnceValue(func() *gws.Upgrader { return newUpgrader(false) })
	compressingUpgrader = sync.OnceValue(func() *gws.Upgrader { return newUpgrader(true) })
)

func newUpgrader(compress bool) *gws.Upgrader {
	return gws.NewUpgrader(events{}, &gws.ServerOption{
		ReadMaxPayloadSize:  maxFrame,
		WriteMaxPayloadSize: maxFrame,
		PermessageDeflate:   gws.PermessageDeflate{Enabled: compress},
		NewSession:          func() gws.SessionStorage { return newSession() },
	})
}

// events answers pings (gws.BuiltinEventHandler does) and passes pongs to
// the Conn waiting in Ping. Messages are read with ReadMessage, so
// OnMessage is never called.
type events struct{ gws.BuiltinEventHandler }

func (events) OnPong(socket *gws.Conn, _ []byte) {
	if s, ok := socket.Session().(*session); ok {
		select {
		case s.pong <- struct{}{}:
		default:
		}
	}
}

// session is what gws keeps for each connection: only the channel pongs
// arrive on. It stores nothing else, so a connection costs no map, which
// is what gws's own session would be.
type session struct{ pong chan struct{} }

func newSession() *session { return &session{pong: make(chan struct{}, 1)} }

func (*session) Len() int                     { return 0 }
func (*session) Load(string) (any, bool)      { return nil, false }
func (*session) Delete(string)                {}
func (*session) Store(string, any)            {}
func (*session) Range(func(string, any) bool) {}

// Conn is a transport.Conn over one WebSocket.
type Conn struct {
	ws     *gws.Conn
	remote string
	s      *session
	once   sync.Once
}

// Send writes one text frame (GUN always speaks JSON text). Writes are
// serialised by gws.
func (c *Conn) Send(ctx context.Context, frame []byte) error {
	if ctx.Done() != nil { // gundb passes none: no callback per frame
		defer context.AfterFunc(ctx, func() { c.Abort() })()
	}
	return closedOr(c.ws.WriteMessage(gws.OpcodeText, frame))
}

// Recv reads the next frame. gws reads it into a pooled buffer; Recv
// returns a copy at its exact size.
func (c *Conn) Recv(ctx context.Context) ([]byte, error) {
	if ctx.Done() != nil {
		defer context.AfterFunc(ctx, func() { c.Abort() })()
	}
	msg, err := c.ws.ReadMessage()
	if err != nil {
		return nil, closedOr(err)
	}
	b := bytes.Clone(msg.Bytes())
	msg.Close()
	return b, nil
}

// Ping sends a WebSocket ping and waits for the pong. It needs Recv to be
// running at the same time, which is how gundb uses a Conn.
func (c *Conn) Ping(ctx context.Context) error {
	select { // a late pong from an earlier ping
	case <-c.s.pong:
	default:
	}
	if err := c.ws.WritePing(nil); err != nil {
		return closedOr(err)
	}
	select {
	case <-c.s.pong:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close closes the connection with a normal closure.
func (c *Conn) Close() error {
	err := transport.ErrClosed
	c.once.Do(func() { err = closedOr(c.ws.WriteClose(1000, nil)) })
	return err
}

// Abort drops the connection at once, without waiting for a write in
// progress or sending a close frame.
func (c *Conn) Abort() error {
	err := transport.ErrClosed
	c.once.Do(func() { err = c.ws.NetConn().Close() })
	return err
}

// RemoteAddr returns the dialled URL or the client's network address.
func (c *Conn) RemoteAddr() string { return c.remote }

// closedOr returns transport.ErrClosed for the errors that mean the
// connection is closed: a close frame (gws reports its status code),
// a closed or ended socket.
func closedOr(err error) error {
	if err == nil {
		return nil
	}
	var ce *gws.CloseError
	var status interface{ Uint16() uint16 }
	if errors.As(err, &ce) || errors.As(err, &status) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return transport.ErrClosed
	}
	return err
}

// Listener is a transport.Listener that serves WebSocket upgrades on one
// path of its own HTTP server. Prefer http.Handle("/gun", db) when you
// already run an HTTP server.
type Listener struct {
	addr   string
	server *http.Server
	conns  chan transport.Conn
	done   chan struct{}
	once   sync.Once
}

// Listen starts an HTTP server on addr that accepts WebSocket peers at path
// (DefaultPath if empty).
func Listen(addr, path string) (*Listener, error) {
	if path == "" {
		path = DefaultPath
	}
	nl, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("ws: listen %s: %w", addr, err)
	}
	l := &Listener{addr: nl.Addr().String(), conns: make(chan transport.Conn), done: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r)
		if err != nil {
			return
		}
		select {
		case l.conns <- c:
		case <-l.done:
			c.Close()
		}
	})
	l.server = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go l.server.Serve(nl)
	return l, nil
}

// Accept waits for the next peer.
func (l *Listener) Accept(ctx context.Context) (transport.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, transport.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close stops the HTTP server. Established connections stay open.
func (l *Listener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.server.Close()
}

// Addr returns the bound address, e.g. "127.0.0.1:8765".
func (l *Listener) Addr() string { return l.addr }
