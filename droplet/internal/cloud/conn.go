package cloud

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"droplet/internal/wsproto"
)

// Writes must never block: they happen with room and ping-bucket locks held.
type Conn struct {
	srv *Server
	id  uint64
	nc  net.Conn
	raw syscall.RawConn

	deflate     bool
	connectedAt time.Time
	bucket      *pingBucket
	ip          string
	username    string
	userAgent   string
	origin      string

	wmu  sync.Mutex
	busy atomic.Bool
	// Guarded by wmu.
	wclosed          bool
	closeWhenDrained bool
	pending          []byte
	wbuf             []byte
	wn               int
	werr             error
	writeFn          func(fd uintptr) bool

	joined       atomic.Bool
	kicked       atomic.Int32
	pinged       atomic.Bool
	awaitingPong atomic.Bool
	pingPayload  atomic.Uint64

	// Only used by the reader goroutine.
	room      *room
	closing   bool
	closeCode int

	// Guarded by room.mu.
	sentSeq      uint64
	lastWriteSeq uint64
}

type writeResult int

const (
	writeOK writeResult = iota
	writeBusy
	writeClosed
)

type frameKind int

const (
	frameData frameKind = iota
	frameControl
	// Capped, so a client can't make us buffer pongs by pinging without reading.
	framePong
	frameClose
)

const maxPendingPongs = 4096

func (c *Conn) rawWrite(fd uintptr) bool {
	for {
		c.wn, c.werr = syscall.Write(int(fd), c.wbuf)
		if c.werr != syscall.EINTR {
			return true
		}
	}
}

// frame is only borrowed and must be copied to be kept.
func (c *Conn) write(frame []byte, kind frameKind) writeResult {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.wclosed {
		return writeClosed
	}
	if kind == frameClose {
		c.wclosed = true
	}
	if c.busy.Load() {
		if kind == frameData {
			return writeBusy
		}
		if kind != framePong || len(c.pending) < maxPendingPongs {
			c.pending = append(c.pending, frame...)
		}
		return writeOK
	}

	n := 0
	if c.raw != nil {
		c.wbuf = frame
		err := c.raw.Write(c.writeFn)
		c.wbuf = nil
		if err == nil {
			err = c.werr
		}
		if err != nil && err != syscall.EAGAIN {
			c.wclosed = true
			c.nc.Close()
			return writeClosed
		}
		if c.wn > 0 {
			n = c.wn
		}
		if n == len(frame) {
			return writeOK
		}
	}

	rest := append([]byte(nil), frame[n:]...)
	c.busy.Store(true)
	c.srv.metrics.slowSends.Add(1)
	go c.drain(rest)
	return writeOK
}

func (c *Conn) drain(rest []byte) {
	for {
		_, err := c.nc.Write(rest)
		c.wmu.Lock()
		if err != nil {
			c.wclosed = true
			c.pending = nil
			c.wmu.Unlock()
			c.nc.Close()
			return
		}
		if len(c.pending) > 0 {
			rest = c.pending
			c.pending = nil
			c.wmu.Unlock()
			continue
		}
		c.busy.Store(false)
		if c.closeWhenDrained {
			c.nc.Close()
		}
		c.wmu.Unlock()
		return
	}
}

func (c *Conn) logPrefix() string {
	p := "["
	if c.ip != "" {
		p += c.ip
	}
	if c.username != "" {
		if len(p) > 1 {
			p += " "
		}
		p += c.username
	}
	if c.room != nil {
		if len(p) > 1 {
			p += " "
		}
		p += c.room.id
	}
	return p + "] "
}

func (c *Conn) beginClose(code int) {
	if c.closing {
		return
	}
	c.closing = true
	c.closeCode = code
	var buf [16]byte
	payload := wsproto.AppendClosePayload(buf[:0], code, "")
	var fbuf [20]byte
	c.write(wsproto.AppendFrame(fbuf[:0], wsproto.OpClose, false, payload), frameClose)
	c.srv.leave(c)
	if c.bucket != nil {
		c.bucket.remove(c)
	}
	c.nc.SetReadDeadline(time.Now().Add(c.srv.cfg.CloseTimeout))
}

func (c *Conn) kick(code int) bool {
	if !c.kicked.CompareAndSwap(0, int32(code)) {
		return false
	}
	var buf [16]byte
	payload := wsproto.AppendClosePayload(buf[:0], code, "")
	var fbuf [20]byte
	if c.write(wsproto.AppendFrame(fbuf[:0], wsproto.OpClose, false, payload), frameClose) != writeOK {
		return false
	}
	c.nc.SetReadDeadline(time.Now().Add(c.srv.cfg.CloseTimeout))
	return true
}

func (c *Conn) fail(code int, reason string) {
	if c.closing {
		return
	}
	c.srv.metrics.errorCounter(code).Add(1)
	if c.srv.log.Enabled(LevelInfo) {
		c.srv.log.Info(c.logPrefix(), "Error handling connection: ", reason, " (code ", strconv.Itoa(code), ")")
	}
	c.beginClose(code)
}

