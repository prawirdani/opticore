# Opticore

A minimal CWMP (TR-069) ACS daemon for FTTH fleets, written in Go. One binary,
one PostgreSQL database, an HTTP API. It speaks the protocol, keeps the device
state and runs the RPCs you ask for; it holds no provisioning logic of its own.

- Wire behaviour, faults and session handling match GenieACS, so it can replace
  it without changing the ONT side.
- No embedded library, no plugin system: clients are HTTP/JSON.
- Failures are visible: every task keeps its attempts, fault code, previous
  values and result, and is streamed over SSE as it changes.

## Why it exists

The job of an ACS is narrow: accept an Inform, keep a session alive, exchange
RPCs, wake devices, and remember what happened. GenieACS does that, and also
does provisioning — presets that match devices and run JavaScript fragments, a
MongoDB data store, its own config language. For a fleet whose subscriber
configuration already lives in a subscriber system, that puts the same
decisions in two places: the ACS grows rules nobody can test in isolation, and
reading or changing a device means going through the ACS's data model instead
of yours.

Opticore splits it: the ACS is the transport and the ledger, your application
is the brain. The ACS keeps devices, sessions, the task queue with every
attempt, fault and previous value, wake-up and events. Your application decides
what to configure, and says so as tasks — over HTTP, or through the inform hook
when a device comes online.

What that buys:

- **No hidden writes.** Opticore writes exactly one thing on its own: its
  connection-request credentials. Everything else is a task someone asked for.
- **Your data, your queries.** State is plain PostgreSQL, so subscriber joins,
  audits and reports run where the rest of your data already is.
- **Every change is a row.** A task carries its args, its previous values, its
  result and its fault, and can be inspected or cancelled like any other record.
- **Boring operations.** One static binary, migrations on start, JSON logs, no
  message broker, no external config service.
- **Provisioning stays testable.** The hook is HTTP, so the rules can be unit
  tested, replayed and versioned outside the ACS, in whatever language you
  already use.

It is deliberately not a device manager UI, not a template engine, not an
inventory, and not a ZTP server. Those belong on top.

## Requirements

