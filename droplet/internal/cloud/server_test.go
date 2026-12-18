package cloud

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"droplet/internal/wsclient"
	"droplet/internal/wsproto"
)

const chromeOffer = "permessage-deflate; client_max_window_bits"

type testServer struct {
	*Server
	t    *testing.T
	http *httptest.Server
	addr string
}

func newTestServer(t *testing.T, cfg Config) *testServer {
	t.Helper()
	if cfg.FlushInterval == 0 {
		cfg.FlushInterval = 30 * time.Millisecond
	}
	if cfg.FlushTick == 0 {
		cfg.FlushTick = 2 * time.Millisecond
	}
	if cfg.Logger == nil && os.Getenv("TEST_LOG") != "" {
		cfg.Logger = NewLogger(os.Stderr, LevelDebug)
	}
	s := NewServer(cfg)
	hs := httptest.NewServer(s)
	t.Cleanup(func() {
		hs.CloseClientConnections()
		hs.Close()
		s.Close()
	})
	return &testServer{Server: s, t: t, http: hs, addr: strings.TrimPrefix(hs.URL, "http://")}
}

type testClient struct {
	*wsclient.Client
	t                *testing.T
	name             string
	autoPong         bool
	deflatedMessages int
}

func (ts *testServer) dialOpt(name string, opt wsclient.Options) *testClient {
	ts.t.Helper()
	if opt.Header == nil {
		opt.Header = http.Header{"User-Agent": {"droplet-test"}}
	}
	c, err := wsclient.Dial(ts.addr, opt)
	if err != nil {
		ts.t.Fatalf("%s: dial: %v", name, err)
	}
	ts.t.Cleanup(func() { c.Conn.Close() })
	return &testClient{Client: c, t: ts.t, name: name, autoPong: true}
}

func (ts *testServer) dial(name string) *testClient {
	ts.t.Helper()
	return ts.dialOpt(name, wsclient.Options{})
}

func (ts *testServer) join(name, room string) *testClient {
	ts.t.Helper()
	c := ts.dial(name)
	c.handshake(room)
	return c
}

func (ts *testServer) joinDeflate(name, room string) *testClient {
	ts.t.Helper()
	c := ts.dialOpt(name, wsclient.Options{Extensions: chromeOffer})
	if !c.Deflate {
		ts.t.Fatalf("%s: deflate was not negotiated", name)
	}
	c.handshake(room)
	return c
}

func (c *testClient) send(s string) {
	c.t.Helper()
	if err := c.SendText(s); err != nil {
		c.t.Fatalf("%s: send: %v", c.name, err)
	}
}

func (c *testClient) handshake(room string) {
	c.t.Helper()
	c.send(fmt.Sprintf(`{"method":"handshake","project_id":%q,"user":"%s"}`, room, c.name))
}

func setMsg(name, value string) string {
	return `{"method":"set","name":"☁ ` + name + `","value":"` + value + `"}`
}

func (c *testClient) set(name, value string) {
	c.t.Helper()
	c.send(`{"method":"set","user":"` + c.name + `","project_id":"1","name":"☁ ` + name + `","value":"` + value + `"}` + "\n")
}

func (c *testClient) next(timeout time.Duration) (wsclient.Message, error) {
	c.Conn.SetReadDeadline(time.Now().Add(timeout))
	for {
		m, err := c.Read()
		if err != nil {
			return m, err
		}
		switch m.Opcode {
		case wsproto.OpPing:
			if c.autoPong {
				c.Pong(m.Payload)
			}
			continue
		case wsproto.OpPong:
			continue
		}
		if m.Deflated {
			c.deflatedMessages++
		}
		return m, nil
	}
}

func (c *testClient) expect(want string) {
	c.t.Helper()
	m, err := c.next(5 * time.Second)
	if err != nil {
		c.t.Fatalf("%s: expected %.200q, got error %v", c.name, want, err)
	}
	if m.Opcode != wsproto.OpText || string(m.Payload) != want {
		c.t.Fatalf("%s: expected %.200q, got opcode %d code %d %.200q", c.name, want, m.Opcode, m.CloseCode, m.Payload)
	}
}

