package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Frame represents a single session-layer frame.
//
// Wire format:
//
//	+----------+-------------------+-------------------+------+
//	| command  | streamId          | data length       | data |
//	+----------+-------------------+-------------------+------+
//	| uint8    | uint32 Big-Endian | uint16 Big-Endian | var  |
//	+----------+-------------------+-------------------+------+
//	       Total header overhead: 7 Bytes
type Frame struct {
	Command  Command
	StreamID uint32
	Data     []byte
}

var (
	ErrFrameTooLarge       = errors.New("tsunami: frame data exceeds maximum length")
	ErrInvalidFrame        = errors.New("tsunami: invalid frame")
	ErrStreamClosed        = errors.New("tsunami: stream closed")
	ErrSessionClosed       = errors.New("tsunami: session closed")
	ErrAuthFailed          = errors.New("tsunami: authentication failed")
	ErrAuthPaddingTooLarge = errors.New("tsunami: authentication padding exceeds maximum length")
	ErrVersionMismatch     = errors.New("tsunami: version mismatch")
	ErrStreamRejected      = errors.New("tsunami: stream rejected")
	ErrTooManyStreams      = errors.New("tsunami: too many concurrent streams")
	ErrStreamRecvOverflow  = errors.New("tsunami: stream receive buffer overflow")
)

// frameBufPool reuses frame encode buffers to reduce GC pressure under high throughput.
var frameBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, MaxFrameDataLen+FrameHeaderLen)
		return &buf
	},
}

// RelayBufPool provides MaxFrameDataLen-sized (65535 B) buffers for bidirectional
// relay copies so a full read maps to a single TSUNAMI PSH frame without an extra
// 1-byte tail frame.
var RelayBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, MaxFrameDataLen)
		return &buf
	},
}

// PreframedRelayBufPool provides [FrameHeaderLen + MaxFrameDataLen]-byte buffers
// so relay loops can read payload at offset FrameHeaderLen and write the 7-byte
// CmdPSH header in-place without a second 64 KiB copy.
var PreframedRelayBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, FrameHeaderLen+MaxFrameDataLen)
		return &buf
	},
}

// writeCoalesceBufPool provides buffers for WriteFrames coalescing.
var writeCoalesceBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, 128*1024)
		return &buf
	},
}

// AlignedRelayPayloadLen is the maximum single-frame payload whose wire length
// (FrameHeaderLen + AlignedRelayPayloadLen = 65536 = 4 * 16384) aligns cleanly
// to TLS 1.2/1.3 16 KiB records without emitting a 6-byte trailing runt record.
const AlignedRelayPayloadLen = 4*16384 - FrameHeaderLen

const (
	recvPoolSmallCap    = 4 * 1024
	recvPoolMediumCap   = 16 * 1024
	recvPoolMidLargeCap = 32 * 1024
	recvPoolLargeCap    = MaxFrameDataLen
	maxCoalescePool     = 512 * 1024
)

var (
	recvPoolSmall = sync.Pool{
		New: func() any {
			buf := make([]byte, recvPoolSmallCap)
			return &buf
		},
	}
	recvPoolMedium = sync.Pool{
		New: func() any {
			buf := make([]byte, recvPoolMediumCap)
			return &buf
		},
	}
	recvPoolMidLarge = sync.Pool{
		New: func() any {
			buf := make([]byte, recvPoolMidLargeCap)
			return &buf
		},
	}
	recvPoolLarge = sync.Pool{
		New: func() any {
			buf := make([]byte, recvPoolLargeCap)
			return &buf
		},
	}
)

func getRecvPayloadBuf(n int) (*[]byte, []byte) {
	var bufp *[]byte
	switch {
	case n <= recvPoolSmallCap:
		bufp = recvPoolSmall.Get().(*[]byte)
	case n <= recvPoolMediumCap:
		bufp = recvPoolMedium.Get().(*[]byte)
	case n <= recvPoolMidLargeCap:
		bufp = recvPoolMidLarge.Get().(*[]byte)
	default:
		bufp = recvPoolLarge.Get().(*[]byte)
	}
	return bufp, (*bufp)[:n]
}