- Go 1.26 or newer to build.
- PostgreSQL. Tested against 18.
- The CWMP listener must be reachable by the devices, and it should sit on an
  isolated management VLAN (see [Security](#security)).

## Install

Three ways in; each gives one binary or one image. Commands below use
`opticore` for the binary you ended up with.

### Prebuilt binary

Each release carries static binaries for `linux`, `darwin` and `windows`, on
`amd64` and `arm64`, plus `checksums.txt`:

```sh
ver=v0.3.0   # the release you want
curl -LO "https://github.com/prawirdani/opticore/releases/download/$ver/opticore_${ver}_linux_amd64"
curl -LO "https://github.com/prawirdani/opticore/releases/download/$ver/checksums.txt"
sha256sum -c checksums.txt --ignore-missing
chmod +x "opticore_${ver}_linux_amd64"
sudo mv "opticore_${ver}_linux_amd64" /usr/local/bin/opticore
opticore version
```

Nothing else is needed at runtime: the binary is static, and migrations are
embedded.

### From source

```sh
git clone https://github.com/prawirdani/opticore
cd opticore
make build            # bin/opticore, version from git describe
./bin/opticore version
```

Go 1.26 or newer is the only build dependency.

### Container

```sh
docker run --rm -p 7547:7547 -p 8081:8081 \
  -e OPTICORE_DB_DSN='postgres://user:pass@db:5432/opticore?sslmode=disable' \
  ghcr.io/prawirdani/opticore:latest
```

The image is distroless and runs as non-root, with `serve` as the command, so
migrations apply at start. It carries CA certificates for an `https` hook URL.
Mount nothing: all configuration is environment variables.

## First run

```sh
cat > .env <<ENV
OPTICORE_DB_DSN=postgres://postgres:secret@localhost:5432/opticore?sslmode=disable
CWMP_ADDR=:7547
OPTICORE_API_ADDR=:8081
ENV

chmod 600 .env
opticore migrate      # schema; `serve` also does this on start
opticore serve        # foreground process, logs on stderr, Ctrl-C to stop
```

`migrate` and `serve` create the database named in the DSN when it does not
exist, by connecting to `postgres` with the same credentials; the role needs
`CREATEDB`. Any other connection error stops them as before.

`serve` is one foreground process, like `genieacs-cwmp`: no daemonising, no pid
file, no stop command. Run it under systemd, s6, or a container restart policy
and let that own the lifecycle. A second `serve` on the same database exits
because of the PostgreSQL advisory lock.

The CLI loads `./.env` itself; no `source` step. Point it elsewhere with
`-env-file /etc/opticore/.env` (or `OPTICORE_ENV_FILE`), which every subcommand
accepts before or after the command name. With the container, pass the same
variables with `-e` instead: real environment variables always win over the
file, and `migrate` is unnecessary because `serve` applies migrations.

Then point a device at the ACS, and check the API answers:

```sh
curl localhost:8081/v1/devices
```

Give the ONTs `http://<this host>:7547/` as their ACS URL. The first Inform
creates the device row; Opticore then writes its own connection-request
credentials so it can wake the device later.

## Configuration

Every setting is an environment variable. Values in parentheses are defaults.

The CLI reads a dotenv file before anything else, in this order:

1. `-env-file path` (must exist),
2. `$OPTICORE_ENV_FILE` (must exist),
3. `./.env` (optional),
4. `.env` in the directory of the `opticore` binary (optional).

Variables already present in the environment are never overridden, so a systemd
unit, a container, or a one-off `FOO=1 opticore serve` behaves as written.

### Required

| Variable | Meaning |
|---|---|
| `OPTICORE_DB_DSN` | PostgreSQL DSN, e.g. `postgres://user:pass@host:5432/opticore?sslmode=disable` |

### Device-facing listener

| Variable | Default | Meaning |
|---|---|---|
| `CWMP_ADDR` | `:7547` | listener address; bind the management-VLAN address where possible |
| `CWMP_GPV_BATCH` | `32` | parameter names per `GetParameterValues` |
| `CWMP_SESSION_TIMEOUT` | `30s` | idle limit between requests, also the session-lock TTL |
| `CWMP_CR_TIMEOUT` | `2s` | connection-request timeout |
| `CWMP_REQUEST_TIMEOUT` | `10s` | per-request read/write limit |
| `CWMP_MAX_BODY` | `10MiB` | largest accepted body, after decompression |
| `CWMP_MAX_SESSIONS` | `1000` | concurrent sessions before `503` + `Retry-After` |
| `CWMP_ALLOW_CIDRS` | any | comma list of CIDRs or IPs allowed to reach the listener |
| `CWMP_CR_URL_MATCH_SOURCE` | `true` | drop a `ConnectionRequestURL` whose host is not the Inform's source IP |
| `CWMP_AUTH_USERNAME` | off | device-to-ACS username; set with the password or neither |
| `CWMP_AUTH_PASSWORD` | off | device-to-ACS password |

### HTTP API

| Variable | Default | Meaning |
|---|---|---|
| `OPTICORE_API_ADDR` | `:8081` | API listener. There is no authentication: bind it to an address only your provisioning system can reach |

### Inform hook

| Variable | Default | Meaning |
|---|---|---|
| `OPTICORE_HOOK_URL` | off | `http://`, `https://` or `unix:/path/to.sock` |
| `OPTICORE_HOOK_EVENTS` | `0 BOOTSTRAP` | event codes that trigger the hook; a prefix matches |
| `OPTICORE_HOOK_PREFETCH` | — | parameter paths read before step 1 |
| `OPTICORE_HOOK_STEP_TIMEOUT` | `2s` | one provisioner call |
| `OPTICORE_HOOK_TIMEOUT` | `10s` | the whole hook, across steps |

### Tasks and retention

| Variable | Default | Meaning |
|---|---|---|
| `OPTICORE_AUTO_TREE_READ` | `true` | after a new or factory-reset device's session work, read the whole parameter tree once |
| `OPTICORE_TASK_EXPIRY` | `10m` | minimum lifetime of a task, from `run_at` |
| `OPTICORE_TASK_MAX_ATTEMPTS` | `5` | retries before a task is left failed |
| `OPTICORE_TASK_RETENTION` | `720h` | finished tasks older than this are deleted |
| `OPTICORE_EVENT_RETENTION` | `720h` | events older than this are deleted |

## How a session works

1. The device POSTs an `Inform`. Opticore records the device, its parameters and
   the event, and answers.
2. If the device has no connection-request credentials, or sent `0 BOOTSTRAP`,
   Opticore sets fresh ones. Those two leaves are the only parameters it writes
   on its own. A set touching them directly is rejected.
3. If a hook is configured and the event matches, the hook runs (see below).
4. Queued tasks run in order. When the device's tree has never been read, or
   `0 BOOTSTRAP` reset it, one full-tree `get` is queued after them and runs in
   the same session, so the cache ends up holding the whole tree the way
   GenieACS shows it. Set `OPTICORE_AUTO_TREE_READ=false` to leave that to the
   caller. A batch is a series of tasks with one `batch_id`
   and a sequence number; when one fails, the rest of the batch is cancelled.
5. An empty reply ends the session.

Faults `9002` and `9004` are retried, but only for `get`, `set` and
`delete_object`; a retryable fault ends the session and the retry happens on
the next wake. Other faults fail the task. A non-idempotent task whose session
died mid-RPC is marked `unknown` rather than retried.

One session per device. A new Inform replaces an idle session; a busy one gets
`400`. Bootstrap replaces the parameter cache and clears `pending_reboot`.

Tasks expire at `max(2 × inform interval, OPTICORE_TASK_EXPIRY)` after
`run_at`, so a reboot scheduled for 02:00 stays valid until then, and a device
that stays away does not accumulate a queue forever.

**TR-181 is accepted as it comes.** The data-model root is whatever the Inform
reports first — `InternetGatewayDevice.` for TR-098, `Device.` for TR-181 — and
the connection-request paths, the diagnostics objects and the automatic tree read all
follow it. A device that exposes both trees gets the one it reported first; that
is the only TR-181 case not covered, and nothing in the fleet has it.

**Summon is wake plus get.** GenieACS's Summon button is a connection request
followed by a whole-tree refresh; Opticore has the same two halves and no
separate command. `opticore task <serial> get` with no paths queues that
refresh, and queueing it wakes the device, so the `get` runs inside the session
the connection request opened: `opticore summon <serial|id>` is that one call,
and `f` on the console's device screen queues the same task after a `y/n`.
Wake alone (`POST .../wake`, `w` in the console) only asks the device to call
in; it reads nothing.

## Tasks

`POST /v1/devices/{id}/tasks` takes one task or an array of them (an ordered
batch). `args` by name:

| Task | Args |
|---|---|
| `get` | `{"paths": ["InternetGatewayDevice.DeviceInfo."]}` — exact names or a subtree ending in `.`. Omit `paths` (or send `[]`) to read every parameter under the device's root in one `GetParameterValues` |
| `set` | `{"values": [["path", "value", "xsd:string"]]}` — leaves only; the type may be omitted |
| `add_object` | `{"path": "InternetGatewayDevice.X."}` — result carries the new instance number |
| `delete_object` | `{"path": "InternetGatewayDevice.X.3."}` |
| `reboot` | `{}` |
| `reset` | `{}` — factory reset |
| `ping` | `{"host": "8.8.8.8", "count": 4, "timeout_ms": 1000, "size": 64, "interface": ""}` — only `host` is required |
| `download_test` | `{"url": "http://host/path", "interface": "", "dscp": 0, "ethernet_priority": 0, "connections": 0}` — TR-143 download speed test; only `url` is required |
| `upload_test` | `{"url": "http://host/path", "file_length": 10485760, "interface": "", "dscp": 0, "ethernet_priority": 0, "connections": 0}` — TR-143 upload speed test; `url` and `file_length` are required |

A `set` reads the old values with a `GetParameterValues` in the same session
first and stores them in the task's `prev`. A revert queues a new `set` built
from that `prev`: `POST /v1/devices/{id}/tasks/{taskId}/revert` for one done
`set`, `POST /v1/jobs/{id}/revert` for every done `set` of a job, as a new job
with the same `max_parallel`. Sealed values are reverted without being shown.

**Diagnostics** — `ping`, `download_test` and `upload_test` — span two
sessions. In the first, Opticore sets the device's diagnostics object to
`Requested` and the task stays `running`. When the device informs
`8 DIAGNOSTICS COMPLETE`, a `GetParameterValues` in that session reads the
result into the task. A CPE runs one diagnostic at a time and its event 8 does
not say which one finished, so a device has at most one waiting: a second
diagnostic of any kind stays `pending` until the first finishes, fails or
expires. Other tasks keep running meanwhile. A diagnostic that never completes
expires with the task, and an event 8 that arrives in the same session as the
request is taken to be an older test's and ignored.

`ping` uses `IPPingDiagnostics.` (TR-098) or `IP.Diagnostics.IPPing.`
(TR-181) and reads
`{"state": "Complete", "success": 4, "failure": 0, "avg_ms": 3, "min_ms": 2, "max_ms": 5}`.

`download_test` and `upload_test` use `DownloadDiagnostics.` /
`UploadDiagnostics.` (TR-098) or `IP.Diagnostics.DownloadDiagnostics.` /
`IP.Diagnostics.UploadDiagnostics.` (TR-181). The URL is `http://` or `ftp://`
— TR-143 has no HTTPS — and points at a server you run. The start writes only
`DiagnosticsState`, the URL, `TestFileLength` for an upload, and the optional
leaves you gave: an unknown leaf faults the whole set, and vendors differ.
`connections` is written only when the cached tree shows `NumberOfConnections`.
`interface` is the full object path of the WAN connection to test, such as
`InternetGatewayDevice.WANDevice.1.WANConnectionDevice.1.WANPPPConnection.1`.
Left empty, the device picks the route itself, which may be its management WAN
rather than the subscriber's; `ip_address_used` shows which one it took, on
devices that report it.
The result read takes the whole object:

```json
{
  "state": "Completed",
  "rom_time": "...", "bom_time": "...", "eom_time": "...",
  "tcp_open_request_time": "...", "tcp_open_response_time": "...",
  "bytes": 104857600,
  "total_bytes": 105000000,
  "duration_ms": 8392,
  "throughput_bps": 99959581,
  "ip_address_used": "10.0.0.2",
  "raw": {"DiagnosticsState": "Completed", "TestBytesReceived": "104857600", "...": "..."}
}
```

`bytes` is `TestBytesReceived` for a download and `TestFileLength` for an
upload; `total_bytes` is `TotalBytesReceived` / `TotalBytesSent`, omitted when
the device does not report it. `duration_ms` is `EOMTime - BOMTime`, and
`throughput_bps` is `bytes × 8` over that span, 0 when the span is not
positive. `raw` holds every leaf read, keyed relative to the object, so vendor
extensions stay visible. Both the request and the result read also update the
device's parameter cache, so the tree shows the finished state rather than
`Requested`.

Success is `Complete` for a ping and `Completed` for a transfer test, as the
standards spell them. Any other state fails the task with the device's own
state string as the fault (`Error_CannotResolveHostName`,
`Error_TransferFailed`, `Error_Timeout`, a vendor value), and the parsed result
is kept.

Nothing is masked. Values written to `password`, `passphrase`, `secret`, `psk`
or `key` leaves — PPPoE passwords, WiFi keys — and the connection-request
password are stored and returned as written, the way GenieACS does it. Treat a
database dump, a backup or a replica as a secret document, and keep `/v1` on a
network you trust; an old `?reveal=1` still parses and does nothing.

Task statuses: `pending`, `running`, `done`, `failed`, `unknown`, `cancelled`,
`expired`.

## Inform hook

The daemon holds no provisioning rules. When an Inform matches
`OPTICORE_HOOK_EVENTS`, Opticore reads `OPTICORE_HOOK_PREFETCH` and then POSTs
to your provisioner, inside the live session:

```json
{
  "step": 1,
  "device": {"id": "00259E-HG8145V5-48575443BD7589AB", "serial": "48575443BD7589AB",
             "oui": "00259E", "product_class": "HG8145V5", "software_version": "V5R020C10S271"},
  "events": ["0 BOOTSTRAP", "1 BOOT"],
  "params": {"InternetGatewayDevice.ManagementServer.PeriodicInformInterval": {"value": "300", "type": "xsd:unsignedInt"}},
  "prefetch": {"InternetGatewayDevice.DeviceInfo.SoftwareVersion": {"value": "V5R020C10S271", "type": "xsd:string"}},
  "state": "opaque string you returned last time",
  "results": [{"name": "set", "status": "done", "result": {}}]
}
```

Reply with the tasks to run and an opaque `state`:

```json
{"tasks": [{"name": "set", "args": {"values": [["InternetGatewayDevice.X.SSID", "Home", "xsd:string"]]}}],
 "state": "any string"}
```

Opticore executes them as ordinary task rows (so SSE, `prev` and the task log
see them), then calls the next step with their results. An empty `tasks` array
ends the hook, and the session continues with anything queued by the API.

The hook stops on a non-2xx answer, a timeout, or 8 steps, and the session
continues without it; the Inform is still published over SSE, so a provisioner
that is down means "no extra work", never a failed session. Not calling the
hook at all is normal: with no `OPTICORE_HOOK_URL` the daemon only runs what
the API queues.

## Go client

`github.com/prawirdani/opticore/client` is a thin, standard-library-only
client for the HTTP API and the hook. It adds no logic of its own: every call
is one request, and everything Opticore decides is decided by the daemon.

### Install

```sh
go get github.com/prawirdani/opticore@v0.3.0
```

The module is versioned with the daemon. Point `go get` at the release the
daemon runs, and import:

```go
import "github.com/prawirdani/opticore/client"
```

It needs Go 1.26 or newer and pulls in no other module.

### Connect

```go
c, err := client.New("http://acs.internal:8081")
if err != nil {
	return err
}
```

There is no credential to pass: the daemon trusts whoever reaches its API
address. The default `http.Client` has no timeout so a `Watch` can stay open;
give every ordinary call a context deadline.

`client.WithHTTPClient(hc)` replaces the HTTP client, for a private CA or a
proxy.

### Read

```go
page, err := c.ListDevices(ctx, client.ListDevicesOptions{ProductClass: "HG8145V5", Limit: 50})
dev, err := c.GetDevice(ctx, "48575443BD7589AB") // id or serial
params, err := c.ListParams(ctx, dev.ID, "InternetGatewayDevice.WANDevice.")
tasks, err := c.ListTasks(ctx, dev.ID, client.ListTasksOptions{Status: "failed"})
events, err := c.ListEvents(ctx, dev.ID, client.ListEventsOptions{Limit: 20})
```

A device id is `OUI-ProductClass-Serial`; a bare serial is accepted everywhere.
Every value comes back as stored; there is nothing to reveal.

### Write

```go
tasks, err := c.CreateTasks(ctx, dev.ID, []client.Task{
	client.Set(
		client.Value{Path: "InternetGatewayDevice.LANDevice.1.WLANConfiguration.1.SSID", Value: "Home"},
		client.Value{Path: "InternetGatewayDevice.LANDevice.1.WLANConfiguration.1.KeyPassphrase",
			Value: "correct horse", Type: "xsd:string"},
	),
	client.Get("InternetGatewayDevice.DeviceInfo.SoftwareVersion"),
}, "order-1234") // Idempotency-Key; "" for none
```

A call with several tasks is an ordered batch: they run in order inside one
session. The `Idempotency-Key` is kept per device forever, so a retried request
returns the original rows instead of queueing twice.

Builders: `Get(paths...)` (no path reads every parameter under the device
root), `Set(values...)`, `AddObject(path)`, `DeleteObject(path)`, `Reboot()`,
`Reset()`, `Ping(host, opts...)` with `PingCount`, `PingTimeout`, `PingSize`
and `PingInterface`, `DownloadTest(url, opts...)` and
`UploadTest(url, fileLength, opts...)` with `TransferInterface`,
`TransferDSCP`, `TransferPriority` and `TransferConnections`.
`DiagnosticResultOf(task)` decodes a finished transfer test into a
`*DiagnosticResult` (`ThroughputBPS`, `DurationMS`, `Bytes`, `Raw`, …); it
returns nil while the test is still waiting.

Creating tasks wakes the device. To poll one to its end:

```go
t, err := c.GetTask(ctx, tasks[0].ID)
switch t.Status {
case "done":   // t.Result holds the output
case "failed": f := t.Fault()  // *client.Fault, nil unless a CWMP fault came back
}
```

Other calls: `Wake`, `Summon`, `CancelTask`, `RevertTask(deviceID, taskID, idemKey)`.
`Summon` is one call for the whole-tree refresh: it queues a root `get`, which
also wakes the device.
`RevertTask` queues a `set` that restores what a done `set` overwrote, using the
`prev` the daemon recorded in that session.

### Jobs

```go
job, err := c.CreateJob(ctx, client.JobSpec{
	Name:        "reboot-olt3",
	Task:        client.Reboot(),
	Select:      client.JobSelector{ProductClass: "HG8145V5"},
	MaxParallel: 10,
})
job, err = c.GetJob(ctx, job.ID)   // Status, Counts, Failures
err = c.CancelJob(ctx, job.ID)     // pending tasks cancelled, running ones finish
job, err = c.RevertJob(ctx, job.ID) // new job reverting the job's done sets
```

`Status` flips to `done` on the daemon's once-a-minute sweep; `Counts` is
current on every read.

### Watch

```go
events, errs := c.Watch(ctx, client.WatchFilter{Types: []string{"task", "job"}})
for e := range events {
	switch e.Kind {
	case "task":
		log.Println(e.Task.Status, e.Task.Fault())
	case "job":
		log.Println(e.Job.ID, e.Job.Status, e.Job.Counts)
	default: // an Inform event type, e.g. "0 BOOTSTRAP"
		log.Println(e.Kind, e.DeviceID, e.Detail)
	}
}
if err := <-errs; err != nil { /* *client.Error: 4xx other than 408/429 */ }
```

`Types` takes Inform event types plus `task` and `job`; `DeviceID` narrows
event and task frames, and job frames are aggregate so they are not sent when
it is set. `Watch` reconnects on a dropped stream, a 5xx or a 429 with
`Last-Event-ID` and backs off from 100 ms to 5 s; a 4xx other than 408 is
terminal and arrives as one `*client.Error`. Cancelling `ctx` closes both
channels. Set `LastEventID` to resume from a known point.

### Hook

The daemon POSTs a step to your provisioner during a live session; the SDK
serves it and gives you typed tasks back:

```go
http.Handle("/hook", client.HookHandler(func(ctx context.Context, s client.Step) ([]client.Task, error) {
	if !client.Matches(s.Events, []string{"0 BOOTSTRAP", "1 BOOT"}) || s.Step > 1 {
		return nil, nil // an empty reply ends the hook
	}
	return []client.Task{client.Get("InternetGatewayDevice.DeviceInfo.")}, nil
}))
```

The hook carries no credential: serve it on loopback, a unix socket, or behind
TLS, because whoever can answer it chooses the tasks Opticore will run on a
device. `s` carries the device identity, the Inform events, the Inform
parameters, the prefetched parameters and, from step 2, the results of the
previous step. `s.State` is whatever string you returned last
time, so keep per-device state in your reply. Set `OPTICORE_HOOK_URL` to this
endpoint and `OPTICORE_HOOK_EVENTS` to the events you want. Returning an error
sends 500, which the daemon treats as "hook failed, session continues".
`client.HandlerFunc` is the same handler with access to `state`.

### Errors

API errors are `*client.Error{Status, Code, Message}`, so match on the code:

```go
var ce *client.Error
if errors.As(err, &ce) && ce.Code == "DEVICE_NOT_FOUND" {
	// forget it
}
```

A task that ended with a CWMP fault has `Task.Fault() *client.Fault` carrying
`Code` and `String`, which are the device's own fault code and message.

## HTTP API

There is no authentication on `/v1`: whatever can reach `OPTICORE_API_ADDR`
can read devices, queue tasks, read every stored secret and factory-reset
hardware. Treat
the listener address as the access control — bind it to the interface your
provisioning system uses, and keep it off any network with devices or end users
on it. The CWMP listener and the API are separate addresses for this reason.

`Idempotency-Key` on task creation is kept permanently and unique per device:
a retry returns the original rows instead of enqueueing again.

| Method and path | Purpose |
|---|---|
| `GET /v1/devices` | list; `serial_prefix`, `product_class`, `limit`, `cursor` |
| `GET /v1/devices/{id}` | one device |
| `GET /v1/devices/{id}/params?prefix=P` | cached parameters under a prefix |
| `GET /v1/devices/{id}/tasks` | task log; `status`, `limit` |
| `GET /v1/devices/{id}/events` | events; `before`, `limit` |
| `GET /v1/tasks/{taskId}` | one task |
| `POST /v1/devices/{id}/tasks` | queue tasks; `{name,args,run_at,expires_at}` or an array |
| `DELETE /v1/devices/{id}/tasks/{taskId}` | cancel a pending task |
| `POST /v1/devices/{id}/tasks/{taskId}/revert` | queue a `set` restoring a done `set`'s `prev` |
| `POST /v1/devices/{id}/wake` | connection request now |
| `DELETE /v1/devices/{id}` | forget a device; it re-registers if it informs again |
| `POST /v1/jobs` | bulk job |
| `GET /v1/jobs` | list jobs |
| `GET /v1/jobs/{id}` | progress and the per-device failure list |
| `DELETE /v1/jobs/{id}` | cancel: pending tasks become `cancelled`, running ones finish |
| `POST /v1/jobs/{id}/revert` | new job reverting the job's done `set` tasks |
| `GET /v1/events` | SSE stream |
| `GET /healthz` | database reachability and the age of the newest Inform |

A device id is `OUI-ProductClass-Serial`, e.g.
`00259E-HG8145V5-48575443BD7589AB`; a bare serial is accepted everywhere a
device is addressed.

Lists answer `{"data": [...], "meta": {"next_cursor": "...", "total": n}}`.
Errors answer `{"error": {"code": "DEVICE_NOT_FOUND", "message": "...",
"details": {}}}`; codes include `VALIDATION` (400), `DEVICE_NOT_FOUND` /
`TASK_NOT_FOUND` / `JOB_NOT_FOUND` (404), `CONFLICT` (409),
`DEVICE_UNREACHABLE` (502) and `INTERNAL` (500).

### Jobs

```json
POST /v1/jobs
{"name": "reboot-olt3",
 "task": {"name": "reboot", "args": {}},
 "select": {"serials": ["48575443BD7589AB"], "product_class": "HG8145V5"},
 "max_parallel": 10,
 "run_at": "2026-11-14T02:00:00+07:00"}
```

The selector accepts `serials`, `ids`, `product_class` and
`software_version`, combined as filters; `serials` must all exist. A job
expands to one task per device in a single transaction. The daemon wakes at
most `max_parallel` devices at a time and the rest run when they inform on
their own, so a mass reboot does not become an inform storm. A job is `done`
when no task of it is pending or running.

### SSE

`GET /v1/events` streams Inform events, task transitions and job progress.
Filter with `type=` (an event type, `task` or `job`) and `device_id=`, and
resume with `Last-Event-ID` (or `?last_event_id=`). Ids are `e<events.id>` for
events, `t<task id>:<unix nano>` for task updates and `j<job id>:<unix nano>`
for jobs; each frame's data is the event, task or job as JSON. A `job` frame is
the `GET /v1/jobs/{id}` body, sent when one of its tasks finishes and when the
job is cancelled or done. `device_id=` leaves job frames out.

## CLI

```
opticore [-env-file path] <command>            path defaults to ./.env
opticore serve                                 run the daemon in the foreground
opticore migrate                               apply migrations
opticore devices [--serial P] [--class C]      list devices
opticore device <serial|id> [--prefix P]       one device and its parameters
opticore tasks <serial|id>                     task log
opticore task <serial|id> get [path]...        no path: every parameter
opticore task <serial|id> set <path> <value> [type]
opticore task <serial|id> reboot
opticore task <serial|id> ping <host>
opticore task <serial|id> download-test <url>
opticore task <serial|id> upload-test <url> <bytes>
opticore task <serial|id> revert <taskId>
opticore jobs | job <id> | job cancel <id> | job revert <id>
opticore wake <serial|id>                      connection request only
opticore summon <serial|id>                    wake plus a whole-tree get
opticore version
opticore tui                                   operator console (also the no-arg default)
```

Every listing subcommand takes `--json`. The CLI connects to the database
directly and never applies DDL except `migrate`.

## Console

`opticore tui` (or just `opticore`) opens the operator console when stdin and
stdout are a terminal; a pipe gets the usage text instead. It reads the local
database, never talks to a device, and keeps its lists current on a five-second
timer; `r` forces it, and a detail screen only reloads on `r`. The last refresh
time is always shown.

| Key | Action |
|---|---|
| `↑ ↓` / `j k`, `g G` | move, jump to ends |
| `Enter` | open a device or job; expand one parameter level |
| `Esc` / `Backspace` | collapse a level, then back to the list; cancel a confirm. While typing a filter, `Backspace` deletes a character |
| `/` | filter the rows: serial prefix, product class, version, freshness. On the device screen it filters the active section: cached paths, task name/status/fault, or event type/detail |
| `Tab` | on the device screen, cycle the Parameters, Tasks and Events sections |
| `s` | cycle the task status filter (tasks screen) |
| `r` | refresh now; the last refresh time is shown |
| `w` | wake the selected device, after `y/n` |
| `f` | fetch every parameter from the open device: queues a root `get` and wakes it, after `y/n` |
| `b` / `x` | reboot / factory reset the open device, after `y/n` |
| `1 2 3`, `Tab` | devices, tasks, jobs |
| `q`, `Ctrl+C` | quit |

The device screen puts the facts and the actions side by side — the actions
move below them under 82 columns — so the parameter tree gets the width. Below
the header is a section bar, `Parameters | Tasks | Events`, with counts and a
failed-task badge; `Tab` cycles sections, only the active one is on screen and it
takes the full height, and each keeps its own cursor, scroll and filter
(`Tasks 3 of 20`). A device whose tree has one root opens with that root
expanded one level. Facts
shown: serial, product class, software version, inform age (`fresh` within two
inform intervals, `stale` within six, `offline` beyond), last address,
whether connection-request credentials are set, cached parameters one level at
a time, tasks with fault codes, events, and jobs with their per-device
failures, including the values of secret leaves as stored.

Reboot and factory reset queue ordinary tasks through the same validation as
the API, which also wakes the device.

The header shows whether a daemon is serving this database: `● serving`, or
`✕ daemon not running` on every screen when no `opticore serve` holds the
database lock. Devices cannot reach the ACS then, so wakes are sent but nothing
answers, and queued tasks wait for the daemon. The console still works and
still queues; a confirm says so.

## Security

- **Single source of truth for the ACS URL.** Two ACSes pointed at one device
  overwrite each other's connection-request credentials and the wakes start
  failing with `401`. Keep one.
- **`CWMP_ALLOW_CIDRS`** rejects requests from outside the management subnets
  before the body is read.
- **`CWMP_CR_URL_MATCH_SOURCE`** drops a `ConnectionRequestURL` whose host is
  not the Inform's source IP, and gives that session no credentials, so a
  spoofed Inform cannot redirect wakes.
- **`CWMP_AUTH_USERNAME` / `CWMP_AUTH_PASSWORD`** make devices authenticate with
  HTTP Digest (MD5, `qop=auth`, stateless signed nonces) or Basic. Set the same
  pair in the ONTs' `ManagementServer.Username` / `Password`.
- **`/v1` has no authentication.** The API listener can read devices, queue
  tasks, read every stored secret and factory-reset hardware, so
  `OPTICORE_API_ADDR` is the access control: bind it to the interface your
  provisioning system uses, never to a network with devices or end users on it,
  and prefer a private address over `:8081`. Anyone who reaches it is you.
- **The inform hook has no authentication either.** Whoever can answer
  `OPTICORE_HOOK_URL` decides which tasks Opticore runs on the device, so serve
  it on loopback, a unix socket or https. A plain `http://` hook URL across a
  network lets anything on the path write to your ONTs.
- **Secrets are not hidden at all.** Parameter values written to
  `password|passphrase|secret|psk|key` leaves, and the connection-request
  password, sit readable in PostgreSQL and come back over `/v1` as stored. A
  database dump, a backup or a replica leaks them, and so does anything that
  can reach the API. Protect both like the devices' own credentials.
- A refused wake clears the stored credentials, so the next Inform sets them
  again instead of leaving the device unreachable.

## Operations

- One daemon per database: it takes a PostgreSQL advisory lock at startup and
  refuses to run if another holds it. Keep it that way — sessions and wake
  coalescing live in process memory.
- `serve` applies migrations, then logs the schema version and the active
  device-security settings.
- The janitor runs every minute: it expires overdue tasks, and once an hour it
  deletes finished tasks and events past their retention. Pending and running
  tasks are never deleted.
- `GET /healthz` is served on both listeners.
- Logs go to stderr as plain lines through the standard library `log`
  package, with the usual timestamp prefix: `2026/11/13 17:00:46 inform
  device=00259E-HG8145V5-48575443BD7589AB events=[1 BOOT 0 BOOTSTRAP]`. Nothing
  is persisted; redirect or capture them the way you would any service's
  stderr. Lines starting `WARN ` or `ERROR ` need attention; `DEBUG ` lines
  are the device auth challenge.

## Development

```sh
make dev      # hot reload (air)
make build    # bin/opticore, version from git describe
make test     # unit tests
make itest    # everything, needs PostgreSQL and OPTICORE_TEST_DSN
make vet fmt lint
```

`make itest` needs `OPTICORE_TEST_DSN`; the database tests skip themselves
without it, and they run in a throwaway schema so they can share one database.
Locally, `make db-test` creates `opticore_test` if it is missing.

CI runs gofmt, vet, build, `go test -race` against a PostgreSQL service, and a
container build.

`make release major|minor|patch` tags the next `v*` version from the latest tag
and nothing else. Pushing that tag:

- builds static binaries for `linux`, `darwin` and `windows`, on `amd64` and
  `arm64`, with `-X main.version` set to the tag, plus `checksums.txt`;
- publishes them as a GitHub release;
- builds and pushes the multi-arch image
  `ghcr.io/<owner>/opticore:<tag>` and `:latest`.

## Not implemented yet

Planned, not built yet:

- Firmware: upload, a device-facing file server, the `download` task and
  `TransferComplete`.
- Creating a job from the CLI.

Out of scope on purpose: `ScheduleInform`, `ScheduleDownload`, `Upload`,
parameter attributes and notification flags, TLS on the CWMP port, clustering,
multi-tenancy, USP and TR-181-specific handling.

## Layout

```
cmd/opticore/     daemon wiring, CLI
internal/cwmp/    HTTP transport, sessions, XML scanner, SOAP decode/write, auth
internal/acs/     session engine, task service, jobs, wake self-heal
client/           public Go SDK: API client, task builders, SSE watch, hook handler
internal/hook/    the daemon's side of the hook; wire types alias client/
internal/api/     /v1 handlers, SSE
internal/store/   pgx store, secrets, migrations runner
internal/wake/    connection-request client (Digest + Basic)
migrations/       embedded goose migrations
```
