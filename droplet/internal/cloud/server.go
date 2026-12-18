package cloud

import (
	"embed"
	"io/fs"
	"math/rand/v2"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"droplet/internal/wsproto"
)

//go:embed public
var publicFiles embed.FS

type Config struct {
	TrustProxy         bool
	AnonymizeAddresses bool

	FlushInterval time.Duration
	FlushTick     time.Duration

	PingInterval time.Duration
	PingBuckets  int

	RoomIdleTimeout time.Duration
	JanitorInterval time.Duration
	CloseTimeout    time.Duration

	MaxPayload          int
	MaxRooms            int
	MaxClientsPerRoom   int
	MaxVariablesPerRoom int

	DisableCompression    bool
	CompressionLevel      int
	SmallCompressionLevel int
	MaxFrameSize          int
	ChunkSize             int
	SmallMessageSize      int
	MinCompressSize       int

	Shards int

	Logger *Logger

	Blocklist     *Blocklist
	BlocklistPoll time.Duration

	Store         *Store
	SaveInterval  time.Duration
	SaveTick      time.Duration
	Retention     time.Duration
	SweepInterval time.Duration
}

func (c *Config) setDefaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	defInt := func(d *int, v int) {
		if *d == 0 {
			*d = v
		}
	}
	def(&c.FlushInterval, 100*time.Millisecond)
	def(&c.FlushTick, 10*time.Millisecond)
	def(&c.PingInterval, 30*time.Second)
	defInt(&c.PingBuckets, 100)
	def(&c.RoomIdleTimeout, time.Hour)
	def(&c.JanitorInterval, time.Minute)
	def(&c.CloseTimeout, 5*time.Second)
	def(&c.BlocklistPoll, 2*time.Second)
	def(&c.SaveInterval, 30*time.Second)
	def(&c.SaveTick, time.Second)
	def(&c.Retention, 30*24*time.Hour)
	def(&c.SweepInterval, time.Hour)
	defInt(&c.MaxPayload, MaxPayload)
	defInt(&c.MaxRooms, MaxRooms)
	defInt(&c.MaxClientsPerRoom, MaxClientsPerRoom)
	defInt(&c.MaxVariablesPerRoom, MaxVariablesPerRoom)
	c.MaxVariablesPerRoom = max(c.MaxVariablesPerRoom, 1)
	defInt(&c.CompressionLevel, -2) // flate.HuffmanOnly: LZ77 finds little in digit strings
	defInt(&c.SmallCompressionLevel, 6)
	defInt(&c.MaxFrameSize, 128*1024)
	defInt(&c.ChunkSize, 2048)
	defInt(&c.SmallMessageSize, 2*c.ChunkSize)
	defInt(&c.MinCompressSize, 96)
	defInt(&c.Shards, min(runtime.GOMAXPROCS(0), 8))
	if c.FlushTick > c.FlushInterval {
		c.FlushTick = c.FlushInterval
	}
	if c.SaveTick > c.SaveInterval {
		c.SaveTick = c.SaveInterval
	}
}

type Server struct {
	cfg       Config
	log       *Logger
	metrics   serverMetrics
	shards    []*shard
	saver     saver
	buckets   []pingBucket
	nextID    atomic.Uint64
	base      time.Time
	done      chan struct{}
	closeOnce sync.Once
	stopping  atomic.Bool
	static    http.Handler
}

func NewServer(cfg Config) *Server {
	cfg.setDefaults()
	s := &Server{
		cfg:  cfg,
		log:  cfg.Logger,
		base: time.Now(),
		done: make(chan struct{}),
	}
	s.metrics.startTime = time.Now()
	public, err := fs.Sub(publicFiles, "public")
	if err != nil {
		panic(err)
	}
	s.static = http.FileServerFS(public)

	s.buckets = make([]pingBucket, cfg.PingBuckets)
	for i := range s.buckets {
		s.buckets[i].conns = make(map[*Conn]struct{})
	}
	for i := 0; i < cfg.Shards; i++ {
		sh := &shard{srv: s, rooms: make(map[string]*room), wake: make(chan struct{}, 1)}
		s.shards = append(s.shards, sh)
		go sh.run()
	}
	go s.runPinger()
	go s.runJanitor()
	if cfg.Blocklist != nil {
		go s.runBlocklist()
	}
	if cfg.Store != nil {
		s.saver.flush = make(chan chan struct{})
		go s.runSaver()
	}
	return s
}

func (s *Server) Close() {
	s.closeOnce.Do(func() { close(s.done) })
}

// Never 0, so that 0 can mean unset.
func (s *Server) now() int64 {
	return int64(time.Since(s.base)) + 1
}

func (s *Server) Clients() int {
	return int(s.metrics.clients.Load())
}