func putRecvPayloadBuf(bufp *[]byte) {
	if bufp == nil {
		return
	}
	switch cap(*bufp) {
	case recvPoolSmallCap:
		*bufp = (*bufp)[:recvPoolSmallCap]
		recvPoolSmall.Put(bufp)
	case recvPoolMediumCap:
		*bufp = (*bufp)[:recvPoolMediumCap]
		recvPoolMedium.Put(bufp)
	case recvPoolMidLargeCap:
		*bufp = (*bufp)[:recvPoolMidLargeCap]
		recvPoolMidLarge.Put(bufp)
	case recvPoolLargeCap:
		*bufp = (*bufp)[:recvPoolLargeCap]
		recvPoolLarge.Put(bufp)
	}
}

// EncodeFrame writes a frame to the writer in TSUNAMI wire format.
// The data length MUST NOT exceed MaxFrameDataLen (65535).
func EncodeFrame(w io.Writer, f *Frame) error {
	if f == nil {
		return ErrInvalidFrame
	}
	dataLen := len(f.Data)
	if dataLen > MaxFrameDataLen {
		return ErrFrameTooLarge
	}

	if dataLen == 0 {
		// Header-only frame — use stack-allocated buffer, no pool needed
		var header [FrameHeaderLen]byte
		header[0] = byte(f.Command)
		binary.BigEndian.PutUint32(header[1:5], f.StreamID)
		binary.BigEndian.PutUint16(header[5:7], 0)
		_, err := w.Write(header[:])
		return err
	}

	// Data frame — use pooled buffer to avoid per-frame allocation
	poolBufp := frameBufPool.Get().(*[]byte)
	buf := (*poolBufp)[:FrameHeaderLen+dataLen]

	buf[0] = byte(f.Command)
	binary.BigEndian.PutUint32(buf[1:5], f.StreamID)
	binary.BigEndian.PutUint16(buf[5:7], uint16(dataLen))
	copy(buf[FrameHeaderLen:], f.Data)

	_, err := w.Write(buf)
	*poolBufp = (*poolBufp)[:MaxFrameDataLen+FrameHeaderLen]
	frameBufPool.Put(poolBufp)
	return err
}

// DecodeFrame reads a single frame from the reader.
func DecodeFrame(r io.Reader) (*Frame, error) {
	var header [FrameHeaderLen]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, fmt.Errorf("tsunami: read frame header: %w", err)
	}

	f := &Frame{
		Command:  Command(header[0]),
		StreamID: binary.BigEndian.Uint32(header[1:5]),
	}
	dataLen := int(binary.BigEndian.Uint16(header[5:7]))

	if dataLen > 0 {
		f.Data = make([]byte, dataLen)
		if _, err := io.ReadFull(r, f.Data); err != nil {
			return nil, fmt.Errorf("tsunami: read frame data: %w", err)
		}
	}

	return f, nil
}

// NewFrame creates a new Frame with the given command, stream ID, and optional data.
func NewFrame(cmd Command, streamID uint32, data []byte) *Frame {
	return &Frame{
		Command:  cmd,
		StreamID: streamID,
		Data:     data,
	}
}

// NewWasteFrame creates a cmdWaste padding frame with the specified number of zero bytes.
func NewWasteFrame(size int) *Frame {
	if size < 0 {
		size = 0
	}
	return &Frame{
		Command:  CmdWaste,
		StreamID: 0,
		Data:     make([]byte, size),
	}
}

// FrameWriter provides buffered frame writing with optional padding support.
type FrameWriter struct {
	w        io.Writer
	smallBuf [256]byte
}

// NewFrameWriter creates a new FrameWriter.
func NewFrameWriter(w io.Writer) *FrameWriter {
	return &FrameWriter{w: w}
}

// WriteFrame encodes and writes a single frame.
func (fw *FrameWriter) WriteFrame(f *Frame) error {
	if f == nil {
		return ErrInvalidFrame
	}
	dataLen := len(f.Data)
	if dataLen > MaxFrameDataLen {
		return ErrFrameTooLarge
	}
	if FrameHeaderLen+dataLen <= len(fw.smallBuf) {
		fw.smallBuf[0] = byte(f.Command)
		binary.BigEndian.PutUint32(fw.smallBuf[1:5], f.StreamID)
		binary.BigEndian.PutUint16(fw.smallBuf[5:7], uint16(dataLen))
		if dataLen > 0 {
			copy(fw.smallBuf[FrameHeaderLen:], f.Data)
		}
		_, err := fw.w.Write(fw.smallBuf[:FrameHeaderLen+dataLen])
		return err
	}
	return EncodeFrame(fw.w, f)
}

