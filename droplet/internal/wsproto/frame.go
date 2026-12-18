package wsproto

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
)

const (
	OpContinuation = 0x0
	OpText         = 0x1
	OpBinary       = 0x2
	OpClose        = 0x8
	OpPing         = 0x9
	OpPong         = 0xA
)

const (
	CloseProtocolError  = 1002
	CloseNoStatus       = 1005
	CloseInvalidPayload = 1007
	CloseTooBig         = 1009
	CloseInternalError  = 1011
)

type ProtocolError struct {
	Code   int
	Reason string
}

func (e *ProtocolError) Error() string {
	return fmt.Sprintf("websocket protocol error %d: %s", e.Code, e.Reason)
}

type Frame struct {
	Opcode byte
	// Only valid until the next call to Next.
	Payload  []byte
	Deflated bool
}

type Reader struct {
	br           *bufio.Reader
	MaxPayload   int
	ExpectMasked bool
	AllowDeflate bool

	pendingDiscard int
	lent           *[]byte
	fragmenting    bool
	fragOpcode     byte
	fragDeflated   bool
	frag           *[]byte
}

func NewReader(br *bufio.Reader, maxPayload int, expectMasked, allowDeflate bool) *Reader {
	return &Reader{br: br, MaxPayload: maxPayload, ExpectMasked: expectMasked, AllowDeflate: allowDeflate}
}

const payloadStep = 64 * 1024

type bufferPool struct {
	pool    sync.Pool
	maxKeep int
}

func (bp *bufferPool) get(n int) *[]byte {
	p, _ := bp.pool.Get().(*[]byte)
	if p == nil || cap(*p) < n {
		// Round up so the pool converges on a few sizes.
		c := payloadStep
		for c < n {
			c *= 2
		}
		b := make([]byte, 0, c)
		p = &b
	}
	*p = (*p)[:0]
	return p
}

func (bp *bufferPool) put(p *[]byte) {
	if cap(*p) <= bp.maxKeep {
		bp.pool.Put(p)
	}
}

// Keep only small buffers: they are taken before the payload arrives, so a
// peer sending just a header must not be able to pin a large one.
var readPool = bufferPool{maxKeep: payloadStep}

func (r *Reader) Release() {
	if r.lent != nil {
		readPool.put(r.lent)
		r.lent = nil
	}
	if r.frag != nil {
		readPool.put(r.frag)
		r.frag = nil
	}
}

func (r *Reader) Next() (Frame, error) {
	if r.lent != nil {
		readPool.put(r.lent)
		r.lent = nil
	}
	for {
		if r.pendingDiscard > 0 {
			if _, err := r.br.Discard(r.pendingDiscard); err != nil {
				return Frame{}, err
			}
			r.pendingDiscard = 0
		}

		hdr, err := r.br.Peek(2)
		if err != nil {
			return Frame{}, eofIsUnexpected(err, false)
		}
		b0, b1 := hdr[0], hdr[1]
		fin := b0&0x80 != 0
		rsv1 := b0&0x40 != 0
		opcode := b0 & 0x0f
		masked := b1&0x80 != 0
		length := uint64(b1 & 0x7f)

		if b0&0x30 != 0 {
			return Frame{}, &ProtocolError{CloseProtocolError, "RSV2 and RSV3 must be clear"}
		}
		if masked != r.ExpectMasked {
			return Frame{}, &ProtocolError{CloseProtocolError, "invalid MASK bit"}
		}

		hdrLen := 2
		switch length {
		case 126:
			hdrLen += 2
		case 127:
			hdrLen += 8
		}
		maskOff := hdrLen
		if masked {
			hdrLen += 4
		}
		hdr, err = r.br.Peek(hdrLen)
		if err != nil {
			return Frame{}, eofIsUnexpected(err, true)
		}
		// RFC 6455 requires minimal length encoding, but some clients always send a
		// 16-bit length, so only control frames (<= 125 bytes) are held to it.
		extended := length >= 126
		switch length {
		case 126:
			length = uint64(binary.BigEndian.Uint16(hdr[2:]))
		case 127:
			length = binary.BigEndian.Uint64(hdr[2:])
		}
		var key [4]byte
		if masked {
			copy(key[:], hdr[maskOff:])
		}
		r.br.Discard(hdrLen)

		isControl := opcode&0x8 != 0
		if isControl {
			if !fin {
				return Frame{}, &ProtocolError{CloseProtocolError, "fragmented control frame"}
			}
			if rsv1 {
				return Frame{}, &ProtocolError{CloseProtocolError, "RSV1 set on control frame"}
			}
			if extended {
				return Frame{}, &ProtocolError{CloseProtocolError, "control frame too long"}
			}
			if opcode != OpClose && opcode != OpPing && opcode != OpPong {
				return Frame{}, &ProtocolError{CloseProtocolError, "unknown opcode"}
			}
			// Needs br's buffer to hold 125 bytes.
			payload, err := r.br.Peek(int(length))
			if err != nil {
				return Frame{}, eofIsUnexpected(err, true)
			}
			r.pendingDiscard = int(length)
			if masked {
				maskBytes(key, payload)
			}
			return Frame{Opcode: opcode, Payload: payload}, nil
		}

		switch opcode {
		case OpText, OpBinary:
			if r.fragmenting {
				return Frame{}, &ProtocolError{CloseProtocolError, "expected continuation frame"}
			}
			if rsv1 && !r.AllowDeflate {
				return Frame{}, &ProtocolError{CloseProtocolError, "RSV1 set but compression was not negotiated"}
			}
		case OpContinuation:
			if !r.fragmenting {
				return Frame{}, &ProtocolError{CloseProtocolError, "unexpected continuation frame"}
			}
			if rsv1 {
				return Frame{}, &ProtocolError{CloseProtocolError, "RSV1 set on continuation frame"}
			}
		default:
			return Frame{}, &ProtocolError{CloseProtocolError, "unknown opcode"}
		}

		already := 0
		if r.fragmenting {
			already = len(*r.frag)
		}
		if length > uint64(r.MaxPayload) || uint64(already)+length > uint64(r.MaxPayload) {
			return Frame{}, &ProtocolError{CloseTooBig, "message too big"}
		}
		n := int(length)

		if fin && !r.fragmenting && n <= r.br.Size() {
			payload, err := r.br.Peek(n)
			if err != nil {
				return Frame{}, eofIsUnexpected(err, true)
			}
			r.pendingDiscard = n
			if masked {
				maskBytes(key, payload)
			}
			return Frame{Opcode: opcode, Payload: payload, Deflated: rsv1}, nil
		}

		if !r.fragmenting {
			r.fragmenting = true
			r.fragOpcode = opcode
			r.fragDeflated = rsv1
			r.frag = readPool.get(0)
		}
		// Grow only as data arrives, so a header alone can't force a big allocation.
		p := r.frag
		for end := already + n; len(*p) < end; {
			have := len(*p)
			next := min(end, have+payloadStep)
			if cap(*p) < next {
				np := readPool.get(next)
				*np = append(*np, *p...)
				readPool.put(p)
				p = np
				r.frag = p
			}
			*p = (*p)[:next]
			if _, err := io.ReadFull(r.br, (*p)[have:]); err != nil {
				return Frame{}, eofIsUnexpected(err, true)
			}
		}
		if masked {
			maskBytes(key, (*p)[already:])
		}
		if fin {
			r.fragmenting = false
			r.lent = p
			r.frag = nil
			return Frame{Opcode: r.fragOpcode, Payload: *p, Deflated: r.fragDeflated}, nil
		}
	}
}

