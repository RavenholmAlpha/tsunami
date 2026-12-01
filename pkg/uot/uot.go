// Package uot implements UDP-over-TCP relay using the sing-box UoT v2 protocol.
//
// Wire format (within a Stream):
//
//	+------+----------+-------+--------+------+
//	| ATYP | address  | port  | length | data |
//	+------+----------+-------+--------+------+
//	| 1B   | variable | u16be | u16be  | var  |
//	+------+----------+-------+--------+------+
//
// Each UDP packet is independently framed.
package uot

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/tsunami-protocol/tsunami/pkg/protocol"
)

const (
	resolveCacheTTL        = 30 * time.Second
	maxResolveCacheEntries = 256
	uotUDPSocketBufBytes   = 4 << 20
	uotStreamReadBufBytes  = 64 * 1024
)

// UDPPacket represents a single UDP packet in the UoT stream.
type UDPPacket struct {
	Addr net.Addr
	Data []byte
}

type preframedSingleWriter interface {
	WritePreframedSingle(framed []byte, payloadLen int) error
}

var (
	uotStreamReaderPool = sync.Pool{
		New: func() any {
			return bufio.NewReaderSize(nil, uotStreamReadBufBytes)
		},
	}
	uotFallbackPayloadPool = sync.Pool{
		New: func() any {
			buf := make([]byte, 65535)
			return &buf
		},
	}
	uotSinglePktBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, protocol.FrameHeaderLen+1+16+2+2+65535)
			return &buf
		},
	}
)

type cachedUDPAddr struct {
	addrPort netip.AddrPort
	expireAt time.Time
}

type cachedIPAddr struct {
	addr     netip.Addr
	expireAt time.Time
}

// Relay handles bidirectional UDP-over-TCP relay for a single stream.
type Relay struct {
	stream io.ReadWriteCloser

	// UDP socket for outbound
	udpConn   *net.UDPConn
	closeOnce sync.Once

	// NAT mapping: remote AddrPort -> last seen UnixNano (shared across streamToUDP & udpToStream)
	natTable   map[netip.AddrPort]int64
	natTimeout time.Duration
	mu         sync.Mutex

	// Per-relay resolve caches owned exclusively by the streamToUDP goroutine.
	resolveCache   map[string]cachedUDPAddr
	ipResolveCache map[netip.Addr]cachedIPAddr
	resolve        func(string) (*net.UDPAddr, error) // resolves and validates the destination
}

// NewRelay creates a new UoT relay for the given stream. resolve resolves a
// UoT destination exactly once and enforces the address policy; nil accepts
// any destination.
func NewRelay(stream io.ReadWriteCloser, resolve func(string) (*net.UDPAddr, error)) *Relay {
	return &Relay{
		stream:         stream,
		natTable:       make(map[netip.AddrPort]int64),
		resolveCache:   make(map[string]cachedUDPAddr),
		ipResolveCache: make(map[netip.Addr]cachedIPAddr),
		natTimeout:     120 * time.Second,
		resolve:        resolve,
	}
}

func (r *Relay) closeUDP() {
	r.closeOnce.Do(func() {
		if r.udpConn != nil {
			_ = r.udpConn.Close()
		}
	})
}

// Run starts the bidirectional UDP relay. Blocks until the stream closes.
func (r *Relay) Run() error {
	// Create UDP socket for outbound
	udpAddr, _ := net.ResolveUDPAddr("udp", ":0")
	var err error
	r.udpConn, err = net.ListenUDP("udp", udpAddr)
	if err != nil {
		return fmt.Errorf("uot: listen UDP: %w", err)
	}
	// Best-effort enlarge kernel UDP socket buffers to absorb QUIC/HTTP3 bursts.
	_ = r.udpConn.SetReadBuffer(uotUDPSocketBufBytes)
	_ = r.udpConn.SetWriteBuffer(uotUDPSocketBufBytes)
	defer r.closeUDP()

	// Stream → UDP runs on a helper goroutine while UDP → Stream runs inline
	// (2 goroutines per relay instead of 3).
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer r.closeUDP()
		r.streamToUDP()
	}()

	r.udpToStream()
	_ = r.stream.Close()

	<-done
	return nil
}

func (r *Relay) natRefreshStepNs() int64 {
	step := r.natTimeout / 4
	if step > time.Second {
		step = time.Second
	}
	if step <= 0 {
		return 0
	}
	return step.Nanoseconds()
}

