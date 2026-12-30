# mongo-adapter

A Go proxy for MongoDB with a single writer, weighted reads and live writer changes. Applications keep one endpoint. Different client sockets can write concurrently. Each command goes to one deployment, except for cursor cleanup spanning multiple owners. The adapter never copies business writes to other targets and never promotes a reader on its own.

**Upgrade notice.** This release retires adapter write replay, journals, repairs and read comparison. Arrange external replication before serving reads from another deployment. The old `mirror-queue`, `mirror-oplog`, `mirror-compare-reads` and related settings fail configuration validation. The legacy `mirror-uri` flag is now a secondary **read** destination only. No old journal is opened or replayed. Keep historical data for investigation. See [historical verification](e2e/MIRROR.md) for the previous architecture.

## Run

Use Go 1.25 or later. Keep the application and administration listeners private. Translation shares the upstream account with every connected client.

```sh
go build -o mongo-adapter .
./mongo-adapter -config=adapter.yaml
```

For a single parsed target you can also use `./mongo-adapter -uri='mongodb://127.0.0.1:27017' -listen=127.0.0.1:37017 -expose=127.0.0.1:37017`. A single forward target uses the dedicated raw gnet relay.

## Target configuration

Example for migrating from a legacy deployment to two independent parsed targets. The following configuration assumes an application on a trusted network without client-side authentication. Each parsed URI can have its own service credentials.

```yaml
listen: '127.0.0.1:37017'
expose: '127.0.0.1:37017'
http-listen: '127.0.0.1:8080'
reload-token-file: /etc/mongo-adapter/reload.token
write-target: legacy
switch-delay: 100ms
read-timeout: 10s
targets:
  - name: legacy
    mode: forward
    uri: 'mongodb://old-a:27017,old-b:27017/?replicaSet=old'
    priority: 100
  - name: upgraded
    mode: parse
    uri: 'mongodb://new-a:27017,new-b:27017/?replicaSet=new'
    priority: 50
    read-percent: 0
  - name: reporting
    mode: parse
    uri: 'mongodb://reports:27017/?directConnection=true'
    priority: 10
    read-percent: 0
```

Connect clients to `mongodb://127.0.0.1:37017/?directConnection=true&retryWrites=false`. Clients should use acknowledged writes and timeouts longer than the expected drain and pause. Use a single YAML mapping. Explicit command-line flags override the file on startup and every reload.

| Setting | Behavior |
| --- | --- |
| `targets` | 1–256 separate deployments. Stable unique names are recommended. Omitted names default to `target-1`, `target-2`, etc. in file order. |
| `mode` | `parse` translates commands using the target's Go driver pool. At most one `forward` target can use a dedicated raw TCP connection per client. |
| `uri` | MongoDB URI for a parsed target. A forwarded target takes a plain host or replica set seeds with a set name. Do not embed credentials or TLS settings in a forward URI. |
| `priority` | Larger integers take precedence. File order breaks ties. |
| `write-target` | Exact target name. If omitted, the highest-priority target owns writes. A reload that changes this winner also triggers the write pause. |
| `read-percent` | Integer 0–100, default 0. Shares are allocated in priority order. The writer takes leftover points. |
| `switch-delay` | Minimum wait **after** the old writer has drained, default `100ms`. Accepts Go durations from `0s` to `1h`. Zero still drains. |
| `read-timeout` | Timeout for driver-routed reads, default `10s`. |
| `reload-token-file` | Path to a file containing the private bearer token for `POST /reload`. Setting it enables live routing at startup. Requires a configuration file, multiple targets and an HTTP listener. Defaults to disabled. |
| `plugins`, `loglevel` | Optional `status,tps` logging and log level (default `INFO`). |
| `relay-idle-wake` | Optional local event-loop wake interval. Off by default, consumes additional CPU. |

