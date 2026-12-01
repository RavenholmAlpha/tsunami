// Package server provides the TSUNAMI server implementation.
package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tsunami-protocol/tsunami/pkg/control"
	"github.com/tsunami-protocol/tsunami/pkg/fallback"
	"github.com/tsunami-protocol/tsunami/pkg/fronting"
	"github.com/tsunami-protocol/tsunami/pkg/padding"
	"github.com/tsunami-protocol/tsunami/pkg/protocol"
	"github.com/tsunami-protocol/tsunami/pkg/shaping"
	"github.com/tsunami-protocol/tsunami/pkg/transport"
	"github.com/tsunami-protocol/tsunami/pkg/uot"
	"golang.org/x/net/http2"
)

// UserAuthenticator authenticates a TSUNAMI auth hash.
type UserAuthenticator interface {
	Authenticate(hash [protocol.AuthHashLen]byte) *protocol.UserInfo
}

// Config holds the TSUNAMI server configuration.
type Config struct {
	// Listen address (e.g., ":443")
	Listen string

	// TLS settings
	TLS transport.TLSConfig
	// TCP tuning settings
	TCP transport.TCPConfig

	// Users list
	Users []*protocol.UserInfo
	// Authenticator allows dynamic control-plane user stores.
	Authenticator UserAuthenticator

	// Surge settings
	SurgeMode      string // "auto" or "none"
	MaxConnections int
	SurgeThreshold int

	// Fallback backend address (e.g., "127.0.0.1:8080")
	FallbackAddr string

	// Fronting enables the built-in Caddy-like HTTPS/HTTP2/WebSocket front.
	Fronting fronting.Config

	// Shaping enables constant-rate traffic shaping when the client requests it.
	Shaping *shaping.Config

	// Padding scheme text
	PaddingScheme string

	// Traffic applies per-user accounting and rate limiting.
	Traffic control.TrafficPolicy

	// AllowAll disables the private-IP blocklist, allowing proxying to any address.
	AllowAll bool

	// SessionAdmission authorizes a connection after protocol authentication but
	// before the server acknowledges it. It is used by panel-managed nodes for
	// device and connection limits.
	SessionAdmission control.SessionAdmission

	// AdmissionTimeout bounds each panel lease request. Zero uses 10 seconds.
	AdmissionTimeout time.Duration
	// SessionRenewInterval controls the lease refresh cadence. Zero uses 90
	// seconds, which is comfortably below XBoard's five-minute lease TTL.
	SessionRenewInterval time.Duration

	// MaxStreams bounds concurrent streams per session. Zero uses
	// protocol.DefaultMaxStreams.
	MaxStreams int
}

// Server is the TSUNAMI proxy server.
type Server struct {
	config        Config
	auth          UserAuthenticator
	fallback      *fallback.Handler
	scheme        *padding.Scheme
	listener      net.Listener
	httpSrv       *http.Server
	site          http.Handler
	siteHosts     *fronting.CertSelector // nil unless strict SNI is in force
	traffic       control.TrafficPolicy
	frontKeys     [][32]byte
	nonceCache    *fronting.NonceCache
	splitSessions *fronting.SplitSessionRegistry

	mu     sync.Mutex
	closed bool

	connectionsMu sync.Mutex
	connections   map[net.Conn]struct{}
}

// New creates a new TSUNAMI server.
func New(config Config) (*Server, error) {
	// Parse padding scheme
	var scheme *padding.Scheme
	var err error
	if config.PaddingScheme != "" {
		scheme, err = padding.Parse(config.PaddingScheme)
		if err != nil {
			return nil, fmt.Errorf("tsunami: parse padding scheme: %w", err)
		}
	} else {
		scheme = padding.DefaultScheme()
	}

	// Create authenticator
	auth := config.Authenticator
	if auth == nil {
		userStore, err := control.NewUserStore(config.Users)
		if err != nil {
			return nil, fmt.Errorf("tsunami: create user store: %w", err)
		}
		auth = userStore
	}

	// Create fallback handler
	var fb *fallback.Handler
	if config.FallbackAddr != "" {
		fb = fallback.NewHandler(config.FallbackAddr)
	}

	config.Fronting.Normalize()
	if err := config.Fronting.SiteError(); err != nil {
		return nil, fmt.Errorf("tsunami fronting: site camouflage: %w", err)
	}
	frontKeys, err := buildFrontingKeys(config)
	if err != nil {
		return nil, err
	}
	siteHandler, err := newFrontingSiteHandler(config.Fronting)
	if err != nil {
		return nil, err
	}

	// Set defaults
	if config.MaxConnections == 0 {
		config.MaxConnections = 4
	}
	if config.SurgeThreshold == 0 {
		config.SurgeThreshold = 2
	}
	if config.SurgeMode == "" {
		config.SurgeMode = "auto"
	}
	if config.Traffic.Limiter == nil {
		config.Traffic.Limiter = control.NewUserLimiter()
	}
	if config.AdmissionTimeout <= 0 {
		config.AdmissionTimeout = 10 * time.Second
	}
	if config.SessionRenewInterval <= 0 {
		config.SessionRenewInterval = 90 * time.Second
	}
	if config.MaxStreams <= 0 {
		config.MaxStreams = protocol.DefaultMaxStreams
	}

	return &Server{
		config:        config,
		auth:          auth,
		fallback:      fb,
		scheme:        scheme,
		site:          siteHandler,
		traffic:       config.Traffic,
		frontKeys:     frontKeys,
		nonceCache:    fronting.NewNonceCache(fronting.ClockSkew + 30*time.Second),
		splitSessions: fronting.NewSplitSessionRegistry(),
		connections:   make(map[net.Conn]struct{}),
	}, nil
}

