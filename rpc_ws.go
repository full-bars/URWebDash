package main

// A minimal WebSocket JSON-RPC client for the Bittensor chain endpoints.
//
// Only what one short-lived request needs is here: the RFC 6455 upgrade, masked
// client text frames, server text frames (with continuation), ping/pong, a size
// cap and a clean close. It uses the standard library alone, so no WebSocket
// module enters go.mod. The warm pool (rpc_pool.go) keeps up to two of these
// connections open between lookups and closes one as soon as it fails.

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

/* the largest server message read, after continuation frames are joined */
const wsMaxMessage = 1 << 20

/* messages read while waiting for one reply, so a chatty server cannot spin us */
const wsMaxSkipped = 16

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	wsOpCont  = 0x0
	wsOpText  = 0x1
	wsOpBin   = 0x2
	wsOpClose = 0x8
	wsOpPing  = 0x9
	wsOpPong  = 0xA
)

/* rpcHandshakeError is a refused upgrade, kept with its status and a body prefix */
type rpcHandshakeError struct {
	Status int
	Head   string
	/* the raw Retry-After header of a refused upgrade, if any */
	RetryAfter string
}

func (e *rpcHandshakeError) Error() string {
	if e.Status == http.StatusForbidden && strings.Contains(e.Head, "1010") {
		return "HTTP 403, Cloudflare 1010"
	}
	if e.Status == http.StatusTooManyRequests {
		return "websocket upgrade refused: HTTP 429, rate limited"
	}
	return fmt.Sprintf("websocket upgrade refused: HTTP %d", e.Status)
}

/* rpcError is a JSON-RPC error object */
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

/* Never surface provider-supplied error text: it can contain secrets or data. */
func (e *rpcError) Error() string {
	if ok, _ := rpcErrorRateLimit(e); ok {
		return fmt.Sprintf("rpc error %d: rate limited", e.Code)
	}
	msg := strings.ToLower(e.Message)
	if e.Code == -32601 || (strings.Contains(msg, "method") && strings.Contains(msg, "is not found")) {
		return fmt.Sprintf("rpc error %d: method not found", e.Code)
	}
	return fmt.Sprintf("rpc error %d", e.Code)
}

/* the largest upgrade response header block accepted, status line included */
const wsMaxHeaderBytes = 64 << 10

/* wsHeaderCap bounds the bytes the upgrade parser may read from the socket */
type wsHeaderCap struct {
	r io.Reader
	/* bytes left under the cap, negative once it is lifted */
	left int
}

var errWSHeaderTooLarge = fmt.Errorf("websocket upgrade: response headers over %d bytes", wsMaxHeaderBytes)

func (h *wsHeaderCap) Read(p []byte) (int, error) {
	if h.left == 0 {
		return 0, errWSHeaderTooLarge
	}
	if h.left > 0 && len(p) > h.left {
		p = p[:h.left]
	}
	n, err := h.r.Read(p)
	if h.left > 0 {
		h.left -= n
	}
	return n, err
}

/* lift removes the cap: only the upgrade headers are bounded, never the frames */
func (h *wsHeaderCap) lift() { h.left = -1 }

type wsConn struct {
	conn    net.Conn
	br      *bufio.Reader
	timeout time.Duration
	nextID  int
}

