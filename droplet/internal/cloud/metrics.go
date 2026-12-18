package cloud

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"runtime"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Names and labels shared with puddle must not change: dashboards rely on them.

var sendDelayBuckets = [...]float64{0.025, 0.05, 0.1, 0.15, 0.2, 0.25, 0.5, 1, 2.5, 5}

type histogram struct {
	buckets [len(sendDelayBuckets) + 1]atomic.Uint64
	sumNano atomic.Uint64
	count   atomic.Uint64
}

func (h *histogram) observe(d time.Duration, n uint64) {
	if n == 0 {
		return
	}
	if d < 0 {
		d = 0
	}
	sec := d.Seconds()
	i := 0
	for i < len(sendDelayBuckets) && sec > sendDelayBuckets[i] {
		i++
	}
	h.buckets[i].Add(n)
	h.sumNano.Add(uint64(d) * n)
	h.count.Add(n)
}

var (
	errorCodes     = [...]int{CloseError, CloseUsername, CloseOverloaded, CloseProjectUnavailable}
	messageMethods = [...]string{"handshake", "set", "create", "delete", "rename"}
)

const (
	methodHandshake = iota
	methodSet
	methodCreate
	methodDelete
	methodRename
)

const (
	timeoutNoPong = iota
	timeoutNoHandshake
)

const (
	refusedInsecure = iota
	refusedNoUserAgent
)

var storeRefusalNames = [...]string{"full", "room_too_large"}

const (
	storeOpRead = iota
	storeOpWrite
	storeOpDelete
)

var storeOpNames = [...]string{"read", "write", "delete"}

type serverMetrics struct {
	startTime time.Time

	clients atomic.Int64
	rooms   atomic.Int64

	connections     atomic.Uint64
	refused         [2]atomic.Uint64
	errors          [len(errorCodes)]atomic.Uint64
	socketErrors    atomic.Uint64
	protocolErrors  atomic.Uint64
	timeouts        [2]atomic.Uint64
	messages        [len(messageMethods)]atomic.Uint64
	forwarded       atomic.Uint64
	evicted         atomic.Uint64
	sent            atomic.Uint64
	sendDelay       histogram
	receivedBytes   atomic.Uint64
	sentBytes       atomic.Uint64
	mismatchedPongs atomic.Uint64

	receivedWireBytes atomic.Uint64
	sentWireBytes     atomic.Uint64
	sentFrames        atomic.Uint64
	sentDeflated      atomic.Uint64
	slowSends         atomic.Uint64
	skippedSends      atomic.Uint64
	segments          atomic.Uint64
	segmentReuse      atomic.Uint64
	roomsCreated      atomic.Uint64
	blocked           [len(BlockKinds)]atomic.Uint64
	blocklistErrors   atomic.Uint64

	storeWrites       atomic.Uint64
	storeWrittenBytes atomic.Uint64
	storeLoads        atomic.Uint64
	storeExpired      atomic.Uint64
	storeDeleted      atomic.Uint64
	storeRefused      [len(storeRefusalNames)]atomic.Uint64
	storeErrors       [len(storeOpNames)]atomic.Uint64

	httpMu       sync.Mutex
	httpRequests map[httpKey]uint64
}

type httpKey struct {
	method string
	route  string
	status int
}

func (m *serverMetrics) errorCounter(code int) *atomic.Uint64 {
	for i, c := range errorCodes {
		if c == code {
			return &m.errors[i]
		}
	}
	return &m.protocolErrors
}

func (m *serverMetrics) countHTTP(method, route string, status int) {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "DELETE", "OPTIONS", "PATCH":
	default:
		method = "other"
	}
	m.httpMu.Lock()
	if m.httpRequests == nil {
		m.httpRequests = make(map[httpKey]uint64)
	}
	m.httpRequests[httpKey{method, route, status}]++
	m.httpMu.Unlock()
}

