package wsclient

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"droplet/internal/wsproto"
)

type Options struct {
	Extensions string
	Header     http.Header
	Network    string
	Timeout    time.Duration
}

// Writes may run concurrently with each other and with Read; Reads may not.
type Client struct {
	Conn                  net.Conn
	Deflate               bool
	ServerContextTakeover bool
	Extensions            string

	rd       *wsproto.Reader
	wmu      sync.Mutex
	wbuf     []byte
	def      *wsproto.Deflater
	inflated []byte
	window   []byte

	WireBytesRead int64
}

type Message struct {
	Opcode byte
	// Only valid until the next call to Read.
	Payload   []byte
	CloseCode int
	Deflated  bool
}

func Dial(url string, opt Options) (*Client, error) {
	addr := strings.TrimPrefix(url, "ws://")
	path := "/"
	if i := strings.IndexByte(addr, '/'); i >= 0 {
		addr, path = addr[:i], addr[i:]
	}
	network := opt.Network
	if network == "" {
		network = "tcp"
	}
	timeout := opt.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	nc, err := net.DialTimeout(network, addr, timeout)
	if err != nil {
		return nil, err
	}
	var keyBytes [16]byte
	rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	var req strings.Builder
	host := addr
	if network == "unix" {
		host = "localhost"
	}
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n", path, host, key)
	if opt.Extensions != "" {
		fmt.Fprintf(&req, "Sec-WebSocket-Extensions: %s\r\n", opt.Extensions)
	}
	for name, values := range opt.Header {
		for _, v := range values {
			fmt.Fprintf(&req, "%s: %s\r\n", name, v)
		}
	}
	req.WriteString("\r\n")

	nc.SetDeadline(time.Now().Add(timeout))
	if _, err := nc.Write([]byte(req.String())); err != nil {
		nc.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(nc, 4096)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		nc.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		nc.Close()
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != wsproto.AcceptKey(key) {
		nc.Close()
		return nil, errors.New("bad Sec-WebSocket-Accept")
	}
	nc.SetDeadline(time.Time{})

	c := &Client{Conn: nc}
	c.Extensions = resp.Header.Get("Sec-WebSocket-Extensions")
	if strings.Contains(strings.ToLower(c.Extensions), "permessage-deflate") {
		c.Deflate = true
		c.ServerContextTakeover = !strings.Contains(strings.ToLower(c.Extensions), "server_no_context_takeover")
	}
	c.rd = wsproto.NewReader(br, 64<<20, false, c.Deflate)
	return c, nil
}

func maskKey() (k [4]byte) {
	rand.Read(k[:])
	return
}

func (c *Client) WriteFrame(opcode byte, fin, rsv1 bool, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.wbuf = wsproto.AppendMaskedFrame(c.wbuf[:0], opcode, fin, rsv1, payload, maskKey())
	_, err := c.Conn.Write(c.wbuf)
	return err
}

func (c *Client) WriteRaw(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.Conn.Write(b)
	return err
}

func (c *Client) SendText(s string) error {
	return c.WriteFrame(wsproto.OpText, true, false, []byte(s))
}

func (c *Client) SendBytes(payload []byte, compress bool) error {
	if !compress {
		return c.WriteFrame(wsproto.OpText, true, false, payload)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.def == nil {
		c.def = wsproto.NewDeflater(1)
	}
	seg := c.def.AppendSegment(nil, payload)
	c.wbuf = wsproto.AppendMaskedFrame(c.wbuf[:0], wsproto.OpText, true, true, seg, maskKey())
	_, err := c.Conn.Write(c.wbuf)
	return err
}

func (c *Client) Close(code int) error {
	return c.WriteFrame(wsproto.OpClose, true, false, wsproto.AppendClosePayload(nil, code, ""))
}

func (c *Client) Read() (Message, error) {
	f, err := c.rd.Next()
	if err != nil {
		return Message{}, err
	}
	m := Message{Opcode: f.Opcode, Payload: f.Payload, Deflated: f.Deflated}
	if f.Opcode == wsproto.OpText || f.Opcode == wsproto.OpBinary {
		c.WireBytesRead += int64(len(f.Payload))
	}
	if f.Opcode == wsproto.OpClose {
		m.CloseCode, _, _ = wsproto.ParseClosePayload(f.Payload)
	}
	if f.Deflated {
		var dict []byte
		if c.ServerContextTakeover {
			dict = c.window
		}
		c.inflated, err = wsproto.Inflate(c.inflated[:0], f.Payload, 64<<20, dict)
		if err != nil {
			return m, fmt.Errorf("inflate: %w", err)
		}
		m.Payload = c.inflated
		if c.ServerContextTakeover {
			c.window = append(c.window, c.inflated...)
			if len(c.window) > 32768 {
				n := copy(c.window, c.window[len(c.window)-32768:])
				c.window = c.window[:n]
			}
		}
	}
	return m, nil
}

func (c *Client) Pong(payload []byte) error {
	return c.WriteFrame(wsproto.OpPong, true, false, payload)
}
