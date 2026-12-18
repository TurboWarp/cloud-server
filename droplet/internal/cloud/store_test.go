package cloud

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"droplet/internal/wsproto"
)

func openTestStore(t *testing.T, dir string, limits StoreLimits) *Store {
	t.Helper()
	st, err := OpenStore(dir, limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

// Short, but long enough that a burst of sets is one write.
func storeConfig(st *Store) Config {
	return Config{Store: st, SaveInterval: 60 * time.Millisecond, SaveTick: 5 * time.Millisecond}
}

func (c *testClient) leave() {
	c.t.Helper()
	c.Close(1000)
	c.next(time.Second)
}

func TestStoredFileNames(t *testing.T) {
	long := strings.Repeat("x", 300)
	names := map[string]string{}
	for _, id := range []string{
		"1", "123456789", "abc-def_0", "ABC", "abc", "Abc", "a b", "a/b", "../../etc/passwd", ".", "..", "a.room", "=x", "%41", "☁", "\x00", "\xed\xa0\x80",
		long, long + "y", strings.Repeat("É", 60), "lock",
	} {
		name := storedFileName(id)
		if other, ok := names[strings.ToLower(name)]; ok {
			t.Errorf("%q and %q share the file %q", id, other, name)
		}
		names[strings.ToLower(name)] = id
		if len(name) > 255 || strings.ContainsAny(name, "/\x00") || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, storedSuffix) {
			t.Errorf("%q: bad file name %q", id, name)
		}
		back, ok := roomIDFromFileName(name)
		if hashed := strings.HasPrefix(name, "="); ok == hashed || !hashed && back != id {
			t.Errorf("%q: file name %q reads back as %q, %v", id, name, back, ok)
		}
	}
	if name := storedFileName("12345"); name != "12345.room" {
		t.Errorf("a number became %q", name)
	}
}

func (ts *testServer) waitVariables(room string, n int) {
	ts.t.Helper()
	waitFor(ts.t, func() bool {
		r, ok := ts.Room(room)
		return ok && r.Variables == n
	})
}

func (ts *testServer) metric(name string) string {
	var out strings.Builder
	ts.WriteMetrics(&out)
	for _, line := range strings.Split(out.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, name+" "); ok {
			return rest
		}
	}
	return ""
}

func TestStoreSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("Long room ", 50)
	const quoted = `quote \" and \\ slash`
	st := openTestStore(t, dir, StoreLimits{})
	ts := newTestServer(t, storeConfig(st))
	a := ts.join("a", "1")
	b := ts.join("b", "1")
	a.set("first", "1")
	a.set("second", "-2.5")
	a.set(quoted, "3")
	a.set("first", "10")
	syncVia(a, b)
	marker := setMsg("sync marker", strconv.Itoa(syncCounter))
	ts.join("c", long).set("x", "7")
	ts.waitVariables(long, 1)
	ts.join("d", "empty")
	// Idempotent.
	ts.Shutdown()
	ts.Shutdown()
	if rooms, _, _ := st.Usage(); rooms != 2 {
		t.Fatalf("%d rooms stored", rooms)
	}
	contents := setMsg("second", "-2.5") + "\n" + setMsg(quoted, "3") + "\n" + setMsg("first", "10") + "\n" + marker
	data, err := os.ReadFile(filepath.Join(dir, "1.room"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"method":"room","project_id":"1"}`+"\n"+contents+"\n" {
		t.Fatalf("file: %s", data)
	}
	ts.Close()
	st.Close()

	os.WriteFile(filepath.Join(dir, "README"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(dir, "NOT A ROOM.room"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(dir, "2.room.tmp"), []byte("half"), 0o644)

	st2 := openTestStore(t, dir, StoreLimits{})
	if rooms, bytes, skipped := st2.Usage(); rooms != 2 || bytes <= int64(len(data)) || skipped != 1 {
		t.Fatalf("after reopening: %d rooms, %d bytes, %d skipped", rooms, bytes, skipped)
	}
	if _, err := os.Stat(filepath.Join(dir, "2.room.tmp")); err == nil {
		t.Fatal("temporary file was not removed")
	}
	ts2 := newTestServer(t, storeConfig(st2))
	e := ts2.join("e", "1")
	e.expect(contents)
	ts2.join("f", long).expect(setMsg("x", "7"))
	ts2.join("g", "empty").expectNothing(quiet)
	if n := ts2.metrics.storeLoads.Load(); n != 2 {
		t.Fatalf("%d loads", n)
	}
	h := ts2.join("h", "1")
	h.expect(contents)
	e.set("second", "5")
	h.expect(setMsg("second", "5"))
	if room, ok := ts2.Room("1"); !ok || !room.Stored || room.Variables != 4 || room.Sets != 5 {
		t.Fatalf("room: %+v", room.RoomInfo)
	}
}

func TestStoreIsOneServers(t *testing.T) {
	dir := t.TempDir()
	st := openTestStore(t, dir, StoreLimits{})
	if _, err := OpenStore(dir, StoreLimits{}); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("opened a store twice: %v", err)
	}
	st.Close()
	openTestStore(t, dir, StoreLimits{})
}

func TestStoreWritesBehind(t *testing.T) {
	st := openTestStore(t, t.TempDir(), StoreLimits{})
	ts := newTestServer(t, storeConfig(st))
	a := ts.join("a", "1")
	b := ts.join("b", "1")
	for i := 0; i < 200; i++ {
		a.set("x", strconv.Itoa(i))
	}
	syncVia(a, b)
	waitFor(t, func() bool { return ts.metrics.storeWrites.Load() > 0 })
	if n := ts.metrics.storeWrites.Load(); n > 20 {
		t.Fatalf("%d writes for one burst", n)
	}
	waitFor(t, func() bool {
		data, _ := st.read("1")
		return strings.Contains(string(data), setMsg("x", "199"))
	})
	time.Sleep(150 * time.Millisecond)
	n := ts.metrics.storeWrites.Load()
	time.Sleep(150 * time.Millisecond)
	if ts.metrics.storeWrites.Load() != n {
		t.Fatal("an unchanged room was written again")
	}
	if ts.metric("cloud_stored_rooms") != "1" || ts.metric("cloud_stored_bytes") == "0" {
		t.Fatal("metrics do not show the stored room")
	}
}

func TestStoreWritesWhenRoomEmpties(t *testing.T) {
	st := openTestStore(t, t.TempDir(), StoreLimits{})
	cfg := storeConfig(st)
	cfg.SaveInterval = time.Hour
	ts := newTestServer(t, cfg)
	a := ts.join("a", "1")
	a.set("x", "1")
	ts.waitVariables("1", 1)
	if st.has("1") {
		t.Fatal("written before it was due")
	}
	a.leave()
	waitFor(t, func() bool { return st.has("1") })
}

func (ts *testServer) waitSets(room string, n uint64) {
	ts.t.Helper()
	waitFor(ts.t, func() bool {
		r, ok := ts.Room(room)
		return ok && r.Sets == n
	})
}

func TestStoredRoomEvictsOldest(t *testing.T) {
	dir := t.TempDir()
	st := openTestStore(t, dir, StoreLimits{})
	cfg := storeConfig(st)
	cfg.MaxVariablesPerRoom = 3
	ts := newTestServer(t, cfg)
	a := ts.join("a", "1")
	a.set("x", "1")
	a.set("y", "1")
	a.set("z", "1")
	a.set("x", "2")
	ts.waitSets("1", 4)
	ts.Shutdown()
	ts.Close()
	st.Close()

	st2 := openTestStore(t, dir, StoreLimits{})
	cfg.Store = st2
	ts2 := newTestServer(t, cfg)
	b := ts2.join("b", "1")
	b.expect(setMsg("y", "1") + "\n" + setMsg("z", "1") + "\n" + setMsg("x", "2"))
	b.set("w", "1")
	ts2.waitSets("1", 4)
	ts2.join("c", "1").expect(setMsg("z", "1") + "\n" + setMsg("x", "2") + "\n" + setMsg("w", "1"))
	ts2.Shutdown()
	ts2.Close()
	st2.Close()

	st3 := openTestStore(t, dir, StoreLimits{})
	cfg.Store = st3
	cfg.MaxVariablesPerRoom = 2
	ts3 := newTestServer(t, cfg)
	ts3.join("d", "1").expect(setMsg("x", "2") + "\n" + setMsg("w", "1"))
	if n := ts3.metrics.evicted.Load(); n != 0 {
		t.Fatalf("%d counted as evicted", n)
	}
	ts3.Shutdown()
	data, err := os.ReadFile(filepath.Join(dir, "1.room"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"method":"room","project_id":"1"}` + "\n" + setMsg("x", "2") + "\n" + setMsg("w", "1") + "\n"; string(data) != want {
		t.Fatalf("file: %s", data)
	}
}

