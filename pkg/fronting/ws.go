package fronting

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	websocketGUID          = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsMaxWriteFramePayload = 64 * 1024
	wsPooledFrameBufCap    = 72 * 1024
	wsReadBufSize          = 32 * 1024
)

var wsWriteBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, wsPooledFrameBufCap)
		return &b
	},
}

// IsWebSocketUpgrade reports whether r is a HTTP/1.1 WebSocket upgrade.
func IsWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		headerContainsToken(r.Header.Get("Connection"), "upgrade")
}

// UpgradeServer upgrades an accepted HTTP request to a WebSocket net.Conn.
func UpgradeServer(w http.ResponseWriter, r *http.Request, serverHeader string) (net.Conn, error) {
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		return nil, fmt.Errorf("fronting: missing websocket key")
	}
	if version := r.Header.Get("Sec-WebSocket-Version"); version != "13" {
		return nil, fmt.Errorf("fronting: unsupported websocket version %q", version)
	}

	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, fmt.Errorf("fronting: websocket hijack: %w", err)
	}

	accept := websocketAccept(key)
	response := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n"
	if serverHeader != "" {
		response += "Server: " + serverHeader + "\r\n"
	}
	response += "\r\n"

	if _, err := brw.WriteString(response); err != nil {
		conn.Close()
		return nil, err
	}
	if err := brw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}

	// Replace net/http's 4 KiB hijack bufio.Reader with a 32 KiB reader so server
	// WebSocket reads coalesce TLS records instead of issuing 8x tiny reads.
	var reader *bufio.Reader
	if buffered := brw.Reader.Buffered(); buffered > 0 {
		reader = bufio.NewReaderSize(io.MultiReader(io.LimitReader(brw.Reader, int64(buffered)), conn), wsReadBufSize)
	} else {
		reader = bufio.NewReaderSize(conn, wsReadBufSize)
	}

	return NewWebSocketConn(conn, reader, false), nil
}

// ClientWebSocketHandshake performs a WebSocket client handshake on conn using
// DefaultUserAgent.
func ClientWebSocketHandshake(conn net.Conn, endpoint *url.URL, host string, key [32]byte) (net.Conn, error) {
	return ClientWebSocketHandshakeWithUserAgent(conn, endpoint, host, key, DefaultUserAgent)
}

// ClientWebSocketHandshakeWithUserAgent performs a WebSocket client handshake on
// conn with the specified User-Agent header.
func ClientWebSocketHandshakeWithUserAgent(conn net.Conn, endpoint *url.URL, host string, key [32]byte, userAgent string) (net.Conn, error) {
	wsKey, err := newWebSocketKey()
	if err != nil {
		return nil, err
	}
	if userAgent == "" {
		userAgent = DefaultUserAgent
	}

	req, err := http.NewRequest(http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	if host != "" {
		req.Host = host
	}
	if req.Host == "" {
		req.Host = endpoint.Host
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", wsKey)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if err := SignRequest(req, key, time.Now()); err != nil {
		return nil, err
	}

	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("fronting: websocket request: %w", err)
	}

	br := bufio.NewReaderSize(conn, wsReadBufSize)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, fmt.Errorf("fronting: websocket response: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, fmt.Errorf("fronting: websocket status %s", resp.Status)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		!headerContainsToken(resp.Header.Get("Connection"), "upgrade") {
		return nil, fmt.Errorf("fronting: invalid websocket upgrade response")
	}
	if got, want := resp.Header.Get("Sec-WebSocket-Accept"), websocketAccept(wsKey); got != want {
		return nil, fmt.Errorf("fronting: invalid websocket accept")
	}

	return NewWebSocketConn(conn, br, true), nil
}

// WebSocketConn adapts WebSocket frames into a stream-oriented net.Conn.
type WebSocketConn struct {
	conn       net.Conn
	reader     *bufio.Reader
	maskWrites bool

	// Streaming RX state: avoids allocating/copying through a 72 KiB scratch buffer
	// and parses frame headers directly into hdrScratch with 0 heap allocations.
	hdrScratch   [14]byte
	pingBuf      [125]byte
	frameRem     uint64
	frameMasked  bool
	frameMask    [4]byte
	frameMaskPos int

	writeMu       sync.Mutex
	maskRng       *mrand.ChaCha8
	smallWriteBuf [256]byte
}

// NewWebSocketConn creates a WebSocket net.Conn wrapper.
func NewWebSocketConn(conn net.Conn, reader *bufio.Reader, maskWrites bool) *WebSocketConn {
	if reader == nil {
		reader = bufio.NewReaderSize(conn, wsReadBufSize)
	}
	var maskRng *mrand.ChaCha8
	if maskWrites {
		var seed [32]byte
		_, _ = rand.Read(seed[:])
		maskRng = mrand.NewChaCha8(seed)
	}
	return &WebSocketConn{conn: conn, reader: reader, maskWrites: maskWrites, maskRng: maskRng}
}