// WriteFrames writes multiple frames in a single buffer to minimize TLS records.
func (fw *FrameWriter) WriteFrames(frames []*Frame) error {
	totalLen := 0
	for _, f := range frames {
		if f == nil {
			return ErrInvalidFrame
		}
		if len(f.Data) > MaxFrameDataLen {
			return ErrFrameTooLarge
		}
		totalLen += FrameHeaderLen + len(f.Data)
	}
	if totalLen == 0 {
		return nil
	}
	if totalLen <= len(fw.smallBuf) {
		off := 0
		for _, f := range frames {
			fw.smallBuf[off] = byte(f.Command)
			binary.BigEndian.PutUint32(fw.smallBuf[off+1:off+5], f.StreamID)
			binary.BigEndian.PutUint16(fw.smallBuf[off+5:off+7], uint16(len(f.Data)))
			off += FrameHeaderLen
			if len(f.Data) > 0 {
				off += copy(fw.smallBuf[off:], f.Data)
			}
		}
		_, err := fw.w.Write(fw.smallBuf[:off])
		return err
	}

	bufp := writeCoalesceBufPool.Get().(*[]byte)
	buf := *bufp
	if cap(buf) < totalLen {
		buf = make([]byte, 0, totalLen)
	}
	buf = buf[:0]

	var header [FrameHeaderLen]byte
	for _, f := range frames {
		header[0] = byte(f.Command)
		binary.BigEndian.PutUint32(header[1:5], f.StreamID)
		binary.BigEndian.PutUint16(header[5:7], uint16(len(f.Data)))
		buf = append(buf, header[:]...)
		if len(f.Data) > 0 {
			buf = append(buf, f.Data...)
		}
	}

	_, err := fw.w.Write(buf)
	if cap(buf) <= maxCoalescePool {
		*bufp = buf[:0]
		writeCoalesceBufPool.Put(bufp)
	}
	return err
}

// FrameReader provides frame reading from a connection with a compact
// internal buffer and direct-into-pool bypass for large payloads.
type FrameReader struct {
	r         io.Reader
	buf       []byte
	rPos      int
	wPos      int
	rErr      error
	waste     []byte
	scratch   Frame
	headerBuf [FrameHeaderLen]byte
	ctrlBuf   [64]byte
}

// NewFrameReader creates a new FrameReader.
func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{r: r}
}

// NewBufferedFrameReader creates a FrameReader backed by a lightweight internal
// buffer of bufSize bytes so header+small-payload reads avoid double syscalls,
// while remaining payloads >= bufSize bypass directly into pooled receive slices.
func NewBufferedFrameReader(r io.Reader, bufSize int) *FrameReader {
	if bufSize <= 0 {
		return &FrameReader{r: r}
	}
	return &FrameReader{
		r:   r,
		buf: make([]byte, bufSize),
	}
}

