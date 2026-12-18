package cloud

import (
	"hash/maphash"
	"slices"
	"strings"
	"sync"
	"time"

	"droplet/internal/wsproto"
)

// There are no per-client queues: each client records the seq it has been sent
// up to, and when its socket is writable gets the latest value of every
// variable with a higher seq that it didn't write itself.

type variable struct {
	name      string
	msg       []byte
	prefixLen int
	seq       uint64
	writer    uint64

	seg       []byte
	segSeq    uint64
	segStored bool
}

type room struct {
	id    string
	shard *shard

	// Guarded by shard.mu.
	refs           int
	lastDisconnect time.Time

	mu sync.Mutex
	// Everything below is guarded by mu.
	vars       map[string]*variable
	order      []*variable
	clients    []*Conn
	seq        uint64
	flushedSeq uint64
	dirty      []*variable
	dirtySince int64
	lastFlush  int64
	queued     bool

	savedSeq   uint64
	stored     bool
	saveQueued bool
	// Saving an unreadable room would overwrite the file we failed to read.
	unreadable bool

	// Guarded by shard.mu. Forgetting a room mid-save would let the write
	// land after, and overwrite, a newer save.
	saving bool
}

type queueEntry struct {
	r   *room
	due int64
}

type shard struct {
	srv *Server

	mu      sync.Mutex
	rooms   map[string]*room
	queue   []queueEntry
	waiting bool
	wake    chan struct{}

	// Used only by the flusher goroutine.
	asm  assembler
	keep []queueEntry
}

var roomHashSeed = maphash.MakeSeed()

func (s *Server) shardFor(roomID string) *shard {
	if len(s.shards) == 1 {
		return s.shards[0]
	}
	return s.shards[maphash.String(roomHashSeed, roomID)%uint64(len(s.shards))]
}

// The caller holds r.mu: room locks are taken before shard locks.
func (s *shard) enqueue(r *room, due int64) {
	s.mu.Lock()
	s.queue = append(s.queue, queueEntry{r, due})
	wake := s.waiting
	s.waiting = false
	s.mu.Unlock()
	if wake {
		s.wake <- struct{}{}
	}
}

func (s *shard) run() {
	tick := int64(s.srv.cfg.FlushTick)
	interval := int64(s.srv.cfg.FlushInterval)
	var q []queueEntry
	for {
		s.mu.Lock()
		for len(s.queue) == 0 {
			s.waiting = true
			s.mu.Unlock()
			select {
			case <-s.wake:
			case <-s.srv.done:
				return
			}
			s.mu.Lock()
		}
		q, s.queue = s.queue, q[:0]
		s.mu.Unlock()

		started := s.srv.now()
		grid := started - started%tick
		keep := s.keep[:0]
		for _, e := range q {
			if e.due > started {
				keep = append(keep, e)
				continue
			}
			e.r.mu.Lock()
			again := e.r.flush(&s.asm, s.srv, grid)
			e.r.mu.Unlock()
			if again {
				// From grid, not started: counting from when the flush ran
				// would miss a wakeup every interval.
				keep = append(keep, queueEntry{e.r, grid + interval})
			}
		}
		clear(q) // don't keep rooms alive through the spare slice
		if len(keep) > 0 {
			s.mu.Lock()
			s.queue = append(s.queue, keep...)
			s.mu.Unlock()
			clear(keep)
		}
		s.keep = keep[:0]

		select {
		case <-time.After(time.Duration(tick - s.srv.now()%tick)):
		case <-s.srv.done:
			return
		}
	}
}