func (c *Conn) serve(br *bufio.Reader) {
	s := c.srv
	rd := wsproto.NewReader(br, s.cfg.MaxPayload, true, c.deflate)

	defer func() {
		rd.Release()
		s.leave(c)
		c.wmu.Lock()
		c.wclosed = true
		if c.busy.Load() {
			c.closeWhenDrained = true
			c.nc.SetWriteDeadline(time.Now().Add(s.cfg.CloseTimeout))
		} else {
			c.nc.Close()
		}
		c.wmu.Unlock()
		if c.bucket != nil {
			c.bucket.remove(c)
			s.metrics.clients.Add(-1)
		}
		if s.log.Enabled(LevelDebug) {
			code := c.closeCode
			if kicked := int(c.kicked.Load()); kicked != 0 {
				code = kicked
			}
			s.log.Debug(c.logPrefix(), "Connection closed: code ", strconv.Itoa(code))
		}
	}()

	for {
		f, err := rd.Next()
		if err != nil {
			var pe *wsproto.ProtocolError
			if errors.As(err, &pe) {
				if c.closing || c.kicked.Load() != 0 {
					return
				}
				s.metrics.protocolErrors.Add(1)
				if s.log.Enabled(LevelInfo) {
					s.log.Info(c.logPrefix(), "WebSocket error: ", pe.Reason)
				}
				c.beginClose(pe.Code)
				// Closing a socket with unread input sends a reset that can
				// destroy our close frame, so drain it first.
				io.CopyN(io.Discard, br, int64(2*s.cfg.MaxPayload))
				return
			}
			if !c.closing {
				if !isOrdinaryDisconnect(err) {
					s.metrics.socketErrors.Add(1)
					if s.log.Enabled(LevelInfo) {
						s.log.Info(c.logPrefix(), "Socket error: ", socketErrorText(err))
					}
				}
			}
			return
		}

		if c.kicked.Load() != 0 && f.Opcode != wsproto.OpClose {
			continue
		}

		switch f.Opcode {
		case wsproto.OpText:
			if c.closing {
				continue
			}
			s.metrics.receivedWireBytes.Add(uint64(len(f.Payload)))
			if !f.Deflated {
				if !utf8.Valid(f.Payload) {
					s.metrics.protocolErrors.Add(1)
					c.beginClose(wsproto.CloseInvalidPayload)
					continue
				}
				c.handleText(f.Payload)
				continue
			}
			buf := wsproto.GetBuffer(min(len(f.Payload)*3, s.cfg.MaxPayload))
			out, err := wsproto.Inflate(*buf, f.Payload, s.cfg.MaxPayload, nil)
			if err != nil || !utf8.Valid(out) {
				wsproto.PutBuffer(buf)
				code := wsproto.CloseInvalidPayload
				if err == wsproto.ErrInflateTooBig {
					code = wsproto.CloseTooBig
				}
				s.metrics.protocolErrors.Add(1)
				c.beginClose(code)
				continue
			}
			c.handleText(out)
			*buf = out[:0]
			wsproto.PutBuffer(buf)

		case wsproto.OpBinary:

		case wsproto.OpPing:
			if c.closing {
				continue
			}
			var buf [2 + 125]byte
			c.write(wsproto.AppendFrame(buf[:0], wsproto.OpPong, false, f.Payload), framePong)

		case wsproto.OpPong:
			c.handlePong(f.Payload)

		case wsproto.OpClose:
			if c.closing {
				return
			}
			code, reason, ok := wsproto.ParseClosePayload(f.Payload)
			if !ok {
				code = wsproto.CloseProtocolError
			} else if !utf8.Valid(reason) {
				code = wsproto.CloseInvalidPayload
			}
			c.beginClose(code)
			return
		}
	}
}

// Leaves out the addresses in *net.OpError, which would defeat anonymization.
func socketErrorText(err error) string {
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Op + ": " + op.Err.Error()
	}
	return err.Error()
}

func isOrdinaryDisconnect(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ETIMEDOUT) ||
		errors.Is(err, os.ErrDeadlineExceeded)
}

// Pings queue behind unsent data, so a pong echoing the latest payload proves
// the client is reading.
func (c *Conn) handlePong(payload []byte) {
	if c.pinged.Load() && len(payload) == 8 && binary.BigEndian.Uint64(payload) == c.pingPayload.Load() {
		c.awaitingPong.Store(false)
	} else {
		c.srv.metrics.mismatchedPongs.Add(1)
	}
}

func (c *Conn) handleText(data []byte) {
	c.srv.metrics.receivedBytes.Add(uint64(len(data)))

	if m, ok := parseMessage(data); ok {
		c.handleMessage(&m)
		return
	}

	handled := 0
	for len(data) > 0 && !c.closing && c.kicked.Load() == 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		if isBlank(line) {
			continue
		}
		m, ok := parseMessage(line)
		if !ok {
			c.fail(CloseError, "Invalid message")
			return
		}
		handled++
		c.handleMessage(&m)
	}
	if handled == 0 {
		c.fail(CloseError, "Invalid message")
	}
}

func isBlank(b []byte) bool {
	for _, c := range b {
		if !isJSONSpace(c) {
			return false
		}
	}
	return true
}

