// Package proxy provides local SOCKS5 and HTTP proxy servers
// that forward connections through the TSUNAMI protocol.
package proxy

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/tsunami-protocol/tsunami/pkg/client"
	"github.com/tsunami-protocol/tsunami/pkg/protocol"
)

// SOCKS5Server implements a local SOCKS5 proxy that forwards through TSUNAMI.
type SOCKS5Server struct {
	client   *client.Client
	listener net.Listener
	mu       sync.Mutex
	closed   bool
}

// NewSOCKS5Server creates a new SOCKS5 proxy server.
func NewSOCKS5Server(c *client.Client) *SOCKS5Server {
	return &SOCKS5Server{client: c}
}

// ListenAndServe starts the SOCKS5 server on the given address.
func (s *SOCKS5Server) ListenAndServe(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("socks5: listen %s: %w", addr, err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return nil
	}
	s.listener = ln
	s.mu.Unlock()
	log.Printf("socks5: listening on %s", addr)

	for {
		conn, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return nil
			}
			log.Printf("socks5: accept error: %v", err)
			continue
		}
		go s.handleConn(conn)
	}
}

// Close shuts down the SOCKS5 server.
func (s *SOCKS5Server) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.listener != nil {
		return s.listener.Close()
	}
	return nil
}

// Addr returns the listener address (available after ListenAndServe starts).
func (s *SOCKS5Server) Addr() net.Addr {
	s.mu.Lock()
	ln := s.listener
	s.mu.Unlock()
	if ln != nil {
		return ln.Addr()
	}
	return nil
}

// handleConn handles a single SOCKS5 client connection.
func (s *SOCKS5Server) handleConn(conn net.Conn) {
	defer conn.Close()

	br := bufio.NewReaderSize(conn, 512)

	// --- SOCKS5 Handshake (RFC 1928) ---

	// 1. Read auth methods
	// +----+----------+----------+
	// |VER | NMETHODS | METHODS  |
	// +----+----------+----------+
	// | 1  |    1     | 1 to 255 |
	// +----+----------+----------+
	var header [2]byte
	if _, err := io.ReadFull(br, header[:]); err != nil {
		return
	}
	if header[0] != 0x05 {
		return // not SOCKS5
	}
	nmethods := int(header[1])
	var methodsBuf [256]byte
	if _, err := io.ReadFull(br, methodsBuf[:nmethods]); err != nil {
		return
	}

	// 2. Reply: no auth required
	// +----+--------+
	// |VER | METHOD |
	// +----+--------+
	// | 1  |   1    |
	// +----+--------+
	conn.Write([]byte{0x05, 0x00}) // No authentication

	// 3. Read request
	// +----+-----+-------+------+----------+----------+
	// |VER | CMD |  RSV  | ATYP | DST.ADDR | DST.PORT |
	// +----+-----+-------+------+----------+----------+
	// | 1  |  1  | X'00' |  1   | Variable |    2     |
	// +----+-----+-------+------+----------+----------+
	var reqHeader [4]byte
	if _, err := io.ReadFull(br, reqHeader[:]); err != nil {
		return
	}
	if reqHeader[0] != 0x05 {
		return
	}
	cmd := reqHeader[1]
	if cmd != 0x01 { // Only CONNECT supported
		// Reply with command not supported
		conn.Write([]byte{0x05, 0x07, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}

	atyp := reqHeader[3]
	var rawTarget [260]byte
	rawTarget[0] = atyp
	var addrData []byte

	switch atyp {
	case 0x01: // IPv4 (4B IP + 2B port)
		if _, err := io.ReadFull(br, rawTarget[1:7]); err != nil {
			return
		}
		addrData = rawTarget[:7]

	case 0x03: // Domain (1B len + domain + 2B port)
		if _, err := io.ReadFull(br, rawTarget[1:2]); err != nil {
			return
		}
		dlen := int(rawTarget[1])
		if _, err := io.ReadFull(br, rawTarget[2:2+dlen+2]); err != nil {
			return
		}
		addrData = rawTarget[:2+dlen+2]

	case 0x04: // IPv6 (16B IP + 2B port)
		if _, err := io.ReadFull(br, rawTarget[1:19]); err != nil {
			return
		}
		addrData = rawTarget[:19]

	default:
		conn.Write([]byte{0x05, 0x08, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}

	// 4. Open TSUNAMI stream directly from raw SOCKS5 target bytes
	stream, err := s.client.OpenStreamRawTarget(addrData)
	if err != nil {
		log.Printf("socks5: open stream to %s: %v", formatRawSocksAddr(addrData), err)
		// Reply with general failure
		conn.Write([]byte{0x05, 0x01, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}

	// 5. Reply success
	// +----+-----+-------+------+----------+----------+
	// |VER | REP |  RSV  | ATYP | BND.ADDR | BND.PORT |
	// +----+-----+-------+------+----------+----------+
	conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0})

	var src io.Reader = conn
	if br.Buffered() > 0 {
		src = io.MultiReader(io.LimitReader(br, int64(br.Buffered())), conn)
	}

	// 6. Bidirectional relay: Stream → SOCKS uses Stream.WriteTo (zero-copy +
	// writev) on a helper goroutine while SOCKS → Stream runs inline.
	downDone := make(chan struct{})
	go func() {
		defer close(downDone)
		_, _ = io.Copy(conn, stream)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	}()

	_, _ = protocol.CopyToStream(stream, src)
	_ = stream.Close()

	<-downDone
}

func formatRawSocksAddr(raw []byte) string {
	if len(raw) < 7 {
		return "<invalid>"
	}
	switch raw[0] {
	case 0x01:
		return fmt.Sprintf("%d.%d.%d.%d:%d", raw[1], raw[2], raw[3], raw[4], binary.BigEndian.Uint16(raw[5:7]))
	case 0x03:
		dlen := int(raw[1])
		if len(raw) < 2+dlen+2 {
			return "<invalid>"
		}
		return fmt.Sprintf("%s:%d", string(raw[2:2+dlen]), binary.BigEndian.Uint16(raw[2+dlen:2+dlen+2]))
	case 0x04:
		if len(raw) < 19 {
			return "<invalid>"
		}
		return fmt.Sprintf("[%s]:%d", net.IP(raw[1:17]).String(), binary.BigEndian.Uint16(raw[17:19]))
	default:
		return "<unknown>"
	}
}
