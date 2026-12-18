package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"droplet/internal/admin"
	"droplet/internal/cloud"
)

func envBool(name string) bool {
	return os.Getenv(name) == "true"
}

func envInt(name string, def, lo, hi int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		fmt.Fprintf(os.Stderr, "invalid %s: %q (use a number from %d to %d)\n", name, v, lo, hi)
		os.Exit(1)
	}
	return n
}

func main() {
	level := cloud.LevelInfo
	if v := os.Getenv("LOG_LEVEL"); v != "" {
		var ok bool
		if level, ok = cloud.ParseLogLevel(v); !ok {
			fmt.Fprintf(os.Stderr, "invalid LOG_LEVEL: %q (use debug, info, warn, error or off)\n", v)
			os.Exit(1)
		}
	}
	logger := cloud.NewLogger(os.Stdout, level)

	if os.Getenv("FILTERS_DIRECTORY") != "" {
		logger.Error("FILTERS_DIRECTORY is set, but *.filter files are no longer read. Username filters are now patterns in the blocklist: " +
			"set BLOCKLIST_FILE, add the patterns there (see the README), and unset FILTERS_DIRECTORY.")
		os.Exit(1)
	}

	var blocklist *cloud.Blocklist
	if path := os.Getenv("BLOCKLIST_FILE"); path != "" {
		var err error
		blocklist, err = cloud.OpenBlocklist(path)
		if err != nil {
			logger.Error("could not load the blocklist: ", err.Error())
			os.Exit(1)
		}
		list := blocklist.List()
		logger.Info("Blocklist has ", strconv.Itoa(len(list.Rooms)), " rooms, ", strconv.Itoa(len(list.RoomPatterns)), " room patterns, ",
			strconv.Itoa(len(list.Usernames)), " usernames and ", strconv.Itoa(len(list.UsernamePatterns)), " username patterns")
	} else {
		logger.Warn("No BLOCKLIST_FILE: no rooms or usernames are blocked")
	}

	var store *cloud.Store
	if dir := os.Getenv("DATA_DIRECTORY"); dir != "" {
		var err error
		store, err = cloud.OpenStore(dir, cloud.StoreLimits{
			MaxBytes:     int64(envInt("DATA_MAX_MB", 1024, 1, 1<<30)) << 20,
			MaxRooms:     envInt("DATA_MAX_ROOMS", 250000, 1, 1<<30),
			MaxRoomBytes: envInt("DATA_MAX_ROOM_KB", 1024, 1, 1<<20) << 10,
		})
		if err != nil {
			logger.Error("could not open the data directory: ", err.Error())
			os.Exit(1)
		}
		rooms, bytes, skipped := store.Usage()
		logger.Info("Data directory has ", strconv.Itoa(rooms), " rooms in ", strconv.FormatInt(bytes, 10), " bytes")
		if skipped > 0 {
			logger.Warn("Ignored ", strconv.Itoa(skipped), " files in the data directory that are not rooms")
		}
	}

	cfg := cloud.Config{
		TrustProxy:         envBool("TRUST_PROXY"),
		AnonymizeAddresses: envBool("ANONYMIZE_ADDRESSES"),
		DisableCompression: os.Getenv("COMPRESSION") == "false",
		// 0 lets the server choose.
		Shards:        envInt("SHARDS", 0, 1, 1024),
		Blocklist:     blocklist,
		Store:         store,
		Retention:     time.Duration(envInt("DATA_RETENTION_DAYS", 30, 1, 36500)) * 24 * time.Hour,
		Logger:        logger,
		FlushInterval: time.Second / time.Duration(envInt("BUFFER_SENDS", 10, 1, 1000)),
	}
	server := cloud.NewServer(cfg)

	port := os.Getenv("PORT")
	if port == "" {
		port = "9080"
	}
	var listener net.Listener
	if _, err := strconv.Atoi(port); err == nil {
		listener, err = net.Listen("tcp", ":"+port)
		if err != nil {
			logger.Error("could not listen: ", err.Error())
			os.Exit(1)
		}
	} else {
		if info, err := os.Lstat(port); err == nil && info.Mode()&os.ModeSocket != 0 {
			os.Remove(port)
		}
		listener, err = net.Listen("unix", port)
		if err != nil {
			logger.Error("could not listen: ", err.Error())
			os.Exit(1)
		}
		mode := int64(0o777)
		if v := os.Getenv("UNIX_SOCKET_PERMISSIONS"); v != "" {
			if mode, err = strconv.ParseInt(v, 8, 32); err != nil {
				logger.Error("invalid UNIX_SOCKET_PERMISSIONS: ", v)
				os.Exit(1)
			}
		}
		if mode >= 0 {
			if err := os.Chmod(port, os.FileMode(mode)); err != nil {
				logger.Error("could not chmod unix socket: ", err.Error())
				os.Exit(1)
			}
		}
	}

	if metricsPort := os.Getenv("METRICS_PORT"); metricsPort != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", server.MetricsHandler())
		mux.Handle("/", server.MetricsHandler())
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		metricsListener, err := net.Listen("tcp", "127.0.0.1:"+metricsPort)
		if err != nil {
			logger.Error("could not listen for metrics: ", err.Error())
			os.Exit(1)
		}
		logger.Info("Metrics on port: ", metricsPort)
		go http.Serve(metricsListener, mux)
	}

	if adminPort := os.Getenv("ADMIN_PORT"); adminPort != "" {
		adminListener, err := net.Listen("tcp", "127.0.0.1:"+adminPort)
		if err != nil {
			logger.Error("could not listen for admin: ", err.Error())
			os.Exit(1)
		}
		logger.Info("Admin on port: ", adminPort)
		go http.Serve(adminListener, admin.Handler(server))
	}

	httpServer := &http.Server{
		Handler:           server,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 * 1024,
	}
	go func() {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
		<-signals
		logger.Info("Server closing")
		saved := make(chan struct{})
		go func() {
			server.Shutdown()
			close(saved)
		}()
		select {
		case <-saved:
		case <-signals:
			logger.Error("Interrupted while saving rooms")
		case <-time.After(30 * time.Second):
			logger.Error("Gave up on saving rooms")
		}
		os.Exit(0)
	}()

	logger.Info("Server started on port: ", port)
	if err := httpServer.Serve(listener); err != nil {
		logger.Error("server stopped: ", err.Error())
		os.Exit(1)
	}
}
