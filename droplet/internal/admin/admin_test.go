package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"droplet/internal/cloud"
)

func newAdmin(t *testing.T, cfg cloud.Config) (*cloud.Server, http.Handler) {
	t.Helper()
	server := cloud.NewServer(cfg)
	t.Cleanup(server.Close)
	return server, Handler(server)
}

func request(h http.Handler, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestBlocking(t *testing.T) {
	blocklist, err := cloud.OpenBlocklist(filepath.Join(t.TempDir(), "blocklist.json"))
	if err != nil {
		t.Fatal(err)
	}
	server, h := newAdmin(t, cloud.Config{Blocklist: blocklist})
	const blockRoom = `{"kind":"room","value":"123","reason":"spam","blocked":true}`

	for _, headers := range [][]string{
		nil,
		{"Content-Type", "application/json"},
		{writeHeader, "1", "Sec-Fetch-Site", "cross-site"},
		{writeHeader, "1", "Sec-Fetch-Site", "same-site"},
	} {
		if w := request(h, "POST", "/api/block", blockRoom, headers...); w.Code != http.StatusForbidden {
			t.Errorf("%v: status %d", headers, w.Code)
		}
	}
	if w := request(h, "GET", "/api/block", ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: status %d", w.Code)
	}
	if w := request(h, "OPTIONS", "/api/block", "", "Access-Control-Request-Headers", "x-droplet-admin"); w.Code < 400 || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("preflight: status %d", w.Code)
	}
	if list, _ := server.Blocks(); len(list.Rooms) != 0 {
		t.Fatal("a refused request blocked something")
	}

	for _, headers := range [][]string{{writeHeader, "1"}, {writeHeader, "1", "Sec-Fetch-Site", "same-origin"}} {
		if w := request(h, "POST", "/api/block", blockRoom, headers...); w.Code != http.StatusNoContent {
			t.Fatalf("%v: status %d: %s", headers, w.Code, w.Body)
		}
	}
	if w := request(h, "POST", "/api/block", `{"kind":"username","value":"not a name","blocked":true}`, writeHeader, "1"); w.Code != http.StatusBadRequest {
		t.Errorf("invalid username: status %d", w.Code)
	}
	if w := request(h, "POST", "/api/block", `{`, writeHeader, "1"); w.Code != http.StatusBadRequest {
		t.Errorf("invalid JSON: status %d", w.Code)
	}

	var resp struct {
		Blocklist bool
		Data      []block
	}
	w := request(h, "GET", "/api/blocks", "")
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Blocklist || len(resp.Data) != 1 || resp.Data[0] != (block{"room", "123", "spam", resp.Data[0].Added}) || resp.Data[0].Added == 0 {
		t.Fatalf("blocks: %s", w.Body)
	}

	if w := request(h, "POST", "/api/block", `{"kind":"username_pattern","value":"(","blocked":true}`, writeHeader, "1"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "missing") {
		t.Errorf("invalid pattern: status %d: %s", w.Code, w.Body)
	}
	for _, body := range []string{
		`{"kind":"username_pattern","value":"wom+bat","reason":"marsupial","blocked":true}`,
		`{"kind":"room_pattern","value":"^spam","blocked":true}`,
	} {
		if w := request(h, "POST", "/api/block", body, writeHeader, "1"); w.Code != http.StatusNoContent {
			t.Fatalf("%s: status %d: %s", body, w.Code, w.Body)
		}
	}
	w = request(h, "GET", "/api/blocks", "")
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.Data) != 3 {
		t.Fatalf("blocks: %s", w.Body)
	}

	if w := request(h, "POST", "/api/block", `{"kind":"room","value":"123","blocked":false}`, writeHeader, "1"); w.Code != http.StatusNoContent {
		t.Fatalf("unblock: status %d", w.Code)
	}
	if list, _ := server.Blocks(); len(list.Rooms) != 0 || len(list.RoomPatterns) != 1 {
		t.Fatal("still blocked, or more was unblocked")
	}
}

func TestWithoutBlocklist(t *testing.T) {
	_, h := newAdmin(t, cloud.Config{})
	if w := request(h, "GET", "/api/blocks", ""); w.Code != http.StatusNotFound {
		t.Errorf("list: status %d", w.Code)
	}
	if w := request(h, "POST", "/api/block", `{"kind":"room","value":"1","blocked":true}`, writeHeader, "1"); w.Code != http.StatusNotFound {
		t.Errorf("block: status %d", w.Code)
	}
	w := request(h, "GET", "/api/rooms", "")
	if !strings.Contains(w.Body.String(), `"blocklist":false`) {
		t.Errorf("rooms: %s", w.Body)
	}
}

