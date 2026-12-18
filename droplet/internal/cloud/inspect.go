package cloud

import (
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
)

type RoomInfo struct {
	ID        string  `json:"id"`
	Clients   int     `json:"clients"`
	Variables int     `json:"variables"`
	Bytes     int     `json:"bytes"`
	Sets      uint64  `json:"sets"`
	Busy      int     `json:"busy"`
	EmptyFor  float64 `json:"emptyFor,omitempty"`
	Stored    bool    `json:"stored,omitempty"`
}

type ClientInfo struct {
	ID         uint64  `json:"id"`
	Room       string  `json:"room"`
	Username   string  `json:"username"`
	Address    string  `json:"address,omitempty"`
	UserAgent  string  `json:"userAgent"`
	Origin     string  `json:"origin,omitempty"`
	Age        float64 `json:"age"`
	Compressed bool    `json:"compressed"`
	Busy       bool    `json:"busy"`
	Behind     uint64  `json:"behind"`
}

type VariableInfo struct {
	Name   string `json:"name"`
	Bytes  int    `json:"bytes"`
	Value  string `json:"value"`
	SetAt  uint64 `json:"setAt"`
	Writer uint64 `json:"writer"`
}

type RoomDetail struct {
	RoomInfo
	BlockedBy  []BlockMatch   `json:"blockedBy,omitempty"`
	Cold       bool           `json:"cold,omitempty"`
	LastActive int64          `json:"lastActive,omitempty"`
	Members    []ClientInfo   `json:"members"`
	Vars       []VariableInfo `json:"vars"`
}

const valuePreview = 200

// Lock order is room then shard, so rooms are locked only after this returns.
func (s *Server) allRooms() []*room {
	var rooms []*room
	for _, sh := range s.shards {
		sh.mu.Lock()
		for _, r := range sh.rooms {
			rooms = append(rooms, r)
		}
		sh.mu.Unlock()
	}
	return rooms
}

func (r *room) info(now time.Time) RoomInfo {
	info := RoomInfo{ID: r.id, Clients: len(r.clients), Variables: len(r.order), Sets: r.seq, Stored: r.stored}
	for _, v := range r.order {
		info.Bytes += len(v.msg) - v.prefixLen - 1
	}
	for _, c := range r.clients {
		if c.busy.Load() {
			info.Busy++
		}
	}
	// Not len(r.clients): refs also counts clients still joining.
	r.shard.mu.Lock()
	if r.refs == 0 {
		info.EmptyFor = now.Sub(r.lastDisconnect).Seconds()
	}
	r.shard.mu.Unlock()
	return info
}

func (r *room) members(dst []ClientInfo, now time.Time) []ClientInfo {
	for _, c := range r.clients {
		dst = append(dst, ClientInfo{
			ID:         c.id,
			Room:       r.id,
			Username:   c.username,
			Address:    c.ip,
			UserAgent:  c.userAgent,
			Origin:     c.origin,
			Age:        now.Sub(c.connectedAt).Seconds(),
			Compressed: c.deflate,
			Busy:       c.busy.Load(),
			Behind:     r.seq - c.sentSeq,
		})
	}
	return dst
}

func (s *Server) Rooms() []RoomInfo {
	now := time.Now()
	rooms := s.allRooms()
	infos := make([]RoomInfo, 0, len(rooms))
	for _, r := range rooms {
		r.mu.Lock()
		infos = append(infos, r.info(now))
		r.mu.Unlock()
	}
	return infos
}

func (s *Server) AllClients() []ClientInfo {
	now := time.Now()
	clients := []ClientInfo{}
	for _, r := range s.allRooms() {
		r.mu.Lock()
		clients = r.members(clients, now)
		r.mu.Unlock()
	}
	return clients
}

func (s *Server) Room(id string) (RoomDetail, bool) {
	return s.roomDetail(id, valuePreview)
}

// VariableValue returns a variable's value as text: a string value without
// its JSON quoting, anything else as JSON.
func (s *Server) VariableValue(roomID, name string) (string, bool) {
	d, ok := s.roomDetail(roomID, math.MaxInt)
	if !ok {
		return "", false
	}
	for _, v := range d.Vars {
		if v.Name == name {
			var text string
			if json.Unmarshal([]byte(v.Value), &text) == nil {
				return text, true
			}
			return v.Value, true
		}
	}
	return "", false
}

