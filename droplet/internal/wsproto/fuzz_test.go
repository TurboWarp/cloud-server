package wsproto

import (
	"bufio"
	"bytes"
	"testing"
)

func FuzzReader(f *testing.F) {
	key := [4]byte{1, 2, 3, 4}
	f.Add(AppendMaskedFrame(nil, OpText, true, false, []byte(`{"method":"set"}`), key), true)
	f.Add(append(AppendMaskedFrame(nil, OpText, false, true, []byte("abc"), key), AppendMaskedFrame(nil, OpContinuation, true, false, []byte("def"), key)...), true)
	f.Add(AppendMaskedFrame(nil, OpPing, true, false, []byte("x"), key), false)
	f.Add([]byte{0x81, 0xfe, 0xff, 0xff, 1, 2, 3, 4}, true)
	f.Add([]byte{0x81, 0xff, 0, 0, 0, 0, 0, 1, 0, 0, 1, 2, 3, 4}, true)
	f.Fuzz(func(t *testing.T, data []byte, deflate bool) {
		const limit = 300
		r := NewReader(bufio.NewReaderSize(bytes.NewReader(data), 64), limit, true, deflate)
		defer r.Release()
		for i := 0; i < len(data)+2; i++ {
			fr, err := r.Next()
			if err != nil {
				return
			}
			if len(fr.Payload) > limit {
				t.Fatalf("payload of %d bytes exceeds limit", len(fr.Payload))
			}
			if fr.Deflated && !deflate {
				t.Fatal("deflated frame without deflate")
			}
		}
		t.Fatal("reader did not make progress")
	})
}

func FuzzInflate(f *testing.F) {
	d := NewDeflater(6)
	f.Add(d.AppendSegment(nil, []byte(`{"method":"set","name":"☁ x","value":"123123123123"}`)))
	f.Add(d.AppendSegment(nil, bytes.Repeat([]byte("0"), 5000)))
	f.Add([]byte{0x00})
	f.Add([]byte{0xff, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		const limit = 2000
		out, err := Inflate(nil, data, limit, nil)
		if err == nil && len(out) > limit {
			t.Fatalf("%d bytes of output exceeds limit", len(out))
		}
		if err != nil && len(out) != 0 {
			t.Fatal("output returned along with an error")
		}
	})
}

func FuzzSegmentRoundTrip(f *testing.F) {
	f.Add([]byte("hello"), []byte("world"))
	f.Add([]byte{}, bytes.Repeat([]byte("1234567890"), 100))
	deflaters := []*Deflater{NewDeflater(-2), NewDeflater(1), NewDeflater(6)}
	f.Fuzz(func(t *testing.T, a, b []byte) {
		for _, d := range deflaters {
			payload := d.AppendSegment(nil, a)
			payload = append(payload, SegmentJoinNewline...)
			payload = d.AppendSegment(payload, b)
			payload = append(payload, SegmentJoin...)
			payload = AppendStoredSegment(payload, a)
			want := append(append(append(append([]byte{}, a...), '\n'), b...), a...)
			got, err := Inflate(nil, payload, len(want), nil)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("round trip failed: %v", err)
			}
		}
	})
}
