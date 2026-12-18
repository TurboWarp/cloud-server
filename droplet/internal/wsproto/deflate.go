package wsproto

import (
	"bytes"
	"compress/flate"
	"errors"
	"io"
	"sync"
)

// A segment is DEFLATE output from a fresh compressor, sync-flushed, minus the
// trailing 00 00 ff ff. It ends on a byte boundary inside an empty stored block
// header, which a joiner completes, so segments can be concatenated.
var (
	SegmentJoin        = []byte{0x00, 0x00, 0xff, 0xff}
	SegmentJoinNewline = []byte{0x01, 0x00, 0xfe, 0xff, '\n'}
)

const StoredSegmentOverhead = 5

func MaxSegmentLen(n int) int {
	blocks := (n + 65534) / 65535
	if blocks == 0 {
		blocks = 1
	}
	return n + blocks*StoredSegmentOverhead + 1
}

type Deflater struct {
	w   *flate.Writer
	out sliceWriter
}

type sliceWriter struct{ b []byte }

func (s *sliceWriter) Write(p []byte) (int, error) {
	s.b = append(s.b, p...)
	return len(p), nil
}

func NewDeflater(level int) *Deflater {
	d := &Deflater{}
	w, err := flate.NewWriter(&d.out, level)
	if err != nil {
		panic(err)
	}
	d.w = w
	return d
}

func (d *Deflater) AppendSegment(dst, src []byte) []byte {
	start := len(dst)
	d.out.b = dst
	d.w.Reset(&d.out)
	d.w.Write(src)
	d.w.Flush()
	dst = d.out.b
	d.out.b = nil

	n := len(dst) - start
	if n >= 4 && bytes.Equal(dst[len(dst)-4:], SegmentJoin) && n-4 < MaxSegmentLen(len(src)) {
		return dst[:len(dst)-4]
	}
	return AppendStoredSegment(dst[:start], src)
}

func AppendStoredSegment(dst, src []byte) []byte {
	for len(src) > 0 {
		n := min(len(src), 65535)
		// BFINAL=0, BTYPE=00, padding; LEN; NLEN
		dst = append(dst, 0x00, byte(n), byte(n>>8), ^byte(n), ^byte(n>>8))
		dst = append(dst, src[:n]...)
		src = src[n:]
	}
	return append(dst, 0x00)
}

var ErrInflateTooBig = errors.New("inflated message too big")

// The stripped sync marker, then an empty final block so the inflater hits EOF.
var inflateTail = []byte{0x00, 0x00, 0xff, 0xff, 0x01, 0x00, 0x00, 0xff, 0xff}

type tailReader struct {
	src  []byte
	tail []byte
}

func (t *tailReader) Read(p []byte) (int, error) {
	if len(t.src) > 0 {
		n := copy(p, t.src)
		t.src = t.src[n:]
		return n, nil
	}
	if len(t.tail) > 0 {
		n := copy(p, t.tail)
		t.tail = t.tail[n:]
		return n, nil
	}
	return 0, io.EOF
}

// ReadByte stops compress/flate from wrapping this in a bufio.Reader.
func (t *tailReader) ReadByte() (byte, error) {
	if len(t.src) > 0 {
		b := t.src[0]
		t.src = t.src[1:]
		return b, nil
	}
	if len(t.tail) > 0 {
		b := t.tail[0]
		t.tail = t.tail[1:]
		return b, nil
	}
	return 0, io.EOF
}

type inflater struct {
	fr  io.ReadCloser
	src tailReader
}

var inflaterPool = sync.Pool{New: func() any {
	i := &inflater{}
	i.fr = flate.NewReader(&i.src)
	return i
}}

func Inflate(dst, src []byte, max int, dict []byte) ([]byte, error) {
	inf := inflaterPool.Get().(*inflater)
	defer func() {
		inf.src = tailReader{}
		inflaterPool.Put(inf)
	}()
	inf.src = tailReader{src: src, tail: inflateTail}
	if err := inf.fr.(flate.Resetter).Reset(&inf.src, dict); err != nil {
		return dst, err
	}
	start := len(dst)
	for {
		if len(dst) == cap(dst) {
			dst = append(dst, 0)[:len(dst)]
		}
		room := cap(dst) - len(dst)
		// Allow one byte past max to tell "at the limit" from "over it".
		if over := max + 1 - (len(dst) - start); room > over {
			room = over
		}
		n, err := inf.fr.Read(dst[len(dst) : len(dst)+room])
		dst = dst[:len(dst)+n]
		if len(dst)-start > max {
			return dst[:start], ErrInflateTooBig
		}
		if err == io.EOF {
			return dst, nil
		}
		if err != nil {
			return dst[:start], err
		}
	}
}

var scratchPool = bufferPool{maxKeep: 4 * 1024 * 1024}

// Don't hold the buffer while waiting for the peer.
func GetBuffer(capacity int) *[]byte { return scratchPool.get(capacity) }

func PutBuffer(p *[]byte) { scratchPool.put(p) }
