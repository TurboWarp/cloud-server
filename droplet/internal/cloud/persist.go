package cloud

import (
	"errors"
	"io/fs"
	"slices"
	"strconv"
	"sync"
	"time"
)

type saveEntry struct {
	r   *room
	due int64
}

type saver struct {
	mu    sync.Mutex
	queue []saveEntry
	flush chan chan struct{}

	// Used only by runSaver, so not guarded by mu.
	due       []saveEntry
	buf       []byte
	vars      []*variable
	problem   string
	problemAt time.Time
}

func (sv *saver) push(r *room, due int64) {
	sv.mu.Lock()
	sv.queue = append(sv.queue, saveEntry{r, due})
	sv.mu.Unlock()
}

func (s *Server) runSaver() {
	tick := time.NewTicker(s.cfg.SaveTick)
	defer tick.Stop()
	sweep := time.NewTicker(s.cfg.SweepInterval)
	defer sweep.Stop()
	for {
		select {
		case <-tick.C:
			s.saveDue()
		case <-sweep.C:
			s.sweepStore()
		case done := <-s.saver.flush:
			s.saveAll()
			close(done)
		case <-s.done:
			return
		}
	}
}

func (s *Server) saveDue() {
	sv := &s.saver
	now := s.now()
	due := sv.due[:0]
	sv.mu.Lock()
	keep := sv.queue[:0]
	for _, e := range sv.queue {
		if e.due <= now {
			due = append(due, e)
		} else {
			keep = append(keep, e)
		}
	}
	clear(sv.queue[len(keep):])
	sv.queue = keep
	sv.mu.Unlock()
	for _, e := range due {
		s.saveRoom(e.r)
	}
	clear(due)
	sv.due = due[:0]
}

func (s *Server) saveRoom(r *room) {
	st := s.cfg.Store
	sv := &s.saver
	sh := r.shard

	r.mu.Lock()
	r.saveQueued = false
	if r.seq == r.savedSeq || len(r.order) == 0 {
		r.mu.Unlock()
		return
	}
	// Only the current room for this ID may write its file, and it must not be
	// forgotten mid-write.
	sh.mu.Lock()
	current := sh.rooms[r.id] == r
	if current {
		r.saving = true
	}
	sh.mu.Unlock()
	if !current {
		r.mu.Unlock()
		return
	}
	defer func() {
		sh.mu.Lock()
		r.saving = false
		sh.mu.Unlock()
	}()

	size := len(appendStoredHeader(sv.buf[:0], r.id))
	for _, v := range r.order {
		size += len(v.msg) + 1
	}
	refusal := st.admit(r.id, size)
	if refusal != storeAdmitted {
		// An outgrown room's old copy would come back as current once the room
		// leaves memory.
		outgrown := refusal == storeRoomTooLarge && r.stored
		if outgrown {
			r.stored = false
		}
		r.mu.Unlock()
		if outgrown {
			if err := st.remove(r.id); err != nil {
				s.storeProblem(storeOpDelete, r.id, err)
			}
		}
		s.metrics.storeRefused[refusal-1].Add(1)
		if s.log.Enabled(LevelDebug) {
			s.log.Debug("Not storing room ", r.id, " (", strconv.Itoa(size), " bytes): ", storeRefusalNames[refusal-1])
		}
		return
	}
	// Oldest first, so eviction order survives a reload.
	vars := append(sv.vars[:0], r.order...)
	slices.SortFunc(vars, compareSeq)
	buf := appendStoredHeader(sv.buf[:0], r.id)
	for _, v := range vars {
		buf = append(buf, v.msg...)
		buf = append(buf, '\n')
	}
	clear(vars)
	sv.vars = vars
	seq := r.seq
	r.mu.Unlock()

	err := st.write(r.id, buf)
	if cap(buf) <= 256*1024 {
		sv.buf = buf
	} else {
		sv.buf = nil
	}

	r.mu.Lock()
	if err == nil {
		r.savedSeq = seq
		r.stored = true
	} else if !r.saveQueued {
		r.saveQueued = true
		sv.push(r, s.now()+int64(s.cfg.SaveInterval))
	}
	r.mu.Unlock()

	if err != nil {
		s.storeProblem(storeOpWrite, r.id, err)
		return
	}
	s.metrics.storeWrites.Add(1)
	s.metrics.storeWrittenBytes.Add(uint64(len(buf)))
}