Keep endpoints distinct even through SRV records, aliases and replica set discovery. For a static two-target deployment the old flag combination `-uri=... -mirror-uri=... -read-split=70:30` selects a forward writer and a parsed reader. Do not combine these flags with `targets`.

### Read splitting

After baseline verification and CDC catch-up, set `read-percent: 30` on `upgraded` and `read-percent: 10` on `reporting`. The writer receives the remaining 60%. Explicit requests of 70 and 40 become 70 and 30. A zero share is also valid for a future writer.

A weighted schedule across clients assigns each eligible initial `find`, `count`, `distinct` and supported read-only `aggregate` to one target. Reserved namespaces, causal reads, unsupported commands, DDL, `$out` and `$merge` stay with the writer. If a reader fails its background probe, new reads from its share go to the writer. A command already sent to a target is never resent elsewhere. A healthy reader can lag behind CDC. Leave read shares at zero for workloads requiring immediate read-after-write visibility.

For split reads, the original target owns subsequent batches across sockets and writer changes. Parsed cursors use synthetic IDs tied to their pool, namespace and session. Each pool retains up to 256 cursors and expires idle entries after five minutes. Mixed `killCursors` lists can span owners. Keep the old deployment available until outstanding cursors finish.

Raw responses and commands outside the split policy keep their native cursor IDs. A reloadable adapter remembers the 4,096 most recent native IDs and their owners. If two deployments issue the same native ID, the latest reply wins. An unknown native ID goes to the current writer. Finish long scans before cutover if these limits could apply.

### Access and compatibility

- The fixed forward route keeps the client's original authentication socket. For a replica set it rewrites discovery to the adapter and retires sockets after an election. Use an explicit reachable `expose` address. Disable compression for multi-target routing.
- **Setting `reload-token-file` activates the following restrictions for the entire run**, including before the first reload. The token protects the HTTP reload endpoint only. Restrict the MongoDB listener to trusted applications that can share the same database privileges.
  - Applications connect to the adapter without MongoDB credentials. A `parse` target can authenticate with its own service account in the upstream URI. A `forward` source that requires each application connection to authenticate cannot use live switching in this release. Keep source authentication enabled and use a compatible route.
  - Set `retryWrites=false` on the application connection. The adapter rejects commands carrying `txnNumber`, including the first attempt of a retryable write. An independent target may lack the old writer's retry history.
  - Explicit multi-document transactions are rejected even when no switch is underway. Disabling retryable writes does not enable transactions. Supported ordinary writes wait during cutover.
  - The adapter translates discovery so clients see a single endpoint with conservative batch limits. Test driver compatibility across both versions.
- A parsed read uses its configured identity independently of any source-side authentication. Restrict access to the application listener accordingly.
- `GET /compatibility` is an advisory [rule scan](mirror/rules.go) of supported command shapes on multi-target routes. The bounded background checker conservatively checks all known version boundaries. It issues no database writes. Findings contain namespace names and counts, stay in memory and reset on restart.

## Live writer change

| Current writer | Requested writer | Behavior |
| --- | --- | --- |
| `forward` | `parse` | Drain, wait, switch |
| `parse` | Another `parse` | Drain, wait, switch |
| Any | A different `forward` | Reject before pausing |
| Unchanged | Same target | Replace read schedule and delay immediately |