func (c *WebSocketConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.frameRem > 0 {
		return c.readStreamingPayload(p)
	}
	return c.readFrameInto(p)
}

func (c *WebSocketConn) readStreamingPayload(p []byte) (int, error) {
	want := len(p)
	if uint64(want) > c.frameRem {
		want = int(c.frameRem)
	}
	n, err := c.reader.Read(p[:want])
	if n > 0 {
		if c.frameMasked {
			xorMaskBytesOffset(p[:n], c.frameMask, c.frameMaskPos)
			c.frameMaskPos = (c.frameMaskPos + n) & 3
		}
		c.frameRem -= uint64(n)
		return n, nil
	}
	return 0, err
}

func (c *WebSocketConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	// Align multi-frame coalesced chunks to exact 4×16 KiB TLS records
	// (65532 B unmasked / 65528 B masked + 4/8 B WS header = 65536 B) so bulk
	// writes never emit trailing 4 B / 8 B runt TLS records.
	maxChunk := wsMaxWriteFramePayload - 4
	if c.maskWrites {
		maxChunk = wsMaxWriteFramePayload - 8
	}
	if len(p) <= maxChunk {
		if err := c.writeFrame(0x2, p); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	written := 0
	for written < len(p) {
		end := written + maxChunk
		if end > len(p) {
			end = len(p)
		}
		if err := c.writeFrame(0x2, p[written:end]); err != nil {
			return written, err
		}
		written = end
	}
	return written, nil
}

func (c *WebSocketConn) Close() error {
	c.writeMu.Lock()
	_ = c.writeFrame(0x8, nil)
	c.writeMu.Unlock()
	return c.conn.Close()
}

func (c *WebSocketConn) LocalAddr() net.Addr               { return c.conn.LocalAddr() }
func (c *WebSocketConn) RemoteAddr() net.Addr              { return c.conn.RemoteAddr() }
func (c *WebSocketConn) SetDeadline(t time.Time) error     { return c.conn.SetDeadline(t) }
func (c *WebSocketConn) SetReadDeadline(t time.Time) error { return c.conn.SetReadDeadline(t) }
func (c *WebSocketConn) SetWriteDeadline(t time.Time) error {
	return c.conn.SetWriteDeadline(t)
}

func (c *WebSocketConn) readFrameInto(p []byte) (int, error) {
	for {
		if _, err := io.ReadFull(c.reader, c.hdrScratch[:2]); err != nil {
			return 0, err
		}
		b1, b2 := c.hdrScratch[0], c.hdrScratch[1]

		opcode := b1 & 0x0f
		masked := b2&0x80 != 0
		length := uint64(b2 & 0x7f)
		switch length {
		case 126:
			if _, err := io.ReadFull(c.reader, c.hdrScratch[2:4]); err != nil {
				return 0, err
			}
			length = uint64(binary.BigEndian.Uint16(c.hdrScratch[2:4]))
		case 127:
			if _, err := io.ReadFull(c.reader, c.hdrScratch[2:10]); err != nil {
				return 0, err
			}
			length = binary.BigEndian.Uint64(c.hdrScratch[2:10])
		}
		if length > 16*1024*1024 {
			return 0, fmt.Errorf("fronting: websocket frame too large")
		}

		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.reader, c.hdrScratch[10:14]); err != nil {
				return 0, err
			}
			mask = [4]byte{c.hdrScratch[10], c.hdrScratch[11], c.hdrScratch[12], c.hdrScratch[13]}
		}

		switch opcode {
		case 0x0, 0x1, 0x2:
			if length == 0 {
				continue
			}
			c.frameRem = length
			c.frameMasked = masked
			c.frameMask = mask
			c.frameMaskPos = 0
			return c.readStreamingPayload(p)
		case 0x8:
			if length > 0 && length <= uint64(len(c.pingBuf)) {
				_, _ = io.ReadFull(c.reader, c.pingBuf[:length])
			}
			return 0, io.EOF
		case 0x9, 0xA:
			if length > uint64(len(c.pingBuf)) {
				return 0, fmt.Errorf("fronting: websocket control frame too large")
			}
			payload := c.pingBuf[:length]
			if length > 0 {
				if _, err := io.ReadFull(c.reader, payload); err != nil {
					return 0, err
				}
				if masked {
					xorMaskBytes(payload, mask)
				}
			}
			if opcode == 0x9 {
				c.writeMu.Lock()
				_ = c.writeFrame(0xA, payload)
				c.writeMu.Unlock()
			}
		default:
			return 0, fmt.Errorf("fronting: unsupported websocket opcode 0x%x", opcode)
		}
	}
}