func (s *shard) janitor(now time.Time) {
	threshold := now.Add(-s.srv.cfg.RoomIdleTimeout)
	removed := 0
	store := s.srv.cfg.Store
	var left []roomLeft
	s.mu.Lock()
	for id, r := range s.rooms {
		if r.refs == 0 && !r.saving && r.lastDisconnect.Before(threshold) {
			delete(s.rooms, id)
			removed++
			if store != nil {
				// Must happen before s.mu is released, or the file could
				// be deleted as stale in between.
				store.markActive(id, r.lastDisconnect)
				left = append(left, roomLeft{id, r.lastDisconnect})
			}
			if s.srv.log.Enabled(LevelDebug) {
				s.srv.log.Debug("Removed room: ", id)
			}
		}
	}
	s.mu.Unlock()
	s.srv.metrics.rooms.Add(int64(-removed))
	for _, l := range left {
		store.stamp(l.id, l.at)
	}
}

type roomLeft struct {
	id string
	at time.Time
}

func (s *Server) join(c *Conn, roomID string) int {
	sh := s.shardFor(roomID)
	sh.mu.Lock()
	r := sh.rooms[roomID]
	created := r == nil
	if created {
		// Other shards create rooms concurrently, so claim a slot before checking.
		if s.metrics.rooms.Add(1) > int64(s.cfg.MaxRooms) {
			s.metrics.rooms.Add(-1)
			sh.mu.Unlock()
			return CloseOverloaded
		}
		r = &room{id: roomID, shard: sh, vars: make(map[string]*variable)}
		sh.rooms[roomID] = r
		s.metrics.roomsCreated.Add(1)
		if s.log.Enabled(LevelDebug) {
			s.log.Debug("Created room: ", roomID)
		}
	}
	if r.refs >= s.cfg.MaxClientsPerRoom {
		sh.mu.Unlock()
		return CloseOverloaded
	}
	r.refs++
	// Load holding only r.mu so other rooms don't wait for the disk. Taking
	// r.mu under the shard lock breaks lock order, but nobody else has r yet.
	load := created && s.cfg.Store != nil && s.cfg.Store.has(roomID)
	if load {
		r.mu.Lock()
	}
	sh.mu.Unlock()

	if load {
		r.unreadable = !s.loadRoom(r)
	} else {
		r.mu.Lock()
	}
	if r.unreadable {
		sh.mu.Lock()
		r.refs--
		if r.refs == 0 {
			delete(sh.rooms, roomID)
			s.metrics.rooms.Add(-1)
		}
		sh.mu.Unlock()
		r.mu.Unlock()
		return wsproto.CloseInternalError
	}
	r.clients = append(r.clients, c)
	c.room = r
	c.sentSeq = 0
	c.lastWriteSeq = 0
	if len(r.order) > 0 {
		asm := assemblerPool.Get().(*assembler)
		st, frames := r.catchUp(c, asm, r.order, s)
		st.record(s, frames)
		clear(asm.cand)
		assemblerPool.Put(asm)
		if c.sentSeq != r.seq && !r.queued {
			r.queued = true
			r.shard.enqueue(r, s.now())
		}
	}
	r.mu.Unlock()
	return 0
}

// source must contain every update c is missing: once it is all sent, c is
// marked as caught up to r.seq.
func (r *room) catchUp(c *Conn, asm *assembler, source []*variable, s *Server) (st frameStats, frames uint64) {
	cand := asm.cand[:0]
	for _, v := range source {
		if v.seq > c.sentSeq && v.writer != c.id {
			cand = append(cand, v)
		}
	}
	slices.SortFunc(cand, compareSeq)
	asm.cand = cand
	for len(cand) > 0 {
		if c.busy.Load() {
			return st, frames
		}
		n, size := 1, len(cand[0].msg)
		for n < len(cand) && size+1+len(cand[n].msg) <= s.cfg.MaxFrameSize {
			size += 1 + len(cand[n].msg)
			n++
		}
		var frame frameStats
		asm.custom, frame = asm.build(asm.custom[:0], cand[:n], c.deflate, s)
		switch c.write(asm.custom, frameData) {
		case writeBusy:
			return st, frames
		case writeOK:
			st.add(frame)
			frames++
			c.sentSeq = cand[n-1].seq
			cand = cand[n:]
		case writeClosed:
			cand = nil
		}
	}
	c.sentSeq = r.seq
	return st, frames
}