/*
wsDial opens one connection and completes the upgrade. timeout bounds the

	TCP connect, the TLS handshake and the upgrade together, and every later
	call gets its own deadline of the same length.
*/
func wsDial(ctx context.Context, rawURL string, timeout time.Duration) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	host, port := u.Hostname(), u.Port()
	secure := false
	switch u.Scheme {
	case "wss":
		secure = true
		if port == "" {
			port = "443"
		}
	case "ws":
		if port == "" {
			port = "80"
		}
	default:
		return nil, fmt.Errorf("websocket url must be ws or wss, got %q", u.Scheme)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d := net.Dialer{}
	raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	conn := raw
	if secure {
		tc := tls.Client(raw, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(ctx); err != nil {
			raw.Close()
			return nil, err
		}
		conn = tc
	}
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	c := &wsConn{conn: conn, br: bufio.NewReader(conn), timeout: timeout}
	/* A peer that accepts TCP but never answers the upgrade leaves the HTTP
	   read blocked until the deadline even when the caller has already given
	   up, and the pool's connection gate is held for that whole time. Closing
	   the socket from the watcher interrupts the read. The watcher is stopped
	   and acknowledged before a successful socket is returned, so it cannot
	   close a connection that is on its way into the pool. */
	stopWatch := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-ctx.Done():
			conn.Close()
		case <-stopWatch:
		}
	}()
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(func() { close(stopWatch) }) }
	defer stop()
	if err := c.upgrade(u); err != nil {
		conn.Close()
		var he *rpcHandshakeError
		if errors.As(err, &he) {
			/* the server answered with a refusal: that status and its
			   Retry-After are the pool's cooldown hint, so they outrank a
			   caller deadline that ran out while the refusal was read */
			return nil, he
		}
		if cerr := ctx.Err(); cerr != nil {
			/* the watcher closed the socket because the caller gave up */
			return nil, cerr
		}
		return nil, err
	}
	stop()
	<-watched
	if err := ctx.Err(); err != nil {
		/* the watcher closed the socket as the upgrade completed */
		conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *wsConn) upgrade(u *url.URL) error {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"User-Agent: urwebdash\r\n\r\n"
	if _, err := io.WriteString(c.conn, req); err != nil {
		return err
	}
	/* the response headers are read before the frame reader's message cap can
	   apply, and the standard parser puts no practical bound on them: a peer
	   that never ends its header block could make the process allocate it all
	   before the dial deadline. The cap covers the status line and the headers
	   only; whatever the parser read past them stays buffered for the frames. */
	capped := &wsHeaderCap{r: c.br, left: wsMaxHeaderBytes}
	br := bufio.NewReader(capped)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	/* the frame reader takes over this buffer, and the cap is lifted before
	   anything past the headers is read */
	c.br = br
	capped.lift()
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		/* Classify from the status line and the headers before touching the
		   body. A refusal body can stall until the dial deadline, and closing a
		   persistent response drains what is left of it, so either can turn a
		   known 429 and its Retry-After into the caller's context error. The
		   body is never drained: the socket is closed as soon as this error is
		   returned. */
		he := &rpcHandshakeError{Status: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After")}
		if resp.StatusCode != http.StatusTooManyRequests {
			/* the body is diagnostics only, and a 429 needs none of it */
			he.Head = c.refusalHead()
		}
		return he
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	if resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		return errors.New("websocket upgrade: bad Sec-WebSocket-Accept")
	}
	return nil
}

/* how long a refused upgrade's body is waited for, as diagnostics only */
const wsRefusalReadBudget = 250 * time.Millisecond

/*
refusalHead reads a short prefix of a refused upgrade body for the error text.

	The status and the Retry-After are already known from the headers, so this
	read never decides them: it is bounded by wsRefusalReadBudget, and whatever
	did not arrive by then is left unread instead of waited for.
*/
func (c *wsConn) refusalHead() string {
	if c.br == nil || c.conn == nil {
		return ""
	}
	/* the dial's own deadline may be further away or already near: this read
	   gets its own short window, so it cannot hold the dial or turn a refusal
	   into the caller's deadline */
	_ = c.conn.SetReadDeadline(time.Now().Add(wsRefusalReadBudget))
	head, _ := io.ReadAll(io.LimitReader(c.br, 512))
	return string(head)
}

/* writeFrame sends one final, masked frame, as RFC 6455 requires of a client */
func (c *wsConn) writeFrame(op byte, payload []byte) error {
	hdr := []byte{0x80 | op}
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	hdr = append(hdr, mask[:]...)
	body := make([]byte, n)
	for i := range payload {
		body[i] = payload[i] ^ mask[i%4]
	}
	_, err := c.conn.Write(append(hdr, body...))
	return err
}