func (fr *FrameReader) readExact(dst []byte) error {
	off := 0
	if fr.rPos < fr.wPos {
		n := copy(dst, fr.buf[fr.rPos:fr.wPos])
		fr.rPos += n
		if fr.rPos == fr.wPos {
			fr.rPos, fr.wPos = 0, 0
		}
		off = n
		if off == len(dst) {
			return nil
		}
	}
	if fr.rErr != nil {
		err := fr.rErr
		fr.rErr = nil
		if off > 0 && err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	// Direct-into-destination bypass: when our compact buffer is empty and the
	// caller wants at least a full buffer's worth of data (e.g. remaining 48 KiB
	// of a 64 KiB CmdPSH frame), read straight into dst without an extra memcpy.
	if len(fr.buf) == 0 || len(dst)-off >= len(fr.buf) {
		_, err := io.ReadFull(fr.r, dst[off:])
		if off > 0 && err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	for off < len(dst) {
		n, err := fr.r.Read(fr.buf)
		if n > 0 {
			copied := copy(dst[off:], fr.buf[:n])
			off += copied
			if copied < n {
				fr.rPos = copied
				fr.wPos = n
				if err != nil {
					fr.rErr = err
				}
				return nil
			}
			if off == len(dst) {
				if err != nil {
					fr.rErr = err
				}
				return nil
			}
		}
		if err != nil {
			if off > 0 && err == io.EOF {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
	return nil
}

func (fr *FrameReader) discardExact(rem int) error {
	if rem <= 0 {
		return nil
	}
	if fr.rPos < fr.wPos {
		avail := fr.wPos - fr.rPos
		if avail >= rem {
			fr.rPos += rem
			if fr.rPos == fr.wPos {
				fr.rPos, fr.wPos = 0, 0
			}
			return nil
		}
		rem -= avail
		fr.rPos, fr.wPos = 0, 0
	}
	if fr.rErr != nil {
		err := fr.rErr
		fr.rErr = nil
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	if len(fr.buf) > 0 {
		for rem > 0 {
			n, err := fr.r.Read(fr.buf)
			if n > 0 {
				if n >= rem {
					fr.rPos = rem
					fr.wPos = n
					if fr.rPos == fr.wPos {
						fr.rPos, fr.wPos = 0, 0
					}
					if err != nil {
						fr.rErr = err
					}
					return nil
				}
				rem -= n
			}
			if err != nil {
				if err == io.EOF {
					return io.ErrUnexpectedEOF
				}
				return err
			}
		}
		return nil
	}
	if len(fr.waste) == 0 {
		fr.waste = make([]byte, 4096)
	}
	for rem > 0 {
		chunk := rem
		if chunk > len(fr.waste) {
			chunk = len(fr.waste)
		}
		if _, err := io.ReadFull(fr.r, fr.waste[:chunk]); err != nil {
			return err
		}
		rem -= chunk
	}
	return nil
}

// ReadFrame reads and decodes the next frame.
func (fr *FrameReader) ReadFrame() (*Frame, error) {
	if err := fr.readExact(fr.headerBuf[:]); err != nil {
		return nil, fmt.Errorf("tsunami: read frame header: %w", err)
	}
	f := &Frame{
		Command:  Command(fr.headerBuf[0]),
		StreamID: binary.BigEndian.Uint32(fr.headerBuf[1:5]),
	}
	dataLen := int(binary.BigEndian.Uint16(fr.headerBuf[5:7]))
	if dataLen > 0 {
		f.Data = make([]byte, dataLen)
		if err := fr.readExact(f.Data); err != nil {
			return nil, fmt.Errorf("tsunami: read frame data: %w", err)
		}
	}
	return f, nil
}

func (fr *FrameReader) readFramePooled() (*Frame, *[]byte, error) {
	if err := fr.readExact(fr.headerBuf[:]); err != nil {
		return nil, nil, fmt.Errorf("tsunami: read frame header: %w", err)
	}

	cmd := Command(fr.headerBuf[0])
	streamID := binary.BigEndian.Uint32(fr.headerBuf[1:5])
	dataLen := int(binary.BigEndian.Uint16(fr.headerBuf[5:7]))

	if dataLen == 0 {
		fr.scratch = Frame{Command: cmd, StreamID: streamID}
		return &fr.scratch, nil, nil
	}

	if cmd == CmdWaste {
		if err := fr.discardExact(dataLen); err != nil {
			return nil, nil, fmt.Errorf("tsunami: read frame data: %w", err)
		}
		fr.scratch = Frame{Command: CmdWaste}
		return &fr.scratch, nil, nil
	}

	if cmd == CmdPSH {
		bufp, payload := getRecvPayloadBuf(dataLen)
		if err := fr.readExact(payload); err != nil {
			putRecvPayloadBuf(bufp)
			return nil, nil, fmt.Errorf("tsunami: read frame data: %w", err)
		}
		fr.scratch = Frame{Command: cmd, StreamID: streamID, Data: payload}
		return &fr.scratch, bufp, nil
	}

	if dataLen <= len(fr.ctrlBuf) {
		data := fr.ctrlBuf[:dataLen]
		if err := fr.readExact(data); err != nil {
			return nil, nil, fmt.Errorf("tsunami: read frame data: %w", err)
		}
		fr.scratch = Frame{Command: cmd, StreamID: streamID, Data: data}
		return &fr.scratch, nil, nil
	}

	data := make([]byte, dataLen)
	if err := fr.readExact(data); err != nil {
		return nil, nil, fmt.Errorf("tsunami: read frame data: %w", err)
	}
	fr.scratch = Frame{Command: cmd, StreamID: streamID, Data: data}
	return &fr.scratch, nil, nil
}