func (r *Relay) touchNAT(ap netip.AddrPort, nowNs int64, lastAP *netip.AddrPort, lastTouchNs *int64, refreshStepNs int64) {
	if ap == *lastAP && refreshStepNs > 0 && nowNs-*lastTouchNs < refreshStepNs {
		return
	}
	r.mu.Lock()
	r.natTable[ap] = nowNs
	r.mu.Unlock()
	*lastAP = ap
	*lastTouchNs = nowNs
}

func (r *Relay) resolveDomainCached(target string, now time.Time) (netip.AddrPort, bool) {
	if r.resolve == nil {
		return netip.AddrPort{}, false
	}

	if cached, ok := r.resolveCache[target]; ok {
		if now.Before(cached.expireAt) {
			return cached.addrPort, true
		}
		delete(r.resolveCache, target)
	}

	udpAddr, err := r.resolve(target)
	if err != nil || udpAddr == nil {
		return netip.AddrPort{}, false
	}
	addr, ok := netip.AddrFromSlice(udpAddr.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	ap := netip.AddrPortFrom(addr.Unmap(), uint16(udpAddr.Port))

	if len(r.resolveCache) >= maxResolveCacheEntries {
		for k, v := range r.resolveCache {
			if !now.Before(v.expireAt) {
				delete(r.resolveCache, k)
			}
		}
		if len(r.resolveCache) >= maxResolveCacheEntries {
			for k := range r.resolveCache {
				delete(r.resolveCache, k)
				break
			}
		}
	}
	r.resolveCache[target] = cachedUDPAddr{addrPort: ap, expireAt: now.Add(resolveCacheTTL)}
	return ap, true
}

func (r *Relay) resolveIPCached(rawAP netip.AddrPort, now time.Time) (netip.AddrPort, bool) {
	if r.resolve == nil {
		return netip.AddrPort{}, false
	}

	rawAddr := rawAP.Addr().Unmap()
	if cached, ok := r.ipResolveCache[rawAddr]; ok {
		if now.Before(cached.expireAt) {
			return netip.AddrPortFrom(cached.addr, rawAP.Port()), true
		}
		delete(r.ipResolveCache, rawAddr)
	}

	// Format address string only once on cache miss to invoke the policy resolver.
	udpAddr, err := r.resolve(rawAP.String())
	if err != nil || udpAddr == nil {
		return netip.AddrPort{}, false
	}
	addr, ok := netip.AddrFromSlice(udpAddr.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	unmapped := addr.Unmap()
	ap := netip.AddrPortFrom(unmapped, uint16(udpAddr.Port))

	if uint16(udpAddr.Port) == rawAP.Port() {
		if len(r.ipResolveCache) >= maxResolveCacheEntries {
			for k, v := range r.ipResolveCache {
				if !now.Before(v.expireAt) {
					delete(r.ipResolveCache, k)
				}
			}
			if len(r.ipResolveCache) >= maxResolveCacheEntries {
				for k := range r.ipResolveCache {
					delete(r.ipResolveCache, k)
					break
				}
			}
		}
		r.ipResolveCache[rawAddr] = cachedIPAddr{addr: unmapped, expireAt: now.Add(resolveCacheTTL)}
	}
	return ap, true
}

// readUoTPacket decodes one UoT packet directly from br into payloadBuf.
// IPv4/IPv6 destinations are decoded straight into netip.AddrPort with zero
// string allocations.
func readUoTPacket(br *bufio.Reader, payloadBuf []byte, domainScratch *[258]byte) (ap netip.AddrPort, domainTarget string, isIP bool, data []byte, err error) {
	atyp, err := br.ReadByte()
	if err != nil {
		return netip.AddrPort{}, "", false, nil, err
	}

	var dataLen int
	switch atyp {
	case protocol.AtypIPv4:
		var hdr [8]byte // 4B IPv4 + 2B port + 2B length
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return netip.AddrPort{}, "", false, nil, err
		}
		ip := netip.AddrFrom4([4]byte(hdr[:4]))
		port := binary.BigEndian.Uint16(hdr[4:6])
		dataLen = int(binary.BigEndian.Uint16(hdr[6:8]))
		ap = netip.AddrPortFrom(ip, port)
		isIP = true

	case protocol.AtypIPv6:
		var hdr [20]byte // 16B IPv6 + 2B port + 2B length
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return netip.AddrPort{}, "", false, nil, err
		}
		ip := netip.AddrFrom16([16]byte(hdr[:16])).Unmap()
		port := binary.BigEndian.Uint16(hdr[16:18])
		dataLen = int(binary.BigEndian.Uint16(hdr[18:20]))
		ap = netip.AddrPortFrom(ip, port)
		isIP = true

	case protocol.AtypDomain:
		domainLenByte, err := br.ReadByte()
		if err != nil {
			return netip.AddrPort{}, "", false, nil, err
		}
		domainLen := int(domainLenByte)
		// Read domain + 2B port + 2B length in one call.
		if _, err := io.ReadFull(br, domainScratch[:domainLen+4]); err != nil {
			return netip.AddrPort{}, "", false, nil, err
		}
		port := binary.BigEndian.Uint16(domainScratch[domainLen : domainLen+2])
		dataLen = int(binary.BigEndian.Uint16(domainScratch[domainLen+2 : domainLen+4]))
		var out [272]byte
		b := append(out[:0], domainScratch[:domainLen]...)
		b = append(b, ':')
		b = strconv.AppendUint(b, uint64(port), 10)
		domainTarget = string(b)

	default:
		return netip.AddrPort{}, "", false, nil, fmt.Errorf("uot: unknown ATYP: 0x%02x", atyp)
	}

	data = payloadBuf[:dataLen]
	if _, err := io.ReadFull(br, data); err != nil {
		return netip.AddrPort{}, "", false, nil, err
	}
	return ap, domainTarget, isIP, data, nil
}