func TestStoredRooms(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"1.room":     `{"method":"room","project_id":"1"}` + "\n" + `{"method":"set","name":"☁ a","value":"12345"}` + "\n",
		"22.room":    `{"method":"room","project_id":"22"}` + "\n",
		"%41bc.room": `{"method":"room","project_id":"Abc"}` + "\n" + `{"method":"set","name":"☁ a","value":"1"}` + "\n" + `{"method":"set","name":"☁ b","value":"2"}` + "\n",
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store, err := cloud.OpenStore(dir, cloud.StoreLimits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	_, h := newAdmin(t, cloud.Config{Store: store})

	var list struct {
		Stored bool
		Data   cloud.StoredRooms
	}
	get := func(path string, into any) {
		t.Helper()
		w := request(h, "GET", path, "")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, w.Code)
		}
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			t.Fatal(err)
		}
	}
	ids := func() string {
		var ids []string
		for _, r := range list.Data.List {
			ids = append(ids, r.ID)
		}
		return strings.Join(ids, ",")
	}
	get("/api/stored", &list)
	if !list.Stored || list.Data.Rooms != 3 || list.Data.Matched != 3 || list.Data.MaxRooms == 0 || list.Data.Retention != 30*24*3600 || ids() != "1,22,Abc" {
		t.Fatalf("stored: %+v", list.Data)
	}
	get("/api/stored?sort=bytes&dir=desc&limit=2", &list)
	if list.Data.Matched != 3 || ids() != "Abc,1" {
		t.Fatalf("largest two: %s", ids())
	}
	get("/api/stored?q=aB", &list)
	if list.Data.Matched != 1 || ids() != "Abc" || list.Data.List[0].LastActive == 0 || list.Data.List[0].InMemory {
		t.Fatalf("search: %+v", list.Data)
	}

	var room struct{ Data cloud.RoomDetail }
	get("/api/room?id=Abc", &room)
	if d := room.Data; !d.Cold || !d.Stored || d.LastActive == 0 || d.Variables != 2 || d.Bytes != 6 || len(d.Vars) != 2 || d.Vars[1].Name != "☁ b" || d.Vars[1].Value != `"2"` {
		t.Fatalf("room: %+v", d)
	}
	if w := request(h, "GET", "/api/room?id=nowhere", ""); w.Code != http.StatusNotFound {
		t.Errorf("missing room: status %d", w.Code)
	}
	if w := request(h, "GET", "/api/value?room=1&name=%E2%98%81+a", ""); w.Code != http.StatusOK || w.Body.String() != "12345" {
		t.Errorf("value: status %d: %q", w.Code, w.Body)
	}
	if w := request(h, "GET", "/api/value?room=1&name=nope", ""); w.Code != http.StatusNotFound {
		t.Errorf("missing value: status %d", w.Code)
	}

	if w := request(h, "POST", "/api/delete", `{"id":"Abc"}`); w.Code != http.StatusForbidden {
		t.Errorf("delete from elsewhere: status %d", w.Code)
	}
	if w := request(h, "POST", "/api/delete", `{"id":"Abc"}`, writeHeader, "1"); w.Code != http.StatusNoContent {
		t.Errorf("delete: status %d: %s", w.Code, w.Body)
	}
	if w := request(h, "POST", "/api/delete", `{"id":"Abc"}`, writeHeader, "1"); w.Code != http.StatusNotFound {
		t.Errorf("delete again: status %d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, "%41bc.room")); err == nil {
		t.Error("the file is still there")
	}
	get("/api/stored", &list)
	if list.Data.Rooms != 2 || ids() != "1,22" {
		t.Fatalf("after deleting: %+v", list.Data)
	}
}

func TestWithoutStore(t *testing.T) {
	_, h := newAdmin(t, cloud.Config{})
	if w := request(h, "GET", "/api/stored", ""); w.Code != http.StatusNotFound {
		t.Errorf("list: status %d", w.Code)
	}
	if w := request(h, "POST", "/api/delete", `{"id":"1"}`, writeHeader, "1"); w.Code != http.StatusNotFound {
		t.Errorf("delete: status %d", w.Code)
	}
	if w := request(h, "GET", "/api/rooms", ""); !strings.Contains(w.Body.String(), `"stored":false`) {
		t.Errorf("rooms: %s", w.Body)
	}
}