func formatFloat(f float64) string {
	if math.IsInf(f, 1) {
		return "+Inf"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

type metricsWriter struct {
	sb strings.Builder
}

func (w *metricsWriter) head(name, typ, help string) {
	fmt.Fprintf(&w.sb, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

func (w *metricsWriter) simple(name, typ, help string, value float64) {
	w.head(name, typ, help)
	fmt.Fprintf(&w.sb, "%s %s\n", name, formatFloat(value))
}

func (w *metricsWriter) labeled(name, label, labelValue string, value uint64) {
	fmt.Fprintf(&w.sb, "%s{%s=%q} %d\n", name, label, labelValue, value)
}

func (s *Server) WriteMetrics(out io.Writer) error {
	m := &s.metrics
	var w metricsWriter

	w.simple("cloud_clients", "gauge", "Connected clients", float64(m.clients.Load()))
	w.simple("cloud_rooms", "gauge", "Rooms", float64(m.rooms.Load()))
	w.simple("cloud_rooms_created_total", "counter", "Rooms created", float64(m.roomsCreated.Load()))
	w.simple("cloud_connections_total", "counter", "Connections", float64(m.connections.Load()))

	w.head("cloud_connections_refused_total", "counter", "Refused connections")
	w.labeled("cloud_connections_refused_total", "reason", "insecure", m.refused[refusedInsecure].Load())
	w.labeled("cloud_connections_refused_total", "reason", "no_user_agent", m.refused[refusedNoUserAgent].Load())

	w.head("cloud_errors_total", "counter", "Connection errors")
	for i, code := range errorCodes {
		w.labeled("cloud_errors_total", "code", strconv.Itoa(code), m.errors[i].Load())
	}
	w.labeled("cloud_errors_total", "code", "socket_error", m.socketErrors.Load())
	w.labeled("cloud_errors_total", "code", "protocol_error", m.protocolErrors.Load())

	w.head("cloud_timeouts_total", "counter", "Timed out connections")
	w.labeled("cloud_timeouts_total", "reason", "no ws", 0)
	w.labeled("cloud_timeouts_total", "reason", "no pong", m.timeouts[timeoutNoPong].Load())
	w.labeled("cloud_timeouts_total", "reason", "no handshake", m.timeouts[timeoutNoHandshake].Load())

	w.head("cloud_messages_total", "counter", "Messages received")
	for i, method := range messageMethods {
		w.labeled("cloud_messages_total", "method", method, m.messages[i].Load())
	}

	w.simple("cloud_forwarded_sets_total", "counter", "Variable sets forwarded to other clients", float64(m.forwarded.Load()))
	w.simple("cloud_sent_sets_total", "counter", "Variable sets actually sent to other clients after buffering", float64(m.sent.Load()))
	w.simple("cloud_evicted_variables_total", "counter", "Variables forgotten to make space for a new one in a full room", float64(m.evicted.Load()))

	w.head("cloud_set_send_delay_seconds", "histogram", "Time from the oldest buffered set to the buffer being sent, per flush")
	var cumulative uint64
	for i, le := range sendDelayBuckets {
		cumulative += m.sendDelay.buckets[i].Load()
		w.labeled("cloud_set_send_delay_seconds_bucket", "le", formatFloat(le), cumulative)
	}
	cumulative += m.sendDelay.buckets[len(sendDelayBuckets)].Load()
	w.labeled("cloud_set_send_delay_seconds_bucket", "le", "+Inf", cumulative)
	fmt.Fprintf(&w.sb, "cloud_set_send_delay_seconds_sum %s\n", formatFloat(float64(m.sendDelay.sumNano.Load())/1e9))
	fmt.Fprintf(&w.sb, "cloud_set_send_delay_seconds_count %d\n", cumulative)

	w.simple("cloud_received_bytes_total", "counter", "Bytes of messages received", float64(m.receivedBytes.Load()))
	w.simple("cloud_sent_bytes_total", "counter", "Bytes of messages sent", float64(m.sentBytes.Load()))
	w.simple("cloud_mismatched_pongs_total", "counter", "Pongs that did not echo the payload of the most recent ping", float64(m.mismatchedPongs.Load()))

	w.simple("cloud_received_wire_bytes_total", "counter", "Bytes of messages received, after any compression", float64(m.receivedWireBytes.Load()))
	w.simple("cloud_sent_wire_bytes_total", "counter", "Bytes of messages sent, after any compression and including frame headers", float64(m.sentWireBytes.Load()))
	w.simple("cloud_sent_frames_total", "counter", "Messages sent", float64(m.sentFrames.Load()))
	w.simple("cloud_sent_deflated_frames_total", "counter", "Messages sent compressed", float64(m.sentDeflated.Load()))
	w.simple("cloud_slow_sends_total", "counter", "Sends that did not fit in the socket buffer", float64(m.slowSends.Load()))
	w.simple("cloud_skipped_sends_total", "counter", "Flushes that skipped a client because its socket was still draining", float64(m.skippedSends.Load()))
	w.simple("cloud_compressed_segments_total", "counter", "Variable updates compressed", float64(m.segments.Load()))
	w.simple("cloud_reused_segments_total", "counter", "Times an already compressed variable update was sent to another client", float64(m.segmentReuse.Load()))

	if b := s.cfg.Blocklist; b != nil {
		list := b.List()
		w.head("cloud_blocklist_entries", "gauge", "Rooms and usernames on the blocklist")
		for i, kind := range BlockKinds {
			w.labeled("cloud_blocklist_entries", "kind", kind, uint64(len(*list.table(i))))
		}
		w.head("cloud_blocked_total", "counter", "Clients turned away or removed because their room or username is blocked")
		for i, kind := range BlockKinds {
			w.labeled("cloud_blocked_total", "kind", kind, m.blocked[i].Load())
		}
		w.simple("cloud_blocklist_errors_total", "counter", "Times the blocklist could not be read or written", float64(m.blocklistErrors.Load()))
	}

	if st := s.cfg.Store; st != nil {
		rooms, bytes, _ := st.Usage()
		w.simple("cloud_stored_rooms", "gauge", "Rooms on disk", float64(rooms))
		w.simple("cloud_stored_bytes", "gauge", "Size of the rooms on disk", float64(bytes))
		w.simple("cloud_store_max_rooms", "gauge", "Rooms on disk at which new rooms stop being stored", float64(st.limits.MaxRooms))
		w.simple("cloud_store_max_bytes", "gauge", "Size of the rooms on disk at which new rooms stop being stored", float64(st.limits.MaxBytes))
		w.head("cloud_store_refused_total", "counter", "Times a room was not written to disk because of a limit")
		for i, reason := range storeRefusalNames {
			w.labeled("cloud_store_refused_total", "reason", reason, m.storeRefused[i].Load())
		}
		w.simple("cloud_store_writes_total", "counter", "Rooms written to disk", float64(m.storeWrites.Load()))
		w.simple("cloud_store_written_bytes_total", "counter", "Bytes of rooms written to disk", float64(m.storeWrittenBytes.Load()))
		w.simple("cloud_store_loads_total", "counter", "Rooms read back from disk", float64(m.storeLoads.Load()))
		w.simple("cloud_store_expired_total", "counter", "Rooms deleted from disk for not being used", float64(m.storeExpired.Load()))
		w.simple("cloud_store_deleted_total", "counter", "Rooms deleted from disk from the admin interface", float64(m.storeDeleted.Load()))
		w.head("cloud_store_errors_total", "counter", "Disk operations that failed")
		for i, op := range storeOpNames {
			w.labeled("cloud_store_errors_total", "op", op, m.storeErrors[i].Load())
		}
	}

	w.head("http_requests_total", "counter", "HTTP requests")
	m.httpMu.Lock()
	keys := make([]httpKey, 0, len(m.httpRequests))
	for k := range m.httpRequests {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.route != b.route {
			return a.route < b.route
		}
		if a.method != b.method {
			return a.method < b.method
		}
		return a.status < b.status
	})
	for _, k := range keys {
		fmt.Fprintf(&w.sb, "http_requests_total{method=%q,route=%q,status=\"%d\"} %d\n", k.method, k.route, k.status, m.httpRequests[k])
	}
	m.httpMu.Unlock()

	writeProcessMetrics(&w, m.startTime)

	_, err := io.WriteString(out, w.sb.String())
	return err
}

func writeProcessMetrics(w *metricsWriter, start time.Time) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil {
		cpu := float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 + float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
		w.simple("process_cpu_seconds_total", "counter", "Total user and system CPU time spent in seconds.", cpu)
	}
	w.simple("process_start_time_seconds", "gauge", "Start time of the process since unix epoch in seconds.", float64(start.UnixNano())/1e9)
	if rss, ok := residentMemory(); ok {
		w.simple("process_resident_memory_bytes", "gauge", "Resident memory size in bytes.", float64(rss))
	}
	if entries, err := os.ReadDir("/dev/fd"); err == nil {
		// Minus the descriptor used to read the directory.
		w.simple("process_open_fds", "gauge", "Number of open file descriptors.", float64(len(entries)-1))
	}
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err == nil {
		w.simple("process_max_fds", "gauge", "Maximum number of open file descriptors.", float64(lim.Cur))
	}

	w.simple("go_goroutines", "gauge", "Number of goroutines that currently exist.", float64(runtime.NumGoroutine()))
	samples := []metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/gc/heap/allocs:bytes"},
	}
	metrics.Read(samples)
	names := [...][3]string{
		{"go_heap_objects_bytes", "gauge", "Memory occupied by live objects and dead objects not yet collected."},
		{"go_memory_total_bytes", "gauge", "All memory mapped by the Go runtime."},
		{"go_gc_cycles_total", "counter", "Completed GC cycles."},
		{"go_gc_cpu_seconds_total", "counter", "Estimated CPU time spent on garbage collection."},
		{"go_heap_allocated_bytes_total", "counter", "Cumulative bytes allocated on the heap."},
	}
	for i, sample := range samples {
		var v float64
		switch sample.Value.Kind() {
		case metrics.KindUint64:
			v = float64(sample.Value.Uint64())
		case metrics.KindFloat64:
			v = sample.Value.Float64()
		default:
			continue
		}
		w.simple(names[i][0], names[i][1], names[i][2], v)
	}
}

func residentMemory() (uint64, bool) {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return pages * uint64(os.Getpagesize()), true
}

func (s *Server) MetricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		s.WriteMetrics(w)
	})
}
