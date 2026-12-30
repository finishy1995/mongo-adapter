# mongo-adapter

A Go proxy for MongoDB command traffic. The default mode translates commands through the MongoDB Go driver. Optional [mirror mode](#mirror-mode) relays traffic to a single server or the [current primary of a legacy replica set](#legacy-replica-set-source) and checks a copy against an independent MongoDB deployment.

## Docker Compose soak test

[Compose](compose.yaml) starts two PyMongo 3.7.2 clients, the adapter and a standalone MongoDB 4.0 primary. Both clients connect only to the adapter. The adapter replays the traffic against the external MongoDB 8.0 target in your mounted configuration. **This writes and deletes real data on the target.** Use a dedicated, disposable Atlas cluster with an empty `mongo_adapter_soak` database, no other writers and an account limited to that database. Allow the adapter's outbound address and ensure the container can resolve SRV records and reach Atlas over TLS.

From a fresh checkout, create a private local configuration once.

```sh
mkdir -p -m 700 deploy/local
test -e deploy/local/adapter.yaml || install -m 644 deploy/adapter.example.yaml deploy/local/adapter.yaml
```

Edit only `mirror-uri` in `deploy/local/adapter.yaml` for a first run. Paste the Atlas SRV URI inside single quotes, with special characters in the credentials percent-encoded. The URI's default database does not redirect the workload. The commands select `mongo_adapter_soak.orders`.

```yaml
mirror-uri: 'mongodb+srv://USER:PASSWORD@CLUSTER.mongodb.net/?retryWrites=true&w=majority'
```

The parent directory keeps the file private on the host. Compose mounts just the file read-only for the non-root adapter. Git and the Docker build context exclude `deploy/local/`. The image includes TLS root certificates. Neither MongoDB port is published. Only the adapter has outbound network access.

```sh
docker compose up -d --build --wait
curl -sS http://127.0.0.1:8080/health
curl -sS http://127.0.0.1:8080/status | python3 -m json.tool
docker compose logs --tail=20 -f client1 client2 adapter
```

| Compose setting | Default | Purpose |
| --- | --- | --- |
| `ADAPTER_CONFIG` | `./deploy/local/adapter.yaml` | Read-only file on the host |
| `ADAPTER_HTTP_PORT` | `8080` | Loopback port for health and status |
| `CLIENT_TPS` | `50` | Target CRUD commands per second **per client** |

For example, `CLIENT_TPS=20 docker compose up -d --wait` sets a combined target of 40. Use a local `.env` for persistent overrides. The clients run until stopped. Each checks the relayed 4.0 version and logs its achieved rate, operation mix and cumulative errors every ten seconds. At a sustained 100 TPS the two clients issue 8.64 million CRUD commands per day. Plan for Atlas traffic, writes and local journal I/O.

The [workload](deploy/client/workload.py) interleaves order placement, point reads, conditional payment or cancellation, sorted customer order lists, history checks, cleanup and checks for deleted orders. It uses acknowledged writes and disables retryable writes. Each client reuses 32 distinct IDs and retires unfinished orders from its own slots on restart. There are at most 64 live workload orders per database. Each container rotates five 20 MB log files.

The single mirror worker may fall behind over a WAN. Every half second the clients check `/status`. They pause on unhealthy or missing status, a stopped mirror, at least 100 pending operations, or half of either queue budget. They resume at the configured pace once clear. Actual TPS can fall below the target. With a persistent `gap=true`, follow [the recovery procedure](#when-the-target-stops).

To pause the workload, run `docker compose stop client1 client2`. Wait for `pending=0` and `seq=checkpoint` in `/status` before `docker compose down`. The MongoDB and adapter volumes survive normal shutdown. Use the same project name, volumes and URI on the next `docker compose up -d --wait`. Avoid `down -v` when resuming. Configuration is read at startup. To apply file changes, recreate the adapter after draining. The oplog binds the **entire** target URI including credentials to its verification window.

For a disposable local test, `python3 e2e/compose_smoke.py` supplies its own temporary 8.0 container and configuration, checks both HTTP endpoints on a random loopback port, restarts the workload and compares the two databases. This stack was tested on Linux amd64 with MongoDB 4.0.28 and 8.0.38 standalones. A separate isolated test used SRV and TXT records, required TLS with a temporary trusted CA and authenticated with SCRAM-SHA-256. No live Atlas cluster or multi-day run was tested.

## Configuration and HTTP monitoring

`-config=PATH` reads one YAML mapping. Use the CLI flag names without the leading dash and scalar values as in [the example](deploy/adapter.example.yaml). Explicit flags override file settings in either order. To run the image independently, build it with `docker build -t mongo-adapter .`, mount the file at `/etc/mongo-adapter.yaml` and pass `-config=/etc/mongo-adapter.yaml`. Mount durable storage at `/var/lib/mongo-adapter` for mirror mode.

`-http-listen=127.0.0.1:8080` enables a separate, unauthenticated HTTP listener in either mode. It defaults to off outside Compose. Keep it private. Responses contain no URIs, credentials or request bodies.

| Endpoint | Result |
| --- | --- |
| `GET /health` | HTTP 200 once the listener has started and the configured databases pass their latest ping. HTTP 503 during startup, a failed ping, a mirror gap or shutdown. Check `primary_ok`, `target_ok` (mirror mode) and `gap`. |
| `GET /status` | HTTP 200 even when unhealthy. Includes health, `uptime_seconds`, `traffic` and, in mirror mode, `mirror`. |

Probes run in the background every five seconds with a three-second timeout. A ping does not establish write permissions or data agreement. `traffic.tps`, `avg_ms` and `max_ms` describe the last complete second. Request, success, failure and successful CRUD counts accumulate for the process lifetime. Mirror mode observes captured primary commands while capture is active. HTTP snapshots work independently of log plugins.

Watch `mirror.seq`, `checkpoint`, `pending`, `bytes`, `lag_ms` (last replay lag), `matched`, `different`, `failed`, `gap` and `stop`. The sequence and checkpoint survive restarts. Outcome counters start over on each process start. The primary relay can still serve traffic after mirror verification stops.

## Run in translation mode

With Go 1.25+ and a MongoDB server on port 27017, run the adapter on a different port.

```sh
go build -o mongo-adapter .
./mongo-adapter -uri='mongodb://127.0.0.1:27017' \
  -listen=127.0.0.1:37017 -expose=127.0.0.1:37017
```

Connect clients to `mongodb://127.0.0.1:37017/?directConnection=true`. Keep the listener private. Clients share the upstream identity and the adapter does not authenticate them.

| Flag | Default | Purpose |
| --- | --- | --- |
| `-config` | Off | Mounted YAML settings |
| `-http-listen` | Off | [HTTP health and status](#configuration-and-http-monitoring) bind address |
| `-uri` | Required | Upstream MongoDB URI |
| `-listen` | `0.0.0.0:27017` | TCP bind address |
| `-expose` | `127.0.0.1:27017` | Address clients receive during discovery |
| `-loglevel` | `INFO` | `DEBUG`, `INFO`, `WARN`, `ERROR` |
| `-plugins` | Off | `status`, `tps`, or `status,tps` |

Metrics log at INFO once per active second. `status` reports request count, success rate and latency. `tps` counts successful `find`, `insert`, `update` and `delete` commands.

## Mirror mode

Use a trusted, private listener and an **isolated, disposable target**. Prepare the target with matching data, indexes, collation and validators. Initial copies and catch-up synchronization belong to external tools such as MongoShake. Verify the tool's version and topology support separately. Stop the external writer at handover and keep all relevant writers on this route. The target must have no production consumers, triggers or downstream side effects. Use a separate target identity with only the permissions needed for the selected data. Never point both URIs at the same deployment, even through aliases.

```sh
go build -o mongo-adapter .
./mongo-adapter -listen=127.0.0.1:37017 \
  -uri='mongodb://127.0.0.1:27017' \
  -mirror-uri='mongodb://127.0.0.1:47017/?directConnection=true' \
  -mirror-oplog=/var/lib/mongo-adapter/window-01
```

Each client gets a dedicated plain TCP connection. Clients authenticate directly on this socket. Omit credentials, database names and TLS options from the source URI. Only source replies reach clients. The relay preserves request IDs, `responseTo`, ordered command BSON and server errors. The shadow uses Go Driver v2.11.0 and its own sessions.

For a fixed address, use one source host and port, optionally followed by `/?directConnection=true`. Connect the application to `mongodb://127.0.0.1:37017/?directConnection=true&retryWrites=false`. This mode leaves all handshakes unchanged and ignores `-expose`. Use the replica set configuration below to follow elections.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-mirror-uri` | Off | Enable replay to a separate target |
| `-mirror-oplog` | `.mongo-adapter` | Private, durable directory for a single source, target and verification window |
| `-mirror-queue` | 4096 | Maximum outstanding operations across sockets, including requests awaiting primary replies |
| `-mirror-bytes` | 134217728 | Budget in bytes for owned request and reply frames plus retained cursor data |
| `-mirror-lag` | 0s | Minimum estimated lag for the second read |
| `-mirror-timeout` | 10s | Per-attempt SDK timeout |
| `-mirror-retries` | 2 | Extra attempts for read failures and writes known to have failed before dispatch |

### Legacy replica set source

Supply one or more seeds and the **source** set name. All member names advertised by the set must resolve from the adapter. Use a client-reachable DNS name and port for `-expose`, especially behind Docker or NAT. If omitted, the adapter uses the listener address, substituting loopback for a wildcard bind.

```sh
./mongo-adapter -listen=127.0.0.1:37017 -expose=127.0.0.1:37017 \
  -uri='mongodb://old-a:27017,old-b:27017,old-c:27017/?replicaSet=legacy' \
  -mirror-uri='mongodb://isolated-target:27017/?directConnection=true' \
  -mirror-oplog=/var/lib/mongo-adapter/legacy-01
```

For a client on the same machine, use `mongodb://127.0.0.1:37017/?replicaSet=legacy&retryWrites=false&w=majority`. Give clients **only the adapter address**. Keep read preference on primary. A source URI with `replicaSet` accepts optional `directConnection=false`. Multiple seeds require the set name.

- One shared Go Driver v1 monitor discovers the primary and supplies the HTTP primary probe. Application commands still use dedicated raw sockets. Discovery replies to `isMaster` and `hello` advertise the adapter as the only member, retain the set name, wire limits and authentication fields, and omit compression negotiation. Secondary routing is unavailable.
- On loss or change of primary, the relay closes sockets bound to the old primary. The client reconnects and authenticates again. New connections have a ten-second budget for primary selection and dialing. In-flight operations can fail. The adapter never resends them to a new primary. An unanswered write stops verification under the [existing recovery rules](#when-the-target-stops).
- Disable retryable writes, transactions and compression for verification. Prefer majority acknowledgement. The verifier cannot detect a source rollback of an already acknowledged write. If a rollback is suspected, stop the verification window and realign the target.
- The oplog identity includes the set name and normalized seed list. Seed order and elections do not affect it. Changing the seed list, changing the set name or converting a fixed source to replica set mode requires a fresh verification window. Address checks cover configured hosts and discovered members. Operators must still exclude aliases and overlaps with SRV targets.

The [loopback suite](network/replica_test.go) exercises Go Driver v1.17.4 with two simulated members advertising wire version 7 and an in-memory target. It checks discovery from a secondary, a verified insert, primary loss, reconnection, reads on both primaries and an ambiguous write. This route has no live replica set or PyMongo failover validation yet. The [standalone acceptance results](e2e/MIRROR.md) apply to fixed sources.

### Admission order and restart

1. One ingress loop assigns a monotonic 64-bit `seq` to each captured operation in the order the adapter receives **complete frames** across sockets. Socket-local request IDs still identify replies. The adapter commits the request to its own bbolt oplog before forwarding it, then commits the primary response before returning it to the application. The writer groups up to 64 already queued records in one durable transaction without waiting for a batch to fill. Each frame becomes eligible for forwarding only after commit.
2. Acknowledged CRUD writes across sockets reach the primary one at a time. Only the previous write's matching primary acknowledgement releases the next one during normal operation. Reads can overlap writes. This adds local disk latency and serializes writes, so a slow primary write can delay other writers. The application never waits for target network I/O or retries.
3. A single target worker processes the lowest unfinished `seq`. It cannot pass an earlier missing acknowledgement. Each checkpoint atomically saves any partial primary cursor, retires the completed frames and advances `checkpoint`. Storage pages can be reused. The frame budget limits logical queued data, not the size of the database file.
4. Restart with the **same mounted directory**, source configuration and target URI. Pending acknowledged operations and cursor state survive process replacement. Completed writes stay retired. A read without a primary reply is abandoned. An unanswered write, a potentially mutating aggregate or a write interrupted between target dispatch preparation and checkpoint is treated as ambiguous. The adapter stops target replay to avoid repeating operations such as `$inc`.

The open-source process is replaceable. Its durable state lives in one exclusively owned volume. Provision the directory before use and verify the mount on every start. An empty directory starts a new sequence at 1. The default relative path depends on the working directory. The private `oplog.db` file contains **unencrypted business requests, responses and cursor data**. Protect the directory even after records are retired. Authentication exchanges are excluded and the deployment identity is stored as a digest. A different target URI, including changed credentials, fails the identity check. A locked, unreadable or invalid log prevents startup. There is no memory-only fallback.

### Recheck and limited repair

On a read mismatch, the worker waits **max(measured lag, configured lag) + 1 second** and repeats the same query once on the target against the saved primary result. Measured lag runs from receipt of the primary reply to the start of verification. Later target operations stay queued through the recheck, retries and repair. Transport retries use delays of 1, 2, 4 and then 8 seconds, capped at 8 seconds. Writes are eligible for transport retries only when the driver confirms they never started.

The worker logs the sequence, command, difference, target error code and any rule attempted. A repair changes only the target command. It must match the original primary result on the next comparison.

| Known difference | Automatic action |
| --- | --- |
| [MongoDB 8.0 null equality and BSON undefined](https://www.mongodb.com/docs/manual/reference/bson-types/migrate-undefined/) | After a second mismatch on a simple `find`, `count`, `distinct` or initial `$match`, include BSON undefined in direct null, `$eq: null` or `$in` predicates containing null. |
| Same change, single missed write | For `update`, `delete` or `findAndModify`, require one primary match, a definitive zero target matches and a selector with one explicit supported `_id` and one direct null field. Retry once with that ID and the BSON undefined type. Exclude multi-writes, upserts, write errors, collation and array filters. |
| [Parent and child projection conflict](https://www.mongodb.com/docs/manual/reference/limits/) | On target error 31249 or 31250 for a primary-accepted `find`, keep the later of two simple parent/child inclusion paths. Preserve an optional `_id` selector. |

### When the target stops

An unresolved discrepancy, failed correction, exhausted retry, uncertain mutation, unsafe capture gap or queue limit sets `gap=true` and disconnects the target. The primary relay continues. The stop reason and unprocessed records remain on disk. No timer or normal restart reopens this window. If a storage failure also prevents recording the stop marker, quarantine the volume before restarting.

1. Read `[MIRROR]` logs for the affected sequence and reason. Retain the old oplog for investigation and correct the cause.
2. Quiesce writers for handover. Rebuild or realign the isolated target externally, including changes made while the target was disconnected. Stop external synchronization at the agreed boundary.
3. Start the adapter with a **new, empty** `-mirror-oplog` directory and resume application traffic. Never replay the old backlog onto the freshly synchronized target.

### Verification scope

- Replay acknowledged `insert`, `update`, `delete`, `findAndModify`, `find`, `count`, `distinct` and selected finite read-only `aggregate` pipelines. Large document sequences are split for the SDK, preserving ordered stop behavior and original operation indexes. Compare write counts, modification counts, upsert IDs, returned values, error indexes and codes.
- Join primary cursor batches across sockets before executing the full query on the target. The SDK manages target cursor IDs and batches independently. Compare BSON types, values, document field order and multiplicity. Compare result order for sorts containing `_id`. Skip unstable pages. A cursor interrupted by a relevant write, missing batch, kill, expiry or budget limit cannot count as a match. The worker retains up to 256 open scans, expires idle scans after five minutes and limits a collected result to 32 MiB including per-document overhead.
- Forward other traffic unchanged to the primary. Control commands, source rejections and unsupported reads can be skipped. Unobservable frames, compressed traffic, unacknowledged mutations, recognized DDL, transaction or retryable-write mutations and write pipelines such as `$out` or `$merge` can stop replay. Disable compression and retryable writes throughout the verification window.
- Every five seconds while active, `[MIRROR]` reports `seq`, `checkpoint`, `pending`, retained bytes and the last verification lag. `matched` means first-pass agreement, `recovered` means agreement on recheck and `repaired` means a correction verified against the primary reply. The original mismatch remains counted in `different` or `suspect`. `drift` flags persistent differences on observed full-document point reads. Check `gap`, `stop`, `skipped`, `dropped`, `failed` and `uncertain` separately. Outcome counters restart with the process.
- The adapter oplog covers captured traffic only. There is no MongoDB oplog tailing, full-database consistency scan, automatic data replacement, atomic cross-cluster commit or promotion of the shadow. Concurrent reads can observe different snapshots. A match does not prove an application driver can connect directly to 8.0.

See [four-version acceptance results](e2e/MIRROR.md). To repeat the disposable standalone matrix, run the following command on Unix with Docker.

```sh
go test -tags=e2e -race -count=1 -timeout=10m -v -run '^TestMirror(Matrix|Restart)$' ./network
```

### Relay performance

The relay and journal share one owned copy of a captured frame. When the destination is ready and no earlier frame is waiting, control traffic such as `ping` can use the input buffer directly. Both paths preserve socket order.

Local microbenchmarks on macOS amd64 with Go 1.27.4 and `GOMAXPROCS=3` produced these medians against the previous implementation at `ae5e395`.

| Measurement | Before | After |
| --- | ---: | ---: |
| In-memory relay `ping` round trip | 386 ns, 12 allocations | 110 ns, 1 allocation |
| Journal, one request and reply at a time | 86.8 ms per pair | 87.1 ms per pair |
| Journal, bursts of 32 requests then 32 replies | 86.9 ms per pair | 2.83 ms per pair |
| Durable commits per pair in those bursts | 2 | 0.064 |

The journal test measures total burst time divided by the number of pairs, including local bbolt syncs. A single pair still needs two commits. These tests exclude database round trips, replay checkpoints and target lag. End-to-end throughput depends on storage, concurrency and both databases.

```sh
GOMAXPROCS=3 go test ./network -run '^$' -bench '^BenchmarkRelayPing$' -benchmem -benchtime=300ms -count=5
GOMAXPROCS=3 go test ./mirror -run '^$' -bench '^BenchmarkRecordLoop$' -benchmem -benchtime=40x -count=3
```

## Translation mode compatibility and tests

The adapter accepts `OP_QUERY` commands on `<db>.$cmd` and `OP_MSG` with a single body plus write sequences for `insert`, `update`, `delete` and `bulkWrite`. It translates legacy PyMongo raw and exhaust queries, `OP_GET_MORE`, and unacknowledged insert, update and delete messages. The `getLastError` shim covers an immediately preceding legacy write on the same socket with the default acknowledgement.

The upstream driver embeds write sequences in one BSON command. To leave room for command metadata and array keys, the handshake advertises at most 16 MiB + 16 KiB per message and 1,000 operations per batch. Drivers can split larger writes. Smaller upstream limits still apply. Checksums, compression, client transactions and general legacy opcode support are outside this compatibility scope. The adapter supplies its own upstream sessions. The legacy `getnonce` reply provides no authentication.

### Go checks

```sh
go build ./...
go vet ./...
go test -race -cover ./...
```

Default tests use the driver's in-memory mock. On Unix, the official Go driver and mgo also exercise the proxy over loopback TCP. No running MongoDB or Atlas account is required.

### PyMongo end-to-end tests

On Unix with local Docker, run the full matrix or a single era from the repository root. The runner uses [uv](https://docs.astral.sh/uv/) on PATH when available. Otherwise it uses `python3 -m pip` to install uv in a temporary directory for this run.

```sh
go test -tags=e2e -race -count=1 -timeout=25m -v -run '^TestPyMongoCRUD$' ./network
go test -tags=e2e -count=1 -v -run '^TestPyMongoCRUD$/^mongo3[.]6$' ./network
```

The runner starts a fresh standalone `mongo:8.0` container with temporary storage, publishes a random loopback port and binds the gnet adapter to `127.0.0.1:0`. Python receives only the adapter address. The runner removes the container on test cleanup. The first run may download the image, Python 3.9 and 3.12, and driver packages. Early drivers may build from source.

The [client matrix and before/after results](e2e/RESULTS.md) cover four [historical driver lines](https://pymongo.readthedocs.io/en/3.12.3/changelog.html), late 2022 and 2024 releases, and the latest stable PyMongo available for Python 3.12. The [Python suite](e2e/pymongo_crud.py) checks CRUD results, error details, cursor behavior and stored documents. A command listener rejects unexpected `aggregate` calls. Counts use the `count` command because `count_documents` builds a pipeline.

[Deployment diagram](architecture/normal.drawio.png) · [Cross-region diagram](architecture/cross-region.drawio.png)

## License

mongo-adapter is licensed under the [Apache License, Version 2.0](LICENSE).
