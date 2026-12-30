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

Use a trusted, private listener and an **isolated, disposable target**. Seed the target with matching data, indexes, collation and validators before routing traffic. Keep all relevant writers on this route. The target must have no production consumers, triggers or downstream side effects. Use a separate target identity with only the permissions needed for the selected data. Never point both URIs at the same deployment, even through aliases.

```sh
go build -o mongo-adapter .
./mongo-adapter -listen=127.0.0.1:37017 \
  -uri='mongodb://127.0.0.1:27017' \
  -mirror-uri='mongodb://127.0.0.1:47017/?directConnection=true'
```

Connect the application directly to `127.0.0.1:37017`. Each client gets a dedicated plain TCP connection to the specified primary. The primary URI accepts one host and port, no credentials, and optionally `/?directConnection=true`. The relay preserves handshakes, original request IDs, `responseTo`, ordered BSON, and errors. Only primary replies reach the client. Clients must stay on the relay because discovery can direct them to other hosts. `-expose` applies only in translation mode. The shadow uses Go Driver v2.11.0 and its own sessions.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-mirror-uri` | Off | Enable replay to a separate target |
| `-mirror-queue` | 4096 | Maximum outstanding operations across sockets, including requests awaiting primary replies |
| `-mirror-bytes` | 134217728 | Budget in bytes for owned request and reply frames plus retained cursor data |
| `-mirror-lag` | 0s | Minimum estimated lag for the second read |
| `-mirror-timeout` | 10s | Per-attempt SDK timeout |
| `-mirror-retries` | 2 | Extra attempts for read failures and writes known to have failed before dispatch |

A single worker replays in primary reply order. On a read mismatch, the worker waits **max(measured lag, configured lag) + 1 second** and repeats the same query once against the target. Measured lag runs from receipt of the primary reply to the start of verification. The comparison uses the saved primary result. Later operations, including other sockets' writes, stay queued through the recheck. Transport retries use 1, 2, 4, then 8 second delays, capped at 8 seconds. An exhausted operation or an ambiguous write pauses the worker for five seconds. A possibly dispatched write is never retried blindly.

The queue is bounded and in memory. Saturation drops mirror work only. Repeated mismatches can build a backlog. A restart loses unprocessed traffic. Waiting alone cannot fix missing writes. Realign the target and start a fresh verification window after a gap. No automatic seeding, oplog capture, repair, or failover is performed.

### Verification scope

- Replay acknowledged `insert`, `update`, `delete`, `findAndModify`, `find`, `count`, `distinct` and selected finite read-only `aggregate` pipelines. Large document sequences are split for the SDK, preserving ordered stop behavior and original operation indexes. Compare write counts, modification counts, upsert IDs, returned values, error indexes and codes.
- Join primary cursor batches across sockets before executing the full query on the target. The SDK manages target cursor IDs and batches independently. Compare BSON types, values, document field order and multiplicity. Compare result order for sorts containing `_id`. Skip unstable pages. A cursor interrupted by a relevant write, missing batch, kill, expiry or budget limit cannot count as a match. The worker retains up to 256 open scans, expires idle scans after five minutes and limits a collected result to 32 MiB including per-document overhead.
- Forward other traffic unchanged to the primary. The verifier skips control commands, source rejections, transaction and retryable-write metadata, unacknowledged writes, compressed traffic, unsupported flags, cross-cluster read timestamps, streaming queries and unsupported pipelines such as `$out` and `$merge`. Disable wire compression for a useful verification run. Keep the target free of independent writers.
- Every five seconds `[MIRROR]` reports counts, retained bytes and last verification lag. `matched` is first-pass agreement, `recovered` is agreement on recheck, `different` is an observed mismatch and `suspect` flags overlap or possible state divergence. `drift` is a subset of suspect results for persistent full-document point-read differences. `uncertain` is a subset of failed operations. Inspect `skipped`, `dropped`, `failed`, `gap`, retries and backlog separately. A difference alone cannot establish the cause. The optional status and TPS plugins observe captured primary commands.
- The primary reply order can differ from concurrent commit order. Point-read drift detection covers observed documents only. The relay does not provide atomic dual writes, snapshot isolation across deployments or proof that the original client can connect directly to the target.

See [four-version acceptance results](e2e/MIRROR.md). To repeat the disposable standalone matrix, run the following command on Unix with Docker.

```sh
go test -tags=e2e -race -count=1 -timeout=10m -v -run '^TestMirrorMatrix$' ./network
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