1. Prepare matching data, indexes and validators. Run [MongoShake](https://github.com/alibaba/MongoShake) or another CDC tool outside the adapter. Check version support and replication lag. For a MongoDB 3.6 replica set source, evaluate MongoShake's `oplog` reader. A standalone source has no replication oplog. Validate your actual source and destination versions.
2. Give the adapter a private random bearer token file (at least 16 non-whitespace characters), readable only by the service and authorized operators. Keep the HTTP listener on loopback or behind a private TLS endpoint. The token is loaded at startup. Mount the configuration **directory** if your editor replaces files by rename.
3. Change `write-target: legacy` to `write-target: upgraded` in the same file. Set the old writer's read share to zero unless it will continue receiving changes. Ensure there are no independent writers and CDC is caught up. Apply the file with an empty POST.

```sh
curl --fail-with-body -X POST \
  -H "Authorization: Bearer $(cat /etc/mongo-adapter/reload.token)" \
  http://127.0.0.1:8080/reload
curl -fsS http://127.0.0.1:8080/status
```

4. Check the active writer and generation in the response. Verify final data and coordinate stopping or reversing the external CDC stream. To promote another parsed target, first synchronize it from the **current** writer. A former forward writer cannot be promoted by reload.

### What happens to a write during the switch

The adapter re-reads the original file and validates the complete plan. Target identities, URIs, modes, membership, listener settings and other startup options must remain fixed. Only the writer selection, priorities, read percentages and switch delay can change. The candidate must report a writable primary before admission closes.

Each client worker already executing a writer command finishes on the old deployment. Other workers hold their next write in memory. The event loop stays responsive. An independent read on another socket can still run. Later commands on the waiting socket cannot overtake the held write. After drain, the configured delay elapses, an optional [CDC readiness hook](routing/plan.go) can veto the switch, and the candidate is checked again. A single publication replaces both the writer and the read schedule. Held writes are then dispatched once to the new writer.

If validation, drain, the hook or the second probe fails, the current plan stays active. Held writes resume on the original writer. **Only the administrative request reports the switch failure.** An in-flight write with a lost acknowledgement is never retried. The control operation has a 30-second budget in addition to the delay. A concurrent reload returns HTTP 409. Inspect `/status` if the control connection is lost. Restore a rejected file before restarting, since startup reads the file again.

The wait holds one current request per socket and uses the normal bounded socket input buffer for pipelined traffic. It provides no crash recovery. Client disconnects, application deadlines, excessive buffering, unacknowledged writes, upstream faults and topology changes can still affect requests.

**100 ms cannot establish CDC consistency.** This release has no MongoShake checkpoint integration. The hook is an extension point in Go. For a strict cutover, establish and verify an external write fence and a final replication watermark, including any uncertain writes. A ping or writable-primary response proves neither authorization nor catch-up. Each adapter coordinates only its own sockets. Multiple adapter instances or other writers need a common external barrier.

### TODO

- [ ] Coordinate writer changes across multiple adapter instances. All instances must hold new writes and drain in-flight writes before checking the final CDC watermark. Release held writes only after a shared decision on the writer and routing generation. Prevent disconnected or restarting instances with stale configuration from writing to the previous target. Test delayed, failed and restarted instances to verify that the two targets never accept application writes concurrently.

## HTTP monitoring

`http-listen` is off by default. Keep monitoring private. GET endpoints require no token and exclude URIs and request bodies. Probes run in the background every five seconds with a three-second timeout. Polling never triggers a database operation.

| Endpoint | Result |
| --- | --- |
| `GET /health` | HTTP 200 when the writer is healthy, 503 on startup, writer probe failure or shutdown. An unhealthy reader does not take the writer offline. |
| `GET /status` | Uptime, traffic, current writer and priority-sorted targets. Each includes `primary`, `ok`, requested and effective read percentages, initial reads, fallback and writer-command counts. |
| `GET /compatibility` | Multi-target advisory findings, sorted by frequency. |
| `POST /reload` | Bearer token required. Returns active routing status on success. Disabled routes return 404. |

Inspect `routing.generation`, `switch_delay_ms`, `switching_to`, `in_flight`, `waiting` and `unconfirmed` during migration. Writer commands include conservative fallbacks such as DDL and unclassified requests. The cumulative `unconfirmed` count includes writes with no reply. A new unknown outcome during drain vetoes that switch. Check earlier uncertain outcomes separately. Monitor external CDC lag independently.

## Docker Compose smoke workload

[Compose](compose.yaml) uses the [example file](deploy/adapter.example.yaml), two PyMongo clients and a standalone MongoDB 4.0 writer. Place the file at `deploy/local/adapter.yaml` and replace the URI placeholder with an isolated secondary target. The workload expects all reads and writes on `legacy`. It pauses if the active writer or read plan changes. Compose uses a read-only single file mount and leaves hot reload off by default.

The [disposable smoke test](e2e/compose_smoke.py) uses a second local 8.0 container and checks that this target stays empty without CDC. The [read-only comparison tool](e2e/compare-soak/main.go) remains available for separately synchronized copies of this workload. Stop independent writers and verify CDC catch-up before comparing. Historical mirror throughput and equality results do not describe the new router.

[Routing tests](network/routes_test.go) use simulated loopback upstreams. [Admission tests](routing/plan_test.go) cover drain timing, cancellation, failed promotion and a delayed CDC hook. These tests do not establish live CDC or production cutover behavior.

## Translation mode compatibility and tests

The adapter accepts `OP_QUERY` commands on `<db>.$cmd` and `OP_MSG` with a single body plus write sequences for `insert`, `update`, `delete` and `bulkWrite`. It translates legacy PyMongo raw and exhaust queries, `OP_GET_MORE`, and unacknowledged insert, update and delete messages. The `getLastError` shim covers an immediately preceding legacy write on the same socket with the default acknowledgement.

The upstream driver embeds write sequences in one BSON command. To leave room for command metadata and array keys, the handshake advertises at most 16 MiB + 16 KiB per message and 1,000 operations per batch. Drivers can split larger writes. Smaller upstream limits still apply. Checksums, compression, client transactions and general legacy opcode support are outside this compatibility scope. The adapter supplies its own upstream sessions. The legacy `getnonce` reply provides no authentication.

### Single-target performance

The [loopback tests](network/translation_latency_test.go) use one gnet loop and the regular driver pool against a simulated primary. With eight connected clients and 20 ms of simulated database work per query, peak concurrent queries rose from **1 to 8**. The median time for all eight replies fell from **173.73 ms to 21.65 ms**. Each run used a warm-up burst and five timed bursts. The [concurrency tests](network/integration_test.go) also hold one query until another socket finishes and check cancellation with a one-connection pool.

The following client-visible overhead is the relayed round trip minus the direct round trip for each pair, alternating which goes first. Figures show the medians of three runs on macOS amd64 with Go 1.27.4, without the race detector or metrics hooks. Each idle case had 40 pairs spaced 100 ms apart. Each continuous case had 400 pairs with one command outstanding. The insert carries seven small documents. The larger count uses 100 predicates in `$or`.

| Request | At `c399596` P50 / P95 | Concurrent P50 / P95 | Concurrent with `-relay-idle-wake=250us` P50 / P95 |
| --- | ---: | ---: | ---: |
| Idle count | 232 / 373 µs | 229 / 369 µs | 94 / 147 µs |
| Idle insert | 257 / 403 µs | 240 / 376 µs | 85 / 170 µs |
| Continuous count | 54 / 90 µs | 56 / 87 µs | 57 / 95 µs |
| Continuous insert | 64 / 101 µs | 57 / 91 µs | 57 / 91 µs |
| Continuous count with 100 predicates | 153 / 212 µs | 63 / 102 µs | 63 / 93 µs |

The extra worker scheduling can slightly increase latency on tiny commands. A separate [in-memory driver test](protocol/translation_bench_test.go) measured a 100-document inline insert at 140 µs and 1,300 allocations before the change, then 16 µs and 57 allocations. Neither test includes real server execution, TLS or a WAN. These measurements do not establish a 50 µs latency bound.

```sh
go test -tags=e2e -count=3 -v -run '^TestTranslation((IdleWake)?Latency|Burst)$' ./network
go test -tags=e2e -count=1 -v -run '^TestTranslationCost$' ./protocol
```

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
