// Package admin has no login, so serve it somewhere private.
package admin

import (
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"droplet/internal/cloud"
)

//go:embed index.html
var page []byte

// Required on writes. With no login, any site the admin visits could POST
// here; browsers let it add a custom header only after a CORS preflight,
// which this server never approves.
const writeHeader = "X-Droplet-Admin"

func allowWrite(r *http.Request) bool {
	if r.Header.Get(writeHeader) == "" {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	return true
}

const maxListed = 500

type block struct {
	Kind   string `json:"kind"`
	Value  string `json:"value"`
	Reason string `json:"reason"`
	Added  int64  `json:"added"`
}

func blocks(list *cloud.Blocks) []block {
	out := []block{}
	for _, kind := range cloud.BlockKinds {
		for value, e := range list.Entries(kind) {
			out = append(out, block{kind, value, e.Reason, e.Added.UnixMilli()})
		}
	}
	slices.SortFunc(out, func(a, b block) int {
		return strings.Compare(a.Kind+"\x00"+a.Value, b.Kind+"\x00"+b.Value)
	})
	return out
}

func Handler(server *cloud.Server) http.Handler {
	started := time.Now()
	send := func(w http.ResponseWriter, data any) {
		_, blocklist := server.Blocks()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"now":       time.Now().UnixMilli(),
			"started":   started.UnixMilli(),
			"clients":   server.Clients(),
			"blocklist": blocklist,
			"stored":    server.HasStore(),
			"data":      data,
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	mux.HandleFunc("GET /api/rooms", func(w http.ResponseWriter, r *http.Request) {
		send(w, server.Rooms())
	})
	mux.HandleFunc("GET /api/clients", func(w http.ResponseWriter, r *http.Request) {
		send(w, server.AllClients())
	})
	mux.HandleFunc("GET /api/room", func(w http.ResponseWriter, r *http.Request) {
		room, ok := server.Room(r.URL.Query().Get("id"))
		if !ok {
			http.Error(w, "no such room", http.StatusNotFound)
			return
		}
		send(w, room)
	})
	mux.HandleFunc("GET /api/value", func(w http.ResponseWriter, r *http.Request) {
		value, ok := server.VariableValue(r.URL.Query().Get("room"), r.URL.Query().Get("name"))
		if !ok {
			http.Error(w, "no such variable", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(value))
	})
	mux.HandleFunc("GET /api/stored", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil || limit > maxListed {
			limit = maxListed
		}
		rooms, ok := server.StoredRooms(q.Get("q"), q.Get("sort"), q.Get("dir") == "desc", limit)
		if !ok {
			http.Error(w, cloud.ErrNoStore.Error(), http.StatusNotFound)
			return
		}
		send(w, rooms)
	})
	mux.HandleFunc("POST /api/delete", func(w http.ResponseWriter, r *http.Request) {
		if !allowWrite(r) {
			http.Error(w, "not from the admin page", http.StatusForbidden)
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		switch err := server.DeleteStored(req.ID); {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, cloud.ErrRoomInMemory):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, cloud.ErrNotStored), errors.Is(err, cloud.ErrNoStore):
			http.Error(w, err.Error(), http.StatusNotFound)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.HandleFunc("GET /api/blocks", func(w http.ResponseWriter, r *http.Request) {
		list, ok := server.Blocks()
		if !ok {
			http.Error(w, cloud.ErrNoBlocklist.Error(), http.StatusNotFound)
			return
		}
		send(w, blocks(list))
	})
	mux.HandleFunc("POST /api/block", func(w http.ResponseWriter, r *http.Request) {
		if !allowWrite(r) {
			http.Error(w, "not from the admin page", http.StatusForbidden)
			return
		}
		var req struct {
			Kind    string `json:"kind"`
			Value   string `json:"value"`
			Reason  string `json:"reason"`
			Blocked bool   `json:"blocked"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		switch err := server.SetBlocked(req.Kind, req.Value, req.Reason, req.Blocked); {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, cloud.ErrInvalidBlock):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, cloud.ErrNoBlocklist):
			http.Error(w, err.Error(), http.StatusNotFound)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		// Defence in depth: room IDs, usernames and values come from clients.
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'")
		mux.ServeHTTP(w, r)
	})
}