// parseUoTPacketFromSlice decodes one complete UoT packet directly from an
// in-memory slice (e.g. from bufio.Reader.Peek) with zero payload copying.
// If b does not contain a full packet yet, complete is false and err is nil.
func parseUoTPacketFromSlice(b []byte) (ap netip.AddrPort, domainTarget string, isIP bool, data []byte, consumed int, complete bool, err error) {
	if len(b) == 0 {
		return netip.AddrPort{}, "", false, nil, 0, false, nil
	}
	switch b[0] {
	case protocol.AtypIPv4:
		const hdrLen = 1 + 4 + 2 + 2
		if len(b) < hdrLen {
			return netip.AddrPort{}, "", false, nil, 0, false, nil
		}
		dataLen := int(binary.BigEndian.Uint16(b[7:9]))
		total := hdrLen + dataLen
		if len(b) < total {
			return netip.AddrPort{}, "", false, nil, 0, false, nil
		}
		ip := netip.AddrFrom4([4]byte(b[1:5]))
		port := binary.BigEndian.Uint16(b[5:7])
		return netip.AddrPortFrom(ip, port), "", true, b[hdrLen:total], total, true, nil

	case protocol.AtypIPv6:
		const hdrLen = 1 + 16 + 2 + 2
		if len(b) < hdrLen {
			return netip.AddrPort{}, "", false, nil, 0, false, nil
		}
		dataLen := int(binary.BigEndian.Uint16(b[19:21]))
		total := hdrLen + dataLen
		if len(b) < total {
			return netip.AddrPort{}, "", false, nil, 0, false, nil
		}
		ip := netip.AddrFrom16([16]byte(b[1:17])).Unmap()
		port := binary.BigEndian.Uint16(b[17:19])
		return netip.AddrPortFrom(ip, port), "", true, b[hdrLen:total], total, true, nil

	case protocol.AtypDomain:
		if len(b) < 2 {
			return netip.AddrPort{}, "", false, nil, 0, false, nil
		}
		domainLen := int(b[1])
		hdrLen := 2 + domainLen + 4
		if len(b) < hdrLen {
			return netip.AddrPort{}, "", false, nil, 0, false, nil
		}
		dataLen := int(binary.BigEndian.Uint16(b[hdrLen-2 : hdrLen]))
		total := hdrLen + dataLen
		if len(b) < total {
			return netip.AddrPort{}, "", false, nil, 0, false, nil
		}
		port := binary.BigEndian.Uint16(b[2+domainLen : 2+domainLen+2])
		var out [272]byte
		dst := append(out[:0], b[2:2+domainLen]...)
		dst = append(dst, ':')
		dst = strconv.AppendUint(dst, uint64(port), 10)
		return netip.AddrPort{}, string(dst), false, b[hdrLen:total], total, true, nil

	default:
		return netip.AddrPort{}, "", false, nil, 0, false, fmt.Errorf("uot: unknown ATYP: 0x%02x", b[0])
	}
}