// Start starts the TSUNAMI server.
func (s *Server) Start() error {
	if s.config.Fronting.Enabled {
		return s.startFronting()
	}

	// Build TLS config
	tlsCfg, err := s.config.TLS.BuildServerTLSConfig()
	if err != nil {
		return fmt.Errorf("tsunami server: build TLS config: %w", err)
	}

	// Listen on raw TCP so we can access *net.TCPConn for tuning before TLS wrap
	ln, err := net.Listen("tcp", s.config.Listen)
	if err != nil {
		return fmt.Errorf("tsunami server: listen %s: %w", s.config.Listen, err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return nil
	}
	s.listener = ln
	s.mu.Unlock()

	log.Printf("tsunami server: listening on %s", s.config.Listen)

	// Accept loop
	for {
		conn, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return nil
			}
			log.Printf("tsunami server: accept error: %v", err)
			continue
		}

		// Apply TCP tuning on the raw TCPConn BEFORE TLS handshake
		if tc, ok := conn.(*net.TCPConn); ok {
			s.config.TCP.ApplyTCPOptions(tc)
		}

		// Wrap with TLS and handle
		tlsConn := tls.Server(conn, tlsCfg)
		go s.handleTLSConn(tlsConn)
	}
}

func (s *Server) startFronting() error {
	baseTLSCfg, err := s.config.TLS.BuildServerTLSConfig()
	if err != nil {
		return fmt.Errorf("tsunami fronting: build TLS config: %w", err)
	}
	tlsCfg := fronting.CaddyLikeTLSConfig(baseTLSCfg.Certificates)
	siteHosts, err := s.strictSiteHosts(baseTLSCfg.Certificates)
	if err != nil {
		return fmt.Errorf("tsunami fronting: %w", err)
	}
	if siteHosts != nil {
		tlsCfg = fronting.CaddyLikeStrictTLSConfig(siteHosts)
	}
	s.siteHosts = siteHosts

	ln, err := net.Listen("tcp", s.config.Listen)
	if err != nil {
		return fmt.Errorf("tsunami fronting: listen %s: %w", s.config.Listen, err)
	}
	httpSrv := &http.Server{
		Handler:           http.HandlerFunc(s.handleFrontingHTTP),
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	if err := http2.ConfigureServer(httpSrv, &http2.Server{
		MaxConcurrentStreams:         256,
		MaxReadFrameSize:             512 << 10,
		MaxUploadBufferPerConnection: 32 << 20,
		MaxUploadBufferPerStream:     16 << 20,
		WriteByteTimeout:             30 * time.Second,
	}); err != nil {
		ln.Close()
		return fmt.Errorf("tsunami fronting: configure http2: %w", err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return nil
	}
	s.listener = ln
	s.httpSrv = httpSrv
	s.mu.Unlock()

	log.Printf("tsunami fronting: listening on %s path=%s", s.config.Listen, s.config.Fronting.Path)
	tuned := &tcpTuningListener{Listener: ln, tcp: &s.config.TCP}
	err = httpSrv.Serve(tls.NewListener(tuned, tlsCfg))
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// strictSiteHosts returns the certificate selector that enforces strict SNI
// and Host matching, or nil when the fronting listener accepts any name.
func (s *Server) strictSiteHosts(certs []tls.Certificate) (*fronting.CertSelector, error) {
	if !s.config.Fronting.StrictSNIEnabled() {
		log.Printf("tsunami fronting: strict SNI is disabled: any server name completes the TLS handshake")
		return nil, nil
	}
	if s.config.TLS.CertFile == "" && s.config.TLS.KeyFile == "" {
		// The generated test certificate only names localhost, so no remote
		// client could ever match it.
		log.Printf("tsunami fronting: strict SNI is not applied to the generated self-signed certificate")
		return nil, nil
	}
	selector, err := fronting.NewCertSelector(certs)
	if err != nil {
		return nil, err
	}
	names := selector.Names()
	if len(names) == 0 {
		log.Printf("tsunami fronting: the certificate names no host, so strict SNI is not applied")
		return nil, nil
	}
	log.Printf("tsunami fronting: strict SNI for %s", strings.Join(names, ", "))
	return selector, nil
}

// handleTLSConn performs the TLS handshake and delegates to handleConn.
func (s *Server) handleTLSConn(tlsConn *tls.Conn) {
	// TLS handshake with timeout
	tlsConn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tlsConn.Handshake(); err != nil {
		log.Printf("tsunami server: TLS handshake failed remote=%s err=%v", tlsConn.RemoteAddr(), err)
		tlsConn.Close()
		return
	}
	tlsConn.SetDeadline(time.Time{})

	s.handleConn(tlsConn)
}

// handleConn handles a single incoming TLS connection.
func (s *Server) handleConn(conn net.Conn) {
	s.trackConnection(conn)
	defer s.untrackConnection(conn)
	defer conn.Close()

	// Set read deadline for auth phase
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))

	// Capture all bytes read during auth for potential fallback replay
	var authBuf bytes.Buffer
	teeReader := io.TeeReader(conn, &authBuf)

	// Authenticate the 34-byte header BEFORE reading variable padding so HTTP/TLS
	// visitors (whose bytes 32..33 look like a huge uint16 paddingLen) and short
	// probes (< 34 bytes) fall back immediately instead of stalling for 10s.
	user, authErrReason, err := s.readAndAuthenticateConn(conn, teeReader)
	if err != nil {
		s.doFallback(conn, authErrReason, authBuf.Bytes(), err)
		return
	}

	// Clear read deadline after successful auth
	conn.SetReadDeadline(time.Time{})

	log.Printf("tsunami server: user '%s' authenticated from %s", user.Name, conn.RemoteAddr())

	// Read client settings (first frame after auth, before session event loop)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	settingsFrame, err := protocol.DecodeFrame(conn)
	conn.SetReadDeadline(time.Time{})
	if err != nil {
		log.Printf("tsunami server: read client settings: %v", err)
		return
	}
	if settingsFrame.Command != protocol.CmdSettings || settingsFrame.StreamID != 0 || len(settingsFrame.Data) == 0 {
		log.Printf("tsunami server: invalid client settings frame command=%s stream=%d data_len=%d", settingsFrame.Command, settingsFrame.StreamID, len(settingsFrame.Data))
		return
	}
	clientSettings, err := protocol.DecodeClientSettings(settingsFrame.Data)
	if err != nil {
		log.Printf("tsunami server: decode client settings: %v", err)
		return
	}
	if clientSettings.Version != protocol.CurrentVersion {
		log.Printf("tsunami server: reject client version=%d expected=%d", clientSettings.Version, protocol.CurrentVersion)
		return
	}
	log.Printf("tsunami server: client v=%d client=%s", clientSettings.Version, clientSettings.Client)

	var lease control.SessionLease
	if s.config.SessionAdmission != nil {
		clientIP, err := normalizedRemoteIP(conn.RemoteAddr())
		if err != nil {
			log.Printf("tsunami server: reject user '%s': invalid client address %q: %v", user.Name, conn.RemoteAddr(), err)
			return
		}
		sessionID, err := newSessionID()
		if err != nil {
			log.Printf("tsunami server: create session id for user '%s': %v", user.Name, err)
			return
		}
		admissionCtx, cancel := context.WithTimeout(context.Background(), s.config.AdmissionTimeout)
		lease, err = s.config.SessionAdmission.Admit(admissionCtx, user, clientIP, sessionID)
		cancel()
		if err != nil {
			if errors.Is(err, control.ErrAdmissionDenied) {
				log.Printf("tsunami server: reject user '%s' from %s: device or connection limit reached", user.Name, clientIP)
			} else {
				log.Printf("tsunami server: admission failed for user '%s' from %s: %v", user.Name, clientIP, err)
			}
			return
		}
		if lease == nil {
			log.Printf("tsunami server: admission returned no lease for user '%s'", user.Name)
			return
		}
		defer s.releaseSessionLease(user, lease)
	}

	// Create session
	session := protocol.NewSession(conn, 0)
	session.SetMaxStreams(s.config.MaxStreams)
	if lease != nil {
		stopRenewal := s.startLeaseRenewal(session, user, lease)
		defer stopRenewal()
	}

	// Set up stream handler
	session.SetOnStreamOpen(func(stream *protocol.Stream) {
		s.handleStream(stream, user)
	})

	// Determine if shaping, flow control, and fast-open should be activated
	shapingEnabled := s.config.Shaping != nil && clientSettings != nil && clientSettings.Shaping
	flowControlEnabled := clientSettings != nil && clientSettings.FlowControl
	fastOpenEnabled := clientSettings != nil && clientSettings.FastOpen
	serverStreamWindow := 0
	if flowControlEnabled {
		remoteWindow := protocol.ClampStreamWindow(clientSettings.StreamWindow)
		session.EnableFlowControl(protocol.DefaultStreamWindow, remoteWindow)
		serverStreamWindow = protocol.DefaultStreamWindow
	}
	if fastOpenEnabled {
		session.EnableFastOpen()
	}

	// Send server settings as auth-success confirmation (unpadded so handshake framing
	// cleanly separates from post-handshake traffic shaping / padding v2).
	// The client blocks waiting for this frame after sending auth+settings.
	serverSettings := &protocol.ServerSettings{
		Version:        protocol.CurrentVersion,
		SurgeMode:      protocol.SurgeMode(s.config.SurgeMode),
		MaxConnections: s.config.MaxConnections,
		Threshold:      s.config.SurgeThreshold,
		Shaping:        shapingEnabled,
		FlowControl:    flowControlEnabled,
		StreamWindow:   serverStreamWindow,
		FastOpen:       fastOpenEnabled,
	}
	if err := session.SendServerSettings(serverSettings); err != nil {
		log.Printf("tsunami server: send server settings: %v", err)
		return
	}

	// Activate traffic shaping after settings exchange and before binding padding.
	activeConn := conn
	if shapingEnabled {
		shaped := shaping.Wrap(conn, *s.config.Shaping)
		session.ReplaceConn(shaped)
		activeConn = shaped
		log.Printf("tsunami server: traffic shaping enabled for user '%s'", user.Name)
	}

	// Wire padding system into session write path on top of the active connection.
	pw := padding.NewWriterForRole(activeConn, s.scheme, padding.RoleServer)
	bindServerPadding(session, pw)

	// Push the padding scheme when the client's version differs. Clients that
	// do not advertise padding-v2 support cannot parse the v2 syntax (`~`
	// pad-to segments, ctl/stream_bytes/c<n>/s<n> keys) and would fail the
	// scheme update and close the session, so they are never pushed it. The
	// tunnel stays functional either way: padding only adds cmdWaste frames,
	// which the peer discards regardless of which scheme it runs.
	if clientSettings != nil && !clientSettings.PaddingV2 && clientSettings.PaddingMD5 != "" && clientSettings.PaddingMD5 != s.scheme.MD5() {
		log.Printf("tsunami server: client predates padding-v2; not pushing scheme (client md5=%s, server md5=%s)",
			clientSettings.PaddingMD5, s.scheme.MD5())
	} else if clientSettings != nil && clientSettings.PaddingMD5 != "" && clientSettings.PaddingMD5 != s.scheme.MD5() {
		log.Printf("tsunami server: pushing updated padding scheme to client (client md5=%s, server md5=%s)",
			clientSettings.PaddingMD5, s.scheme.MD5())
		schemeData := []byte(s.scheme.Encode())
		if err := session.WriteFrame(protocol.NewFrame(protocol.CmdUpdatePaddingScheme, 0, schemeData)); err != nil {
			log.Printf("tsunami server: send padding scheme: %v", err)
		}
	}

	// Start keepalive generator if configured, and connect stream count tracking
	var kg *padding.KeepaliveGenerator
	if s.scheme.Keepalive != nil {
		kg = padding.NewKeepaliveGenerator(s.scheme.Keepalive, func(f *protocol.Frame) error {
			return session.WriteFrame(f)
		})
		kg.Start()
		defer kg.Stop()
	}

	// Track active/idle state for keepalive
	session.SetOnStreamCountChange(func(activeCount int) {
		if kg != nil {
			kg.SetActive(activeCount > 0)
		}
	})

	// Run session event loop (blocks until closed)
	if err := session.RunEventLoop(); err != nil {
		log.Printf("tsunami server: session error for user '%s': %v", user.Name, err)
	}
}

func (s *Server) readAndAuthenticateConn(deadlineConn net.Conn, r io.Reader) (*protocol.UserInfo, string, error) {
	var header [protocol.AuthHashLen + 2]byte
	n, err := r.Read(header[:])
	if err != nil && n == 0 {
		return nil, "auth_decode_error", fmt.Errorf("tsunami: read auth header: %w", err)
	}
	if n < len(header) {
		followUp := 1500 * time.Millisecond
		if looksLikePlainProbe(header[:n]) {
			followUp = 150 * time.Millisecond
		}
		_ = deadlineConn.SetReadDeadline(time.Now().Add(followUp))
		if _, err := io.ReadFull(r, header[n:]); err != nil {
			return nil, "auth_decode_error", fmt.Errorf("tsunami: read auth header: %w", err)
		}
		_ = deadlineConn.SetReadDeadline(time.Now().Add(10 * time.Second))
	}

	var hash [protocol.AuthHashLen]byte
	copy(hash[:], header[:protocol.AuthHashLen])
	user := s.auth.Authenticate(hash)
	if user == nil {
		return nil, "auth_no_matching_user", protocol.ErrAuthFailed
	}

	paddingLen := binary.BigEndian.Uint16(header[protocol.AuthHashLen : protocol.AuthHashLen+2])
	if paddingLen > 0 {
		if _, err := io.CopyN(io.Discard, r, int64(paddingLen)); err != nil {
			return nil, "auth_decode_error", fmt.Errorf("tsunami: read auth padding: %w", err)
		}
	}
	return user, "", nil
}

func looksLikePlainProbe(prefix []byte) bool {
	for _, sig := range []string{"GET ", "HEAD ", "POST ", "PUT ", "DELETE ", "OPTIONS ", "CONNECT ", "PRI *", "SSH-", "\x16\x03"} {
		if len(prefix) >= len(sig) && string(prefix[:len(sig)]) == sig {
			return true
		}
	}
	return false
}

// bindServerPadding wires a padding writer into a session: frame writes go
// through the writer and closed streams drop their per-stream padding state.
// The writer is passed as a parameter (not captured from a variable) so that
// re-wrapping the connection later only rebinds the current writer.
func bindServerPadding(session *protocol.Session, pw *padding.Writer) {
	session.SetPaddingWriteFn(func(frames []*protocol.Frame) error {
		return pw.WriteFramesWithPadding(frames)
	})
	session.SetPaddingPSHWriteFn(pw.WritePSH)
	session.SetPaddingPSHPreframedWriteFn(pw.WritePSHPreframed)
	session.SetPaddingCoalesceFns(pw.CanCoalescePSH, pw.WriteRaw)
	session.SetPaddingFastRawFn(pw.SchemeGen, pw.WriteRawUnlocked)
	session.SetOnStreamClosed(func(id uint32) {
		pw.ForgetStream(id)
	})
}

func (s *Server) startLeaseRenewal(session *protocol.Session, user *protocol.UserInfo, lease control.SessionLease) func() {
	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		ticker := time.NewTicker(s.config.SessionRenewInterval)
		defer ticker.Stop()

		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), s.config.AdmissionTimeout)
				err := lease.Renew(ctx)
				cancel()
				if err == nil {
					continue
				}
				log.Printf("tsunami server: lease renewal failed for user '%s': %v; closing session", user.Name, err)
				_ = session.Close()
				return
			}
		}
	}()

	return func() {
		close(stop)
		<-done
	}
}

