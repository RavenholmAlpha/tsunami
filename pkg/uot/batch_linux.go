//go:build linux

package uot

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"

	"github.com/tsunami-protocol/tsunami/pkg/protocol"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

const (
	uotSendBatchSize = 32
	uotRecvBatchSize = 16
	uotMaxUDPPacket  = 65535
)

type uotRecvSlab struct {
	bufs [uotRecvBatchSize][uotMaxUDPPacket]byte
	out  []byte
}

var uotRecvSlabPool = sync.Pool{
	New: func() any {
		return &uotRecvSlab{
			out: make([]byte, protocol.FrameHeaderLen, protocol.FrameHeaderLen+protocol.AlignedRelayPayloadLen),
		}
	},
}

type batchConn interface {
	ReadBatch(ms []ipv6.Message, flags int) (int, error)
	WriteBatch(ms []ipv6.Message, flags int) (int, error)
}

func newBatchConn(udpConn *net.UDPConn) batchConn {
	if la, ok := udpConn.LocalAddr().(*net.UDPAddr); ok && la.IP != nil && la.IP.To4() != nil {
		return ipv4.NewPacketConn(udpConn)
	}
	return ipv6.NewPacketConn(udpConn)
}

func (r *Relay) streamToUDP() {
	defer r.cleanupNAT()

	br := uotStreamReaderPool.Get().(*bufio.Reader)
	br.Reset(r.stream)
	defer func() {
		br.Reset(nil)
		uotStreamReaderPool.Put(br)
	}()

	var fallbackBufp *[]byte
	defer func() {
		if fallbackBufp != nil {
			uotFallbackPayloadPool.Put(fallbackBufp)
		}
	}()

	bw := newBatchConn(r.udpConn)

	var msgs [uotSendBatchSize]ipv6.Message
	var addrs [uotSendBatchSize]net.UDPAddr
	var ip4Bufs [uotSendBatchSize][4]byte
	var ip16Bufs [uotSendBatchSize][16]byte
	for i := range msgs {
		msgs[i].Buffers = make([][]byte, 1)
		msgs[i].Addr = &addrs[i]
	}

	var domainScratch [258]byte
	var lastAP netip.AddrPort
	var lastTouchNs int64
	refreshStepNs := r.natRefreshStepNs()
	batchSupported := true

	for {
		avail := br.Buffered()
		if avail == 0 {
			if _, err := br.Peek(1); err != nil {
				return
			}
			avail = br.Buffered()
		}
		buf, _ := br.Peek(avail)
		rawAP, domainTarget, isIP, data, consumed, complete, parseErr := parseUoTPacketFromSlice(buf)
		if parseErr != nil {
			return
		}
		if !complete {
			// Slow path: packet straddles the 64 KiB bufio boundary.
			if fallbackBufp == nil {
				fallbackBufp = uotFallbackPayloadPool.Get().(*[]byte)
			}
			rAP, dTarget, ipFlag, d, err := readUoTPacket(br, *fallbackBufp, &domainScratch)
			if err != nil {
				return
			}
			if r.resolve == nil {
				continue
			}
			now := time.Now()
			var ap netip.AddrPort
			var ok bool
			if ipFlag {
				ap, ok = r.resolveIPCached(rAP, now)
			} else {
				ap, ok = r.resolveDomainCached(dTarget, now)
			}
			if !ok {
				continue
			}
			r.touchNAT(ap, now.UnixNano(), &lastAP, &lastTouchNs, refreshStepNs)
			_, _ = r.udpConn.WriteToUDPAddrPort(d, ap)
			continue
		}

		if r.resolve == nil {
			_, _ = br.Discard(consumed)
			continue
		}

		now := time.Now()
		var ap netip.AddrPort
		var ok bool
		if isIP {
			ap, ok = r.resolveIPCached(rawAP, now)
		} else {
			ap, ok = r.resolveDomainCached(domainTarget, now)
		}
		if !ok {
			_, _ = br.Discard(consumed)
			continue
		}
		nowNs := now.UnixNano()
		r.touchNAT(ap, nowNs, &lastAP, &lastTouchNs, refreshStepNs)

		// Peek ahead in the same buffer without copying: if no second complete
		// packet is ready, send immediately with 0us delay and zero UDPAddr work.
		offset := consumed
		rAP2, dTarget2, ipFlag2, d2, c2, complete2, parseErr2 := parseUoTPacketFromSlice(buf[offset:])
		if !batchSupported || parseErr2 != nil || !complete2 {
			_, _ = r.udpConn.WriteToUDPAddrPort(data, ap)
			_, _ = br.Discard(offset)
			continue
		}

		// Burst path: build zero-copy iovecs pointing directly into br's buffer
		// and flush up to uotSendBatchSize packets via a single sendmmsg syscall.
		setBatchMsg(&msgs[0], &addrs[0], &ip4Bufs[0], &ip16Bufs[0], data, ap)
		count := 1

		// Consume the already-parsed 2nd packet.
		offset += c2
		var ap2 netip.AddrPort
		var ok2 bool
		if ipFlag2 {
			ap2, ok2 = r.resolveIPCached(rAP2, now)
		} else {
			ap2, ok2 = r.resolveDomainCached(dTarget2, now)
		}
		if ok2 {
			r.touchNAT(ap2, nowNs, &lastAP, &lastTouchNs, refreshStepNs)
			setBatchMsg(&msgs[count], &addrs[count], &ip4Bufs[count], &ip16Bufs[count], d2, ap2)
			count++
		}

		for count < uotSendBatchSize && offset < len(buf) {
			rAP, dTarget, ipFlag, d, c, comp, pErr := parseUoTPacketFromSlice(buf[offset:])
			if pErr != nil || !comp {
				break
			}
			offset += c
			var targetAP netip.AddrPort
			var valid bool
			if ipFlag {
				targetAP, valid = r.resolveIPCached(rAP, now)
			} else {
				targetAP, valid = r.resolveDomainCached(dTarget, now)
			}
			if !valid {
				continue
			}
			r.touchNAT(targetAP, nowNs, &lastAP, &lastTouchNs, refreshStepNs)
			setBatchMsg(&msgs[count], &addrs[count], &ip4Bufs[count], &ip16Bufs[count], d, targetAP)
			count++
		}

		sent := 0
		for sent < count {
			n, wErr := bw.WriteBatch(msgs[sent:count], 0)
			if n > 0 {
				sent += n
			}
			if wErr != nil {
				if errors.Is(wErr, syscall.ENOSYS) || errors.Is(wErr, syscall.EOPNOTSUPP) {
					batchSupported = false
					for i := sent; i < count; i++ {
						if ua, ok := msgs[i].Addr.(*net.UDPAddr); ok {
							_, _ = r.udpConn.WriteToUDP(msgs[i].Buffers[0], ua)
						}
					}
					break
				}
				if n == 0 {
					// Skip only the single failing datagram (e.g. ENETUNREACH/EMSGSIZE)
					// so remaining valid packets in the batch are still delivered.
					sent++
				}
				continue
			}
			if n <= 0 {
				break
			}
		}

		// Discard only after WriteBatch has finished reading slices from buf.
		_, _ = br.Discard(offset)
	}
}

