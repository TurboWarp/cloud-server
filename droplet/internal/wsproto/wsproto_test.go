package wsproto

import (
	"bufio"
	"bytes"
	"compress/flate"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

func digits(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, 1))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('0' + r.IntN(10))
	}
	return b
}

func setMsg(name string, value []byte) []byte {
	return []byte(fmt.Sprintf(`{"method":"set","name":"☁ %s","value":"%s"}`, name, value))
}

func TestAcceptKey(t *testing.T) {
	// Example from RFC 6455.
	if got := AcceptKey("dGhlIHNhbXBsZSBub25jZQ=="); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatal(got)
	}
}

func TestSegments(t *testing.T) {
	for _, level := range []int{flate.HuffmanOnly, 1, 6} {
		d := NewDeflater(level)
		var parts [][]byte
		for i, n := range []int{0, 1, 5, 40, 300, 5000, 70000, 200000} {
			parts = append(parts, setMsg(fmt.Sprint("v", i), digits(n, uint64(i))))
		}
		rnd := make([]byte, 150000)
		r := rand.New(rand.NewPCG(9, 9))
		for i := range rnd {
			rnd[i] = byte(r.Uint32())
		}
		parts = append(parts, rnd, nil, []byte("x"))

		var segs [][]byte
		for _, p := range parts {
			s := d.AppendSegment(nil, p)
			if len(s) > MaxSegmentLen(len(p)) {
				t.Fatalf("level %d: segment for %d bytes is %d bytes, max %d", level, len(p), len(s), MaxSegmentLen(len(p)))
			}
			segs = append(segs, s)
			out, err := Inflate(nil, s, 1<<20, nil)
			if err != nil || !bytes.Equal(out, p) {
				t.Fatalf("level %d: single segment round trip failed: %v", level, err)
			}
			st := AppendStoredSegment(nil, p)
			out, err = Inflate(nil, st, 1<<20, nil)
			if err != nil || !bytes.Equal(out, p) {
				t.Fatalf("stored segment round trip failed: %v", err)
			}
		}
		for trial := 0; trial < 200; trial++ {
			var payload, want []byte
			k := 1 + r.IntN(6)
			for j := 0; j < k; j++ {
				i := r.IntN(len(parts))
				if j > 0 {
					payload = append(payload, SegmentJoinNewline...)
					want = append(want, '\n')
				}
				payload = append(payload, segs[i]...)
				want = append(want, parts[i]...)
			}
			out, err := Inflate(nil, payload, 4<<20, nil)
			if err != nil || !bytes.Equal(out, want) {
				t.Fatalf("level %d: joined round trip failed: %v", level, err)
			}
		}
	}
}

func TestInflateLimit(t *testing.T) {
	d := NewDeflater(1)
	src := bytes.Repeat([]byte("0"), 100000)
	seg := d.AppendSegment(nil, src)
	if _, err := Inflate(nil, seg, 100000, nil); err != nil {
		t.Fatal("exactly at limit should work:", err)
	}
	if _, err := Inflate(nil, seg, 99999, nil); err != ErrInflateTooBig {
		t.Fatal("expected too big, got", err)
	}
	if _, err := Inflate(nil, []byte{0xff, 0xff, 0xff}, 100, nil); err == nil {
		t.Fatal("expected error for garbage")
	}
	if out, err := Inflate(nil, seg, 1<<20, nil); err != nil || !bytes.Equal(out, src) {
		t.Fatal(err)
	}
}

func TestReaderRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	var wire []byte
	type msg struct {
		op      byte
		payload []byte
	}
	var want []msg
	for i := 0; i < 300; i++ {
		var n int
		switch r.IntN(4) {
		case 0:
			n = r.IntN(126)
		case 1:
			n = r.IntN(5000)
		case 2:
			n = r.IntN(100000)
		case 3:
			n = 0
		}
		p := digits(n, uint64(i))
		key := [4]byte{byte(r.Uint32()), byte(r.Uint32()), byte(r.Uint32()), byte(r.Uint32())}
		if r.IntN(3) == 0 && n > 0 {
			cut := r.IntN(n)
			wire = AppendMaskedFrame(wire, OpText, false, false, p[:cut], key)
			wire = AppendMaskedFrame(wire, OpPing, true, false, []byte("hi"), key)
			want = append(want, msg{OpPing, []byte("hi")})
			wire = AppendMaskedFrame(wire, OpContinuation, true, false, p[cut:], key)
		} else {
			wire = AppendMaskedFrame(wire, OpText, true, false, p, key)
		}
		want = append(want, msg{OpText, p})
	}
	rd := NewReader(bufio.NewReaderSize(iotestChunk{bytes.NewReader(wire), r}, 4096), 1<<20, true, false)
	for i, w := range want {
		f, err := rd.Next()
		if err != nil {
			t.Fatalf("msg %d: %v", i, err)
		}
		if f.Opcode != w.op || !bytes.Equal(f.Payload, w.payload) {
			t.Fatalf("msg %d: mismatch (op %d len %d, want op %d len %d)", i, f.Opcode, len(f.Payload), w.op, len(w.payload))
		}
	}
	if _, err := rd.Next(); err != io.EOF {
		t.Fatal("expected EOF, got", err)
	}
}