func (s *Server) releaseSessionLease(user *protocol.UserInfo, lease control.SessionLease) {
	ctx, cancel := context.WithTimeout(context.Background(), s.config.AdmissionTimeout)
	err := lease.Release(ctx)
	cancel()
	if err != nil {
		log.Printf("tsunami server: lease release failed for user '%s': %v", user.Name, err)
	}
}

func normalizedRemoteIP(remote net.Addr) (string, error) {
	if remote == nil {
		return "", errors.New("missing remote address")
	}
	if tcp, ok := remote.(*net.TCPAddr); ok {
		if tcp.IP == nil {
			return "", errors.New("TCP address has no IP")
		}
		address, ok := netip.AddrFromSlice(tcp.IP)
		if !ok {
			return "", errors.New("TCP address has invalid IP")
		}
		return address.Unmap().String(), nil
	}

	raw := strings.TrimSpace(remote.String())
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	} else if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		raw = strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]")
	}
	address, err := netip.ParseAddr(raw)
	if err != nil {
		return "", fmt.Errorf("parse IP: %w", err)
	}
	return address.Unmap().String(), nil
}

func newSessionID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}

func (s *Server) trackConnection(conn net.Conn) {
	if conn == nil {
		return
	}
	s.connectionsMu.Lock()
	s.connections[conn] = struct{}{}
	s.connectionsMu.Unlock()
}

