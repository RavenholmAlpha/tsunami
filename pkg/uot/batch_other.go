//go:build !linux

package uot

import (
	"bufio"
	"net/netip"
	"time"
)

// streamToUDP reads UoT packets from the stream and sends them as UDP using a
// pooled 64 KiB buffered reader, zero-copy Peek parsing, and IP resolution cache.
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

	var domainScratch [258]byte
	var lastAP netip.AddrPort
	var lastTouchNs int64
	refreshStepNs := r.natRefreshStepNs()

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
		if complete {
			if r.resolve != nil {
				now := time.Now()
				var ap netip.AddrPort
				var ok bool
				if isIP {
					ap, ok = r.resolveIPCached(rawAP, now)
				} else {
					ap, ok = r.resolveDomainCached(domainTarget, now)
				}
				if ok {
					r.touchNAT(ap, now.UnixNano(), &lastAP, &lastTouchNs, refreshStepNs)
					_, _ = r.udpConn.WriteToUDPAddrPort(data, ap)
				}
			}
			_, _ = br.Discard(consumed)
			continue
		}

		// Slow path: packet straddles the 64 KiB bufio boundary.
		if fallbackBufp == nil {
			fallbackBufp = uotFallbackPayloadPool.Get().(*[]byte)
		}
		rawAP, domainTarget, isIP, data, err := readUoTPacket(br, *fallbackBufp, &domainScratch)
		if err != nil {
			return
		}
		if r.resolve == nil {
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
			continue
		}
		r.touchNAT(ap, now.UnixNano(), &lastAP, &lastTouchNs, refreshStepNs)
		_, _ = r.udpConn.WriteToUDPAddrPort(data, ap)
	}
}

func (r *Relay) udpToStream() {
	r.udpToStreamSingle()
}
