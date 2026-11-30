# NimoOS-Common In Depth

NimoOS-Common is the shared base library used by all NimoOS microservices, providing core capabilities like logging, JWT, HTTP utilities, file operations, system management, and inter-service communication.

---

## Core Responsibilities

- Unified structured logging (zap wrapper, supports log rotation, takes over the zap global logger)
- JWT generation and verification (ECDSA P-256)
- Timeout-aware HTTP client utilities
- File and directory operation utilities
- System command execution (with injection protection)
- Port and network utilities
- systemd service management interface
- Client interface wrappers for each microservice (Gateway, MessageBus, UserService, KVM, etc.), including Gateway route registration that retries in the background (`external.RegisterRoutes`)
- Client SDK for the core's resource scheduler: leases and placements (`pkg/resourcelease`)
- Network interface, Wi-Fi and access-point configuration (`pkg/network`, used by the core)
- Common kernel for the resumable upload engine (`upload/`, reused by tus-style upload services)
- Storage partition detection and recommended path allocation (`utils/storage/`)
- GPU detection and utilization collection (NVIDIA / Intel)
- Standard error codes and response format
- Version parsing and data migration utilities

---

## Directory Structure

```
NimoOS-Common/
├── model/                   # shared data models
│   ├── sys_common.go        # Result standard response struct
│   ├── device.go            # DeviceInfo (network, hardware)
│   ├── app_info.go           # ComposeApp metadata
│   ├── network.go           # NetworkInterface, WirelessConfig and the other network configuration models
│   ├── gateway.go           # Route, ChangePortRequest, SSLConfigRequest/Response
│   └── notify/              # notification message models
├── upload/                  # common kernel for the resumable upload engine (model/state machine/Store interface/tiered GC)
├── pkg/
│   ├── resourcelease/       # client SDK for the core's resource scheduler (leases, placements, handoff); leasetest/ is its test double
│   ├── network/             # network interface config, Wi-Fi client / AP / concurrent mode, gateway (dnsmasq, nftables) setup
│   └── mod_management/      # client for the mod management API (generated code in codegen/mod_management/)
├── utils/
│   ├── logger/              # zap logging wrapper (file rotation + ReplaceGlobals)
│   ├── jwt/                 # ECDSA JWT generation/verification/JWKS + Echo middleware
│   ├── http/                # timeout-aware HTTP client (Get/Post/Put/Delete), HandlerMultiplexer
│   ├── file/                # file/directory operations, archiving
│   ├── command/             # shell command execution, running the scripts of a directory
│   ├── exec/                # safe command execution (shell injection protection)
│   ├── port/                # port detection utilities
│   ├── systemctl/           # systemd service management (via dbus)
│   ├── ssh/                 # SSH client + WebSocket terminal
│   ├── storage/             # physical partition detection, storage path recommendation
│   ├── version/             # version parsing, migration status tracking
│   ├── idevice/             # reading os-release
│   ├── time/                # time helpers
│   ├── random/              # random name/string generation
│   ├── constants/           # standard system path constants
│   └── common_err/          # standard error codes
├── middleware/
│   └── echo.go              # CORS middleware and the component version route (Echo framework)
├── external/                # client interfaces for each microservice
│   ├── gateway.go           # Gateway management client (create route, change / get port)
│   ├── register.go          # RegisterRoutes: route registration that cannot keep a service from starting (waits up to opts.Wait, then retries in the background)
│   ├── user_service.go      # fetch JWT public key
│   ├── message_bus.go       # MessageBus address, event publishing over the unix socket
│   ├── app_manage.go        # App status queries
│   ├── notify.go            # system notification sending
│   ├── share.go             # Samba share deletion (NimoOS core service)
│   ├── kvm_service.go       # KVM service address discovery
│   ├── gpu.go               # NVIDIA GPU detection (nvidia-smi)
│   └── gpu_intel.go         # Intel GPU utilization collection (intel_gpu_top)
└── interfaces.go            # MigrationTool interface definition
```