func setBatchMsg(msg *ipv6.Message, ua *net.UDPAddr, ip4 *[4]byte, ip16 *[16]byte, data []byte, ap netip.AddrPort) {
	msg.Buffers[0] = data
	addr := ap.Addr()
	if addr.Is4() {
		*ip4 = addr.As4()
		ua.IP = ip4[:]
	} else {
		*ip16 = addr.As16()
		ua.IP = ip16[:]
	}
	ua.Port = int(ap.Port())
	ua.Zone = ""
}

type validUDPReply struct {
	idx int
	n   int
	ap  netip.AddrPort
}

func writeUoTBatchOut(w io.Writer, pf preframedSingleWriter, out []byte) error {
	payloadLen := len(out) - protocol.FrameHeaderLen
	if payloadLen <= 0 {
		return nil
	}
	if pf != nil && payloadLen <= protocol.AlignedRelayPayloadLen {
		return pf.WritePreframedSingle(out, payloadLen)
	}
	_, err := w.Write(out[protocol.FrameHeaderLen:])
	return err
}

func (r *Relay) udpToStream() {
	br := newBatchConn(r.udpConn)
	pfWriter, _ := r.stream.(preframedSingleWriter)

	slab := uotRecvSlabPool.Get().(*uotRecvSlab)
	defer func() {
		const maxPooledOutCap = protocol.FrameHeaderLen + protocol.AlignedRelayPayloadLen + 4096
		if cap(slab.out) <= maxPooledOutCap {
			slab.out = slab.out[:protocol.FrameHeaderLen]
		} else {
			slab.out = make([]byte, protocol.FrameHeaderLen, protocol.FrameHeaderLen+protocol.AlignedRelayPayloadLen)
		}
		uotRecvSlabPool.Put(slab)
	}()

	var msgs [uotRecvBatchSize]ipv6.Message
	for i := range msgs {
		msgs[i].Buffers = [][]byte{slab.bufs[i][:]}
	}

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

		count, err := br.ReadBatch(msgs[:], 0)
		if err != nil {
			if errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP) {
				r.udpToStreamSingle()
				return
			}
			return
		}
		if count <= 0 {
			continue
		}

		nowNs := time.Now().UnixNano()
		var valid [uotRecvBatchSize]validUDPReply
		validCount := 0

		// Hold r.mu ONLY for NAT validation (and periodic expiry sweep); keep
		// all UoT framing and payload copies lock-free outside the mutex.
		r.mu.Lock()
		for i := 0; i < count; i++ {
			n := msgs[i].N
			if n <= 0 {
				continue
			}
			ua, ok := msgs[i].Addr.(*net.UDPAddr)
			if !ok || ua == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(ua.IP)
			if !ok {
				continue
			}
			ap := netip.AddrPortFrom(addr.Unmap(), uint16(ua.Port))
			lastSeenNs, exists := r.natTable[ap]
			if exists && nowNs-lastSeenNs > timeoutNs {
				delete(r.natTable, ap)
				exists = false
			}
			if !exists {
				continue
			}
			valid[validCount] = validUDPReply{idx: i, n: n, ap: ap}
			validCount++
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

		if validCount == 0 {
			continue
		}

		out := slab.out[:protocol.FrameHeaderLen]
		for j := 0; j < validCount; j++ {
			item := valid[j]
			uAddr := item.ap.Addr()
			hdrLen := 21
			if uAddr.Is4() {
				hdrLen = 9
			}
			pktLen := hdrLen + item.n
			if len(out) > protocol.FrameHeaderLen && (len(out)-protocol.FrameHeaderLen)+pktLen > protocol.AlignedRelayPayloadLen {
				slab.out = out
				if err := writeUoTBatchOut(r.stream, pfWriter, out); err != nil {
					return
				}
				out = out[:protocol.FrameHeaderLen]
			}
			if uAddr.Is4() {
				ip4 := uAddr.As4()
				var hdr [9]byte
				hdr[0] = protocol.AtypIPv4
				copy(hdr[1:5], ip4[:])
				binary.BigEndian.PutUint16(hdr[5:7], item.ap.Port())
				binary.BigEndian.PutUint16(hdr[7:9], uint16(item.n))
				out = append(out, hdr[:]...)
			} else {
				ip16 := uAddr.As16()
				var hdr [21]byte
				hdr[0] = protocol.AtypIPv6
				copy(hdr[1:17], ip16[:])
				binary.BigEndian.PutUint16(hdr[17:19], item.ap.Port())
				binary.BigEndian.PutUint16(hdr[19:21], uint16(item.n))
				out = append(out, hdr[:]...)
			}
			out = append(out, slab.bufs[item.idx][:item.n]...)
		}

		slab.out = out
		if len(out) > protocol.FrameHeaderLen {
			if err := writeUoTBatchOut(r.stream, pfWriter, out); err != nil {
				return
			}
		}
	}
}