func (c *testClient) expectClose(code int) {
	c.t.Helper()
	m, err := c.next(5 * time.Second)
	if err != nil {
		c.t.Fatalf("%s: expected close %d, got error %v", c.name, code, err)
	}
	if m.Opcode != wsproto.OpClose || m.CloseCode != code {
		c.t.Fatalf("%s: expected close %d, got opcode %d code %d %.200q", c.name, code, m.Opcode, m.CloseCode, m.Payload)
	}
	c.Close(code)
	if _, err := c.next(5 * time.Second); err == nil || isTimeout(err) {
		c.t.Fatalf("%s: connection was not dropped after close handshake: %v", c.name, err)
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (c *testClient) expectNothing(d time.Duration) {
	c.t.Helper()
	m, err := c.next(d)
	if err == nil {
		c.t.Fatalf("%s: expected nothing, got opcode %d code %d %.200q", c.name, m.Opcode, m.CloseCode, m.Payload)
	}
	if !isTimeout(err) {
		c.t.Fatalf("%s: expected nothing, got error %v", c.name, err)
	}
}

var syncCounter int

func syncVia(sender, watcher *testClient) {
	sender.t.Helper()
	syncCounter++
	v := strconv.Itoa(syncCounter)
	sender.set("sync marker", v)
	want := setMsg("sync marker", v)
	for {
		m, err := watcher.next(5 * time.Second)
		if err != nil {
			sender.t.Fatalf("sync: %v", err)
		}
		lines := strings.Split(string(m.Payload), "\n")
		if lines[len(lines)-1] == want {
			return
		}
	}
}

const quiet = 150 * time.Millisecond

func TestBasicSync(t *testing.T) {
	ts := newTestServer(t, Config{})
	a := ts.join("a", "room1")
	b := ts.join("b", "room1")
	other := ts.join("other", "room2")
	// Wait for b's handshake to be processed so the set is definitely seen.
	b.set("warmup", "0")
	a.expect(setMsg("warmup", "0"))

	a.set("x", "123")
	b.expect(setMsg("x", "123"))
	b.set("x", "456")
	a.expect(setMsg("x", "456"))
	a.expectNothing(quiet)
	b.expectNothing(quiet)
	other.expectNothing(0)

	c := ts.join("c", "room1")
	c.expect(setMsg("warmup", "0") + "\n" + setMsg("x", "456"))
	c.expectNothing(quiet)

	c.send(`{"method":"create","name":"☁ y","value":"7"}`)
	a.expect(setMsg("y", "7"))
	b.expect(setMsg("y", "7"))
	c.send(`{"method":"delete","name":"☁ y"}`)
	c.send(`{"method":"rename","name":"☁ y","new_name":"☁ z"}`)
	c.send(`{"method":"delete"}`)
	c.set("y", "8")
	a.expect(setMsg("y", "8"))

	if n := ts.Clients(); n != 4 {
		t.Errorf("Clients() = %d", n)
	}
}

func TestValueEncoding(t *testing.T) {
	ts := newTestServer(t, Config{})
	a := ts.join("a", "1")
	b := ts.join("b", "1")
	for _, c := range []struct{ in, out string }{
		{`"00.50"`, `"00.50"`}, {`1.0`, `1`}, {`1e2`, `100`}, {`-0`, `0`}, {`""`, `""`}, {`"-"`, ``}, {`"abc"`, ``},
		{`null`, ``}, {`1e999`, ``}, {`"1"`, `"1"`}, {`0.1`, `0.1`}, {`123456789012345678901234567890`, `1.2345678901234568e+29`},
		{`"` + strings.Repeat("9", 100000) + `"`, `"` + strings.Repeat("9", 100000) + `"`},
		{`"` + strings.Repeat("9", 100001) + `"`, ``},
	} {
		a.send(`{"method":"set","name":"☁ v","value":` + c.in + `}`)
		a.send(`{"method":"set","name":"☁ end","value":"1"}`)
		want := `{"method":"set","name":"☁ end","value":"1"}`
		if c.out != "" {
			want = `{"method":"set","name":"☁ v","value":` + c.out + "}\n" + want
		}
		// The two sets may or may not land in the same flush.
		var got []string
		for len(strings.Join(got, "\n")) < len(want) {
			m, err := b.next(5 * time.Second)
			if err != nil {
				t.Fatalf("%.40s: %v", c.in, err)
			}
			got = append(got, string(m.Payload))
		}
		if strings.Join(got, "\n") != want {
			t.Fatalf("%.40s: got %.200q", c.in, got)
		}
	}
	a.send(`{"method":"set","name":"☁ v"}`)
	a.send(`{"method":"set","name":"☁ \"quoted\" \\ \n é 😀","value":"1"}`)
	b.expect(`{"method":"set","name":"☁ \"quoted\" \\ \n é 😀","value":"1"}`)
	a.send(`{"method":"set","name":":cloud: x","value":"1"}`)
	b.expect(`{"method":"set","name":":cloud: x","value":"1"}`)
}

func TestCoalescingAndOrder(t *testing.T) {
	ts := newTestServer(t, Config{FlushInterval: 500 * time.Millisecond})
	a := ts.join("a", "1")
	b := ts.join("b", "1")
	b.set("first", "0")
	a.expect(setMsg("first", "0"))
	b.expectNothing(0)

	start := time.Now()
	for i := 0; i < 50; i++ {
		a.set("x", strconv.Itoa(i))
		a.set("y", strconv.Itoa(i))
	}
	a.set("x", "final")
	a.set("first", "1")
	m, err := b.next(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Errorf("flushed after %v, before the interval had passed", elapsed)
	}
	// "final" is not a valid value, so x stays at 49.
	want := setMsg("y", "49") + "\n" + setMsg("x", "49") + "\n" + setMsg("first", "1")
	want = strings.Replace(want, setMsg("y", "49")+"\n"+setMsg("x", "49"), setMsg("x", "49")+"\n"+setMsg("y", "49"), 1)
	if string(m.Payload) != want {
		t.Fatalf("got %q", m.Payload)
	}
	b.expectNothing(quiet)
	a.expectNothing(0)

	time.Sleep(600 * time.Millisecond)
	start = time.Now()
	a.set("x", "1")
	b.expect(setMsg("x", "1"))
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Errorf("update to a quiet room took %v", elapsed)
	}
}

func TestWritersDoNotGetTheirOwnUpdates(t *testing.T) {
	ts := newTestServer(t, Config{FlushInterval: 500 * time.Millisecond})
	a := ts.join("a", "1")
	b := ts.join("b", "1")
	c := ts.joinDeflate("c", "1")
	// Get all three handshakes processed, and start a fresh interval.
	c.set("go", "1")
	a.expect(setMsg("go", "1"))
	b.expect(setMsg("go", "1"))

	a.set("ax", "1")
	ts.waitValue("1", "ax", "1")
	b.set("bx", "2")
	ts.waitValue("1", "bx", "2")
	a.set("shared", "3")
	ts.waitValue("1", "shared", "3")
	b.set("shared", "4")

	a.expect(setMsg("bx", "2") + "\n" + setMsg("shared", "4"))
	b.expect(setMsg("ax", "1"))
	c.expect(setMsg("ax", "1") + "\n" + setMsg("bx", "2") + "\n" + setMsg("shared", "4"))
	a.expectNothing(quiet)
	b.expectNothing(0)
	c.expectNothing(0)
}

func (ts *testServer) waitValue(room, name, value string) {
	ts.t.Helper()
	waitFor(ts.t, func() bool {
		v, ok := ts.VariableValue(room, "☁ "+name)
		return ok && v == value
	})
}

func expectCloseAfter(t *testing.T, ts *testServer, code int, msgs ...string) {
	t.Helper()
	c := ts.dial("errclient")
	for _, m := range msgs {
		c.send(m)
	}
	for {
		m, err := c.next(5 * time.Second)
		if err != nil {
			t.Fatalf("after %.100q: expected close %d, got %v", msgs, code, err)
		}
		if m.Opcode == wsproto.OpClose {
			if m.CloseCode != code {
				t.Fatalf("after %.100q: expected close %d, got %d", msgs, code, m.CloseCode)
			}
			return
		}
	}
}

func TestProtocolErrors(t *testing.T) {
	ts := newTestServer(t, Config{})
	hs := `{"method":"handshake","project_id":"errors","user":"errclient"}`
	long := strings.Repeat("e", 1100)
	for _, c := range []struct {
		code int
		msgs []string
	}{
		{4000, []string{`not json`}},
		{4000, []string{``}},
		{4000, []string{"\n"}},
		{4000, []string{`[]`}},
		{4000, []string{`null`}},
		{4000, []string{`{}`}},
		{4000, []string{`{"method":5}`}},
		{4000, []string{`{"method":null}`}},
		{4000, []string{`{"method":"bogus"}`}},
		{4000, []string{`{"Method":"handshake","project_id":"1","user":"a"}`}},
		{4000, []string{setMsg("x", "1")}},
		{4000, []string{`{"method":"create","name":"☁ x","value":"1"}`}},
		{4000, []string{hs, hs}},
		{4004, []string{`{"method":"handshake","user":"errclient"}`}},
		{4004, []string{`{"method":"handshake","project_id":null,"user":"errclient"}`}},
		{4004, []string{`{"method":"handshake","project_id":{},"user":"errclient"}`}},
		{4004, []string{`{"method":"handshake","project_id":true,"user":"errclient"}`}},
		{4000, []string{hs, `{"method":"set","name":"x","value":"1"}`}},
		{4000, []string{hs, `{"method":"set","name":"☁ ","value":"1"}`}},
		{4000, []string{hs, `{"method":"set","name":5,"value":"1"}`}},
		{4000, []string{hs, `{"method":"set","value":"1"}`}},
		{4000, []string{hs, `{"method":"set","name":"☁ ` + long + `","value":"1"}`}},
		{4000, []string{hs, setMsg("ok", "1") + "\n" + `{"method":"bogus"}`}},
		{4002, []string{`{"method":"handshake","project_id":"1"}`}},
		{4002, []string{`{"method":"handshake","project_id":"1","user":""}`}},
		{4002, []string{`{"method":"handshake","project_id":"1","user":5}`}},
		{4002, []string{`{"method":"handshake","project_id":"1","user":"has space"}`}},
		{4002, []string{`{"method":"handshake","project_id":"1","user":"123456789012345678901"}`}},
		{4004, []string{`{"method":"handshake","project_id":"","user":"a"}`}},
		{4004, []string{`{"method":"handshake","project_id":"` + strings.Repeat("1", 1000) + `","user":"a"}`}},
		{4004, []string{`{"method":"handshake","project_id":[],"user":"a"}`}},
		{4004, []string{`{"method":"handshake","project_id":"","user":""}`}},
	} {
		expectCloseAfter(t, ts, c.code, c.msgs...)
	}

	a := ts.join("a", "fine")
	b := ts.join("b", "fine")
	a.send(`{"method":"set","name":"☁ x","value":"bad value"}`)
	a.send(`{"method":"set","name":"☁ x","value":{}}`)
	a.WriteFrame(wsproto.OpBinary, true, false, []byte{1, 2, 3})
	a.send(`{"method":"delete","name":"does not exist"}`)
	a.send("  " + setMsg("x", "1") + "  \n\n")
	b.expect(setMsg("x", "1"))
	n1 := ts.dial("n1")
	n1.send(`{"method":"handshake","project_id":123,"user":"n1"}`)
	n2 := ts.join("n2", "123")
	n2.set("x", "5")
	n1.expect(setMsg("x", "5"))
	multi := ts.dial("multi")
	multi.send(`{"method":"handshake","project_id":"fine","user":"multi"}` + "\n" + setMsg("m1", "1") + "\n" + setMsg("m2", "2") + "\n")
	multi.expect(setMsg("x", "1"))
	a.expect(setMsg("m1", "1") + "\n" + setMsg("m2", "2"))
}

func TestLimits(t *testing.T) {
	ts := newTestServer(t, Config{MaxRooms: 3, MaxClientsPerRoom: 2, MaxVariablesPerRoom: 4})
	a := ts.join("a", "r1")
	b := ts.join("b", "r1")
	a.set("v0", "0")
	b.expect(setMsg("v0", "0"))

	c := ts.join("c", "r1")
	c.expectClose(4003)
	for i := 1; i < 4; i++ {
		a.set("v"+strconv.Itoa(i), "1")
	}
	a.set("v0", "2")
	a.set("v4", "1")
	for {
		m, err := b.next(5 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(string(m.Payload), setMsg("v4", "1")) {
			break
		}
	}
	b.leave()
	waitFor(t, func() bool { r, _ := ts.Room("r1"); return r.Clients == 1 })
	d := ts.join("d", "r1")
	d.expect(setMsg("v2", "1") + "\n" + setMsg("v3", "1") + "\n" + setMsg("v0", "2") + "\n" + setMsg("v4", "1"))
	if n := ts.metrics.evicted.Load(); n != 1 {
		t.Fatalf("%d evicted", n)
	}
	a.set("v1", "3")
	d.expect(setMsg("v1", "3"))

	e := ts.join("e", "r2")
	f := ts.join("f", "r3")
	g := ts.join("g", "r4")
	g.expectClose(4003)
	e.set("keep", "1")
	e.Close(1000)
	e.next(time.Second)
	h := ts.join("h", "r5")
	h.expectClose(4003)
	i := ts.join("i", "r2")
	i.expect(setMsg("keep", "1"))
	i.set("x", "1")
	i.expectNothing(quiet)
	f.expectNothing(0)
}

func TestEvictedBeforeFlush(t *testing.T) {
	ts := newTestServer(t, Config{MaxVariablesPerRoom: 2, FlushInterval: time.Second})
	a := ts.join("a", "r")
	b := ts.join("b", "r")
	a.set("x", "1")
	b.expect(setMsg("x", "1"))
	a.send(setMsg("x", "2") + "\n" + setMsg("y", "1") + "\n" + setMsg("z", "1"))
	b.expect(setMsg("x", "2") + "\n" + setMsg("y", "1") + "\n" + setMsg("z", "1"))
	ts.join("c", "r").expect(setMsg("y", "1") + "\n" + setMsg("z", "1"))
	if n := ts.metrics.evicted.Load(); n != 1 {
		t.Fatalf("%d evicted", n)
	}
}

func TestMaxPayload(t *testing.T) {
	ts := newTestServer(t, Config{})
	a := ts.join("a", "1")
	// The server may hang up before we finish writing, so ignore write errors.
	a.SendText(`{"method":"set","name":"☁ x","value":"` + strings.Repeat("1", MaxPayload) + `"}`)
	a.expectCloseNoAck(wsproto.CloseTooBig)

	b := ts.joinDeflate("b", "1")
	b.SendBytes([]byte(`{"method":"set","name":"☁ x","value":"`+strings.Repeat("1", MaxPayload)+`"}`), true)
	b.expectCloseNoAck(wsproto.CloseTooBig)

	c := ts.joinDeflate("c", "1")
	c.WriteFrame(wsproto.OpText, true, true, []byte{0xff, 0xff, 0xff, 0xff, 0xff})
	c.expectCloseNoAck(wsproto.CloseInvalidPayload)

	d := ts.join("d", "1")
	d.WriteFrame(wsproto.OpText, true, false, []byte("{\"method\":\"\xff\"}"))
	d.expectCloseNoAck(wsproto.CloseInvalidPayload)

	e := ts.join("e", "1")
	e.WriteFrame(wsproto.OpText, true, true, []byte("x"))
	e.expectCloseNoAck(wsproto.CloseProtocolError)

	f := ts.join("f", "1")
	f.WriteRaw(wsproto.AppendFrame(nil, wsproto.OpText, false, []byte("{}")))
	f.expectCloseNoAck(wsproto.CloseProtocolError)
}

func (c *testClient) expectCloseNoAck(code int) {
	c.t.Helper()
	m, err := c.next(5 * time.Second)
	if err != nil {
		c.t.Fatalf("%s: expected close %d, got error %v", c.name, code, err)
	}
	if m.Opcode != wsproto.OpClose || m.CloseCode != code {
		c.t.Fatalf("%s: expected close %d, got opcode %d code %d %.200q", c.name, code, m.Opcode, m.CloseCode, m.Payload)
	}
}

func TestRefusedConnections(t *testing.T) {
	ts := newTestServer(t, Config{})
	c := ts.dialOpt("no-ua", wsclient.Options{Header: http.Header{"Origin": {"https://example.com"}}})
	c.expect(noUserAgentMessage)
	c.expectClose(4006)

	c = ts.dialOpt("cookie", wsclient.Options{Header: http.Header{"User-Agent": {"x"}, "Cookie": {"scratchsessionsid=abc; other=1"}}})
	c.expect(insecureMessage)
	c.expectClose(4005)

	c = ts.dialOpt("cookie2", wsclient.Options{Header: http.Header{"User-Agent": {"x"}, "Cookie": {"other=1; scratchsessionsid=abc"}}})
	c.handshake("1")
	c.expectNothing(quiet)

	if n := ts.Clients(); n != 1 {
		t.Errorf("refused connections should not count as clients: %d", n)
	}
	ts2 := newTestServer(t, Config{CloseTimeout: 100 * time.Millisecond})
	c = ts2.dialOpt("no-ua", wsclient.Options{Header: http.Header{}})
	c.expect(noUserAgentMessage)
	c.expectCloseNoAck(4006)
	if _, err := c.next(2 * time.Second); err == nil || isTimeout(err) {
		t.Fatalf("connection was not dropped: %v", err)
	}

	var log syncBuffer
	ts3 := newTestServer(t, Config{Logger: NewLogger(&log, LevelDebug)})
	c = ts3.dialOpt("no-ua", wsclient.Options{Header: http.Header{}})
	c.expect(noUserAgentMessage)
	c.expectClose(4006)
	waitFor(t, func() bool { return strings.Contains(log.String(), "Connection closed: code 4006") })
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestCompression(t *testing.T) {
	ts := newTestServer(t, Config{FlushInterval: 100 * time.Millisecond})
	plain := ts.join("plain", "1")
	d1 := ts.joinDeflate("d1", "1")
	d2 := ts.joinDeflate("d2", "1")
	w := ts.joinDeflate("w", "1")
	if d1.ServerContextTakeover || !strings.Contains(d1.Extensions, "client_no_context_takeover") {
		t.Fatalf("unexpected extensions: %q", d1.Extensions)
	}
	w.set("go", "1")
	for _, c := range []*testClient{plain, d1, d2} {
		c.expect(setMsg("go", "1"))
	}
	if d1.deflatedMessages != 0 {
		t.Error("tiny messages should not be compressed")
	}

	big1 := strings.Repeat("1234567890", 500)
	big2 := strings.Repeat("9876543210", 3000)
	w.SendBytes([]byte(setMsg("big1", big1)), true)
	w.SendBytes([]byte(setMsg("small", "5")), true)
	w.SendBytes([]byte(setMsg("big2", big2)), true)
	want := setMsg("big1", big1) + "\n" + setMsg("small", "5") + "\n" + setMsg("big2", big2)
	for _, c := range []*testClient{plain, d1, d2} {
		c.expect(want)
	}
	if d1.deflatedMessages != 1 || d2.deflatedMessages != 1 || plain.deflatedMessages != 0 {
		t.Errorf("deflated: %d %d %d", d1.deflatedMessages, d2.deflatedMessages, plain.deflatedMessages)
	}
	if d1.WireBytesRead > int64(len(want))/2 {
		t.Errorf("poor compression: %d wire bytes for %d", d1.WireBytesRead, len(want))
	}

	before := ts.metrics.segments.Load()
	d1.set("small", "6")
	time.Sleep(15 * time.Millisecond)
	w.set("big1", big1+"1")
	d2.expect(setMsg("small", "6") + "\n" + setMsg("big1", big1+"1"))
	d1.expect(setMsg("big1", big1+"1"))
	plain.expect(setMsg("small", "6") + "\n" + setMsg("big1", big1+"1"))
	w.expect(setMsg("small", "6"))
	if got := ts.metrics.segments.Load() - before; got < 1 || got > 3 {
		t.Errorf("expected 1 to 3 compressions, got %d", got)
	}

	want = setMsg("go", "1") + "\n" + setMsg("big2", big2) + "\n" + setMsg("small", "6") + "\n" + setMsg("big1", big1+"1")
	late := ts.joinDeflate("late", "1")
	late.expect(want)
	if late.deflatedMessages != 1 {
		t.Error("snapshot should be compressed")
	}
	before = ts.metrics.segments.Load()
	later := ts.joinDeflate("later", "1")
	later.expect(want)
	if got := ts.metrics.segments.Load() - before; got != 0 {
		t.Errorf("second snapshot should not need to compress anything, compressed %d", got)
	}

	ts2 := newTestServer(t, Config{DisableCompression: true})
	c := ts2.dialOpt("x", wsclient.Options{Extensions: chromeOffer})
	if c.Deflate {
		t.Error("compression should be off")
	}
}

func TestFragmentsAndControlFrames(t *testing.T) {
	ts := newTestServer(t, Config{})
	a := ts.join("a", "1")
	b := ts.join("b", "1")
	b.autoPong = false

	msg := []byte(setMsg("frag", "12345"))
	a.WriteFrame(wsproto.OpText, false, false, msg[:10])
	a.WriteFrame(wsproto.OpPing, true, false, []byte("mid"))
	a.WriteFrame(wsproto.OpContinuation, false, false, msg[10:20])
	a.WriteFrame(wsproto.OpContinuation, true, false, msg[20:])
	a.Conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	m, err := a.Read()
	if err != nil || m.Opcode != wsproto.OpPong || string(m.Payload) != "mid" {
		t.Fatalf("expected pong, got %v opcode %d", err, m.Opcode)
	}
	b.expect(setMsg("frag", "12345"))

	c := ts.joinDeflate("c", "1")
	seg := wsproto.NewDeflater(1).AppendSegment(nil, []byte(setMsg("frag", strings.Repeat("7", 5000))))
	c.WriteFrame(wsproto.OpText, false, true, seg[:len(seg)/2])
	c.WriteFrame(wsproto.OpContinuation, true, false, seg[len(seg)/2:])
	b.expect(setMsg("frag", strings.Repeat("7", 5000)))

	a.Close(1000)
	for {
		m, err = a.next(5 * time.Second)
		if err != nil {
			t.Fatalf("expected close echo, got %v", err)
		}
		if m.Opcode == wsproto.OpClose {
			break
		}
	}
	if m.CloseCode != 1000 {
		t.Fatalf("expected close echo with 1000, got %d", m.CloseCode)
	}
	if _, err := a.next(5 * time.Second); err != io.EOF {
		t.Fatalf("expected EOF, got %v", err)
	}
	c.WriteFrame(wsproto.OpClose, true, false, nil)
	for {
		m, err = c.next(5 * time.Second)
		if err != nil {
			t.Fatalf("expected close echo, got %v", err)
		}
		if m.Opcode == wsproto.OpClose {
			break
		}
	}
	if len(m.Payload) != 0 {
		t.Fatalf("expected empty close echo, got code %d", m.CloseCode)
	}
	waitFor(t, func() bool { return ts.Clients() == 1 })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPings(t *testing.T) {
	ts := newTestServer(t, Config{PingInterval: 300 * time.Millisecond, PingBuckets: 3})

	type result struct {
		name     string
		lifetime time.Duration
		pings    int
	}
	results := make(chan result, 10)
	run := func(name string, handshake bool, respond func(c *testClient, payload []byte)) {
		c := ts.dial(name)
		if handshake {
			c.handshake("pingroom")
		}
		go func() {
			start := time.Now()
			pings := 0
			c.Conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			for {
				m, err := c.Read()
				if err != nil {
					results <- result{name, time.Since(start), pings}
					return
				}
				if m.Opcode == wsproto.OpPing {
					pings++
					if len(m.Payload) != 8 {
						t.Errorf("ping payload is %d bytes", len(m.Payload))
					}
					respond(c, m.Payload)
				}
			}
		}()
	}
	run("good", true, func(c *testClient, p []byte) { c.Pong(p) })
	run("silent", true, func(c *testClient, p []byte) {})
	run("wrong", true, func(c *testClient, p []byte) { c.Pong([]byte("12345678")) })
	run("unsolicited", true, func(c *testClient, p []byte) { c.Pong(nil); c.Pong(p[:4]) })
	run("no-handshake", false, func(c *testClient, p []byte) { c.Pong(p) })

	for i := 0; i < 5; i++ {
		r := <-results
		switch r.name {
		case "good":
			if r.lifetime < 1900*time.Millisecond || r.pings < 3 {
				t.Errorf("good client: lifetime %v, pings %d", r.lifetime, r.pings)
			}
		case "silent", "wrong", "unsolicited":
			if r.lifetime > 1200*time.Millisecond || r.pings != 1 {
				t.Errorf("%s client: lifetime %v, pings %d", r.name, r.lifetime, r.pings)
			}
		case "no-handshake":
			if r.lifetime < 300*time.Millisecond || r.lifetime > 1200*time.Millisecond {
				t.Errorf("no-handshake client: lifetime %v, pings %d", r.lifetime, r.pings)
			}
		}
	}
	m := &ts.metrics
	if m.timeouts[timeoutNoPong].Load() != 3 || m.timeouts[timeoutNoHandshake].Load() != 1 || m.mismatchedPongs.Load() < 3 {
		t.Errorf("metrics: no pong %d, no handshake %d, mismatched %d", m.timeouts[timeoutNoPong].Load(), m.timeouts[timeoutNoHandshake].Load(), m.mismatchedPongs.Load())
	}
	waitFor(t, func() bool { return ts.Clients() == 0 })
}

func TestSlowClient(t *testing.T) {
	ts := newTestServer(t, Config{FlushInterval: 10 * time.Millisecond, FlushTick: time.Millisecond})
	writer := ts.join("writer", "1")
	fast := ts.join("fast", "1")
	slow := ts.join("slow", "1")
	writer.set("go", "0")
	fast.expect(setMsg("go", "0"))
	slow.expect(setMsg("go", "0"))

	// Much more in total than socket buffers hold.
	const updates = 400
	pad := strings.Repeat("7", 100000-8)
	value := func(i int) string { return fmt.Sprintf("%08d", i) + pad }
	done := make(chan int)
	go func() {
		seen := 0
		for {
			m, err := fast.next(10 * time.Second)
			if err != nil {
				t.Errorf("fast: %v", err)
				break
			}
			seen++
			if strings.HasPrefix(string(m.Payload), setMsg("big", value(updates-1))[:60]) {
				break
			}
		}
		done <- seen
	}()
	for i := 0; i < updates; i++ {
		writer.set("big", value(i))
		writer.set("counter", strconv.Itoa(i))
		time.Sleep(2 * time.Millisecond)
	}
	fastSeen := <-done
	if fastSeen < updates/20 {
		t.Errorf("fast client only got %d messages", fastSeen)
	}
	if ts.metrics.slowSends.Load() == 0 || ts.metrics.skippedSends.Load() == 0 {
		t.Errorf("expected the slow client to have been detected: slow sends %d, skipped %d", ts.metrics.slowSends.Load(), ts.metrics.skippedSends.Load())
	}

	slowSeen := 0
	var last string
	lastCounter := ""
	for {
		m, err := slow.next(10 * time.Second)
		if err != nil {
			t.Fatalf("slow: %v (after %d messages)", err, slowSeen)
		}
		slowSeen++
		for _, line := range strings.Split(string(m.Payload), "\n") {
			if strings.HasPrefix(line, `{"method":"set","name":"☁ big"`) {
				last = line
			} else {
				lastCounter = line
			}
		}
		if last == setMsg("big", value(updates-1)) && lastCounter == setMsg("counter", strconv.Itoa(updates-1)) {
			break
		}
	}
	if slowSeen > fastSeen/2 {
		t.Errorf("slow client got %d messages, fast client got %d", slowSeen, fastSeen)
	}
	t.Logf("fast client: %d messages, slow client: %d messages, slow sends: %d, skipped: %d", fastSeen, slowSeen, ts.metrics.slowSends.Load(), ts.metrics.skippedSends.Load())
	slow.expectNothing(quiet)
}

func TestStuckClientIsRemoved(t *testing.T) {
	ts := newTestServer(t, Config{PingInterval: 300 * time.Millisecond, PingBuckets: 2, FlushInterval: 10 * time.Millisecond})
	writer := ts.join("writer", "1")
	stuck := ts.join("stuck", "1")
	_ = stuck
	go func() {
		for {
			if _, err := writer.next(5 * time.Second); err != nil {
				return
			}
		}
	}()
	value := strings.Repeat("7", 100000)
	deadline := time.Now().Add(5 * time.Second)
	for ts.Clients() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("stuck client was not removed")
		}
		writer.set("big", value)
		time.Sleep(2 * time.Millisecond)
	}
	if ts.metrics.timeouts[timeoutNoPong].Load() != 1 {
		t.Errorf("expected a no pong timeout")
	}
}

func TestRoomPersistenceAndJanitor(t *testing.T) {
	ts := newTestServer(t, Config{RoomIdleTimeout: 300 * time.Millisecond, JanitorInterval: 50 * time.Millisecond})
	a := ts.join("a", "1")
	a.set("x", "1")
	a.Close(1000)
	a.next(time.Second)
	waitFor(t, func() bool { return ts.Clients() == 0 })
	if ts.metrics.rooms.Load() != 1 {
		t.Fatal("room should still exist")
	}
	b := ts.join("b", "1")
	b.expect(setMsg("x", "1"))
	b.Close(1000)
	b.next(time.Second)
	waitFor(t, func() bool { return ts.metrics.rooms.Load() == 0 })
	c := ts.join("c", "1")
	c.expectNothing(quiet)
	if ts.metrics.rooms.Load() != 1 {
		t.Fatal("room should have been recreated")
	}
	c.Close(1000)
	c.next(time.Second)
	waitFor(t, func() bool { return ts.Clients() == 0 })
	if n := ts.metrics.rooms.Load(); n != 0 {
		t.Fatalf("%d rooms left", n)
	}
	if n := ts.metrics.roomsCreated.Load(); n != 2 {
		t.Fatalf("%d rooms created", n)
	}
}

func TestHTTP(t *testing.T) {
	ts := newTestServer(t, Config{})
	ts.join("a", "1").expectNothing(50 * time.Millisecond)
	get := func(path string) (*http.Response, string) {
		resp, err := http.Get(ts.http.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, string(body)
	}
	resp, body := get("/api/stats")
	if resp.StatusCode != 200 || body != `{"concurrents":1}` || resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("Cache-Control") != "public, max-age=10" {
		t.Errorf("stats: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	index, err := publicFiles.ReadFile("public/index.html")
	if err != nil {
		t.Fatal(err)
	}
	resp, body = get("/")
	if resp.StatusCode != 200 || body != string(index) || resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("index: %d %v", resp.StatusCode, resp.Header)
	}
	resp, body = get("/robots.txt")
	if resp.StatusCode != 200 || !strings.Contains(body, "User-agent") {
		t.Errorf("robots: %d %q", resp.StatusCode, body)
	}
	resp, _ = get("/nope")
	if resp.StatusCode != 404 {
		t.Errorf("404: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", ts.http.URL+"/", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	resp, err = http.DefaultTransport.RoundTrip(req)
	if err != nil || resp.StatusCode != 400 {
		t.Errorf("bad upgrade: %v %v", err, resp)
	}
	resp.Body.Close()

	var buf bytes.Buffer
	ts.WriteMetrics(&buf)
	out := buf.String()
	for _, want := range []string{
		"cloud_clients 1\n", "cloud_rooms 1\n", "cloud_connections_total 1\n", `cloud_messages_total{method="handshake"} 1`,
		`cloud_errors_total{code="4000"} 0`, `cloud_timeouts_total{reason="no pong"} 0`, `cloud_set_send_delay_seconds_bucket{le="0.1"} 0`,
		`cloud_set_send_delay_seconds_bucket{le="+Inf"} 0`, "cloud_sent_sets_total 0\n", "cloud_evicted_variables_total 0\n", "process_cpu_seconds_total ",
		`http_requests_total{method="GET",route="/api/stats",status="200"} 1`, `http_requests_total{method="GET",route="static",status="200"} 2`,
		`http_requests_total{method="GET",route="other",status="404"} 1`, `cloud_connections_refused_total{reason="no_user_agent"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	if t.Failed() {
		t.Log(out)
	}
}

func TestStress(t *testing.T) {
	ts := newTestServer(t, Config{FlushInterval: 10 * time.Millisecond, FlushTick: time.Millisecond})
	const rooms, clientsPerRoom, vars, setsPerClient = 4, 12, 6, 400
	type client struct {
		*testClient
		id   int
		seen map[string]string
	}
	var wg sync.WaitGroup
	all := make([][]*client, rooms)
	for r := 0; r < rooms; r++ {
		for i := 0; i < clientsPerRoom; i++ {
			name := fmt.Sprintf("c%dx%d", r, i)
			var tc *testClient
			if i%2 == 0 {
				tc = ts.joinDeflate(name, fmt.Sprint("stress", r))
			} else {
				tc = ts.join(name, fmt.Sprint("stress", r))
			}
			all[r] = append(all[r], &client{testClient: tc, id: i, seen: map[string]string{}})
		}
	}
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for r := range all {
		for _, c := range all[r] {
			readers.Add(1)
			go func() {
				defer readers.Done()
				for {
					// A timeout can leave the reader in the middle of a frame, so
					// it must never be followed by another read.
					timeout := 5 * time.Second
					select {
					case <-stop:
						timeout = 300 * time.Millisecond
					default:
					}
					m, err := c.next(timeout)
					if err != nil {
						select {
						case <-stop:
							if isTimeout(err) {
								return
							}
						default:
						}
						t.Errorf("%s: read: %v", c.name, err)
						return
					}
					if m.Opcode == wsproto.OpClose {
						t.Errorf("%s: closed with %d", c.name, m.CloseCode)
						return
					}
					for _, line := range strings.Split(string(m.Payload), "\n") {
						name, value, ok := parseSet(line)
						if !ok {
							t.Errorf("%s: bad line %.100q", c.name, line)
							return
						}
						if strings.HasPrefix(value, fmt.Sprintf("%02d", c.id)) && len(value) > 2 {
							t.Errorf("%s: received its own update %s=%.20s", c.name, name, value)
						}
						c.seen[name] = value
					}
				}
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				rnd := rand.New(rand.NewPCG(uint64(c.id), uint64(r)))
				for n := 0; n < setsPerClient; n++ {
					// Values start with the writer's ID so that we can tell who wrote what.
					value := fmt.Sprintf("%02d%06d", c.id, n)
					if rnd.IntN(10) == 0 {
						value += strings.Repeat("5", rnd.IntN(3000))
					}
					msg := []byte(setMsg(fmt.Sprint("v", rnd.IntN(vars)), value))
					if c.Deflate && rnd.IntN(2) == 0 {
						c.SendBytes(msg, true)
					} else {
						c.SendBytes(msg, false)
					}
					if rnd.IntN(4) == 0 {
						time.Sleep(time.Duration(rnd.IntN(3)) * time.Millisecond)
					}
				}
			}()
		}
	}
	wg.Wait()
	time.Sleep(300 * time.Millisecond)
	close(stop)
	for r := range all {
		for _, c := range all[r] {
			c.Conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		}
	}
	readers.Wait()
	if t.Failed() {
		return
	}

	for r := range all {
		fresh := ts.join("fresh", fmt.Sprint("stress", r))
		m, err := fresh.next(5 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		final := map[string]string{}
		for _, line := range strings.Split(string(m.Payload), "\n") {
			name, value, _ := parseSet(line)
			final[name] = value
		}
		if len(final) != vars {
			t.Fatalf("room %d has %d variables", r, len(final))
		}
		for _, c := range all[r] {
			for name, value := range final {
				if strings.HasPrefix(value, fmt.Sprintf("%02d", c.id)) {
					continue // c wrote the final value itself
				}
				if c.seen[name] != value {
					t.Errorf("%s: %s is %.20q, server has %.20q", c.name, name, c.seen[name], value)
				}
			}
		}
	}
	m := &ts.metrics
	t.Logf("sets in: %d, forwarded: %d, sent: %d in %d frames (%d deflated), segments compressed: %d, reused: %d",
		m.messages[methodSet].Load(), m.forwarded.Load(), m.sent.Load(), m.sentFrames.Load(), m.sentDeflated.Load(), m.segments.Load(), m.segmentReuse.Load())
}

func parseSet(line string) (name, value string, ok bool) {
	const prefix = `{"method":"set","name":"☁ `
	if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, `"}`) {
		return "", "", false
	}
	rest := line[len(prefix) : len(line)-2]
	name, value, ok = strings.Cut(rest, `","value":"`)
	return
}

func TestChunkedMessages(t *testing.T) {
	ts := newTestServer(t, Config{FlushInterval: 300 * time.Millisecond, ChunkSize: 512})
	const writers = 4
	var clients []*testClient
	for i := 0; i < writers; i++ {
		clients = append(clients, ts.joinDeflate(fmt.Sprint("w", i), "1"))
	}
	listenerDeflate := ts.joinDeflate("listener1", "1")
	listenerPlain := ts.join("listener2", "1")
	// Start a fresh interval once everyone has joined.
	listenerPlain.set("go", "1")
	for _, c := range append(clients, listenerDeflate) {
		c.expect(setMsg("go", "1"))
	}

	rnd := rand.New(rand.NewPCG(3, 4))
	var lines []string
	var owner []int
	for i := 0; i < 60; i++ {
		size := 20 + rnd.IntN(200)
		if i%13 == 5 {
			size = 600 + rnd.IntN(4000)
		}
		var sb strings.Builder
		for sb.Len() < size {
			sb.WriteByte(byte('0' + rnd.IntN(10)))
		}
		w := rnd.IntN(writers)
		name := fmt.Sprint("var", i)
		clients[w].set(name, sb.String())
		lines = append(lines, setMsg(name, sb.String()))
		owner = append(owner, w)
		// Keep the order in which the server sees them deterministic.
		time.Sleep(2 * time.Millisecond)
	}
	for w, c := range clients {
		var want []string
		for i, line := range lines {
			if owner[i] != w {
				want = append(want, line)
			}
		}
		c.expect(strings.Join(want, "\n"))
		if c.deflatedMessages != 1 {
			t.Errorf("%s: message was not compressed", c.name)
		}
	}
	all := strings.Join(lines, "\n")
	listenerDeflate.expect(all)
	listenerPlain.expect(all)
	if listenerDeflate.WireBytesRead > int64(len(all))*6/10 {
		t.Errorf("poor compression: %d wire bytes for %d", listenerDeflate.WireBytesRead, len(all))
	}
	t.Logf("%d bytes in %d updates took %d compressions for %d different messages", len(all), len(lines), ts.metrics.segments.Load(), writers+1)
}

func TestLoneSurrogatesStayDistinct(t *testing.T) {
	ts := newTestServer(t, Config{})
	a := ts.join("a", "surrogates")
	b := ts.join("b", "surrogates")
	for i, name := range []string{`☁ \ud83d`, `☁ \ud83e`, `☁ \ufffd`} {
		a.send(`{"method":"set","name":"` + name + `","value":"` + strconv.Itoa(i) + `"}`)
	}
	// The updates can arrive in one message or several.
	var got []string
	for len(got) < 3 {
		m, err := b.next(5 * time.Second)
		if err != nil {
			t.Fatalf("after %q: %v", got, err)
		}
		got = append(got, strings.Split(string(m.Payload), "\n")...)
	}
	want := []string{`{"method":"set","name":"☁ \ud83d","value":"0"}`,
		`{"method":"set","name":"☁ \ud83e","value":"1"}`,
		`{"method":"set","name":"☁ �","value":"2"}`}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestCloseFrameIsLast(t *testing.T) {
	s := NewServer(Config{})
	defer s.Close()
	ours, theirs := net.Pipe()
	defer theirs.Close()
	c := &Conn{srv: s, nc: ours}
	closeFrame := wsproto.AppendFrame(nil, wsproto.OpClose, false, wsproto.AppendClosePayload(nil, 4000, ""))
	if r := c.write(closeFrame, frameClose); r != writeOK {
		t.Fatalf("close: %v", r)
	}
	if r := c.write(wsproto.AppendFrame(nil, wsproto.OpText, false, []byte("x")), frameData); r != writeClosed {
		t.Errorf("data after close: %v", r)
	}
	if r := c.write(wsproto.AppendFrame(nil, wsproto.OpPing, false, nil), frameControl); r != writeClosed {
		t.Errorf("ping after close: %v", r)
	}
	got := make([]byte, len(closeFrame))
	if _, err := io.ReadFull(theirs, got); err != nil || !bytes.Equal(got, closeFrame) {
		t.Fatalf("read %x, %v", got, err)
	}
	waitFor(t, func() bool { return !c.busy.Load() })
	ours.Close()
	if rest, _ := io.ReadAll(theirs); len(rest) != 0 {
		t.Errorf("%x was sent after the close frame", rest)
	}
}

func TestNoPingsWhileClosing(t *testing.T) {
	ts := newTestServer(t, Config{PingInterval: 100 * time.Millisecond, PingBuckets: 2, CloseTimeout: 500 * time.Millisecond})
	c := ts.join("closing", "1")
	c.send("not json")
	c.expectCloseNoAck(4000)
	c.Conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		m, err := c.Read()
		if err != nil {
			break
		}
		t.Errorf("got opcode %d after the close frame", m.Opcode)
	}
	waitFor(t, func() bool { return ts.Clients() == 0 })
	if n := ts.metrics.timeouts[timeoutNoPong].Load(); n != 0 {
		t.Errorf("%d ping timeouts", n)
	}
}

func TestQueuedPongsAreLimited(t *testing.T) {
	s := NewServer(Config{})
	defer s.Close()
	ours, theirs := net.Pipe()
	defer ours.Close()
	defer theirs.Close()
	c := &Conn{srv: s, nc: ours}
	data := wsproto.AppendFrame(nil, wsproto.OpText, false, []byte("x"))
	c.write(data, frameData) // nobody is reading, so the connection is now busy
	pong := wsproto.AppendFrame(nil, wsproto.OpPong, false, make([]byte, 125))
	for i := 0; i < 1000; i++ {
		c.write(pong, framePong)
	}
	c.wmu.Lock()
	queued := len(c.pending)
	c.wmu.Unlock()
	if queued < maxPendingPongs || queued > maxPendingPongs+len(pong) {
		t.Fatalf("%d bytes of pongs queued", queued)
	}
	ping := wsproto.AppendFrame(nil, wsproto.OpPing, false, []byte("12345678"))
	closeFrame := wsproto.AppendFrame(nil, wsproto.OpClose, false, wsproto.AppendClosePayload(nil, 4000, ""))
	c.write(ping, frameControl)
	c.write(closeFrame, frameClose)
	want := len(data) + queued + len(ping) + len(closeFrame)
	got := make([]byte, want)
	theirs.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(theirs, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(got, append(ping, closeFrame...)) {
		t.Errorf("the ping and close frame were not sent")
	}
}

func TestCloseWhileDraining(t *testing.T) {
	ts := newTestServer(t, Config{})
	writer := ts.join("writer", "big")
	value := strings.Repeat("7", 100000)
	for i := 0; i < 40; i++ {
		writer.set("v"+strconv.Itoa(i), value)
	}
	ts.waitVariables("big", 40)

	c := ts.join("closer", "big")
	c.Close(1000)
	// Let the snapshot fill the socket buffers before reading any of it.
	time.Sleep(200 * time.Millisecond)
	if ts.metrics.slowSends.Load() == 0 {
		t.Skip("the snapshot fit in the socket buffers")
	}
	for {
		m, err := c.next(5 * time.Second)
		if err != nil {
			t.Fatalf("connection was cut off: %v", err)
		}
		if m.Opcode == wsproto.OpClose {
			if m.CloseCode != 1000 {
				t.Errorf("close code %d", m.CloseCode)
			}
			break
		}
	}
}

func TestLargeUpdatesAreSplit(t *testing.T) {
	const limit, valueSize, count = 64 * 1024, 20000, 30
	for _, deflate := range []bool{false, true} {
		ts := newTestServer(t, Config{MaxFrameSize: limit})
		join := ts.join
		if deflate {
			join = ts.joinDeflate
		}
		writer := ts.join("writer", "big")
		early := join("early", "big")
		for i := 0; i < count; i++ {
			writer.set(strconv.Itoa(i), strings.Repeat(strconv.Itoa(i%10), valueSize))
		}
		late := join("late", "big")
		for _, c := range []*testClient{early, late} {
			seen := 0
			for seen < count {
				m, err := c.next(5 * time.Second)
				if err != nil {
					t.Fatalf("%s: after %d updates: %v", c.name, seen, err)
				}
				if len(m.Payload) > limit {
					t.Errorf("%s: %d byte message", c.name, len(m.Payload))
				}
				for _, line := range strings.Split(string(m.Payload), "\n") {
					if want := setMsg(strconv.Itoa(seen), strings.Repeat(strconv.Itoa(seen%10), valueSize)); line != want {
						t.Fatalf("%s: update %d is %.60q", c.name, seen, line)
					}
					seen++
				}
			}
			c.expectNothing(quiet)
		}
	}
}

func TestSendDelayIgnoresCatchUp(t *testing.T) {
	ts := newTestServer(t, Config{})
	a := ts.join("a", "1")
	a.set("x", "1")
	ts.waitValue("1", "x", "1")
	b := ts.join("b", "1")
	b.expect(setMsg("x", "1"))

	r := ts.shardFor("1").rooms["1"]
	r.mu.Lock()
	for _, c := range r.clients {
		c.sentSeq = 0 // as if the snapshot had not fit in its socket
	}
	before := ts.metrics.sendDelay.count.Load()
	r.flush(new(assembler), ts.Server, ts.now())
	r.mu.Unlock()
	b.expect(setMsg("x", "1"))
	if n := ts.metrics.sendDelay.count.Load() - before; n != 0 {
		t.Errorf("%d delays recorded", n)
	}
}

func TestRoomLimitIsExact(t *testing.T) {
	for round := 0; round < 200; round++ {
		s := NewServer(Config{MaxRooms: 4, Shards: 8})
		var wg sync.WaitGroup
		var joined atomic.Int64
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if s.join(&Conn{srv: s}, strconv.Itoa(i)) == 0 {
					joined.Add(1)
				}
			}()
		}
		wg.Wait()
		s.Close()
		if joined.Load() != 4 || s.metrics.rooms.Load() != 4 {
			t.Fatalf("%d joins succeeded and there are %d rooms, want 4", joined.Load(), s.metrics.rooms.Load())
		}
	}
}

func TestCloseReasonMustBeUTF8(t *testing.T) {
	ts := newTestServer(t, Config{})
	c := ts.join("a", "1")
	c.WriteRaw(wsproto.AppendMaskedFrame(nil, wsproto.OpClose, true, false, []byte{0x03, 0xe8, 'o', 'k'}, [4]byte{1, 2, 3, 4}))
	c.expectCloseNoAck(1000)
	c = ts.join("b", "1")
	c.WriteRaw(wsproto.AppendMaskedFrame(nil, wsproto.OpClose, true, false, []byte{0x03, 0xe8, 0xff, 0xfe}, [4]byte{1, 2, 3, 4}))
	c.expectCloseNoAck(wsproto.CloseInvalidPayload)
}

// The dangerous interleaving is too narrow to hit reliably; this mostly
// checks the locking under the race detector.
func TestLeavingDoesNotDeleteVariables(t *testing.T) {
	s := NewServer(Config{})
	defer s.Close()
	for round := 0; round < 2000; round++ {
		id := strconv.Itoa(round)
		a, b := &Conn{srv: s, id: 1}, &Conn{srv: s, id: 2}
		if s.join(a, id) != 0 || s.join(b, id) != 0 {
			t.Fatal("join failed")
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); s.leave(a) }()
		go func() { defer wg.Done(); b.room.set(b, "☁ x", []byte("1")); s.leave(b) }()
		wg.Wait()
		sh := s.shardFor(id)
		sh.mu.Lock()
		r := sh.rooms[id]
		sh.mu.Unlock()
		if r == nil {
			t.Fatalf("round %d: the room and its variable were deleted", round)
		}
	}
}

func TestInspect(t *testing.T) {
	ts := newTestServer(t, Config{})
	a := ts.join("alice", "inspected")
	b := ts.join("bob", "inspected")
	a.set("a", "1")
	b.expect(setMsg("a", "1"))
	a.set("a", strings.Repeat("7", 500))
	b.expect(setMsg("a", strings.Repeat("7", 500)))

	rooms := ts.Rooms()
	if len(rooms) != 1 || rooms[0].ID != "inspected" || rooms[0].Clients != 2 || rooms[0].Variables != 1 || rooms[0].Sets != 2 || rooms[0].Bytes != 502 {
		t.Fatalf("rooms: %+v", rooms)
	}
	if clients := ts.AllClients(); len(clients) != 2 || clients[0].UserAgent == "" {
		t.Fatalf("clients: %+v", clients)
	}
	room, ok := ts.Room("inspected")
	if !ok || len(room.Members) != 2 || len(room.Vars) != 1 {
		t.Fatalf("room: %+v", room)
	}
	v := room.Vars[0]
	if v.Name != "☁ a" || v.Bytes != 502 || len(v.Value) != valuePreview || v.SetAt != 2 {
		t.Fatalf("variable: %+v", v)
	}
	if _, ok := ts.Room("other"); ok {
		t.Fatal("found a room that does not exist")
	}
}
