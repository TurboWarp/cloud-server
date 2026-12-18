package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	BlockRoom            = "room"
	BlockRoomPattern     = "room_pattern"
	BlockUsername        = "username"
	BlockUsernamePattern = "username_pattern"
)

var BlockKinds = [...]string{BlockRoom, BlockRoomPattern, BlockUsername, BlockUsernamePattern}

const (
	blockedRoom = iota
	blockedRoomPattern
	blockedUsername
	blockedUsernamePattern
	notBlocked = -1
)

var (
	ErrNoBlocklist  = errors.New("no blocklist is configured")
	ErrInvalidBlock = errors.New("invalid block")
)

const (
	maxBlockReason  = 200
	maxBlockPattern = 200
)

type BlockEntry struct {
	Reason string    `json:"reason,omitempty"`
	Added  time.Time `json:"added"`
}

// Readers share a Blocks without locking, so it is never modified once stored.
type Blocks struct {
	Rooms            map[string]BlockEntry `json:"rooms"`
	RoomPatterns     map[string]BlockEntry `json:"room_patterns"`
	Usernames        map[string]BlockEntry `json:"usernames"`
	UsernamePatterns map[string]BlockEntry `json:"username_patterns"`

	roomPatterns     []compiledPattern
	usernamePatterns []compiledPattern
}

func (l *Blocks) table(kind int) *map[string]BlockEntry {
	switch kind {
	case blockedRoom:
		return &l.Rooms
	case blockedRoomPattern:
		return &l.RoomPatterns
	case blockedUsername:
		return &l.Usernames
	}
	return &l.UsernamePatterns
}

func (l *Blocks) Entries(kind string) map[string]BlockEntry {
	i := slices.Index(BlockKinds[:], kind)
	if i < 0 {
		return nil
	}
	return *l.table(i)
}

type compiledPattern struct {
	source string
	re     *regexp.Regexp
}

func compilePattern(source string) (*regexp.Regexp, error) {
	if source == "" || len(source) > maxBlockPattern {
		return nil, fmt.Errorf("a pattern is 1 to %d characters", maxBlockPattern)
	}
	re, err := regexp.Compile("(?i)" + source)
	if err != nil {
		// Hide the (?i) we added.
		return nil, errors.New(strings.Replace(err.Error(), "`(?i)", "`", 1))
	}
	if re.MatchString("") {
		return nil, errors.New("the pattern matches an empty string, so it would block everything")
	}
	return re, nil
}

func compilePatterns(entries map[string]BlockEntry) ([]compiledPattern, error) {
	compiled := make([]compiledPattern, 0, len(entries))
	for source := range entries {
		re, err := compilePattern(source)
		if err != nil {
			return nil, fmt.Errorf("pattern %q: %w", source, err)
		}
		compiled = append(compiled, compiledPattern{source, re})
	}
	// Deterministic order, so the first match reported is stable.
	slices.SortFunc(compiled, func(a, b compiledPattern) int { return strings.Compare(a.source, b.source) })
	return compiled, nil
}

func (l *Blocks) compile() (err error) {
	if l.roomPatterns, err = compilePatterns(l.RoomPatterns); err != nil {
		return err
	}
	l.usernamePatterns, err = compilePatterns(l.UsernamePatterns)
	return err
}

func (l *Blocks) room(id string) (kind int, entry string) {
	if _, ok := l.Rooms[id]; ok {
		return blockedRoom, id
	}
	for i := range l.roomPatterns {
		if l.roomPatterns[i].re.MatchString(id) {
			return blockedRoomPattern, l.roomPatterns[i].source
		}
	}
	return notBlocked, ""
}

func stripUsername(buf *[MaxUsernameLength]byte, name string) []byte {
	stripped := buf[:0]
	for i := 0; i < len(name) && len(stripped) < len(buf); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			stripped = append(stripped, c)
		}
	}
	return stripped
}

func (l *Blocks) username(name string) (kind int, entry string) {
	if len(l.Usernames) > 0 {
		lower := strings.ToLower(name)
		if _, ok := l.Usernames[lower]; ok {
			return blockedUsername, lower
		}
	}
	if len(l.usernamePatterns) > 0 {
		var buf [MaxUsernameLength]byte
		stripped := stripUsername(&buf, name)
		for i := range l.usernamePatterns {
			if l.usernamePatterns[i].re.Match(stripped) {
				return blockedUsernamePattern, l.usernamePatterns[i].source
			}
		}
	}
	return notBlocked, ""
}