---

## Architecture at a Glance

### What kind of repository this is

NimoOS-Common is a Go library (`module github.com/NimoTech/NimoOS-Common`), not a service: it has no process, no port, no systemd unit and no state of its own. It is compiled into the NimoOS services written in Go that require it. `main.go` only carries a (commented-out) `go:generate` directive.

### The groups of packages

| Group | Packages | Used by |
|---|---|---|
| Clients for calls between services | `external` | most Go services |
| Base utilities | `utils/jwt`, `utils/logger`, `utils/http`, `utils/file`, `utils/command`, `utils/exec`, `utils/systemctl`, `utils/ssh`, `utils/port`, `utils/random`, `utils/common_err`, `utils/constants`, `middleware`, `model` | most Go services |
| Resource lease SDK | `pkg/resourcelease` | the services that run models: NimoOS-AI, NimoOS-Photos |
| Shared upload kernel | `upload` | written for the tus-based upload services (its comments name NimoOS and Photos as callers); at the time of writing the NimoOS core is the only repository that imports it |
| Core-only | `pkg/network` | the NimoOS core |

### How services find each other (the conventions this library encodes)

- **Address files**: every service listens on `127.0.0.1` on a random port and writes its address to `/var/run/nimoos/<service>.url`; the `external` clients read that file (the file names are constants in `external`, e.g. `management.url`, `user-service.url`, `message-bus.url`).
- **Routes**: a service becomes reachable from outside by registering its path prefixes at the Gateway's loopback management port (`RegisterRoutes`).
- **Tokens**: the user service signs JWTs; every other service verifies them itself with the public key from `/.well-known/jwks.json` (`GetPublicKey` + `jwt.Validate`).
- **Loopback is trusted**: the shared JWT middleware lets a request from `127.0.0.1` / `::1` through without a token. This relies on every service binding to loopback only and on the Gateway never handing a backend a loopback client address for a request it forwards.
- **Events**: published to MessageBus over its unix socket (`PublishEventInSocket`) or its HTTP port.

### Releases and versions

- Releases are git tags (`v1.9.4-alpha9` is the latest); each service pins one in its `go.mod`. At the time of writing the pins range from `v1.9.4-alpha4` to `v1.9.4-alpha9`.
- A change here therefore reaches a service only when that service raises its `require` line. A fix that every service needs has to be followed by a version bump in each of them.

### State and concurrency inside the library

The library is mostly stateless functions. The main exceptions, all process-local (the list is not exhaustive):

- `external.GetPublicKey` keeps the last fetched key in package-level variables and reuses it for 10 seconds.
- `external.RegisterRoutes` may leave one background goroutine retrying until every route is registered or its context ends.
- `external.StartIntelGpuMonitor` starts one goroutine that runs `intel_gpu_top` and keeps the latest frame.
- `pkg/resourcelease` keeps a registry of the leases a client holds (released by `Client.Close`, except the `KeepOnClose` ones) and runs a heartbeat goroutine per lease the caller puts under `Hold`; a `Placement` runs its own loop once started.
- `utils/logger` keeps the loggers in package-level variables and replaces the zap global logger at **every** `LogInit` / `LogInitWithWriterSyncers` call (only the test helper `LogInitConsoleOnly` is guarded by a `sync.Once`); a service is expected to call it once, at start.
- `upload.StartGC` runs a periodic sweep when a caller starts it.
- `utils/time.GetSystemTimeZoneName` caches its result after the first call; `pkg/network.StartWifiWatchdog` starts its background goroutine at most once per process (`sync.Once`).

---

## Core Modules In Depth

### Logging (logger)

Built on `go.uber.org/zap`, wraps file rotation:

- Automatic dual output to file + console
- Log rotation: 10MB max per file, 60 backups kept, 1-day retention
- Automatically injects caller info (function name, file, line number)
- **Takes over the zap global logger**: `LogInitWithWriterSyncers` calls `zap.ReplaceGlobals` at the end, so `zap.L()`/`zap.S()` point at the initialized instance (`utils/logger/log.go`). Downstream services (e.g. Photos) call `zap.L()` directly a lot; without this Replace those logs would all land in zap's default no-op logger and get silently dropped