func (s *Server) untrackConnection(conn net.Conn) {
	if conn == nil {
		return
	}
	s.connectionsMu.Lock()
	delete(s.connections, conn)
	s.connectionsMu.Unlock()
}

func (s *Server) closeConnections() error {
	s.connectionsMu.Lock()
	connections := make([]net.Conn, 0, len(s.connections))
	for conn := range s.connections {
		connections = append(connections, conn)
	}
	s.connectionsMu.Unlock()

	var errs []error
	for _, conn := range connections {
		if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// handleStream handles a new incoming stream (proxy request).
func (s *Server) handleStream(stream *protocol.Stream, user *protocol.UserInfo) {
	defer stream.Close()

	// Read the target incrementally so it remains correct across short reads
	// and PSH frame boundaries. Using Stream.SetReadDeadline avoids allocating a
	// background timer goroutine on the FastOpen fast path where the target bytes
	// are already buffered in recvRing.
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	target, err := protocol.ReadSocksAddr(stream)
	_ = stream.SetReadDeadline(time.Time{})
	if err != nil {
		log.Printf("tsunami server: decode target addr: %v", err)
		return
	}

	// Check for UDP-over-TCP magic address
	if isUoTTarget(target) {
		log.Printf("tsunami server: UoT relay for user '%s'", user.Name)
		relayStream := s.traffic.WrapReadWriteCloser(stream, user)
		relay := uot.NewRelay(relayStream, func(target string) (*net.UDPAddr, error) {
			return resolveUDPTarget(context.Background(), target, s.config.AllowAll)
		})
		if err := relay.Run(); err != nil {
			log.Printf("tsunami server: UoT relay error: %v", err)
		}
		return
	}

	// Resolve once, validate the resolved addresses, and dial the validated IP.
	targetConn, err := s.dialTarget(context.Background(), target)
	if err != nil {
		if errors.Is(err, errBlockedTarget) {
			log.Printf("tsunami server: blocked connection to private address %s for user '%s'", target, user.Name)
		} else {
			log.Printf("tsunami server: connect to %s: %v", target, err)
		}
		return
	}
	defer targetConn.Close()

	// Bidirectional relay: Stream → Target uses Stream.WriteTo (zero-copy +
	// writev) on one goroutine while Target → Stream runs inline on this
	// handler goroutine (2 goroutines per stream instead of 3).
	uploadDone := make(chan struct{})
	go func() {
		defer close(uploadDone)
		uploadReader := s.traffic.WrapReader(stream, user, control.DirectionUpload)
		_, _ = io.Copy(targetConn, uploadReader)
		if tc, ok := targetConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()

	downloadReader := s.traffic.WrapReader(targetConn, user, control.DirectionDownload)
	_, _ = protocol.CopyToStream(stream, downloadReader)
	_ = stream.Close()

	<-uploadDone
}

func isUoTTarget(target string) bool {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		return false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == protocol.UoTMagicAddress || host == protocol.LegacyUoTMagicAddress
}

// doFallback handles unauthenticated connections by forwarding them to the
// fallback backend and logging why the TSUNAMI auth path was not selected.
func (s *Server) doFallback(conn net.Conn, reason string, preReadData []byte, cause error) {
	backend := "default-page"
	if s.fallback != nil {
		backend = s.fallback.BackendAddr
	}

	if cause != nil {
		log.Printf("tsunami server: fallback route remote=%s reason=%s action=fallback backend=%s pre_read=%d cause=%v",
			conn.RemoteAddr(), reason, backend, len(preReadData), cause)
	} else {
		log.Printf("tsunami server: fallback route remote=%s reason=%s action=fallback backend=%s pre_read=%d",
			conn.RemoteAddr(), reason, backend, len(preReadData))
	}

	var err error
	if s.fallback != nil {
		err = s.fallback.Handle(conn, preReadData)
	} else {
		fallback.HandleDefault(conn)
	}
	if err != nil {
		log.Printf("tsunami server: fallback relay failed remote=%s reason=%s backend=%s err=%v",
			conn.RemoteAddr(), reason, backend, err)
		return
	}
	log.Printf("tsunami server: fallback relay finished remote=%s reason=%s backend=%s", conn.RemoteAddr(), reason, backend)
}

var (
	staticRespCacheNoStore = []string{"no-store"}
	staticRespContentLen0  = []string{"0"}
	staticRespOctetStream  = []string{"application/octet-stream"}
)

func (s *Server) handleFrontingHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := s.config.Fronting

	if cfg.ServerHeader != "" {
		w.Header()["Server"] = []string{cfg.ServerHeader}
	}

	now := time.Now()
	// The authenticated tunnel always wins: only requests that fail the
	// fronting HMAC (or use an unsupported method/protocol) reach the site
	// handler below.
	if r.URL.Path == cfg.Path {
		if sid, seq, hasSeq, ok := fronting.VerifySplitRequest(r, s.frontKeys, now, fronting.ClockSkew, s.nonceCache); ok {
			switch {
			case r.Method == http.MethodGet && fronting.IsWebSocketUpgrade(r):
				time.Sleep(fronting.AuthJitter())
				s.handleFrontingWebSocket(w, r)
				return
			case r.Method == http.MethodGet && sid != "":
				time.Sleep(fronting.AuthJitter())
				s.handleFrontingSplitGET(w, r, sid)
				return
			case r.Method == http.MethodPost && sid != "":
				s.handleFrontingSplitPOST(w, r, sid, seq, hasSeq, now)
				return
			case r.Method == http.MethodPost:
				time.Sleep(fronting.AuthJitter())
				s.handleFrontingHTTP2(w, r)
				return
			}
		}
	}

	// Add jitter before serving decoy to align timing with authenticated
	// session-opening paths.
	time.Sleep(fronting.AuthJitter())

	// A request for a host this site does not serve gets what Caddy sends
	// when no site block matches: 200 with an empty body.
	if s.siteHosts != nil && !s.siteHosts.MatchHost(r.Host) {
		return
	}

	s.site.ServeHTTP(w, r)
}

func (s *Server) handleFrontingSplitGET(w http.ResponseWriter, r *http.Request, sid string) {
	if r.ProtoMajor < 2 {
		s.site.ServeHTTP(w, r)
		return
	}

	conn, err := s.splitSessions.AttachDownlink(sid, w, r)
	if err != nil {
		log.Printf("tsunami fronting: split downlink attach failed remote=%s err=%v", r.RemoteAddr, err)
		s.site.ServeHTTP(w, r)
		return
	}

	hdr := w.Header()
	hdr["Content-Type"] = staticRespOctetStream
	hdr["Cache-Control"] = staticRespCacheNoStore
	w.WriteHeader(http.StatusOK)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	s.handleConn(conn)
}

func (s *Server) handleFrontingSplitPOST(w http.ResponseWriter, r *http.Request, sid string, seq uint64, hasSeq bool, now time.Time) {
	if r.ProtoMajor < 2 || !hasSeq {
		time.Sleep(fronting.AuthJitter())
		s.site.ServeHTTP(w, r)
		return
	}

	if seq == 0 && !s.splitSessions.HasSession(sid) {
		time.Sleep(fronting.AuthJitter())
	}

	body, poolBuf, err := fronting.ReadSplitUplinkBody(r.Body, r.ContentLength)
	if err != nil {
		http.Error(w, "invalid uplink chunk", http.StatusBadRequest)
		return
	}

	if err := s.splitSessions.DeliverUplinkPooled(r.Context(), sid, seq, body, poolBuf); err != nil {
		if seq == 0 {
			s.site.ServeHTTP(w, r)
		} else {
			http.Error(w, "split session closed", http.StatusGone)
		}
		return
	}

	hdr := w.Header()
	hdr["Date"] = fronting.CachedHTTPDateHeader(now)
	hdr["Cache-Control"] = staticRespCacheNoStore
	hdr["Content-Length"] = staticRespContentLen0
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleFrontingHTTP2(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor < 2 {
		s.site.ServeHTTP(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	conn := fronting.NewHTTPServerConn(w, r)
	s.handleConn(conn)
}

func (s *Server) handleFrontingWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := fronting.UpgradeServer(w, r, s.config.Fronting.ServerHeader)
	if err != nil {
		log.Printf("tsunami fronting: websocket upgrade failed remote=%s err=%v", r.RemoteAddr, err)
		s.site.ServeHTTP(w, r)
		return
	}
	s.handleConn(conn)
}

// Fronting site proxy constants. They mirror Caddy's reverse_proxy defaults
// closely enough for a camouflage layer while bounding how long a probe can
// be held open by a broken upstream.
const (
	frontingSiteDialTimeout           = 5 * time.Second
	frontingSiteTLSHandshakeTimeout   = 5 * time.Second
	frontingSiteResponseHeaderTimeout = 10 * time.Second
	frontingSiteIdleConnTimeout       = 90 * time.Second
	frontingSiteMaxIdlePerHost        = 16
	frontingSiteKeepAlive             = 30 * time.Second
)

// frontingSiteHandler answers unauthenticated fronting traffic with either the
// built-in decoy page or a Caddy-like reverse proxy to the configured local or
// remote upstream.
type frontingSiteHandler struct {
	builtin   http.Handler
	proxy     *httputil.ReverseProxy
	transport *http.Transport
}

// ServeHTTP dispatches to the reverse proxy when one is configured.
func (h *frontingSiteHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.proxy != nil {
		// The fronting entry point already set the Server header for the
		// tunnel path. httputil.ReverseProxy *copies* upstream headers with
		// Header.Add, so leaving the pre-set value in place would emit two
		// Server header lines on proxied responses (Caddy emits one). The
		// proxy's ModifyResponse sets the single authoritative value.
		w.Header().Del("Server")
		h.proxy.ServeHTTP(w, r)
		return
	}
	h.builtin.ServeHTTP(w, r)
}

// CloseIdleConnections releases idle upstream connections held by the site
// proxy transport.
func (h *frontingSiteHandler) CloseIdleConnections() {
	if h.transport != nil {
		h.transport.CloseIdleConnections()
	}
}

// newFrontingSiteHandler builds the handler for unauthenticated fronting
// requests: the built-in decoy page (builtin mode) or an httputil.ReverseProxy
// with Caddy reverse_proxy semantics for local and remote upstreams.
//
// The upstream is always operator-configured, never derived from the request,
// so the proxy does not introduce an SSRF surface.
func newFrontingSiteHandler(cfg fronting.Config) (http.Handler, error) {
	cfg.Normalize()
	if err := cfg.SiteError(); err != nil {
		return nil, fmt.Errorf("tsunami fronting: site camouflage: %w", err)
	}
	handler := &frontingSiteHandler{}
	handler.builtin = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveBuiltinDecoy(w, r, cfg)
	})
	if cfg.Site.Mode != fronting.SiteModeLocal && cfg.Site.Mode != fronting.SiteModeRemote {
		return handler, nil
	}

	upstream := cfg.Site.UpstreamURL()
	if upstream == nil {
		return nil, fmt.Errorf("tsunami fronting: site mode %q has no upstream", cfg.Site.Mode)
	}
	serverHeader := cfg.ServerHeader
	preserveHost := cfg.Site.PreserveHostEnabled()
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   frontingSiteDialTimeout,
			KeepAlive: frontingSiteKeepAlive,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   frontingSiteMaxIdlePerHost,
		IdleConnTimeout:       frontingSiteIdleConnTimeout,
		TLSHandshakeTimeout:   frontingSiteTLSHandshakeTimeout,
		ResponseHeaderTimeout: frontingSiteResponseHeaderTimeout,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: cfg.Site.InsecureSkipVerify,
			MinVersion:         tls.VersionTLS12,
		},
	}

	handler.transport = transport
	handler.proxy = &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			clientHost := req.Host
			forwardedProto := "http"
			if req.TLS != nil {
				forwardedProto = "https"
			}

			// Caddy sets the forwarding headers itself and ignores inbound
			// values from untrusted peers, so drop them before ReverseProxy
			// appends the real client address to X-Forwarded-For.
			req.Header.Del("X-Forwarded-For")
			joinSiteUpstreamURL(req.URL, upstream)
			if !preserveHost {
				req.Host = upstream.Host
			}
			req.Header.Set("X-Forwarded-Proto", forwardedProto)
			if clientHost != "" {
				req.Header.Set("X-Forwarded-Host", clientHost)
			}
			// Never forward our internal fronting auth metadata.
			fronting.StripAuthHeaders(req.Header)
		},
		Transport:     transport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if serverHeader != "" {
				resp.Header.Set("Server", serverHeader)
			}
			// We do not serve HTTP/3, so advertising h3 via Alt-Svc would be a
			// fingerprint (and would send probes to a dead endpoint).
			resp.Header.Del("Alt-Svc")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("tsunami fronting: site proxy error remote=%s upstream=%s path=%s err=%v",
				r.RemoteAddr, upstream.Redacted(), r.URL.Path, err)
			// Match Caddy's real upstream-failure response (502 Bad Gateway
			// with empty body) instead of serving a fake 200 decoy page on
			// arbitrary paths or leaking Go/proxy error details.
			if serverHeader != "" {
				w.Header().Set("Server", serverHeader)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return handler, nil
}