func (c *WebSocketConn) writeFrame(opcode byte, payload []byte) error {
	var headerBuf [14]byte
	header := headerBuf[:2]
	header[0] = 0x80 | opcode
	payloadLen := len(payload)
	switch {
	case payloadLen < 126:
		header[1] = byte(payloadLen)
	case payloadLen <= 0xffff:
		header[1] = 126
		binary.BigEndian.PutUint16(headerBuf[2:4], uint16(payloadLen))
		header = headerBuf[:4]
	default:
		header[1] = 127
		binary.BigEndian.PutUint64(headerBuf[2:10], uint64(payloadLen))
		header = headerBuf[:10]
	}

	var mask [4]byte
	if c.maskWrites {
		header[1] |= 0x80
		if c.maskRng != nil {
			binary.LittleEndian.PutUint32(mask[:], uint32(c.maskRng.Uint64()))
		} else if _, err := rand.Read(mask[:]); err != nil {
			return err
		}
		hdrLen := len(header)
		copy(headerBuf[hdrLen:hdrLen+4], mask[:])
		header = headerBuf[:hdrLen+4]
	}

	totalLen := len(header) + payloadLen
	var bufp *[]byte
	var frame []byte
	if totalLen <= len(c.smallWriteBuf) {
		frame = c.smallWriteBuf[:totalLen]
	} else if totalLen <= wsPooledFrameBufCap {
		bufp = wsWriteBufPool.Get().(*[]byte)
		frame = (*bufp)[:totalLen]
	} else {
		frame = make([]byte, totalLen)
	}
	copy(frame, header)
	body := frame[len(header):]
	if c.maskWrites {
		xorCopyMaskBytes(body, payload, mask)
	} else {
		copy(body, payload)
	}
	_, err := c.conn.Write(frame)
	if bufp != nil {
		*bufp = (*bufp)[:wsPooledFrameBufCap]
		wsWriteBufPool.Put(bufp)
	}
	return err
}

func xorMaskBytesOffset(b []byte, mask [4]byte, off int) {
	if off &= 3; off != 0 {
		mask = [4]byte{mask[off], mask[(off+1)&3], mask[(off+2)&3], mask[(off+3)&3]}
	}
	xorMaskBytes(b, mask)
}

func xorMaskBytes(b []byte, mask [4]byte) {
	if len(b) >= 8 {
		m32 := binary.LittleEndian.Uint32(mask[:])
		m64 := uint64(m32) | uint64(m32)<<32
		for len(b) >= 32 {
			binary.LittleEndian.PutUint64(b[0:8], binary.LittleEndian.Uint64(b[0:8])^m64)
			binary.LittleEndian.PutUint64(b[8:16], binary.LittleEndian.Uint64(b[8:16])^m64)
			binary.LittleEndian.PutUint64(b[16:24], binary.LittleEndian.Uint64(b[16:24])^m64)
			binary.LittleEndian.PutUint64(b[24:32], binary.LittleEndian.Uint64(b[24:32])^m64)
			b = b[32:]
		}
		for len(b) >= 8 {
			binary.LittleEndian.PutUint64(b[:8], binary.LittleEndian.Uint64(b[:8])^m64)
			b = b[8:]
		}
	}
	for i := range b {
		b[i] ^= mask[i&3]
	}
}

// xorCopyMaskBytes copies src into dst while applying the 4-byte WebSocket mask
// in a single pass, halving memory bandwidth on client TX frames.
func xorCopyMaskBytes(dst, src []byte, mask [4]byte) {
	n := len(src)
	if n == 0 {
		return
	}
	_ = dst[n-1]
	i := 0
	if n >= 8 {
		m32 := binary.LittleEndian.Uint32(mask[:])
		m64 := uint64(m32) | uint64(m32)<<32
		for i+32 <= n {
			binary.LittleEndian.PutUint64(dst[i:i+8], binary.LittleEndian.Uint64(src[i:i+8])^m64)
			binary.LittleEndian.PutUint64(dst[i+8:i+16], binary.LittleEndian.Uint64(src[i+8:i+16])^m64)
			binary.LittleEndian.PutUint64(dst[i+16:i+24], binary.LittleEndian.Uint64(src[i+16:i+24])^m64)
			binary.LittleEndian.PutUint64(dst[i+24:i+32], binary.LittleEndian.Uint64(src[i+24:i+32])^m64)
			i += 32
		}
		for i+8 <= n {
			binary.LittleEndian.PutUint64(dst[i:i+8], binary.LittleEndian.Uint64(src[i:i+8])^m64)
			i += 8
		}
	}
	for ; i < n; i++ {
		dst[i] = src[i] ^ mask[i&3]
	}
}

func websocketAccept(key string) string {
	sum := sha1.Sum([]byte(key + websocketGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func newWebSocketKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b[:]), nil
}

func headerContainsToken(value, token string) bool {
	for _, part := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}