func parseBlocks(data []byte) (*Blocks, error) {
	list := &Blocks{}
	if err := json.Unmarshal(data, list); err != nil {
		return nil, err
	}
	// The file may have been edited by hand.
	for name, entry := range list.Usernames {
		if lower := strings.ToLower(name); lower != name {
			delete(list.Usernames, name)
			list.Usernames[lower] = entry
		}
	}
	if err := list.compile(); err != nil {
		return nil, err
	}
	return list, nil
}

type Blocklist struct {
	path string
	cur  atomic.Pointer[Blocks]

	mu   sync.Mutex
	seen fs.FileInfo
}

func OpenBlocklist(path string) (*Blocklist, error) {
	b := &Blocklist{path: path}
	b.cur.Store(&Blocks{})
	if _, err := b.Reload(); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Blocklist) List() *Blocks {
	return b.cur.Load()
}

func (b *Blocklist) Reload() (changed bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	info, err := os.Stat(b.path)
	if errors.Is(err, fs.ErrNotExist) {
		info, err = nil, nil
	}
	if err != nil {
		return false, err
	}
	if sameFile(b.seen, info) {
		return false, nil
	}
	list, err := b.read()
	if err != nil {
		var bad *badBlocklistError
		if errors.As(err, &bad) {
			b.seen = info
		}
		return false, err
	}
	b.seen = info
	old := b.cur.Swap(list)
	return !old.equal(list), nil
}

func (l *Blocks) equal(other *Blocks) bool {
	for kind := range BlockKinds {
		if !maps.Equal(*l.table(kind), *other.table(kind)) {
			return false
		}
	}
	return true
}

func sameFile(a, b fs.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size()
}

