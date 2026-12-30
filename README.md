# mongo-adapter

A Go proxy for MongoDB command traffic. The default mode translates commands through the MongoDB Go driver. Optional [mirror mode](#mirror-mode) forwards the original wire traffic to a primary and checks a copy against an independent MongoDB deployment.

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

Connect the application directly to `127.0.0.1:37017`. Each client gets a dedicated plain TCP connection to the specified primary. The primary URI accepts one host and port, no credentials, and optionally `/?directConnection=true`. The relay preserves handshakes, original request IDs, `responseTo`, ordered BSON, and errors. Only primary replies reach the client. Clients must stay on the relay because discovery can direct them to other hosts. `-expose` applies only in translation mode. The shadow uses Go Driver v2.11.0 and its own sessions.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-mirror-uri` | Off | Enable replay to a separate target |
| `-mirror-oplog` | `.mongo-adapter` | Private, durable directory for a single source, target and verification window |
| `-mirror-queue` | 4096 | Maximum outstanding operations across sockets, including requests awaiting primary replies |
| `-mirror-bytes` | 134217728 | Budget in bytes for owned request and reply frames plus retained cursor data |
| `-mirror-lag` | 0s | Minimum estimated lag for the second read |
| `-mirror-timeout` | 10s | Per-attempt SDK timeout |
| `-mirror-retries` | 2 | Extra attempts for read failures and writes known to have failed before dispatch |

### Admission order and restart

1. One ingress loop assigns a monotonic 64-bit `seq` to each captured operation in the order the adapter receives **complete frames** across sockets. Socket-local request IDs still identify replies. The adapter commits the request to its own bbolt oplog before forwarding it, then commits the primary response before returning it to the application.
2. Acknowledged CRUD writes across sockets reach the primary one at a time. Only the previous write's matching primary acknowledgement releases the next one during normal operation. Reads can overlap writes. This adds local disk latency and serializes writes, so a slow primary write can delay other writers. The application never waits for target network I/O or retries.
3. A single target worker processes the lowest unfinished `seq`. It cannot pass an earlier missing acknowledgement. Each checkpoint atomically saves any partial primary cursor, retires the completed frames and advances `checkpoint`. Storage pages can be reused. The frame budget limits logical queued data, not the size of the database file.
4. Restart with the **same mounted directory**, primary address and target URI. Pending acknowledged operations and cursor state survive process replacement. Completed writes stay retired. A read without a primary reply is abandoned. An unanswered write, a potentially mutating aggregate or a write interrupted between target dispatch preparation and checkpoint is treated as ambiguous. The adapter stops target replay to avoid repeating operations such as `$inc`.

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
- Forward other traffic unchanged to the primary. Control commands, source rejections and unsupported reads can be skipped. Unobservable frames, compressed traffic, unacknowledged mutations, recognized DDL, transaction or retryable-write mutations and write pipelines such as `$out` or `$merge` can stop replay. Disable compression and retryable writes for this standalone verification window.
- Every five seconds while active, `[MIRROR]` reports `seq`, `checkpoint`, `pending`, retained bytes and the last verification lag. `matched` means first-pass agreement, `recovered` means agreement on recheck and `repaired` means a correction verified against the primary reply. The original mismatch remains counted in `different` or `suspect`. `drift` flags persistent differences on observed full-document point reads. Check `gap`, `stop`, `skipped`, `dropped`, `failed` and `uncertain` separately. Outcome counters restart with the process.
- The adapter oplog covers captured traffic only. There is no MongoDB oplog tailing, full-database consistency scan, automatic data replacement, atomic cross-cluster commit or failover. Concurrent reads can observe different snapshots. A match does not prove an application driver can connect directly to 8.0.

See [four-version acceptance results](e2e/MIRROR.md). To repeat the disposable standalone matrix, run the following command on Unix with Docker.

```sh
go test -tags=e2e -race -count=1 -timeout=10m -v -run '^TestMirror(Matrix|Restart)$' ./network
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

[Deployment diagram](architecture/normal.drawio.png) · [Cross-region diagram](architecture/cross-region.drawio.png) · Apache 2.0