```go
logger.LogInit("/var/log/nimoos", "nimoos", "log")
logger.Info("Service started", zap.String("service", "app"))
zap.L().Info("also lands in the same file/console sinks")
```

---

### JWT Utilities (jwt)

ECDSA P-256 (ES256) signing:

```go
// key pair generation
GenerateKeyPair() (*ecdsa.PrivateKey, *ecdsa.PublicKey, error)

// token issuance
GetAccessToken(username, privateKey, id)   // valid for 3 hours
GetRefreshToken(username, privateKey, id)  // valid for 7 days

// token verification
Validate(token string, publicKeyFunc) (bool, *Claims, error)         // access tokens only (issuer "nimoos")
ValidateRefresh(token string, publicKeyFunc) (bool, *Claims, error)  // refresh tokens only (issuer "refresh")

// Echo middleware (auto-skips localhost)
JWT(publicKeyFunc) echo.MiddlewareFunc

// JWKS endpoint
JWKSHandler(jwksJSON) http.Handler        // serves /.well-known/jwks.json
```

**Token extraction convention for the Echo middleware** (`JWT()` in `utils/jwt/jwt_helper.go`):

- Skipper: skips verification when `RealIP` is `127.0.0.1` / `::1` (localhost is exempt).
- Token source: prefers the **raw value of the `Authorization` header**, falling back to the `?token=` query parameter if missing.
- **Both header forms are accepted**: the extractor strips a leading `"Bearer "` and otherwise takes the header value as it is, so a **bare JWT** (how NimoOS-UI's axios sends it: `headers.Authorization = token`, no prefix) and the standard `Bearer <jwt>` both verify. Any change to `TokenLookupFuncs` must keep the bare form working.
- **Access tokens only**: `Validate` checks the issuer, so a refresh token (same key, 7 days) is not accepted where an access token is expected; `ValidateRefresh` is the counterpart that accepts only refresh tokens.
- On successful verification, `claims.ID` is written into the `user_id` request header for downstream handlers to read.
- Services that need more than this (the core, the user service, the Gateway, MessageBus) configure Echo's JWT middleware themselves with `Validate` and their own Skipper — typically "a loopback request **without** a token is internal; one that carries a token is always verified".

---

### HTTP Client (http)

Every request carries a timeout context to prevent goroutine leaks:

```go
Get(url, timeout)
Post(url, body, timeout)
Put(url, body, timeout)
Delete(url, body, timeout)
GetWithHeader(url, timeout, headers)
PostWithHeader(url, body, timeout, headers)
```

The same package holds `HandlerMultiplexer` (`utils/http/multiplexer.go`): an `http.Handler` that dispatches on the first path segment (`v1`, `v2`, `doc`, …) to one handler per API version. The services use it as their top-level handler.

---

### File Utilities (file)

- File read/write, create, delete, rename
- Directory creation, deletion, size stats, empty-directory detection
- Recursive file/directory copy and move
- Archive operations (zip, tar.gz, tar.bz2, tar.xz, etc.)
- Collision-free file naming (auto-appends a number)

---

### Resumable Upload Kernel (upload)

A common kernel extracted from the upload services (`upload/`), with no dependency on gorm/tusd/echo — each caller brings its own storage and HTTP layer:

- `UploadTask`: source of truth for an upload task (table name `o_upload_tasks`; gorm tags are plain struct tag strings only, raw-SQL callers can ignore them)
- Status constants: `uploading` / `paused` / `failed` / `completed` / `canceled` (`upload/task.go`)
- `Store` interface + sentinel error `ErrNotFound`; `Cancel(s, id, expiresAt)` idempotent-cancel helper (`upload/store.go`)
- `NewTask(...)` factory (`upload/factory.go`)
- Tiered GC: `SweepTasks` does a single sweep pass + `StartGC` loops it periodically, cleaning up staging directories and expired tasks per `GCConfig{StagingDir, PausedTTL, GCIntervalSecs}`; write-side TTLs are passed in by the caller via the `Default*Seconds` constants (`upload/gc.go`, `upload/config.go`)

---

### Storage Allocation (storage)

`utils/storage/allocator.go`:

```go
GetPhysicalPartitions()    // parses /proc/mounts + syscall.Statfs, counting only physical/persistent filesystem partitions
RecommendStoragePaths()    // recommends on-disk paths for Docker/AppData/UserData/SystemData
```

---

### Safe Command Execution (exec)

Uses `google/safetext` to prevent shell injection:

```go
cmd := exec.Command("docker", "ps")
output, err := cmd.CombinedOutput()
```

---

### System Management Utilities (systemctl)

Manages services through the systemd dbus interface:

```go
systemctl.ListServices(pattern, wait)
systemctl.StartService(name, wait)
systemctl.StopService(name, wait)
systemctl.IsServiceRunning(name, wait)
systemctl.EnableService(nameOrPath, wait)
```

---

### Version & Migration (version)

```go
ParseVersion("v0.4.3-beta") // → major=0, minor=4, patch=3
Compare(v1, v2 string) int  // -1, 0, 1

// migration status tracking (stored under /var/lib/nimoos/migration/)
GetGlobalMigrationStatus(serviceName)
status.Done(version)
```

---

## External Service Clients (external)

Each service discovers other services' addresses by reading `/var/run/nimoos/*.url` files:

| Client | Function | Address file |
|---|---|---|
| `GetPublicKey(runtimePath)` | fetch UserService's JWT public key from `/.well-known/jwks.json`; the key is cached in the process for 10 seconds | `user-service.url` |
| `RegisterRoutes(ctx, runtimePath, routes, opts)` | register path prefixes at the Gateway (below) | `management.url` |
| `NewManagementService(path)` / `NewLazyManagementService(path)` | Gateway management client: create route, change / get port. The lazy form reads the address on each call and never waits or fails at construction | `management.url` |
| `GetMessageBusAddress(runtimePath)` | MessageBus HTTP address | `message-bus.url` |
| `NewNotifyService(path)` | send system notifications | `nimoos.url` |
| `NewAppManageService(path)` | query/update App status | `app-management.url` |
| `NewShareService(path)` | delete Samba shares (`/v1/samba/shares`) | `nimoos.url` |
| `GetKVMServiceAddress(runtimePath)` | KVM service address discovery | `kvm-service.url` |
| `PublishEventInSocket(...)` | publish events to MessageBus over a Unix socket | `message-bus.sock` |

When constructing clients like Gateway (`NewManagementService`) / AppManage, the code first waits for the address file to appear (up to 10 retries, 1s apart), then does a single health check against `/ping` (`external/common.go`).

**Route registration** (`external/register.go`): `RegisterRoutes` is how a service registers at the Gateway without letting a Gateway problem take it down. It retries with back-off for up to `opts.Wait` (default 30 s) and returns nil once every route is registered; otherwise it returns an error wrapping `ErrRegistrationPending` and keeps retrying in a background goroutine (delay doubling from 1 s to at most 60 s, with jitter) until every route is registered or the context ends. **The caller must treat that error as non-fatal** — check `errors.Is(err, ErrRegistrationPending)`, log it and carry on starting: a caller that exits on any non-nil error takes the service down after all, and the background retry ends with the process (or with the context it was given). The only other error is the context's own, when it is cancelled during the wait. Each attempt reads `management.url` again, so a Gateway that is late or restarts on a new port is picked up; every status counts as retryable, and routes already accepted are not sent again. The request is a plain POST to the Gateway's loopback management port, which is the only way the Gateway accepts a route.

**GPU collection** (does not go through `.url` discovery, calls local commands directly):

- `NvidiaGPUInfoList()`: queries NVIDIA GPUs via nvidia-smi (`external/gpu.go`)
- `StartIntelGpuMonitor()` + `GetIntelGpuStat()`: a background goroutine runs `intel_gpu_top -J -s 1000`, streaming and parsing it while keeping the latest frame (the max busy value across engines is used as overall utilization, plus power/frequency); returns not-ok when `intel_gpu_top` isn't present or the cache is more than 5s stale, so callers can degrade accordingly (`external/gpu_intel.go`)

---

## Resource Lease SDK (`pkg/resourcelease`)

The client side of the NimoOS core's resource scheduler (`/v1/resources/leases`, `/v1/resources/placements`); the server side is `pkg/resources` in the core.

- `New(Options)` builds a `Client`; `Acquire(ctx, Request)` asks for a lease and returns a `Result` whose `Lease` is never nil: the held lease, or a fail-open / rejected placeholder. The SDK owns the wire protocol and the acquire state machine (queued long-poll, retry, fail-open).
- `Heartbeat` / `Hold` keep a lease alive, `Release` / `ReleaseAsync` give it back. `Client.Close` releases every lease the client still holds at shutdown except those marked `KeepOnClose`, which stay with the core. Only when `Options.HandoffFile` is set (it is empty by default) are the kept leases also written to that file, and the restarted process releases what its predecessor left there with `ReleaseHandoff`; without the option nothing is written and `ReleaseHandoff` is a no-op.
- `Client.Placement(spec, state)` only builds the handle of a placement group — nothing is sent yet. `Placement.Start(ctx)` registers the group and follows the device the core assigns to it (`Current`, `Changes`, `Ack`); a handle that is never started stays on `spec.LocalDefault`. `CompleteMove` finishes a resident's move to that device.
- The SDK never invents policy: the priority is always the caller's, the budget map is passed through untouched, and the caller decides what to do with a fail-open or rejected result.
- `leasetest/` is an in-process fake of the core's scheduler for tests of SDK users.

---

## Network Configuration (`pkg/network`)

Used by the core's `/v2/nimoos/network/*` endpoints. It reads and writes the interface configuration (`GetAllInterfaceConfigs`, `WriteInterfaceConfig`, `ApplyInterfaceIP`), switches a Wi-Fi interface between client, access-point and concurrent mode (`ApplyWirelessMode`, `ApplyApConfig`, wpa_supplicant / hostapd), and sets the machine up as a gateway for its LAN interfaces (`ApplyGatewayConfig`: dnsmasq, nftables, IP forwarding). It changes system network state and runs system commands, so it only makes sense in a service running as root.

---

## Standard Response Format

```go
type Result struct {
    Success int         // HTTP status code (200/400/401/500)
    Message string      // human-readable message
    Data    interface{} // response data
}
```

---

## Standard Error Codes

| Range | Category |
|---|---|
| 200/400/401/429/500 | HTTP status |
| 4000 | invalid parameters |
| 10001–10013 | user-related (password, account, permissions) |
| 20001–20006 | system-related (files, ports) |
| 40001–40005 | disk-related (formatting, mounting) |
| 50001–50004 | app-related (uninstall, image) |
| 60001–60005 | file operations |

---

## Standard System Paths

```go
DefaultConfigPath   = "/etc/nimoos"
DefaultDataPath     = "/var/lib/nimoos"
DefaultFilePath     = "/var/lib/nimoos/files"
DefaultLogPath      = "/var/log/nimoos"
DefaultRuntimePath  = "/var/run/nimoos"
DefaultConstantPath = "/usr/share/nimoos"
```

---

## Tech Stack

- **Logging**: go.uber.org/zap + lumberjack
- **JWT**: golang-jwt/jwt v4 (ECDSA P-256)
- **Web**: labstack/echo v4
- **WebSocket**: gorilla/websocket
- **systemd**: coreos/go-systemd/v22
- **Command safety**: google/safetext
- **Archiving**: mholt/archiver v3
- **Language**: Go 1.21 (`go.mod`)