// joinSiteUpstreamURL rewrites reqURL to target, joining paths and queries with
// the same rules as httputil.NewSingleHostReverseProxy. Trailing slashes were
// already trimmed from the upstream during fronting.Config normalization.
func joinSiteUpstreamURL(reqURL, upstream *url.URL) {
	reqURL.Scheme = upstream.Scheme
	reqURL.Host = upstream.Host
	reqURL.Path, reqURL.RawPath = joinURLPath(upstream, reqURL)
	if upstream.RawQuery == "" || reqURL.RawQuery == "" {
		reqURL.RawQuery = upstream.RawQuery + reqURL.RawQuery
	} else {
		reqURL.RawQuery = upstream.RawQuery + "&" + reqURL.RawQuery
	}
}

// joinURLPath mirrors net/http/httputil.joinURLPath.
func joinURLPath(a, b *url.URL) (path, rawpath string) {
	if a.RawPath == "" && b.RawPath == "" {
		return singleJoiningSlash(a.Path, b.Path), ""
	}
	apath := a.EscapedPath()
	bpath := b.EscapedPath()
	aslash := strings.HasSuffix(apath, "/")
	bslash := strings.HasPrefix(bpath, "/")
	switch {
	case aslash && bslash:
		return a.Path + b.Path[1:], apath + bpath[1:]
	case !aslash && !bslash:
		return a.Path + "/" + b.Path, apath + "/" + bpath
	}
	return a.Path + b.Path, apath + bpath
}