func (b *Blocklist) read() (*Blocks, error) {
	data, err := os.ReadFile(b.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// Missing, or empty while someone creates it by hand.
	if len(strings.TrimSpace(string(data))) == 0 {
		return &Blocks{}, nil
	}
	list, err := parseBlocks(data)
	if err != nil {
		return nil, &badBlocklistError{b.path, err}
	}
	return list, nil
}

type badBlocklistError struct {
	path string
	err  error
}

func (e *badBlocklistError) Error() string { return e.path + ": " + e.err.Error() }
func (e *badBlocklistError) Unwrap() error { return e.err }

func normalizeBlock(kind, value string) (string, error) {
	switch kind {
	case BlockRoom:
		// Room IDs may contain lone surrogates, which the JSON file can't.
		if isValidRoomID(value) && utf8.ValidString(value) {
			return value, nil
		}
	case BlockUsername:
		if isValidUsernameSyntax(value) {
			return strings.ToLower(value), nil
		}
	case BlockRoomPattern, BlockUsernamePattern:
		value = strings.TrimSpace(value)
		if _, err := compilePattern(value); err != nil {
			return "", fmt.Errorf("%w: %v", ErrInvalidBlock, err)
		}
		return value, nil
	}
	return "", fmt.Errorf("%w: not a valid %s", ErrInvalidBlock, strings.ReplaceAll(kind, "_", " "))
}

func (b *Blocklist) Set(kind, value, reason string, blocked bool) (changed bool, err error) {
	table := slices.Index(BlockKinds[:], kind)
	if table < 0 {
		return false, fmt.Errorf("%w: no such kind", ErrInvalidBlock)
	}
	// Hand-edited entries that would not validate must still be removable.
	raw := value
	value, invalid := normalizeBlock(kind, value)
	if invalid != nil && blocked {
		return false, invalid
	}
	reason = strings.ToValidUTF8(strings.TrimSpace(reason), "")
	if len(reason) > maxBlockReason {
		reason = strings.ToValidUTF8(reason[:maxBlockReason], "")
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	// Excludes other servers sharing the file. A separate lock file, because the
	// list is replaced by rename.
	lock, err := os.OpenFile(b.path+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err := flock(lock, syscall.LOCK_EX); err != nil {
		return false, err
	}

	// Another server may have changed the file since we last read it.
	old, err := b.read()
	if err != nil {
		return false, err
	}
	list := &Blocks{}
	for kind := range BlockKinds {
		entries := maps.Clone(*old.table(kind))
		if entries == nil {
			entries = map[string]BlockEntry{}
		}
		*list.table(kind) = entries
	}
	entries := *list.table(table)
	if _, ok := entries[raw]; ok && !blocked {
		value = raw
	} else if invalid != nil {
		return false, invalid
	}
	_, exists := entries[value]
	if exists == blocked {
		// Nothing to write, but keep what we just read.
		b.cur.Store(old)
		b.seen, _ = os.Stat(b.path)
		return false, nil
	}
	if blocked {
		entries[value] = BlockEntry{Reason: reason, Added: time.Now().UTC().Truncate(time.Second)}
	} else {
		delete(entries, value)
	}

	if err := list.compile(); err != nil {
		return false, err
	}
	data, err := json.MarshalIndent(list, "", "\t")
	if err != nil {
		return false, err
	}
	if err := writeFileAtomic(b.path, append(data, '\n'), 0o644, true); err != nil {
		return false, err
	}
	b.cur.Store(list)
	b.seen, _ = os.Stat(b.path)
	return true, nil
}

func flock(f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if err != syscall.EINTR {
			return err
		}
	}
}

func writeFileAtomic(path string, data []byte, mode os.FileMode, syncDir bool) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		// Otherwise a crash after the rename can leave an empty file.
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if syncDir {
		// Makes the rename itself survive a crash. Best effort: the new file is
		// already visible, so an error here would wrongly report that the write failed.
		if d, err := os.Open(filepath.Dir(path)); err == nil {
			d.Sync()
			d.Close()
		}
	}
	return nil
}

func (s *Server) runBlocklist() {
	ticker := time.NewTicker(s.cfg.BlocklistPoll)
	defer ticker.Stop()
	problem := ""
	for {
		select {
		case <-ticker.C:
		case <-s.done:
			return
		}
		changed, err := s.cfg.Blocklist.Reload()
		if err == nil {
			problem = ""
		} else if err.Error() != problem {
			problem = err.Error()
			s.metrics.blocklistErrors.Add(1)
			s.log.Error("Could not read the blocklist, so it stays as it was: ", problem)
		}
		if changed {
			s.log.Info("The blocklist changed")
			s.enforceBlocks()
		}
	}
}

func (s *Server) blockedBy(roomID, username string) int {
	b := s.cfg.Blocklist
	if b == nil {
		return notBlocked
	}
	list := b.cur.Load()
	if kind, _ := list.room(roomID); kind != notBlocked {
		return kind
	}
	kind, _ := list.username(username)
	return kind
}

func blockCode(kind int) int {
	if kind == blockedRoom || kind == blockedRoomPattern {
		return CloseProjectUnavailable
	}
	return CloseUsername
}

func (s *Server) enforceBlocks() {
	removed := 0
	for _, r := range s.allRooms() {
		r.mu.Lock()
		for _, c := range r.clients {
			if kind := s.blockedBy(r.id, c.username); kind != notBlocked && c.kick(blockCode(kind)) {
				s.metrics.blocked[kind].Add(1)
				removed++
			}
		}
		r.mu.Unlock()
	}
	if removed > 0 && s.log.Enabled(LevelInfo) {
		s.log.Info("Removed ", fmt.Sprint(removed), " clients that are now blocked")
	}
}

func (s *Server) Blocks() (*Blocks, bool) {
	if s.cfg.Blocklist == nil {
		return nil, false
	}
	return s.cfg.Blocklist.List(), true
}

func (s *Server) SetBlocked(kind, value, reason string, blocked bool) error {
	if s.cfg.Blocklist == nil {
		return ErrNoBlocklist
	}
	changed, err := s.cfg.Blocklist.Set(kind, value, reason, blocked)
	if err != nil {
		if !errors.Is(err, ErrInvalidBlock) {
			s.metrics.blocklistErrors.Add(1)
			s.log.Error("Could not change the blocklist: ", err.Error())
		}
		return err
	}
	if changed {
		verb := "Blocked "
		if !blocked {
			verb = "Unblocked "
		}
		s.log.Info(verb, strings.ReplaceAll(kind, "_", " "), ": ", value)
	}
	// Even if unchanged: the file was re-read and may have differed.
	s.enforceBlocks()
	return nil
}

type BlockMatch struct {
	Kind   string `json:"kind"`
	Value  string `json:"value"`
	Reason string `json:"reason"`
}

func (s *Server) roomBlocks(id string) []BlockMatch {
	if s.cfg.Blocklist == nil {
		return nil
	}
	list := s.cfg.Blocklist.List()
	var matches []BlockMatch
	if e, ok := list.Rooms[id]; ok {
		matches = append(matches, BlockMatch{BlockRoom, id, e.Reason})
	}
	for _, p := range list.roomPatterns {
		if p.re.MatchString(id) {
			matches = append(matches, BlockMatch{BlockRoomPattern, p.source, list.RoomPatterns[p.source].Reason})
		}
	}
	return matches
}