type iotestChunk struct {
	r   io.Reader
	rnd *rand.Rand
}

func (c iotestChunk) Read(p []byte) (int, error) {
	n := 1 + c.rnd.IntN(3000)
	if n > len(p) {
		n = len(p)
	}
	return c.r.Read(p[:n])
}

func TestReaderErrors(t *testing.T) {
	key := [4]byte{1, 2, 3, 4}
	cases := []struct {
		name string
		wire []byte
		code int
	}{
		{"unmasked", AppendFrame(nil, OpText, false, []byte("x")), CloseProtocolError},
		{"rsv1 without deflate", AppendMaskedFrame(nil, OpText, true, true, []byte("x"), key), CloseProtocolError},
		{"too big", AppendMaskedFrame(nil, OpText, true, false, make([]byte, 2000), key), CloseTooBig},
		{"too big fragmented", append(AppendMaskedFrame(nil, OpText, false, false, make([]byte, 600), key), AppendMaskedFrame(nil, OpContinuation, true, false, make([]byte, 600), key)...), CloseTooBig},
		{"continuation first", AppendMaskedFrame(nil, OpContinuation, true, false, []byte("x"), key), CloseProtocolError},
		{"fragmented ping", AppendMaskedFrame(nil, OpPing, false, false, []byte("x"), key), CloseProtocolError},
		{"long ping", AppendMaskedFrame(nil, OpPing, true, false, make([]byte, 126), key), CloseProtocolError},
		{"bad opcode", AppendMaskedFrame(nil, 0x3, true, false, nil, key), CloseProtocolError},
		{"bad control opcode", AppendMaskedFrame(nil, 0xB, true, false, nil, key), CloseProtocolError},
		{"rsv2", []byte{0x80 | 0x20 | OpText, 0x80, 0, 0, 0, 0}, CloseProtocolError},
		{"text during fragment", append(AppendMaskedFrame(nil, OpText, false, false, []byte("x"), key), AppendMaskedFrame(nil, OpText, true, false, []byte("x"), key)...), CloseProtocolError},
		{"huge 64 bit length", []byte{0x80 | OpText, 0x80 | 127, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}, CloseTooBig},
		{"64 bit length with the top bit set", []byte{0x80 | OpText, 0x80 | 127, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}, CloseTooBig},
		{"16 bit length on a ping", []byte{0x80 | OpPing, 0x80 | 126, 0, 5, 0, 0, 0, 0, 1, 2, 3, 4, 5}, CloseProtocolError},
		{"64 bit length on a ping", []byte{0x80 | OpPing, 0x80 | 127, 0, 0, 0, 0, 0, 0, 0, 5, 0, 0, 0, 0, 1, 2, 3, 4, 5}, CloseProtocolError},
	}
	for _, c := range cases {
		rd := NewReader(bufio.NewReader(bytes.NewReader(c.wire)), 1000, true, false)
		var err error
		for err == nil {
			_, err = rd.Next()
		}
		pe, ok := err.(*ProtocolError)
		if !ok || pe.Code != c.code {
			t.Errorf("%s: got %v, want code %d", c.name, err, c.code)
		}
	}
	for _, wire := range [][]byte{
		{0x80 | OpText, 0x80 | 126, 0, 5, 0, 0, 0, 0, 'h', 'e', 'l', 'l', 'o'},
		{0x80 | OpText, 0x80 | 127, 0, 0, 0, 0, 0, 0, 0, 5, 0, 0, 0, 0, 'h', 'e', 'l', 'l', 'o'},
	} {
		rd := NewReader(bufio.NewReader(bytes.NewReader(wire)), 1000, true, false)
		if f, err := rd.Next(); err != nil || string(f.Payload) != "hello" {
			t.Errorf("%x: got %q, %v", wire, f.Payload, err)
		}
	}
	wire := AppendMaskedFrame(nil, OpText, true, false, []byte("hello"), key)
	rd := NewReader(bufio.NewReader(bytes.NewReader(wire[:len(wire)-2])), 1000, true, false)
	if _, err := rd.Next(); err != io.ErrUnexpectedEOF {
		t.Errorf("truncated: got %v", err)
	}
}

func TestNegotiateDeflate(t *testing.T) {
	cases := []struct {
		offer string
		want  string
		ok    bool
	}{
		{"", "", false},
		{"permessage-deflate", DeflateResponse, true},
		{"permessage-deflate; client_max_window_bits", DeflateResponse, true},
		{"permessage-deflate; client_max_window_bits=10", DeflateResponse, true},
		{"permessage-deflate;client_no_context_takeover;server_no_context_takeover", DeflateResponse, true},
		{"x-webkit-deflate-frame", "", false},
		{"x-webkit-deflate-frame, permessage-deflate", DeflateResponse, true},
		{"permessage-deflate; server_max_window_bits=10", "", false},
		{"permessage-deflate; server_max_window_bits=10, permessage-deflate", DeflateResponse, true},
		{"permessage-deflate; server_max_window_bits=15", DeflateResponse + "; server_max_window_bits=15", true},
		{"permessage-deflate; mystery", "", false},
		{"permessage-deflate; client_max_window_bits=99", "", false},
		{"PerMessage-Deflate; Client_Max_Window_Bits", DeflateResponse, true},
	}
	for _, c := range cases {
		h := http.Header{}
		if c.offer != "" {
			h.Set("Sec-WebSocket-Extensions", c.offer)
		}
		got, ok := NegotiateDeflate(h)
		if got != c.want || ok != c.ok {
			t.Errorf("%q: got %q %v", c.offer, got, ok)
		}
	}
}