func (s *Server) leave(c *Conn) {
	r := c.room
	if r == nil {
		return
	}
	c.room = nil
	r.mu.Lock()
	if i := slices.Index(r.clients, c); i >= 0 {
		last := len(r.clients) - 1
		r.clients[i] = r.clients[last]
		r.clients[last] = nil
		r.clients = r.clients[:last]
	}
	r.shard.mu.Lock()
	r.refs--
	r.lastDisconnect = time.Now()
	// Drop empty rooms now, or anyone could use up MaxRooms by connecting.
	if r.refs == 0 && len(r.order) == 0 {
		delete(r.shard.rooms, r.id)
		s.metrics.rooms.Add(-1)
	} else if r.refs == 0 && s.cfg.Store != nil && r.seq != r.savedSeq {
		r.saveQueued = true
		s.saver.push(r, s.now())
	}
	r.shard.mu.Unlock()
	r.mu.Unlock()
}

func (r *room) addVariable(name string) *variable {
	v := &variable{name: name}
	v.msg = append(v.msg, `{"method":"set","name":`...)
	v.msg = appendJSONString(v.msg, name)
	v.msg = append(v.msg, `,"value":`...)
	v.prefixLen = len(v.msg)
	r.vars[name] = v
	r.order = append(r.order, v)
	return v
}

func (r *room) evictOldest(s *Server) {
	i := 0
	for j, v := range r.order {
		if v.seq < r.order[i].seq {
			i = j
		}
	}
	v := r.order[i]
	r.order = slices.Delete(r.order, i, i+1)
	delete(r.vars, v.name)
	// Leave an unsent value in dirty so clients that have the variable agree,
	// unless a flood of new names would grow dirty without bound.
	if v.seq > r.flushedSeq && len(r.dirty) > 2*s.cfg.MaxVariablesPerRoom {
		r.dirty = slices.DeleteFunc(r.dirty, func(d *variable) bool { return d == v })
	}
}

func (v *variable) setValue(valueJSON []byte) {
	v.msg = append(v.msg[:v.prefixLen], valueJSON...)
	v.msg = append(v.msg, '}')
	if cap(v.msg) > 4096 && cap(v.msg) > 4*len(v.msg) {
		v.msg = slices.Clone(v.msg)
	}
}

// name may alias a buffer that is about to be reused.
func (r *room) set(c *Conn, name string, valueJSON []byte) {
	s := c.srv
	r.mu.Lock()
	// Once stopping, the room's final save may already be written. Kicks
	// happen under r.mu, so a kicked c can't slip past this check.
	if s.stopping.Load() || c.kicked.Load() != 0 {
		r.mu.Unlock()
		return
	}
	v := r.vars[name]
	if v == nil {
		if len(r.vars) >= s.cfg.MaxVariablesPerRoom {
			r.evictOldest(s)
			s.metrics.evicted.Add(1)
		}
		v = r.addVariable(strings.Clone(name))
	}
	v.setValue(valueJSON)

	r.seq++
	if v.seq <= r.flushedSeq {
		r.dirty = append(r.dirty, v)
	}
	v.seq = r.seq
	v.writer = c.id
	c.lastWriteSeq = r.seq

	if s.cfg.Store != nil && !r.saveQueued {
		r.saveQueued = true
		s.saver.push(r, s.now()+int64(s.cfg.SaveInterval))
	}

	others := len(r.clients) - 1
	if others > 0 {
		if r.dirtySince == 0 {
			r.dirtySince = s.now()
		}
		if !r.queued {
			r.queued = true
			r.shard.enqueue(r, max(r.lastFlush+int64(s.cfg.FlushInterval), r.dirtySince))
		}
	}
	r.mu.Unlock()
	if others > 0 {
		s.metrics.forwarded.Add(uint64(others))
	}
}