func TestStoredRoomOutlivesMemory(t *testing.T) {
	dir := t.TempDir()
	st := openTestStore(t, dir, StoreLimits{})
	cfg := storeConfig(st)
	cfg.RoomIdleTimeout = 100 * time.Millisecond
	cfg.JanitorInterval = 20 * time.Millisecond
	ts := newTestServer(t, cfg)
	a := ts.join("a", "Room A")
	a.set("x", "1")
	ts.waitVariables("Room A", 1)
	a.leave()
	left := time.Now()
	waitFor(t, func() bool { return ts.metrics.rooms.Load() == 0 })
	if !st.has("Room A") {
		t.Fatal("the room was forgotten before it was written")
	}
	info, err := os.Stat(filepath.Join(dir, storedFileName("Room A")))
	if err != nil {
		t.Fatal(err)
	}
	if d := info.ModTime().Sub(left); d < -50*time.Millisecond || d > 50*time.Millisecond {
		t.Fatalf("file is stamped %v after the last client left", d)
	}

	b := ts.join("b", "Room A")
	b.expect(setMsg("x", "1"))
	c := ts.join("c", "Room A")
	c.expect(setMsg("x", "1"))
	if n := ts.metrics.storeLoads.Load(); n != 1 {
		t.Fatalf("%d loads", n)
	}
	writes := ts.metrics.storeWrites.Load()
	b.leave()
	c.leave()
	left = time.Now()
	waitFor(t, func() bool { return ts.metrics.rooms.Load() == 0 })
	if ts.metrics.storeWrites.Load() != writes {
		t.Fatal("an unchanged room was written")
	}
	st.mu.Lock()
	active := st.rooms["Room A"].active
	st.mu.Unlock()
	if d := active - left.Unix(); d < -1 || d > 1 {
		t.Fatalf("room was last active %d seconds after the last client left", d)
	}
}