func TestCompressionRatios(t *testing.T) {
	if !testing.Verbose() {
		t.Skip()
	}
	for _, size := range []int{5, 20, 60, 150, 300, 1000, 10000} {
		var lines [][]byte
		for i := 0; i < 5; i++ {
			lines = append(lines, setMsg(fmt.Sprint("player", i), digits(size, uint64(i+size))))
		}
		raw := bytes.Join(lines, []byte("\n"))
		var sb strings.Builder
		fmt.Fprintf(&sb, "5 sets x %5d digits: raw %6d", size, len(raw))
		for _, level := range []int{flate.HuffmanOnly, 1, 6} {
			d := NewDeflater(level)
			whole := d.AppendSegment(nil, raw)
			var segd []byte
			for i, l := range lines {
				if i > 0 {
					segd = append(segd, SegmentJoinNewline...)
				}
				segd = d.AppendSegment(segd, l)
			}
			fmt.Fprintf(&sb, " | L%2d whole %6d segs %6d", level, len(whole), len(segd))
		}
		t.Log(sb.String())
	}
}

func BenchmarkSegment(b *testing.B) {
	for _, level := range []int{flate.HuffmanOnly, 1, 6} {
		for _, size := range []int{20, 300, 5000, 100000} {
			src := setMsg("player", digits(size, 1))
			b.Run(fmt.Sprintf("L%d/%d", level, size), func(b *testing.B) {
				d := NewDeflater(level)
				var dst []byte
				b.SetBytes(int64(len(src)))
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					dst = d.AppendSegment(dst[:0], src)
				}
			})
		}
	}
}

func BenchmarkInflate(b *testing.B) {
	for _, size := range []int{20, 300, 5000, 100000} {
		src := setMsg("player", digits(size, 1))
		seg := NewDeflater(1).AppendSegment(nil, src)
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			var dst []byte
			b.SetBytes(int64(len(src)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				dst, _ = Inflate(dst[:0], seg, 1<<20, nil)
			}
		})
	}
}

func TestReaderAllocatesAsDataArrives(t *testing.T) {
	const maxPayload = 1 << 20
	var key [4]byte
	whole := AppendMaskedFrame(nil, OpText, true, false, make([]byte, maxPayload), key)
	fragment := AppendMaskedFrame(nil, OpText, false, false, make([]byte, maxPayload), key)
	for i := 0; i < 64; i++ {
		r := NewReader(bufio.NewReader(bytes.NewReader(whole)), maxPayload, true, false)
		if _, err := r.Next(); err != nil {
			t.Fatal(err)
		}
		r.Release()
	}
	for _, frame := range [][]byte{whole, fragment} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		readers := make([]*Reader, 64)
		for i := range readers {
			r := NewReader(bufio.NewReaderSize(bytes.NewReader(frame[:1000]), 512), maxPayload, true, false)
			if _, err := r.Next(); err != io.ErrUnexpectedEOF {
				t.Fatal(err)
			}
			readers[i] = r
		}
		runtime.ReadMemStats(&after)
		if perReader := (after.TotalAlloc - before.TotalAlloc) / uint64(len(readers)); perReader > 2*payloadStep {
			t.Errorf("%d bytes allocated per connection", perReader)
		}
		for _, r := range readers {
			if held := cap(*r.frag); held > payloadStep {
				t.Fatalf("a connection that sent 1000 bytes holds a %d byte buffer", held)
			}
		}
		for _, r := range readers {
			r.Release()
		}
	}
}

func TestInflateBufferIsReused(t *testing.T) {
	msg := setMsg("big", digits(100000, 1))
	compressed := NewDeflater(flate.HuffmanOnly).AppendSegment(nil, msg)
	const runs = 200
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < runs; i++ {
		buf := GetBuffer(min(3*len(compressed), 1<<20))
		out, err := Inflate(*buf, compressed, 1<<20, nil)
		if err != nil || len(out) != len(msg) {
			t.Fatal(err)
		}
		*buf = out[:0]
		PutBuffer(buf)
	}
	runtime.ReadMemStats(&after)
	// The race detector makes sync.Pool drop some puts.
	if raceEnabled {
		return
	}
	if perMessage := (after.TotalAlloc - before.TotalAlloc) / runs; perMessage > 16*1024 {
		t.Errorf("%d bytes allocated per message", perMessage)
	}
}