func (r *room) flush(asm *assembler, s *Server, grid int64) (again bool) {
	newSeq := r.seq
	flushedSeq := r.flushedSeq

	dirty := r.dirty
	if len(dirty) > 1 {
		slices.SortFunc(dirty, compareSeq)
	}
	asm.chunksReady = false
	pending := -1
	for _, v := range dirty {
		pending += 1 + len(v.msg)
	}
	oneFrame := pending <= s.cfg.MaxFrameSize

	var shared [2][]byte
	var sharedStats [2]frameStats
	var sharedBuilt [2]bool
	var sharedCount [2]uint64

	var total frameStats
	var sends uint64
	lagging := 0

	for _, c := range r.clients {
		if c.sentSeq == newSeq {
			continue
		}
		if c.busy.Load() {
			lagging++
			continue
		}

		var frame []byte
		var st frameStats
		sharedIdx := -1
		switch {
		case oneFrame && c.sentSeq == flushedSeq && c.lastWriteSeq <= flushedSeq:
			sharedIdx = 0
			if c.deflate {
				sharedIdx = 1
			}
			if !sharedBuilt[sharedIdx] {
				sharedBuilt[sharedIdx] = true
				if c.deflate {
					shared[1], sharedStats[1] = asm.buildChunked(&asm.deflated, dirty, 0, flushedSeq, true, s)
				} else {
					asm.plain, sharedStats[0] = asm.build(asm.plain[:0], dirty, false, s)
					shared[0] = asm.plain
				}
			}
			frame = shared[sharedIdx]

		case oneFrame && c.sentSeq >= flushedSeq && c.deflate:
			frame, st = asm.buildChunked(&asm.custom, dirty, c.id, c.sentSeq, false, s)

		default:
			source := dirty
			if c.sentSeq < flushedSeq {
				source = r.order
			}
			st, frames := r.catchUp(c, asm, source, s)
			total.add(st)
			sends += frames
			if c.sentSeq != newSeq {
				lagging++
			}
			continue
		}

		if len(frame) == 0 {
			c.sentSeq = newSeq
			continue
		}
		switch c.write(frame, frameData) {
		case writeOK:
			c.sentSeq = newSeq
			if sharedIdx >= 0 {
				sharedCount[sharedIdx]++
			} else {
				total.add(st)
				sends++
			}
		case writeBusy:
			lagging++
		case writeClosed:
			c.sentSeq = newSeq
		}
	}

	for i := range shared {
		if n := sharedCount[i]; n > 0 {
			total.addN(sharedStats[i], n)
			sends += n
		}
	}
	if sends > 0 {
		total.record(s, sends)
	}
	if sends > 0 && r.dirtySince != 0 {
		s.metrics.sendDelay.observe(time.Duration(s.now()-r.dirtySince), sends)
	}
	if lagging > 0 {
		s.metrics.skippedSends.Add(uint64(lagging))
	}

	clear(asm.cand)
	clear(dirty)
	r.dirty = dirty[:0]
	r.flushedSeq = newSeq
	r.dirtySince = 0
	r.lastFlush = grid
	r.queued = lagging > 0
	return r.queued
}

func compareSeq(a, b *variable) int {
	if a.seq < b.seq {
		return -1
	}
	if a.seq > b.seq {
		return 1
	}
	return 0
}

type frameStats struct {
	sets     uint64
	rawBytes uint64
	wire     uint64
	deflated uint64
}

func (t *frameStats) add(s frameStats) {
	t.sets += s.sets
	t.rawBytes += s.rawBytes
	t.wire += s.wire
	t.deflated += s.deflated
}

func (t *frameStats) addN(s frameStats, n uint64) {
	t.sets += s.sets * n
	t.rawBytes += s.rawBytes * n
	t.wire += s.wire * n
	t.deflated += s.deflated * n
}