func (s *Server) runJanitor() {
	ticker := time.NewTicker(s.cfg.JanitorInterval)
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			for _, sh := range s.shards {
				sh.janitor(now)
			}
		case <-s.done:
			return
		}
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if wsproto.IsUpgradeRequest(r) {
		s.upgrade(w, r)
		return
	}

	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Permissions-Policy", "interest-cohort=()")

	if r.URL.Path == "/api/stats" {
		h.Set("Cache-Control", "public, max-age=10")
		h.Set("Content-Type", "application/json")
		w.Write([]byte(`{"concurrents":` + strconv.Itoa(s.Clients()) + `}`))
		s.metrics.countHTTP(r.Method, "/api/stats", http.StatusOK)
		return
	}

	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(rec, "Method Not Allowed", http.StatusMethodNotAllowed)
	} else {
		s.static.ServeHTTP(rec, r)
	}
	route := "other"
	if rec.status < 400 {
		route = "static"
	}
	s.metrics.countHTTP(r.Method, route, rec.status)
}

const (
	insecureMessage    = "The cloud data library you are using is putting your Scratch account at risk by sending us your login token for no reason. Change your Scratch password immediately, then contact the maintainers of that library for further information. This connection is being refused to protect your security."
	noUserAgentMessage = "Please provide a valid User-Agent header as required by https://docs.turbowarp.org/cloud-variables#advanced. If you use a cloud variable library, contact the author to find out how to do that."
)

func (s *Server) clientAddress(r *http.Request) string {
	if s.cfg.AnonymizeAddresses {
		return ""
	}
	if s.cfg.TrustProxy {
		// Only the last address is from our proxy; earlier ones are client-supplied.
		if v := r.Header.Values("X-Forwarded-For"); len(v) > 0 {
			last := v[len(v)-1]
			if i := strings.LastIndexByte(last, ','); i >= 0 {
				last = last[i+1:]
			}
			if last = strings.TrimSpace(last); last != "" {
				return last
			}
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func clipHeader(v string) string {
	return strings.Clone(v[:min(len(v), 256)])
}

func (s *Server) upgrade(w http.ResponseWriter, r *http.Request) {
	key, status, msg := wsproto.CheckUpgrade(r)
	if status != 0 {
		if status == http.StatusUpgradeRequired {
			w.Header().Set("Sec-WebSocket-Version", "13")
		}
		http.Error(w, msg, status)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "WebSocket not supported", http.StatusInternalServerError)
		return
	}

	deflate := false
	extensions := ""
	if !s.cfg.DisableCompression {
		extensions, deflate = wsproto.NegotiateDeflate(r.Header)
	}
	protocol := wsproto.FirstSubprotocol(r.Header)

	refusal := ""
	refusalCode := 0
	if strings.HasPrefix(r.Header.Get("Cookie"), "scratchsessionsid=") {
		refusal, refusalCode = insecureMessage, CloseSecurity
		s.metrics.refused[refusedInsecure].Add(1)
		s.log.Info("A connection closed for security reasons.")
	} else if r.Header.Get("User-Agent") == "" {
		refusal, refusalCode = noUserAgentMessage, CloseIdentify
		s.metrics.refused[refusedNoUserAgent].Add(1)
	}
	ip := s.clientAddress(r)
	userAgent := clipHeader(r.Header.Get("User-Agent"))
	origin := clipHeader(r.Header.Get("Origin"))

	nc, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	s.metrics.connections.Add(1)

	resp := make([]byte, 0, 256)
	resp = append(resp, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "...)
	resp = append(resp, wsproto.AcceptKey(key)...)
	resp = append(resp, "\r\n"...)
	if protocol != "" && !strings.ContainsAny(protocol, "\r\n") {
		resp = append(resp, "Sec-WebSocket-Protocol: "...)
		resp = append(resp, protocol...)
		resp = append(resp, "\r\n"...)
	}
	if deflate {
		resp = append(resp, "Sec-WebSocket-Extensions: "...)
		resp = append(resp, extensions...)
		resp = append(resp, "\r\n"...)
	}
	resp = append(resp, "\r\n"...)

	nc.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := nc.Write(resp); err != nil {
		nc.Close()
		return
	}
	nc.SetDeadline(time.Time{})

	c := &Conn{
		srv:         s,
		id:          s.nextID.Add(1),
		nc:          nc,
		deflate:     deflate,
		connectedAt: time.Now(),
		ip:          ip,
		userAgent:   userAgent,
		origin:      origin,
		closeCode:   1006,
	}
	c.writeFn = c.rawWrite
	if sc, ok := nc.(syscall.Conn); ok {
		if raw, err := sc.SyscallConn(); err == nil {
			c.raw = raw
		}
	}

	if refusal != "" {
		// Deliberately not a protocol message, so clients may display it.
		c.write(wsproto.AppendFrame(nil, wsproto.OpText, false, []byte(refusal)), frameControl)
		c.beginClose(refusalCode)
	} else {
		// Random, so that clients can't crowd into one bucket.
		c.bucket = &s.buckets[rand.IntN(len(s.buckets))]
		c.bucket.add(c)
		s.metrics.clients.Add(1)
		if s.log.Enabled(LevelDebug) {
			s.log.Debug(c.logPrefix(), "Connection opened")
		}
	}

	// A fresh goroutine lets net/http's per-request allocations be freed.
	go c.serve(brw.Reader)
}
