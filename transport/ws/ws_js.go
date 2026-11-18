//go:build js

package ws

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"sync"

	"github.com/coder/websocket"

	"ella.to/gundb/transport"
)

// DialHTTP is Dial; in a browser there is no response to return. It dials
// with the browser's own WebSocket, which sends no custom headers and
// negotiates compression itself: Header, TLSConfig and Compress are not
// used.
func (d Dialer) DialHTTP(ctx context.Context, addr string) (transport.Conn, *http.Response, error) {
	c, resp, err := websocket.Dial(ctx, wsURL(addr), nil)
	if err != nil {
		return nil, resp, err
	}
	c.SetReadLimit(maxFrame)
	return &Conn{ws: c, remote: addr}, resp, nil
}

// AcceptWith cannot accept connections in a browser.
func AcceptWith(http.ResponseWriter, *http.Request, AcceptOptions) (transport.Conn, error) {
	return nil, errors.New("ws: a browser cannot accept WebSocket connections")
}

// Conn is a transport.Conn over one browser WebSocket.
type Conn struct {
	ws     *websocket.Conn
	remote string
	mu     sync.Mutex // serialises writes
	once   sync.Once
}

// Send writes one text frame (GUN always speaks JSON text).
func (c *Conn) Send(ctx context.Context, frame []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return closedOr(c.ws.Write(ctx, websocket.MessageText, frame))
}

// Recv reads the next frame.
func (c *Conn) Recv(ctx context.Context) ([]byte, error) {
	_, b, err := c.ws.Read(ctx)
	if err != nil {
		return nil, closedOr(err)
	}
	return bytes.Clone(b), nil
}

// Close closes the connection with a normal closure.
func (c *Conn) Close() error {
	err := transport.ErrClosed
	c.once.Do(func() { err = c.ws.Close(websocket.StatusNormalClosure, "") })
	return err
}

// Abort closes the connection without waiting.
func (c *Conn) Abort() error {
	err := transport.ErrClosed
	c.once.Do(func() { err = c.ws.CloseNow() })
	return err
}

// RemoteAddr returns the dialled URL.
func (c *Conn) RemoteAddr() string { return c.remote }

func closedOr(err error) error {
	if err == nil {
		return nil
	}
	if websocket.CloseStatus(err) != -1 || errors.Is(err, net.ErrClosed) {
		return transport.ErrClosed
	}
	return err
}