func (s *Server) storeProblem(op int, roomID string, err error) {
	s.metrics.storeErrors[op].Add(1)
	sv := &s.saver
	text := err.Error()
	var pe *fs.PathError
	if errors.As(err, &pe) {
		// Drop the path, which differs per room.
		text = pe.Err.Error()
	}
	text = "Could not " + storeOpNames[op] + " stored room: " + text
	sv.mu.Lock()
	repeat := text == sv.problem && time.Since(sv.problemAt) < time.Minute
	if !repeat {
		sv.problem, sv.problemAt = text, time.Now()
	}
	sv.mu.Unlock()
	if !repeat {
		s.log.Error(text, " (room ", roomID, ")")
	}
}

// A room must never start empty and then overwrite a file that is fine.
func (s *Server) loadRoom(r *room) bool {
	st := s.cfg.Store
	data, err := st.read(r.id)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil && err != errStoredTooLarge {
		s.storeProblem(storeOpRead, r.id, err)
		return false
	}
	id, rest, ok := parseStoredHeader(data)
	if err != nil || !ok || id != r.id {
		what := "not the file of this room"
		if err != nil {
			what = err.Error()
		}
		problem := errors.New(what + "; moved out of the way as " + storedFileName(r.id) + badSuffix)
		if err := st.quarantine(r.id); err != nil {
			s.storeProblem(storeOpRead, r.id, err)
			return false
		}
		s.storeProblem(storeOpRead, r.id, problem)
		return true
	}
	trimmed := false
	skipped := eachStoredVariable(rest, func(name string, valueJSON []byte) {
		v := r.vars[name]
		if v == nil {
			if len(r.vars) >= s.cfg.MaxVariablesPerRoom {
				r.evictOldest(s)
				trimmed = true
			}
			v = r.addVariable(name)
		}
		v.setValue(valueJSON)
		r.seq++
		v.seq = r.seq
	})
	if skipped > 0 {
		s.storeProblem(storeOpRead, r.id, errors.New(strconv.Itoa(skipped)+" invalid lines were ignored"))
	}
	r.flushedSeq = r.seq
	r.savedSeq = r.seq
	if trimmed {
		// Rewrite, so dropped variables don't return if the limit is raised.
		r.savedSeq = 0
	}
	r.stored = true
	s.metrics.storeLoads.Add(1)
	if s.log.Enabled(LevelDebug) {
		s.log.Debug("Loaded room: ", r.id)
	}
	return true
}

func (s *Server) sweepStore() {
	st := s.cfg.Store
	removed := 0
	cutoff := time.Now().Add(-s.cfg.Retention)
	for _, id := range st.inactiveSince(cutoff) {
		sh := s.shardFor(id)
		// Holding the shard lock keeps the room from being loaded mid-delete.
		sh.mu.Lock()
		// Recheck under the lock: its last use may have just been updated.
		if sh.rooms[id] == nil && st.inactive(id, cutoff) {
			if err := st.remove(id); err != nil {
				s.storeProblem(storeOpDelete, id, err)
			} else {
				removed++
			}
		}
		sh.mu.Unlock()
	}
	if removed > 0 {
		s.metrics.storeExpired.Add(uint64(removed))
		s.log.Info("Deleted ", strconv.Itoa(removed), " stored rooms that were not used for ", s.cfg.Retention.String())
	}
}

func (s *Server) saveAll() {
	st := s.cfg.Store
	now := time.Now()
	for _, r := range s.allRooms() {
		s.saveRoom(r)
		r.mu.Lock()
		stored := r.stored
		r.mu.Unlock()
		if !stored {
			continue
		}
		at := now
		r.shard.mu.Lock()
		if r.refs == 0 {
			at = r.lastDisconnect
		}
		r.shard.mu.Unlock()
		st.markActive(r.id, at)
		st.stamp(r.id, at)
	}
}

func (s *Server) Shutdown() {
	if s.cfg.Store == nil {
		return
	}
	s.stopping.Store(true)
	done := make(chan struct{})
	select {
	case s.saver.flush <- done:
		<-done
	case <-s.done:
	}
}