func eofIsUnexpected(err error, midFrame bool) error {
	if err == io.EOF && midFrame {
		return io.ErrUnexpectedEOF
	}
	return err
}

func maskBytes(key [4]byte, b []byte) {
	if len(b) >= 16 {
		var k [8]byte
		for i := range k {
			k[i] = key[i&3]
		}
		k64 := binary.LittleEndian.Uint64(k[:])
		for len(b) >= 8 {
			binary.LittleEndian.PutUint64(b, binary.LittleEndian.Uint64(b)^k64)
			b = b[8:]
		}
	}
	for i := range b {
		b[i] ^= key[i&3]
	}
}

func AppendHeader(dst []byte, opcode byte, rsv1 bool, payloadLen int) []byte {
	b0 := 0x80 | opcode
	if rsv1 {
		b0 |= 0x40
	}
	switch {
	case payloadLen <= 125:
		return append(dst, b0, byte(payloadLen))
	case payloadLen <= 0xffff:
		return append(dst, b0, 126, byte(payloadLen>>8), byte(payloadLen))
	default:
		dst = append(dst, b0, 127)
		return binary.BigEndian.AppendUint64(dst, uint64(payloadLen))
	}
}

const MaxHeaderLen = 10

func AppendFrame(dst []byte, opcode byte, rsv1 bool, payload []byte) []byte {
	dst = AppendHeader(dst, opcode, rsv1, len(payload))
	return append(dst, payload...)
}

func AppendMaskedFrame(dst []byte, opcode byte, fin, rsv1 bool, payload []byte, key [4]byte) []byte {
	b0 := opcode
	if fin {
		b0 |= 0x80
	}
	if rsv1 {
		b0 |= 0x40
	}
	n := len(payload)
	switch {
	case n <= 125:
		dst = append(dst, b0, 0x80|byte(n))
	case n <= 0xffff:
		dst = append(dst, b0, 0x80|126, byte(n>>8), byte(n))
	default:
		dst = append(dst, b0, 0x80|127)
		dst = binary.BigEndian.AppendUint64(dst, uint64(n))
	}
	dst = append(dst, key[:]...)
	start := len(dst)
	dst = append(dst, payload...)
	maskBytes(key, dst[start:])
	return dst
}

func AppendClosePayload(dst []byte, code int, reason string) []byte {
	if code == CloseNoStatus {
		return dst
	}
	dst = append(dst, byte(code>>8), byte(code))
	if len(reason) > 123 {
		reason = reason[:123]
	}
	return append(dst, reason...)
}

func ParseClosePayload(p []byte) (code int, reason []byte, ok bool) {
	if len(p) == 0 {
		return CloseNoStatus, nil, true
	}
	if len(p) == 1 {
		return 0, nil, false
	}
	code = int(binary.BigEndian.Uint16(p))
	return code, p[2:], ValidReceivedCloseCode(code)
}

func ValidReceivedCloseCode(code int) bool {
	switch {
	case code >= 1000 && code <= 1014:
		return code != 1004 && code != 1005 && code != 1006
	case code >= 3000 && code <= 4999:
		return true
	}
	return false
}
