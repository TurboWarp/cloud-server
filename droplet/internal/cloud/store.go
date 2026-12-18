package cloud

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Store struct {
	dir     string
	limits  StoreLimits
	lock    *os.File
	skipped int

	mu    sync.Mutex
	rooms map[string]storedRoom
	bytes int64
}

type StoreLimits struct {
	MaxBytes     int64
	MaxRooms     int
	MaxRoomBytes int
}

type storedRoom struct {
	size   int64
	active int64
}

const (
	storedSuffix = ".room"
	tempSuffix   = ".tmp"
	badSuffix    = ".bad"
	// File names are limited to 255 bytes.
	maxStoredName = 200
	maxStoredFile = 32 << 20
)

var errStoredTooLarge = errors.New("file is too large to be a room")

type storeRefusal int

const (
	storeAdmitted storeRefusal = iota
	storeFull
	storeRoomTooLarge
)

func OpenStore(dir string, limits StoreLimits) (*Store, error) {
	if limits.MaxBytes == 0 {
		limits.MaxBytes = 1 << 30
	}
	if limits.MaxRooms == 0 {
		limits.MaxRooms = 250000
	}
	if limits.MaxRoomBytes == 0 {
		limits.MaxRoomBytes = 1 << 20
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// Two servers' in-memory accounting of one directory would both be wrong.
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := flock(lock, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, fmt.Errorf("%s is in use by another server", dir)
		}
		return nil, err
	}
	st := &Store{dir: dir, limits: limits, lock: lock, rooms: make(map[string]storedRoom)}
	if err := st.scan(); err != nil {
		lock.Close()
		return nil, err
	}
	return st, nil
}

func (st *Store) Close() {
	st.lock.Close()
}