// udpToStreamSingle reads UDP replies one datagram at a time and writes them
// back as UoT packets, using WritePreframedSingle when the underlying stream
// supports in-place TSUNAMI PSH framing.
func (r *Relay) udpToStreamSingle() {
	const framePrefix = protocol.FrameHeaderLen
	const maxHeader = 1 + 16 + 2 + 2 // 21 bytes for IPv6 header
	pktBufp := uotSinglePktBufPool.Get().(*[]byte)
	defer uotSinglePktBufPool.Put(pktBufp)
	pktBuf := *pktBufp
	readBuf := pktBuf[framePrefix+maxHeader:]
	pfWriter, _ := r.stream.(preframedSingleWriter)

	deadlineStep := r.natTimeout / 4
	if deadlineStep > time.Second {
		deadlineStep = time.Second
	}
	sweepStepNs := (30 * time.Second).Nanoseconds()
	if half := (r.natTimeout / 2).Nanoseconds(); half > 0 && half < sweepStepNs {
		sweepStepNs = half
	}
	var lastDeadlineSet time.Time
	lastSweepNs := time.Now().UnixNano()
	timeoutNs := r.natTimeout.Nanoseconds()

	for {
		now := time.Now()
		if lastDeadlineSet.IsZero() || deadlineStep <= 0 || now.Sub(lastDeadlineSet) >= deadlineStep {
			_ = r.udpConn.SetReadDeadline(now.Add(r.natTimeout))
			lastDeadlineSet = now
		}

		n, remoteAP, err := r.udpConn.ReadFromUDPAddrPort(readBuf)
		if err != nil {
			return
		}
		ap := netip.AddrPortFrom(remoteAP.Addr().Unmap(), remoteAP.Port())

		// Check NAT table (with expiry and periodic sweep)
		nowNs := time.Now().UnixNano()
		r.mu.Lock()
		lastSeenNs, exists := r.natTable[ap]
		if exists && nowNs-lastSeenNs > timeoutNs {
			delete(r.natTable, ap)
			exists = false
		}
		if nowNs-lastSweepNs >= sweepStepNs {
			lastSweepNs = nowNs
			for k, v := range r.natTable {
				if nowNs-v > timeoutNs {
					delete(r.natTable, k)
				}
			}
		}
		r.mu.Unlock()
		if !exists {
			continue // drop unsolicited or expired packets
		}

		// Encode UoT response header right in front of pktBuf[framePrefix+maxHeader:]
		addr := ap.Addr()
		var start int
		if addr.Is4() {
			start = framePrefix + maxHeader - (1 + 4 + 2 + 2)
			ip4 := addr.As4()
			pktBuf[start] = protocol.AtypIPv4
			copy(pktBuf[start+1:start+5], ip4[:])
			binary.BigEndian.PutUint16(pktBuf[start+5:start+7], ap.Port())
			binary.BigEndian.PutUint16(pktBuf[start+7:start+9], uint16(n))
		} else {
			start = framePrefix
			ip16 := addr.As16()
			pktBuf[start] = protocol.AtypIPv6
			copy(pktBuf[start+1:start+17], ip16[:])
			binary.BigEndian.PutUint16(pktBuf[start+17:start+19], ap.Port())
			binary.BigEndian.PutUint16(pktBuf[start+19:start+21], uint16(n))
		}

		end := framePrefix + maxHeader + n
		payloadLen := end - start
		if pfWriter != nil && payloadLen <= protocol.AlignedRelayPayloadLen {
			if err := pfWriter.WritePreframedSingle(pktBuf[start-framePrefix:end], payloadLen); err != nil {
				return
			}
		} else if _, err := r.stream.Write(pktBuf[start:end]); err != nil {
			return
		}
	}
}

// cleanupNAT removes all expired entries from the NAT table and resolve caches.
func (r *Relay) cleanupNAT() {
	now := time.Now()
	nowNs := now.UnixNano()
	timeoutNs := r.natTimeout.Nanoseconds()

	r.mu.Lock()
	for k, v := range r.natTable {
		if nowNs-v > timeoutNs {
			delete(r.natTable, k)
		}
	}
	r.mu.Unlock()

	for k, v := range r.resolveCache {
		if !now.Before(v.expireAt) {
			delete(r.resolveCache, k)
		}
	}
	for k, v := range r.ipResolveCache {
		if !now.Before(v.expireAt) {
			delete(r.ipResolveCache, k)
		}
	}
}