func TestStoredRoomsExpire(t *testing.T) {
	dir := t.TempDir()
	st := openTestStore(t, dir, StoreLimits{})
	cfg := storeConfig(st)
	cfg.RoomIdleTimeout = 50 * time.Millisecond
	cfg.JanitorInterval = 10 * time.Millisecond
	// File times are kept in whole seconds.
	cfg.Retention = 2 * time.Second
	cfg.SweepInterval = 20 * time.Millisecond
	ts := newTestServer(t, cfg)
	a := ts.join("a", "kept")
	a.set("x", "1")
	b := ts.join("b", "dropped")
	b.set("x", "2")
	ts.waitVariables("dropped", 1)
	b.leave()
	waitFor(t, func() bool { return st.has("kept") && st.has("dropped") })

	deadline := time.Now().Add(10 * time.Second)
	for st.has("dropped") {
		if time.Now().After(deadline) {
			t.Fatal("the unused room was not deleted")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(dir, "dropped.room")); err == nil {
		t.Fatal("the file is still there")
	}
	time.Sleep(time.Second)
	if !st.has("kept") {
		t.Fatal("a room that is in use was deleted")
	}
	if n := ts.metrics.storeExpired.Load(); n != 1 {
		t.Fatalf("%d expired", n)
	}
	ts.join("c", "dropped").expectNothing(quiet)
}

func TestStoreLimits(t *testing.T) {
	t.Run("rooms", func(t *testing.T) {
		st := openTestStore(t, t.TempDir(), StoreLimits{MaxRooms: 1})
		ts := newTestServer(t, storeConfig(st))
		a := ts.join("a", "1")
		a.set("x", "1")
		waitFor(t, func() bool { return st.has("1") })
		b := ts.join("b", "2")
		b.set("x", "1")
		waitFor(t, func() bool { return ts.metrics.storeRefused[storeFull-1].Load() > 0 })
		if st.has("2") {
			t.Fatal("stored a room over the limit")
		}
		a.set("x", "2")
		waitFor(t, func() bool {
			data, _ := st.read("1")
			return strings.Contains(string(data), setMsg("x", "2"))
		})
		ts.join("c", "2").expect(setMsg("x", "1"))
		if room, _ := ts.Room("2"); room.Stored {
			t.Fatal("the refused room claims to be stored")
		}
		if got := ts.metric(`cloud_store_refused_total{reason="full"}`); got == "0" || got == "" {
			t.Fatalf("refusals in metrics: %q", got)
		}
	})

	t.Run("bytes", func(t *testing.T) {
		st := openTestStore(t, t.TempDir(), StoreLimits{MaxBytes: 300})
		ts := newTestServer(t, storeConfig(st))
		a := ts.join("a", "1")
		a.set("x", strings.Repeat("1", 150))
		waitFor(t, func() bool { return st.has("1") })
		ts.join("b", "2").set("x", strings.Repeat("2", 150))
		waitFor(t, func() bool { return ts.metrics.storeRefused[storeFull-1].Load() > 0 })
		if st.has("2") {
			t.Fatal("stored a room over the limit")
		}
		refused := ts.metrics.storeRefused[storeFull-1].Load()
		a.set("x", strings.Repeat("3", 400))
		waitFor(t, func() bool { return ts.metrics.storeRefused[storeFull-1].Load() > refused })
		if _, bytes, _ := st.Usage(); bytes > 300 {
			t.Fatalf("%d bytes stored", bytes)
		}
		if data, _ := st.read("1"); !strings.Contains(string(data), strings.Repeat("1", 150)) {
			t.Fatalf("the older copy is gone: %s", data)
		}
		if room, _ := ts.Room("1"); !room.Stored {
			t.Fatal("the room no longer counts as stored")
		}
		a.set("x", strings.Repeat("4", 150))
		waitFor(t, func() bool {
			data, _ := st.read("1")
			return strings.Contains(string(data), strings.Repeat("4", 150))
		})
		a.set("x", "5")
		waitFor(t, func() bool {
			_, bytes, _ := st.Usage()
			return bytes < 150
		})
	})

	t.Run("room size", func(t *testing.T) {
		st := openTestStore(t, t.TempDir(), StoreLimits{MaxRoomBytes: 200})
		ts := newTestServer(t, storeConfig(st))
		a := ts.join("a", "1")
		a.set("x", "1")
		waitFor(t, func() bool { return st.has("1") })
		a.set("x", strings.Repeat("1", 300))
		waitFor(t, func() bool { return !st.has("1") })
		if ts.metrics.storeRefused[storeRoomTooLarge-1].Load() == 0 {
			t.Fatal("refusal was not counted")
		}
		if rooms, bytes, _ := st.Usage(); rooms != 0 || bytes != 0 {
			t.Fatalf("%d rooms, %d bytes", rooms, bytes)
		}
		a.set("x", "2")
		waitFor(t, func() bool { return st.has("1") })
	})
}

func TestDamagedStoredRoom(t *testing.T) {
	dir := t.TempDir()
	header := `{"method":"room","project_id":"1"}` + "\n"
	files := map[string]string{
		"1.room": header + setMsg("a", "1") + "\nnot json\n" + setMsg("b", "letters") + "\n" +
			`{"method":"set","name":"no cloud","value":"1"}` + "\n\n" + setMsg("a", "2") + "\n" + setMsg("c", "3"),
		"2.room": `{"method":"room","project_id":"other"}` + "\n" + setMsg("a", "1") + "\n",
		"3.room": "",
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st := openTestStore(t, dir, StoreLimits{})
	ts := newTestServer(t, storeConfig(st))
	ts.join("a", "1").expect(setMsg("a", "2") + "\n" + setMsg("c", "3"))
	ts.join("b", "2").expectNothing(quiet)
	c := ts.join("c", "3")
	c.expectNothing(quiet)
	if n := ts.metrics.storeErrors[storeOpRead].Load(); n != 3 {
		t.Fatalf("%d read errors", n)
	}
	for _, name := range []string{"2.room.bad", "3.room.bad"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if st.has("2") || st.has("3") {
		t.Fatal("a file that was moved away still counts as stored")
	}
	c.set("x", "1")
	waitFor(t, func() bool {
		data, _ := st.read("3")
		return string(data) == `{"method":"room","project_id":"3"}`+"\n"+setMsg("x", "1")+"\n"
	})
}

func TestStoreWriteErrors(t *testing.T) {
	dir := t.TempDir()
	st := openTestStore(t, dir, StoreLimits{})
	var log syncBuffer
	cfg := storeConfig(st)
	cfg.Logger = NewLogger(&log, LevelInfo)
	ts := newTestServer(t, cfg)
	// Block the temp file.
	if err := os.Mkdir(filepath.Join(dir, "1.room.tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := ts.join("a", "1")
	a.set("x", "1")
	waitFor(t, func() bool { return ts.metrics.storeErrors[storeOpWrite].Load() >= 3 })
	if n := strings.Count(log.String(), "Could not write stored room"); n != 1 {
		t.Fatalf("logged %d times: %s", n, log.String())
	}
	if room, _ := ts.Room("1"); room.Stored {
		t.Fatal("claims to be stored")
	}
	os.Remove(filepath.Join(dir, "1.room.tmp"))
	waitFor(t, func() bool { return st.has("1") })
}

func TestDeleteStored(t *testing.T) {
	st := openTestStore(t, t.TempDir(), StoreLimits{})
	cfg := storeConfig(st)
	cfg.RoomIdleTimeout = 50 * time.Millisecond
	cfg.JanitorInterval = 10 * time.Millisecond
	ts := newTestServer(t, cfg)
	a := ts.join("a", "1")
	a.set("x", "1")
	waitFor(t, func() bool { return st.has("1") })
	if err := ts.DeleteStored("1"); err != ErrRoomInMemory {
		t.Fatal(err)
	}
	if rooms, _ := ts.StoredRooms("", "", false, 10); len(rooms.List) != 1 || !rooms.List[0].InMemory {
		t.Fatalf("stored: %+v", rooms)
	}
	a.leave()
	waitFor(t, func() bool { return ts.metrics.rooms.Load() == 0 })
	if room, ok := ts.Room("1"); !ok || !room.Cold || room.Variables != 1 {
		t.Fatalf("room: %+v", room)
	}
	if err := ts.DeleteStored("1"); err != nil {
		t.Fatal(err)
	}
	if err := ts.DeleteStored("1"); err != ErrNotStored {
		t.Fatal(err)
	}
	if _, ok := ts.Room("1"); ok {
		t.Fatal("the room is still there")
	}
	ts.join("b", "1").expectNothing(quiet)
	if ts.metric("cloud_store_deleted_total") != "1" {
		t.Fatal("not counted")
	}
}

func TestQuarantineThatFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "1.room")
	if err := os.WriteFile(path, []byte("something else\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Block the rename.
	if err := os.MkdirAll(filepath.Join(dir, "1.room.bad", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, dir, StoreLimits{})
	ts := newTestServer(t, storeConfig(st))
	for i := 0; i < 3; i++ {
		c := ts.join("a", "1")
		c.set("a", "1")
		c.expectClose(wsproto.CloseInternalError)
	}
	waitFor(t, func() bool { return ts.Clients() == 0 })
	time.Sleep(100 * time.Millisecond)
	if data, _ := os.ReadFile(path); string(data) != "something else\n" || !st.has("1") {
		t.Fatalf("the file was written over or forgotten: %s", data)
	}
	if got := ts.metric(`cloud_errors_total{code="protocol_error"}`); got != "0" {
		t.Fatalf("protocol errors: %s", got)
	}
	os.RemoveAll(filepath.Join(dir, "1.room.bad"))
	ts.join("b", "1")
	waitFor(t, func() bool {
		data, _ := os.ReadFile(path + ".bad")
		return string(data) == "something else\n"
	})
}

func TestUnreadableStoredRoom(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read anything")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "1.room")
	contents := `{"method":"room","project_id":"1"}` + "\n" + setMsg("a", "1") + "\n" + setMsg("b", "2") + "\n"
	if err := os.WriteFile(path, []byte(contents), 0o000); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, dir, StoreLimits{})
	ts := newTestServer(t, storeConfig(st))
	for i := 0; i < 3; i++ {
		c := ts.join("a", "1")
		c.set("a", "wiped")
		c.expectClose(wsproto.CloseInternalError)
	}
	waitFor(t, func() bool { return ts.metrics.rooms.Load() == 0 && ts.Clients() == 0 })
	time.Sleep(100 * time.Millisecond)
	if !st.has("1") || ts.metrics.storeWrites.Load() != 0 {
		t.Fatal("the room was forgotten or written")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != contents {
		t.Fatalf("file: %s", data)
	}
	ts.join("b", "1").expect(setMsg("a", "1") + "\n" + setMsg("b", "2"))
}

func TestSweepSparesRoomsThatWereJustUsed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "1.room")
	if err := os.WriteFile(path, []byte(`{"method":"room","project_id":"1"}`+"\n"+setMsg("a", "1")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-40 * 24 * time.Hour)
	os.Chtimes(path, old, old)
	st := openTestStore(t, dir, StoreLimits{})
	cfg := storeConfig(st)
	cfg.RoomIdleTimeout = 50 * time.Millisecond
	cfg.JanitorInterval = time.Hour // the test is the janitor
	ts := newTestServer(t, cfg)
	a := ts.join("a", "1")
	a.expect(setMsg("a", "1"))
	a.leave()
	waitFor(t, func() bool { return ts.Clients() == 0 })
	time.Sleep(80 * time.Millisecond)

	cutoff := time.Now().Add(-30 * 24 * time.Hour)
	if ids := st.inactiveSince(cutoff); len(ids) != 1 {
		t.Fatal(ids)
	}
	for _, sh := range ts.shards {
		sh.janitor(time.Now())
	}
	if ts.metrics.rooms.Load() != 0 {
		t.Fatal("the room is still in memory")
	}
	if st.inactive("1", cutoff) {
		t.Fatal("still counts as unused")
	}
	ts.sweepStore()
	if !st.has("1") {
		t.Fatal("a room that was just used was deleted")
	}
	if info, _ := os.Stat(path); time.Since(info.ModTime()) > time.Minute {
		t.Fatal("the file still carries the old time")
	}
}

func TestNoSetsAfterShutdown(t *testing.T) {
	st := openTestStore(t, t.TempDir(), StoreLimits{})
	cfg := storeConfig(st)
	cfg.SaveInterval = time.Hour
	ts := newTestServer(t, cfg)
	a := ts.join("a", "1")
	b := ts.join("b", "1")
	a.set("x", "1")
	b.expect(setMsg("x", "1"))
	ts.Shutdown()
	a.set("x", "2")
	b.expectNothing(quiet)
	if data, _ := st.read("1"); !strings.Contains(string(data), setMsg("x", "1")) {
		t.Fatalf("file: %s", data)
	}
	if room, _ := ts.Room("1"); room.Sets != 1 {
		t.Fatalf("room: %+v", room.RoomInfo)
	}
}

func TestOversizedStoredRoom(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "1.room")
	if err := os.WriteFile(path, []byte(`{"method":"room","project_id":"1"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxStoredFile+1); err != nil {
		t.Fatal(err)
	}
	st := openTestStore(t, dir, StoreLimits{})
	ts := newTestServer(t, storeConfig(st))
	ts.join("a", "1")
	// Reading the oversized file can outlast a fixed wait on a slow machine.
	waitFor(t, func() bool {
		info, err := os.Stat(path + ".bad")
		return err == nil && info.Size() == maxStoredFile+1 && !st.has("1")
	})
}