func (c *Conn) handleMessage(m *message) {
	s := c.srv
	if m.method.kind != kindString {
		c.fail(CloseError, "Invalid message")
		return
	}
	switch method := viewJSONString(m.method); method {
	case "set":
		s.metrics.messages[methodSet].Add(1)
		c.handleSet(m)
	case "handshake":
		s.metrics.messages[methodHandshake].Add(1)
		c.handleHandshake(m)
	case "create":
		s.metrics.messages[methodCreate].Add(1)
		c.handleSet(m)
	case "delete":
		s.metrics.messages[methodDelete].Add(1)
	case "rename":
		s.metrics.messages[methodRename].Add(1)
	default:
		if len(method) > 100 {
			method = method[:100]
		}
		c.fail(CloseError, "Unknown message method: "+strconv.Quote(method))
	}
}

func (c *Conn) handleHandshake(m *message) {
	s := c.srv
	if c.room != nil {
		c.fail(CloseError, "Already performed handshake")
		return
	}
	roomID, ok := roomIDFromField(m.projectID)
	if !ok || !isValidRoomID(roomID) {
		c.fail(CloseProjectUnavailable, "Invalid room ID")
		return
	}
	if m.user.kind != kindString {
		c.fail(CloseUsername, "Invalid username")
		return
	}
	username := decodeJSONString(m.user)
	if !isValidUsernameSyntax(username) {
		c.fail(CloseUsername, "Invalid username")
		return
	}
	if isGeneratedUsername(username) {
		username = "player"
	}
	if blocked := s.blockedBy(roomID, username); blocked != notBlocked {
		c.refuseBlocked(blocked, roomID)
		return
	}
	c.username = username

	if code := s.join(c, roomID); code != 0 {
		if code == wsproto.CloseInternalError {
			// Not the client's fault, and clients may retry after this code.
			c.beginClose(code)
			return
		}
		c.fail(code, "Room or server is full: "+roomID)
		return
	}
	c.joined.Store(true)
	// A block added concurrently may have scanned the room just before we
	// joined; if it did find us, it already kicked us.
	if blocked := s.blockedBy(roomID, username); blocked != notBlocked && c.kicked.Load() == 0 {
		c.refuseBlocked(blocked, roomID)
		return
	}
	if s.log.Enabled(LevelDebug) {
		s.log.Debug(c.logPrefix(), "Joined room")
	}
}

func (c *Conn) refuseBlocked(kind int, roomID string) {
	s := c.srv
	s.metrics.blocked[kind].Add(1)
	if s.log.Enabled(LevelDebug) {
		s.log.Debug(c.logPrefix(), "Blocked from room ", roomID, " by ", BlockKinds[kind])
	}
	c.beginClose(blockCode(kind))
}

func (c *Conn) handleSet(m *message) {
	if c.room == nil {
		c.fail(CloseError, "No room setup yet")
		return
	}
	if m.name.kind != kindString {
		c.fail(CloseError, "Invalid variable name")
		return
	}
	name := viewJSONString(m.name)
	if !isValidVariableName(name) {
		c.fail(CloseError, "Invalid variable name")
		return
	}
	var scratch [32]byte
	value, ok := valueJSON(scratch[:0], m.value)
	if !ok {
		return
	}
	c.room.set(c, name, value)
}

type pingBucket struct {
	mu    sync.Mutex
	conns map[*Conn]struct{}
}

func (b *pingBucket) add(c *Conn) {
	b.mu.Lock()
	b.conns[c] = struct{}{}
	b.mu.Unlock()
}

func (b *pingBucket) remove(c *Conn) {
	b.mu.Lock()
	delete(b.conns, c)
	b.mu.Unlock()
}

func (s *Server) runPinger() {
	ticker := time.NewTicker(s.cfg.PingInterval / time.Duration(len(s.buckets)))
	defer ticker.Stop()
	next := 0
	for {
		select {
		case <-ticker.C:
		case <-s.done:
			return
		}
		s.pingBucket(&s.buckets[next])
		next = (next + 1) % len(s.buckets)
	}
}

func (s *Server) pingBucket(b *pingBucket) {
	handshakeDeadline := time.Now().Add(-s.cfg.PingInterval)
	var frame [10]byte
	frame[0] = 0x80 | wsproto.OpPing
	frame[1] = 8
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.conns {
		if c.awaitingPong.Load() {
			s.timeout(c, timeoutNoPong, "no pong")
			continue
		}
		if !c.joined.Load() && c.connectedAt.Before(handshakeDeadline) {
			s.timeout(c, timeoutNoHandshake, "no handshake")
			continue
		}
		payload := rand.Uint64()
		binary.BigEndian.PutUint64(frame[2:], payload)
		c.pingPayload.Store(payload)
		c.pinged.Store(true)
		c.awaitingPong.Store(true)
		c.write(frame[:], frameControl)
	}
}

func (s *Server) timeout(c *Conn, reason int, name string) {
	s.metrics.timeouts[reason].Add(1)
	if s.log.Enabled(LevelDebug) {
		s.log.Debug(c.logPrefix(), "Timed out: ", name)
	}
	c.nc.Close()
}