/* readMessage returns the next text or binary message, answering pings on the way */
func (c *wsConn) readMessage() ([]byte, error) {
	var msg []byte
	started := false
	for {
		var h [2]byte
		if _, err := io.ReadFull(c.br, h[:]); err != nil {
			return nil, err
		}
		fin, op := h[0]&0x80 != 0, h[0]&0x0F
		if h[0]&0x70 != 0 {
			return nil, errors.New("websocket: reserved bits set")
		}
		if h[1]&0x80 != 0 {
			return nil, errors.New("websocket: server frame is masked")
		}
		n := uint64(h[1] & 0x7F)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if op >= 0x8 {
			/* RFC 6455 5.5: a control frame is never fragmented and carries at
			   most 125 bytes. It does not count against the message budget. */
			if !fin || n > 125 {
				return nil, errors.New("websocket: invalid control frame")
			}
		} else if n > wsMaxMessage || uint64(len(msg))+n > wsMaxMessage {
			return nil, fmt.Errorf("websocket: message over %d bytes", wsMaxMessage)
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return nil, err
		}
		switch op {
		case wsOpPing:
			if err := c.writeFrame(wsOpPong, payload); err != nil {
				return nil, err
			}
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			return nil, errors.New("websocket: closed by server")
		case wsOpText, wsOpBin:
			if started {
				return nil, errors.New("websocket: new message inside a fragmented one")
			}
			started = true
		case wsOpCont:
			if !started {
				return nil, errors.New("websocket: continuation without a start")
			}
		default:
			return nil, fmt.Errorf("websocket: unknown opcode %d", op)
		}
		msg = append(msg, payload...)
		if fin {
			return msg, nil
		}
	}
}

/*
call sends one JSON-RPC request and reads until the reply with its id. Other

	messages (subscription noise) are skipped, at most wsMaxSkipped of them.
	The socket deadline is the earlier of the context deadline and the
	per-call timeout, so a refresh with a short budget cannot be held for the
	full per-call timeout on every step.
*/
func (c *wsConn) call(ctx context.Context, method string, params []any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.nextID++
	id := c.nextID
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	deadline := time.Now().Add(c.timeout)
	fromCtx := false
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline, fromCtx = d, true
	}
	/* a socket timeout at the context's own deadline is the caller's deadline, not the endpoint's fault */
	expired := func(err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if fromCtx && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		return err
	}
	_ = c.conn.SetDeadline(deadline)
	/* a cancelled context has no deadline to wait for, so the pending socket I/O
	   is interrupted directly. The interrupt is cleared before the connection is
	   handed back: a watcher that outlived the call would make the next call
	   fail at once on a deadline already in the past. */
	callDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			_ = c.conn.SetDeadline(time.Now())
		case <-callDone:
		}
	}()
	defer func() {
		close(callDone)
		<-watchDone
		_ = c.conn.SetDeadline(time.Time{})
	}()
	if err := c.writeFrame(wsOpText, body); err != nil {
		return expired(err)
	}
	for i := 0; i <= wsMaxSkipped; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := c.readMessage()
		if err != nil {
			return expired(err)
		}
		var env struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *rpcError       `json:"error"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return fmt.Errorf("%s: reply is not JSON", method)
		}
		if string(env.ID) != fmt.Sprint(id) {
			continue
		}
		if env.Error != nil {
			return env.Error
		}
		if out == nil {
			return nil
		}
		if len(env.Result) == 0 {
			return fmt.Errorf("%s: reply has no result", method)
		}
		return json.Unmarshal(env.Result, out)
	}
	return fmt.Errorf("%s: no reply among %d messages", method, wsMaxSkipped)
}

/*
ping sends a WebSocket ping with a short deadline. The pong is skipped by

	the next read, so it needs no reader of its own.
*/
func (c *wsConn) ping() error {
	_ = c.conn.SetWriteDeadline(time.Now().Add(c.timeout))
	return c.writeFrame(wsOpPing, nil)
}

/* close sends a normal close frame with a short deadline and drops the socket */
func (c *wsConn) close() {
	if c == nil || c.conn == nil {
		return
	}
	_ = c.conn.SetDeadline(time.Now().Add(time.Second))
	_ = c.writeFrame(wsOpClose, []byte{0x03, 0xE8})
	_ = c.conn.Close()
}
