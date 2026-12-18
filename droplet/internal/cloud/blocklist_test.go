package cloud

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestBlocklist(t *testing.T, path string) *Blocklist {
	t.Helper()
	b, err := OpenBlocklist(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBlocklistFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocklist.json")
	a := openTestBlocklist(t, path)
	if a.roomBlocked("1") || a.usernameBlocked("someone") {
		t.Fatal("an empty list blocks something")
	}

	if changed, err := a.Set(BlockRoom, "1", "  spam  ", true); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if changed, err := a.Set(BlockRoom, "1", "again", true); err != nil || changed {
		t.Fatal("blocking twice:", changed, err)
	}
	if changed, err := a.Set(BlockUsername, "SomeOne", "", true); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if !a.roomBlocked("1") || a.roomBlocked("2") || !a.usernameBlocked("someone") || !a.usernameBlocked("SOMEONE") {
		t.Fatal("wrong things are blocked")
	}
	if e := a.List().Rooms["1"]; e.Reason != "spam" || time.Since(e.Added) > time.Minute {
		t.Fatalf("entry: %+v", e)
	}
	for _, bad := range [][2]string{{BlockRoom, ""}, {BlockRoom, "\xed\xa0\x80"}, {BlockUsername, "has space"}, {BlockUsername, ""}, {"other", "x"}} {
		if _, err := a.Set(bad[0], bad[1], "", true); !errors.Is(err, ErrInvalidBlock) {
			t.Fatalf("%q: %v", bad, err)
		}
	}

	b := openTestBlocklist(t, path)
	if !b.roomBlocked("1") || !b.usernameBlocked("someone") {
		t.Fatal("the list was not read back")
	}
	if _, err := a.Set(BlockRoom, "2", "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Set(BlockRoom, "3", "", true); err != nil {
		t.Fatal(err)
	}
	if !b.roomBlocked("2") {
		t.Fatal("a change by another server was overwritten")
	}
	if changed, err := a.Reload(); err != nil || !changed || !a.roomBlocked("3") {
		t.Fatal("reload:", changed, err)
	}
	if changed, err := a.Reload(); err != nil || changed {
		t.Fatal("reload of an unchanged file:", changed, err)
	}
	if changed, err := b.Set(BlockRoom, "1", "", false); err != nil || !changed || b.roomBlocked("1") {
		t.Fatal("unblock:", changed, err)
	}

	if err := os.WriteFile(path, []byte(`{"rooms": {`), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := a.Reload(); err == nil || changed || !a.roomBlocked("3") {
		t.Fatal("reload of a broken file:", changed, err)
	}
	if _, err := a.Set(BlockRoom, "4", "", true); err == nil {
		t.Fatal("a broken file was overwritten")
	}
	if _, err := OpenBlocklist(path); err == nil {
		t.Fatal("opened a broken file")
	}

	if err := os.WriteFile(path, []byte(`{"usernames": {"Mixed": {}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := a.Reload(); err != nil || !changed || !a.usernameBlocked("mixed") || a.roomBlocked("3") {
		t.Fatal("reload of a hand-written file:", changed, err)
	}
}

func TestBlocklistFileProblems(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "blocklist.json")
	b := openTestBlocklist(t, path)
	if _, err := b.Set(BlockRoom, "1", "", true); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(path, path+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if changed, err := b.Reload(); err == nil || changed || !b.roomBlocked("1") {
			t.Fatal("reload of an unreadable file:", changed, err)
		}
	}
	os.Remove(path)
	os.Rename(path+".away", path)

	hand := `{"rooms": {"": {}}, "usernames": {"not a name": {}}, "room_patterns": {" ^spam": {}, "^spam": {}}}`
	if err := os.WriteFile(path, []byte(hand), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := b.Reload(); err != nil || !changed {
		t.Fatal(changed, err)
	}
	for _, e := range [][2]string{{BlockRoom, ""}, {BlockUsername, "not a name"}, {BlockRoomPattern, " ^spam"}} {
		if changed, err := b.Set(e[0], e[1], "", false); err != nil || !changed {
			t.Fatalf("%q: %v %v", e, changed, err)
		}
		if e[0] != BlockRoomPattern {
			if _, err := b.Set(e[0], e[1], "", true); !errors.Is(err, ErrInvalidBlock) {
				t.Fatalf("%q: %v", e, err)
			}
		}
	}
	if l := b.List(); len(l.Rooms) != 0 || len(l.Usernames) != 0 || len(l.RoomPatterns) != 1 || !b.roomBlocked("spam") {
		t.Fatalf("left: %+v", l)
	}
	if _, err := b.Set(BlockUsername, "also not a name", "", false); !errors.Is(err, ErrInvalidBlock) {
		t.Fatal(err)
	}
}

func TestBlockedHandshakes(t *testing.T) {
	bl := openTestBlocklist(t, filepath.Join(t.TempDir(), "blocklist.json"))
	ts := newTestServer(t, Config{Blocklist: bl})
	if err := ts.SetBlocked(BlockRoom, "bad", "", true); err != nil {
		t.Fatal(err)
	}
	if err := ts.SetBlocked(BlockUsername, "Villain", "", true); err != nil {
		t.Fatal(err)
	}
	ts.join("alice", "bad").expectClose(CloseProjectUnavailable)
	ts.join("villain", "good").expectClose(CloseUsername)
	ts.join("VILLAIN", "good").expectClose(CloseUsername)
	if rooms := ts.Rooms(); len(rooms) != 0 {
		t.Fatalf("rooms: %+v", rooms)
	}

	if err := ts.SetBlocked(BlockUsernamePattern, "123", "", true); err != nil {
		t.Fatal(err)
	}
	p := ts.join("player123", "good")
	p.expectNothing(quiet)
	if err := ts.SetBlocked(BlockUsername, "player", "", true); err != nil {
		t.Fatal(err)
	}
	p.expectClose(CloseUsername)
	ts.join("player456", "good").expectClose(CloseUsername)

	if err := ts.SetBlocked(BlockRoom, "bad", "", false); err != nil {
		t.Fatal(err)
	}
	ts.join("alice", "bad").expectNothing(quiet)

	var out strings.Builder
	ts.WriteMetrics(&out)
	for _, want := range []string{
		`cloud_blocked_total{kind="room"} 1`, `cloud_blocked_total{kind="username"} 4`,
		`cloud_blocklist_entries{kind="room"} 0`, `cloud_blocklist_entries{kind="username"} 2`, `cloud_blocklist_entries{kind="username_pattern"} 1`,
	} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("metrics lack %s", want)
		}
	}
}

func TestBlockRemovesClients(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocklist.json")
	ts := newTestServer(t, Config{Blocklist: openTestBlocklist(t, path), BlocklistPoll: 10 * time.Millisecond})
	a := ts.join("alice", "1")
	b := ts.join("bob", "1")
	c := ts.join("bob", "2")
	d := ts.join("carol", "2")
	a.set("x", "1")
	b.expect(setMsg("x", "1"))

	if err := ts.SetBlocked(BlockUsername, "bob", "", true); err != nil {
		t.Fatal(err)
	}
	b.expectClose(CloseUsername)
	c.expectClose(CloseUsername)

	other := openTestBlocklist(t, path)
	if _, err := other.Set(BlockRoom, "2", "", true); err != nil {
		t.Fatal(err)
	}
	d.expectClose(CloseProjectUnavailable)

	e := ts.join("erin", "1")
	e.expect(setMsg("x", "1"))
	a.set("x", "2")
	e.expect(setMsg("x", "2"))
	waitFor(t, func() bool { return ts.Clients() == 2 })
}

func TestBlockedClientThatIgnoresClose(t *testing.T) {
	bl := openTestBlocklist(t, filepath.Join(t.TempDir(), "blocklist.json"))
	ts := newTestServer(t, Config{Blocklist: bl, CloseTimeout: 400 * time.Millisecond})
	a := ts.join("alice", "1")
	b := ts.join("bob", "1")
	a.set("x", "1")
	b.expect(setMsg("x", "1"))
	if err := ts.SetBlocked(BlockUsername, "alice", "", true); err != nil {
		t.Fatal(err)
	}
	a.set("x", "2")
	a.set("y", "3")
	if m, err := a.next(time.Second); err != nil || m.CloseCode != CloseUsername {
		t.Fatal(m.CloseCode, err)
	}
	a.set("x", "4")
	a.send(setMsg("x", "5") + "\n" + setMsg("z", "6"))
	b.expectNothing(quiet)
	if room, _ := ts.Room("1"); room.Variables != 1 || room.Sets != 1 {
		t.Fatalf("a blocked client changed the room: %+v", room.RoomInfo)
	}
	waitFor(t, func() bool { return ts.Clients() == 1 })
	if got := ts.metric(`cloud_blocked_total{kind="username"}`); got != "1" {
		t.Fatalf("counted %s times", got)
	}
}

func TestNoBlocklist(t *testing.T) {
	ts := newTestServer(t, Config{})
	if err := ts.SetBlocked(BlockRoom, "1", "", true); !errors.Is(err, ErrNoBlocklist) {
		t.Fatal(err)
	}
	if _, ok := ts.Blocks(); ok {
		t.Fatal("there is a blocklist")
	}
}

func TestBlockUsernamePatterns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocklist.json")
	b := openTestBlocklist(t, path)
	if b.usernameBlocked("ScratchCat") || b.usernameBlocked("wombat") || len(b.List().UsernamePatterns) != 0 {
		t.Fatal("a list without a file blocks something")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the file was created without a change")
	}

	if changed, err := b.Set(BlockUsernamePattern, " wom+bat ", "marsupials", true); err != nil || !changed {
		t.Fatal(changed, err)
	}
	for name, want := range map[string]bool{
		"wombat": true, "WOMBAT": true, "x_Wo-mm_Bat_x": true, "wom_bat99": true,
		"wobat": false, "w0mbat": false, "bat": false,
	} {
		if got := b.usernameBlocked(name); got != want {
			t.Errorf("%q blocked = %v", name, got)
		}
	}
	if e := b.List().UsernamePatterns["wom+bat"]; e.Reason != "marsupials" {
		t.Fatalf("entry: %+v", b.List().UsernamePatterns)
	}
	if _, err := b.Set(BlockUsernamePattern, "^exactly$", "", true); err != nil {
		t.Fatal(err)
	}
	if !b.usernameBlocked("Exact_ly") || b.usernameBlocked("exactly2") {
		t.Fatal("anchors do not work")
	}

	for _, bad := range []string{"", "   ", "(", "a*", "x?", "^", strings.Repeat("a", maxBlockPattern+1)} {
		_, err := b.Set(BlockUsernamePattern, bad, "", true)
		if !errors.Is(err, ErrInvalidBlock) || len(err.Error()) <= len(ErrInvalidBlock.Error()) {
			t.Errorf("%q: %v", bad, err)
		}
	}

	if changed, err := b.Set(BlockUsernamePattern, "^exactly$", "", false); err != nil || !changed || b.usernameBlocked("exactly") {
		t.Fatal("removing a pattern:", changed, err)
	}
	other := openTestBlocklist(t, path)
	if !other.usernameBlocked("wombat") || other.usernameBlocked("exactly") {
		t.Fatal("the file was not read back as it was written")
	}

	if err := os.WriteFile(path, []byte(`{"rooms": {"1": {}}, "username_patterns": {"^Scratch": {}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := b.Reload(); err != nil || !changed || b.usernameBlocked("wombat") || !b.usernameBlocked("scratch_cat") || !b.roomBlocked("1") {
		t.Fatal("reload:", changed, err)
	}
	if err := os.WriteFile(path, []byte(`{"username_patterns": {"koala": {}, "(": {}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := b.Reload(); err == nil || changed || b.usernameBlocked("koala") || !b.roomBlocked("1") {
		t.Fatal("reload of a file with a bad pattern:", changed, err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := b.Reload(); err != nil || !changed || b.usernameBlocked("scratch_cat") || b.roomBlocked("1") {
		t.Fatal("reload of an empty file:", changed, err)
	}
}

func TestPatternsOnTheServer(t *testing.T) {
	bl := openTestBlocklist(t, filepath.Join(t.TempDir(), "blocklist.json"))
	ts := newTestServer(t, Config{Blocklist: bl})
	a := ts.join("wom_bat", "1")
	b := ts.join("Wombat2", "2")
	c := ts.join("koala", "1")
	d := ts.join("koala", "2")
	waitFor(t, func() bool { return len(ts.AllClients()) == 4 })

	for _, bad := range [][2]string{{BlockUsernamePattern, "("}, {BlockRoomPattern, "x*"}, {BlockUsername, "no good"}, {BlockRoom, ""}, {"other", "x"}} {
		if err := ts.SetBlocked(bad[0], bad[1], "", true); !errors.Is(err, ErrInvalidBlock) {
			t.Fatalf("%q: %v", bad, err)
		}
	}

	if err := ts.SetBlocked(BlockUsernamePattern, "wombat", "", true); err != nil {
		t.Fatal(err)
	}
	a.expectClose(CloseUsername)
	b.expectClose(CloseUsername)
	ts.join("xX_wombat_Xx", "3").expectClose(CloseUsername)
	ts.join("ScratchCat", "3").expectNothing(quiet)
	c.set("x", "1")
	d.expectNothing(quiet)
	if got := ts.metric(`cloud_blocked_total{kind="username_pattern"}`); got != "3" {
		t.Fatalf("blocked by pattern: %q", got)
	}
	if got := ts.metric(`cloud_blocklist_entries{kind="username_pattern"}`); got != "1" {
		t.Fatalf("patterns: %q", got)
	}

	if err := ts.SetBlocked(BlockUsername, "wombat", "exactly", true); err != nil {
		t.Fatal(err)
	}
	ts.join("Wombat", "3").expectClose(CloseUsername)
	if err := ts.SetBlocked(BlockUsername, "player", "", true); err != nil {
		t.Fatal(err)
	}
	ts.join("player123", "3").expectClose(CloseUsername)
	ts.join("koala", "3").expectNothing(quiet)
}

func TestRoomPatterns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocklist.json")
	ts := newTestServer(t, Config{Blocklist: openTestBlocklist(t, path)})
	a := ts.join("a", "Spam-1")
	b := ts.join("b", "not spam")
	c := ts.join("c", "12345")
	waitFor(t, func() bool { return len(ts.AllClients()) == 3 })

	if err := ts.SetBlocked(BlockRoomPattern, "^spam-", "ads", true); err != nil {
		t.Fatal(err)
	}
	a.expectClose(CloseProjectUnavailable)
	ts.join("d", "SPAM-2").expectClose(CloseProjectUnavailable)
	ts.join("e", "spam2").expectNothing(quiet)
	b.set("x", "1")
	if err := ts.SetBlocked(BlockRoomPattern, `^\d{5}$`, "", true); err != nil {
		t.Fatal(err)
	}
	c.expectClose(CloseProjectUnavailable)
	ts.join("f", "123456").expectNothing(quiet)
	ts.join("g", "not spam").expect(setMsg("x", "1"))

	if got := ts.metric(`cloud_blocked_total{kind="room_pattern"}`); got != "3" {
		t.Fatalf("blocked: %q", got)
	}
	if got := ts.metric(`cloud_blocklist_entries{kind="room_pattern"}`); got != "2" {
		t.Fatalf("entries: %q", got)
	}
	if err := ts.SetBlocked(BlockRoom, "not spam", "", true); err != nil {
		t.Fatal(err)
	}
	if err := ts.SetBlocked(BlockRoomPattern, "^not", "why", true); err != nil {
		t.Fatal(err)
	}
	if detail, ok := ts.Room("not spam"); !ok || len(detail.BlockedBy) != 2 || detail.BlockedBy[0].Kind != BlockRoom || detail.BlockedBy[1] != (BlockMatch{BlockRoomPattern, "^not", "why"}) {
		t.Fatalf("room: %+v", detail.BlockedBy)
	}
	for _, e := range [][2]string{{BlockRoom, "not spam"}, {BlockRoomPattern, "^not"}} {
		if err := ts.SetBlocked(e[0], e[1], "", false); err != nil {
			t.Fatal(err)
		}
	}
	if m := ts.roomBlocks("Spam-99"); len(m) != 1 || m[0] != (BlockMatch{BlockRoomPattern, "^spam-", "ads"}) {
		t.Fatalf("%+v", m)
	}
	if detail, ok := ts.Room("not spam"); !ok || len(detail.BlockedBy) != 0 {
		t.Fatalf("room: %+v", detail)
	}

	other := openTestBlocklist(t, path)
	if !other.roomBlocked("spam-x") || !other.roomBlocked("54321") || other.roomBlocked("x-spam-x") || len(other.List().RoomPatterns) != 2 {
		t.Fatalf("read back: %+v", other.List())
	}
	if err := ts.SetBlocked(BlockRoomPattern, "^spam-", "", false); err != nil {
		t.Fatal(err)
	}
	ts.join("h", "spam-3").expectNothing(quiet)
	for _, bad := range []string{"", "(", ".*"} {
		if err := ts.SetBlocked(BlockRoomPattern, bad, "", true); !errors.Is(err, ErrInvalidBlock) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func (b *Blocklist) roomBlocked(id string) bool {
	kind, _ := b.cur.Load().room(id)
	return kind != notBlocked
}

func (b *Blocklist) usernameBlocked(name string) bool {
	kind, _ := b.cur.Load().username(name)
	return kind != notBlocked
}