func (st *Store) scan() error {
	d, err := os.Open(st.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	for {
		entries, err := d.ReadDir(1024)
		for _, e := range entries {
			name := e.Name()
			if strings.HasSuffix(name, tempSuffix) {
				os.Remove(filepath.Join(st.dir, name))
				continue
			}
			if !strings.HasSuffix(name, storedSuffix) {
				continue
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				st.skipped++
				continue
			}
			id, ok := roomIDFromFileName(name)
			if !ok {
				id, ok = st.readID(name)
			}
			if !ok || !isValidRoomID(id) || storedFileName(id) != name {
				st.skipped++
				continue
			}
			st.rooms[id] = storedRoom{size: info.Size(), active: info.ModTime().Unix()}
			st.bytes += info.Size()
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (st *Store) readID(name string) (string, bool) {
	f, err := os.Open(filepath.Join(st.dir, name))
	if err != nil {
		return "", false
	}
	defer f.Close()
	buf := make([]byte, 8192)
	n, _ := io.ReadFull(f, buf)
	id, _, ok := parseStoredHeader(buf[:n])
	return id, ok
}

// Escaping keeps an ID from forming a path such as ../x, and upper case is
// escaped too, for case-insensitive file systems.
func storedFileName(id string) string {
	plain := true
	for i := 0; i < len(id); i++ {
		if !isPlainNameByte(id[i]) {
			plain = false
			break
		}
	}
	if plain && len(id) <= maxStoredName {
		return id + storedSuffix
	}
	name := make([]byte, 0, len(id)+16)
	for i := 0; i < len(id) && len(name) <= maxStoredName; i++ {
		if c := id[i]; isPlainNameByte(c) {
			name = append(name, c)
		} else {
			name = append(name, '%', hexDigits[c>>4], hexDigits[c&0xf])
		}
	}
	if len(name) > maxStoredName {
		// '=' never appears in an escaped name, so these can't collide.
		sum := sha256.Sum256([]byte(id))
		return "=" + hex.EncodeToString(sum[:]) + storedSuffix
	}
	return string(name) + storedSuffix
}

func isPlainNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

func roomIDFromFileName(name string) (string, bool) {
	name = strings.TrimSuffix(name, storedSuffix)
	if name == "" || name[0] == '=' {
		return "", false
	}
	if !strings.Contains(name, "%") {
		return name, true
	}
	id := make([]byte, 0, len(name))
	for i := 0; i < len(name); i++ {
		if name[i] != '%' {
			id = append(id, name[i])
			continue
		}
		if i+2 >= len(name) {
			return "", false
		}
		b, err := hex.DecodeString(name[i+1 : i+3])
		if err != nil {
			return "", false
		}
		id = append(id, b[0])
		i += 2
	}
	return string(id), true
}

func (st *Store) path(id string) string {
	return filepath.Join(st.dir, storedFileName(id))
}

func (st *Store) has(id string) bool {
	st.mu.Lock()
	_, ok := st.rooms[id]
	st.mu.Unlock()
	return ok
}

// Nothing is evicted to make space, so filling the store can't push out
// other rooms.
func (st *Store) admit(id string, size int) storeRefusal {
	if size > st.limits.MaxRoomBytes {
		return storeRoomTooLarge
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	old, ok := st.rooms[id]
	if ok && int64(size) <= old.size {
		return storeAdmitted
	}
	if !ok && len(st.rooms) >= st.limits.MaxRooms || st.bytes-old.size+int64(size) > st.limits.MaxBytes {
		return storeFull
	}
	return storeAdmitted
}

func (st *Store) write(id string, data []byte) error {
	// Sync the directory only for a new room: without it a crash could lose the
	// room entirely, while an existing room at worst keeps its previous copy.
	if err := writeFileAtomic(st.path(id), data, 0o644, !st.has(id)); err != nil {
		return err
	}
	st.mu.Lock()
	st.bytes += int64(len(data)) - st.rooms[id].size
	st.rooms[id] = storedRoom{size: int64(len(data)), active: time.Now().Unix()}
	st.mu.Unlock()
	return nil
}

func (st *Store) read(id string) ([]byte, error) {
	f, err := os.Open(st.path(id))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			st.forget(id)
		}
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxStoredFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxStoredFile {
		return nil, errStoredTooLarge
	}
	return data, nil
}

func (st *Store) forget(id string) {
	st.mu.Lock()
	if r, ok := st.rooms[id]; ok {
		st.bytes -= r.size
		delete(st.rooms, id)
	}
	st.mu.Unlock()
}

func (st *Store) remove(id string) error {
	err := os.Remove(st.path(id))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	st.forget(id)
	return nil
}

func (st *Store) markActive(id string, at time.Time) {
	st.mu.Lock()
	if r, ok := st.rooms[id]; ok {
		r.active = at.Unix()
		st.rooms[id] = r
	}
	st.mu.Unlock()
}

func (st *Store) stamp(id string, at time.Time) {
	if st.has(id) {
		os.Chtimes(st.path(id), time.Time{}, at)
	}
}

func (st *Store) inactive(id string, before time.Time) bool {
	st.mu.Lock()
	r, ok := st.rooms[id]
	st.mu.Unlock()
	return ok && r.active < before.Unix()
}

func (st *Store) quarantine(id string) error {
	path := st.path(id)
	err := os.Rename(path, path+badSuffix)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		// Still there: forgetting it would let an empty room overwrite it.
		return err
	}
	st.forget(id)
	return nil
}

func (st *Store) inactiveSince(before time.Time) []string {
	cutoff := before.Unix()
	var ids []string
	st.mu.Lock()
	for id, r := range st.rooms {
		if r.active < cutoff {
			ids = append(ids, id)
		}
	}
	st.mu.Unlock()
	return ids
}

func (st *Store) Usage() (rooms int, bytes int64, skipped int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.rooms), st.bytes, st.skipped
}

const storedHeaderMethod = "room"

func appendStoredHeader(dst []byte, id string) []byte {
	dst = append(dst, `{"method":"`+storedHeaderMethod+`","project_id":`...)
	dst = appendJSONString(dst, id)
	return append(dst, '}', '\n')
}

func parseStoredHeader(data []byte) (id string, rest []byte, ok bool) {
	line := data
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		line, rest = data[:i], data[i+1:]
	}
	m, ok := parseMessage(line)
	if !ok || !m.method.stringEquals(storedHeaderMethod) || m.projectID.kind != kindString {
		return "", nil, false
	}
	return decodeJSONString(m.projectID), rest, true
}

func eachStoredVariable(rest []byte, fn func(name string, valueJSON []byte)) (skipped int) {
	var scratch [32]byte
	for len(rest) > 0 {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		if isBlank(line) {
			continue
		}
		m, ok := parseMessage(line)
		if !ok || !m.method.stringEquals("set") || m.name.kind != kindString {
			skipped++
			continue
		}
		name := decodeJSONString(m.name)
		value, ok := valueJSON(scratch[:0], m.value)
		if !ok || !isValidVariableName(name) {
			skipped++
			continue
		}
		fn(name, value)
	}
	return skipped
}