func (s *Server) roomDetail(id string, preview int) (RoomDetail, bool) {
	sh := s.shardFor(id)
	sh.mu.Lock()
	r := sh.rooms[id]
	sh.mu.Unlock()
	if r == nil {
		return s.storedRoom(id, preview)
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	d := RoomDetail{RoomInfo: r.info(now), Members: r.members([]ClientInfo{}, now), Vars: []VariableInfo{}}
	d.BlockedBy = s.roomBlocks(id)
	for _, v := range r.order {
		value := v.msg[v.prefixLen : len(v.msg)-1]
		d.Vars = append(d.Vars, VariableInfo{
			Name:   v.name,
			Bytes:  len(value),
			Value:  string(value[:min(len(value), preview)]),
			SetAt:  v.seq,
			Writer: v.writer,
		})
	}
	return d, true
}

func (s *Server) HasStore() bool { return s.cfg.Store != nil }

func (s *Server) storedRoom(id string, preview int) (RoomDetail, bool) {
	st := s.cfg.Store
	if st == nil || !st.has(id) {
		return RoomDetail{}, false
	}
	data, err := st.read(id)
	if err != nil {
		return RoomDetail{}, false
	}
	st.mu.Lock()
	stored, ok := st.rooms[id]
	st.mu.Unlock()
	if !ok {
		return RoomDetail{}, false
	}
	d := RoomDetail{Cold: true, LastActive: stored.active * 1000, Members: []ClientInfo{}, Vars: []VariableInfo{}}
	d.ID, d.Stored = id, true
	d.BlockedBy = s.roomBlocks(id)
	if stored, rest, ok := parseStoredHeader(data); ok && stored == id {
		eachStoredVariable(rest, func(name string, value []byte) {
			d.Vars = append(d.Vars, VariableInfo{Name: name, Bytes: len(value), Value: string(value[:min(len(value), preview)])})
			d.Bytes += len(value)
		})
	}
	d.Variables = len(d.Vars)
	return d, true
}

type StoredRoomInfo struct {
	ID         string `json:"id"`
	Bytes      int64  `json:"bytes"`
	LastActive int64  `json:"lastActive"`
	InMemory   bool   `json:"inMemory,omitempty"`
}

type StoredRooms struct {
	Rooms        int              `json:"rooms"`
	Bytes        int64            `json:"bytes"`
	MaxRooms     int              `json:"maxRooms"`
	MaxBytes     int64            `json:"maxBytes"`
	MaxRoomBytes int              `json:"maxRoomBytes"`
	Retention    float64          `json:"retention"`
	Matched      int              `json:"matched"`
	List         []StoredRoomInfo `json:"list"`
}

func (s *Server) StoredRooms(query, sortBy string, descending bool, limit int) (StoredRooms, bool) {
	st := s.cfg.Store
	if st == nil {
		return StoredRooms{}, false
	}
	out := StoredRooms{
		MaxRooms:     st.limits.MaxRooms,
		MaxBytes:     st.limits.MaxBytes,
		MaxRoomBytes: st.limits.MaxRoomBytes,
		Retention:    s.cfg.Retention.Seconds(),
	}
	query = strings.ToLower(query)
	list := []StoredRoomInfo{}
	st.mu.Lock()
	out.Rooms, out.Bytes = len(st.rooms), st.bytes
	for id, r := range st.rooms {
		if query == "" || strings.Contains(strings.ToLower(id), query) {
			list = append(list, StoredRoomInfo{ID: id, Bytes: r.size, LastActive: r.active * 1000})
		}
	}
	st.mu.Unlock()

	slices.SortFunc(list, func(a, b StoredRoomInfo) int {
		c := 0
		switch sortBy {
		case "bytes":
			c = cmp.Compare(a.Bytes, b.Bytes)
		case "lastActive":
			c = cmp.Compare(a.LastActive, b.LastActive)
		}
		if c == 0 {
			c = strings.Compare(a.ID, b.ID)
		}
		if descending {
			c = -c
		}
		return c
	})
	out.Matched = len(list)
	list = list[:min(len(list), max(limit, 0))]
	for i := range list {
		sh := s.shardFor(list[i].ID)
		sh.mu.Lock()
		list[i].InMemory = sh.rooms[list[i].ID] != nil
		sh.mu.Unlock()
	}
	out.List = list
	return out, true
}

var (
	ErrNoStore      = errors.New("no data directory is configured")
	ErrNotStored    = errors.New("the room is not stored")
	ErrRoomInMemory = errors.New("the room is in memory")
)

func (s *Server) DeleteStored(id string) error {
	st := s.cfg.Store
	if st == nil {
		return ErrNoStore
	}
	sh := s.shardFor(id)
	// Keeps the room from being loaded mid-delete.
	sh.mu.Lock()
	defer sh.mu.Unlock()
	// A room in memory would just be written again.
	if sh.rooms[id] != nil {
		return ErrRoomInMemory
	}
	if !st.has(id) {
		return ErrNotStored
	}
	if err := st.remove(id); err != nil {
		s.storeProblem(storeOpDelete, id, err)
		return err
	}
	s.metrics.storeDeleted.Add(1)
	s.log.Info("Deleted stored room: ", id)
	return nil
}