func (t frameStats) record(s *Server, frames uint64) {
	m := &s.metrics
	m.sent.Add(t.sets)
	m.sentBytes.Add(t.rawBytes)
	m.sentWireBytes.Add(t.wire)
	m.sentFrames.Add(frames)
	if t.deflated > 0 {
		m.sentDeflated.Add(t.deflated)
	}
}

// Without context takeover, independently compressed segments can be
// concatenated, so each chunk is compressed once and shared by every client.

type chunk struct {
	first, n int
	raw      int
	off, end int
	single   *variable
}

type assembler struct {
	def      *wsproto.Deflater
	defSmall *wsproto.Deflater

	plain    []byte
	deflated []byte
	custom   []byte
	joined   []byte
	cand     []*variable

	chunksReady bool
	chunks      []chunk
	arena       []byte
}

var assemblerPool = sync.Pool{New: func() any { return new(assembler) }}

func (a *assembler) deflaters(s *Server) {
	if a.def == nil {
		a.def = wsproto.NewDeflater(s.cfg.CompressionLevel)
		a.defSmall = wsproto.NewDeflater(s.cfg.SmallCompressionLevel)
	}
}

func (a *assembler) appendLines(dst []byte, vars []*variable, raw int, s *Server) []byte {
	joined := slices.Grow(a.joined[:0], raw)
	for i, v := range vars {
		if i > 0 {
			joined = append(joined, '\n')
		}
		joined = append(joined, v.msg...)
	}
	a.joined = joined
	if raw < s.cfg.MinCompressSize {
		return wsproto.AppendStoredSegment(dst, joined)
	}
	a.deflaters(s)
	s.metrics.segments.Add(1)
	if raw <= s.cfg.SmallMessageSize {
		return a.defSmall.AppendSegment(dst, joined)
	}
	return a.def.AppendSegment(dst, joined)
}

func (a *assembler) ensureSegment(v *variable, s *Server) {
	if v.segSeq == v.seq {
		if !v.segStored {
			s.metrics.segmentReuse.Add(1)
		}
		return
	}
	v.segSeq = v.seq
	v.segStored = true
	if len(v.msg) >= s.cfg.MinCompressSize {
		a.deflaters(s)
		v.seg = a.def.AppendSegment(v.seg[:0], v.msg)
		s.metrics.segments.Add(1)
		v.segStored = len(v.seg)+len(v.seg)/16 >= len(v.msg)
	}
	if v.segStored {
		v.seg = nil
	}
}

func (a *assembler) prepareChunks(dirty []*variable, s *Server) {
	a.chunks = a.chunks[:0]
	a.arena = a.arena[:0]
	size := s.cfg.ChunkSize
	for i := 0; i < len(dirty); {
		v := dirty[i]
		if len(v.msg) >= size {
			a.ensureSegment(v, s)
			ch := chunk{first: i, n: 1, raw: len(v.msg)}
			if v.segStored {
				ch.off = len(a.arena)
				a.arena = wsproto.AppendStoredSegment(a.arena, v.msg)
				ch.end = len(a.arena)
			} else {
				ch.single = v
			}
			a.chunks = append(a.chunks, ch)
			i++
			continue
		}
		j := i
		raw := -1
		for j < len(dirty) && len(dirty[j].msg) < size && raw < size {
			raw += len(dirty[j].msg) + 1
			j++
		}
		ch := chunk{first: i, n: j - i, raw: raw, off: len(a.arena)}
		a.arena = a.appendLines(a.arena, dirty[i:j], raw, s)
		ch.end = len(a.arena)
		a.chunks = append(a.chunks, ch)
		i = j
	}
}

