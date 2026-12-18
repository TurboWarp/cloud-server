# Droplet

A reasonably fast [cloud variable server](../doc/protocol.md) written in Go.

It uses its own WebSocket protocol implementation (no external libraries) so that we get more control over the pipeline. For example, its able to reuse compressed frames across sockets which requires taking some control over how the protocol works, beyond what most libraries would expose.

For transparency, AI was heavily used in the server's development and validation.

## Performance

When we replaced Puddle with Droplet on clouddata.turbowarp.org, CPU usage dropped by 73%.

![](images/cpu.svg)

And memory usage dropped by 90%.

![](images/memory.svg)

This is despite a 40% *increase* in peak concurrent clients due to loosened project blocklists.

## Development

```sh
git clone https://github.com/TurboWarp/cloud-server
cd cloud-server/droplet
go build -o droplet ./cmd/droplet
./droplet
```

A quick way to test is opening https://turbowarp.org/760266457?cloud_host=ws://localhost:9080/ in two tabs and dragging the slide around.

(you'll have to grant local network access if your browser + OS asks)

## Configuration and deployment

Our deployment environment is:

* nginx handles TLS termination
* tailscale serve exposes metrics and admin pages to the tailnet, but not the public internet

All configuration is via environment variables:

| Variable | Default | |
| --- | --- | --- |
| `PORT` | `9080` | Port for the WebSocket server to listen on. TCP port or unix socket path. |
| `UNIX_SOCKET_PERMISSIONS` | `777` | Only if `PORT` is a unix socket. |
| `TRUST_PROXY` | `false` | If true, logs will read from `x-forwarded-for` |
| `ANONYMIZE_ADDRESSES` | `false` | Hides IP addresses from logs and admin pages. |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` or `off`. |
| `METRICS_PORT` | | Port for the prometheus metrics server. Disabled if left blank. |
| `ADMIN_PORT` | | Port for the admin server. Disabled if left blank. |
| `BUFFER_SENDS` | `10` | Flushes per room per second. |
| `COMPRESSION` | `true` | Enables per-message deflate compression. |
| `SHARDS` | min(# CPUs, 8) | Number of goroutines that are flushing messages out. |
| `BLOCKLIST_FILE` | | Path to store room and username blocklist. |
| `DATA_DIRECTORY` | | Path to store variables locally. |
| `DATA_RETENTION_DAYS` | `30` | How long variables can be stored without anyone connecting to the project. |
| `DATA_MAX_MB` | `1024` | Max size of the data directory. |
| `DATA_MAX_ROOMS` | `250000` | Max number of rooms in the data directory. |
| `DATA_MAX_ROOM_KB` | `1024` | Max size for each room in the data directory. |