func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	}
	return a + b
}

// serveBuiltinDecoy serves the generated decoy website for the builtin site
// mode. It is intentionally minimal: a landing page, robots.txt and favicon,
// with ordinary 404s for everything else.
func serveBuiltinDecoy(w http.ResponseWriter, r *http.Request, cfg fronting.Config) {
	w.Header().Set("Server", cfg.ServerHeader)

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}

	switch r.URL.Path {
	case "/", "/index.html":
		writeBuiltinDecoyPage(w, r, cfg, http.StatusOK)
	case "/robots.txt":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.WriteString(w, "User-agent: *\nDisallow:\n")
	case "/favicon.ico":
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

// writeBuiltinDecoyPage renders the generated decoy landing page with the given
// status code. It is also the site proxy's upstream-failure fallback, so proxy
// failures never surface as 502s or internal errors.
func writeBuiltinDecoyPage(w http.ResponseWriter, r *http.Request, cfg fronting.Config, status int) {
	w.Header().Set("Server", cfg.ServerHeader)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	body := fmt.Sprintf(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>%s</title>
</head>
<body>
<main>
<h1>%s</h1>
<p>The site is running.</p>
</main>
</body>
</html>
`, cfg.SiteName, cfg.SiteName)
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func buildFrontingKeys(config Config) ([][32]byte, error) {
	if !config.Fronting.Enabled {
		return nil, nil
	}
	if strings.TrimSpace(config.Fronting.Secret) != "" {
		return [][32]byte{fronting.KeyFromSecret(config.Fronting.Secret)}, nil
	}

	// Compatibility fallback for single-user deployments only: derive one key
	// from the sole user with a password/token hash. Do NOT add every user as a
	// fronting key: VerifyRequest computes one HMAC per key for every probe,
	// so a large user list turns unauthenticated requests into CPU DoS, and it
	// widens the fronting credential to every account on the server.
	// Reject multi-user configs without an explicit fronting_secret up front so
	// users 2..N do not silently fail fronting auth with decoy 404s.
	var (
		fallbackKey  [32]byte
		fallbackName string
		fallbackKind string
		haveKey      bool
	)
	distinctKeys := make(map[[32]byte]struct{}, len(config.Users))
	for _, user := range config.Users {
		if user == nil {
			continue
		}
		var (
			key  [32]byte
			kind string
		)
		switch {
		case user.Password != "":
			key = fronting.KeyFromSecret(user.Password)
			kind = "password"
		case user.TokenHash != "":
			decoded, err := hex.DecodeString(strings.TrimSpace(user.TokenHash))
			if err != nil {
				return nil, fmt.Errorf("tsunami fronting: decode token hash for user %q: %w", user.Name, err)
			}
			if len(decoded) != protocol.AuthHashLen {
				return nil, fmt.Errorf("tsunami fronting: token hash for user %q has length %d", user.Name, len(decoded))
			}
			copy(key[:], decoded)
			kind = "token hash"
		default:
			continue
		}
		if !haveKey {
			fallbackKey = key
			fallbackName = user.Name
			fallbackKind = kind
			haveKey = true
		}
		distinctKeys[key] = struct{}{}
	}
	if !haveKey {
		return nil, fmt.Errorf("tsunami fronting: fronting_secret or a static user with a password is required")
	}
	if len(distinctKeys) > 1 {
		return nil, fmt.Errorf("tsunami fronting: fronting_secret is required when multiple users (%d distinct credentials) are configured; leaving it empty only authenticates the first user and rejects all others", len(distinctKeys))
	}
	log.Printf("tsunami fronting: fronting_secret is not configured; deriving the fronting key from user %q %s (deprecated: configure a separate fronting secret before adding more users)", fallbackName, fallbackKind)
	return [][32]byte{fallbackKey}, nil
}

type tcpTuningListener struct {
	net.Listener
	tcp *transport.TCPConfig
}

func (l *tcpTuningListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tc, ok := conn.(*net.TCPConn); ok && l.tcp != nil {
		_ = l.tcp.ApplyTCPOptions(tc)
	}
	return conn, nil
}

// Close shuts down the server.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	httpSrv := s.httpSrv
	listener := s.listener
	s.mu.Unlock()

	var errs []error
	if httpSrv != nil {
		if err := httpSrv.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
	}
	if listener != nil {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	if s.splitSessions != nil {
		s.splitSessions.CloseAll()
	}
	if s.nonceCache != nil {
		_ = s.nonceCache.Close()
	}
	if err := s.closeConnections(); err != nil {
		errs = append(errs, err)
	}
	if closer, ok := s.site.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
	return errors.Join(errs...)
}