func (a *assembler) buildChunked(bufp *[]byte, dirty []*variable, exclude, minSeq uint64, all bool, s *Server) ([]byte, frameStats) {
	if !a.chunksReady {
		a.prepareChunks(dirty, s)
		a.chunksReady = true
	}
	var st frameStats
	buf := append((*bufp)[:0], make([]byte, wsproto.MaxHeaderLen)...)
	raw := 0
	pieces := 0
	for i := range a.chunks {
		ch := &a.chunks[i]
		vars := dirty[ch.first : ch.first+ch.n]
		kept := ch.n
		keptRaw := ch.raw
		if !all {
			kept = 0
			keptRaw = -1
			for _, v := range vars {
				if v.seq > minSeq && v.writer != exclude {
					kept++
					keptRaw += len(v.msg) + 1
				}
			}
			if kept == 0 {
				continue
			}
		}
		if pieces > 0 {
			buf = append(buf, wsproto.SegmentJoinNewline...)
			raw++
		}
		pieces++
		raw += keptRaw
		st.sets += uint64(kept)
		switch {
		case kept < ch.n:
			cand := a.cand[:0]
			for _, v := range vars {
				if v.seq > minSeq && v.writer != exclude {
					cand = append(cand, v)
				}
			}
			a.cand = cand
			buf = a.appendLines(buf, cand, keptRaw, s)
		case ch.single != nil:
			buf = append(buf, ch.single.seg...)
		default:
			buf = append(buf, a.arena[ch.off:ch.end]...)
		}
	}
	*bufp = buf
	if pieces == 0 {
		return nil, st
	}
	st.rawBytes = uint64(raw)

	payloadLen := len(buf) - wsproto.MaxHeaderLen
	if payloadLen >= raw {
		cand := a.cand[:0]
		for _, v := range dirty {
			if all || v.seq > minSeq && v.writer != exclude {
				cand = append(cand, v)
			}
		}
		a.cand = cand
		*bufp, st = a.build(buf[:0], cand, false, s)
		return *bufp, st
	}
	var hdr [wsproto.MaxHeaderLen]byte
	h := wsproto.AppendHeader(hdr[:0], wsproto.OpText, true, payloadLen)
	start := wsproto.MaxHeaderLen - len(h)
	copy(buf[start:], h)
	frame := buf[start:]
	st.wire = uint64(len(frame))
	st.deflated = 1
	return frame, st
}

func (a *assembler) build(dst []byte, vars []*variable, deflate bool, s *Server) ([]byte, frameStats) {
	rawLen := len(vars) - 1
	for _, v := range vars {
		rawLen += len(v.msg)
	}
	st := frameStats{sets: uint64(len(vars)), rawBytes: uint64(rawLen)}

	if deflate && rawLen >= s.cfg.MinCompressSize {
		start := len(dst)
		dst = append(dst, make([]byte, wsproto.MaxHeaderLen)...)
		if rawLen <= s.cfg.SmallMessageSize {
			dst = a.appendLines(dst, vars, rawLen, s)
		} else {
			for i, v := range vars {
				if i > 0 {
					dst = append(dst, wsproto.SegmentJoinNewline...)
				}
				a.ensureSegment(v, s)
				if v.segStored {
					dst = wsproto.AppendStoredSegment(dst, v.msg)
				} else {
					dst = append(dst, v.seg...)
				}
			}
		}
		payloadLen := len(dst) - start - wsproto.MaxHeaderLen
		if payloadLen < rawLen {
			var hdr [wsproto.MaxHeaderLen]byte
			h := wsproto.AppendHeader(hdr[:0], wsproto.OpText, true, payloadLen)
			copy(dst[start:], h)
			copy(dst[start+len(h):], dst[start+wsproto.MaxHeaderLen:])
			dst = dst[:start+len(h)+payloadLen]
			st.wire = uint64(len(dst) - start)
			st.deflated = 1
			return dst, st
		}
		dst = dst[:start]
	}

	dst = slices.Grow(dst, wsproto.MaxHeaderLen+rawLen)
	start := len(dst)
	dst = wsproto.AppendHeader(dst, wsproto.OpText, false, rawLen)
	for i, v := range vars {
		if i > 0 {
			dst = append(dst, '\n')
		}
		dst = append(dst, v.msg...)
	}
	st.wire = uint64(len(dst) - start)
	return dst, st
}
