# mongo-adapter

A Go proxy for MongoDB with a single writer, weighted reads and live writer changes. Applications keep one endpoint. Different client sockets can write concurrently. Each command goes to one deployment, except for cursor cleanup spanning multiple owners. The adapter never copies business writes to other targets and never promotes a reader on its own.

**Upgrade notice.** This release retires adapter write replay, journals, repairs and read comparison. Arrange external replication before serving reads from another deployment. The old `mirror-queue`, `mirror-oplog`, `mirror-compare-reads` and related settings fail configuration validation. The legacy `mirror-uri` flag is now a secondary **read** destination only. No old journal is opened or replayed. Keep historical data for investigation. See [historical verification](e2e/MIRROR.md) for the previous architecture.

## Run

Use Go 1.25 or later. Keep the application and administration listeners private. Translation shares the upstream account with every connected client.

**We recommend at least one identical SCRAM account on the adapter and every target.** Match the username, password, authentication database (`authSource`) and enabled SCRAM mechanism. Prefer SCRAM-SHA-256 where supported. Verify the intended privileges on each deployment. Each server generates its own salt. Never copy password hashes between servers.

```sh
go build -o mongo-adapter .
./mongo-adapter -config=adapter.yaml
```

For a single parsed target you can also use `./mongo-adapter -uri='mongodb://127.0.0.1:27017' -listen=127.0.0.1:37017 -expose=127.0.0.1:37017`. A single forward target uses the dedicated raw gnet relay when adapter login is disabled.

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

For cutover, connect clients to `mongodb://127.0.0.1:37017/?directConnection=true&retryWrites=false`. Before migration, applications using a reloadable route can keep retryable writes enabled on an eligible replica set. See [Safety scan](#safety-scan) for when to disable them. Use acknowledged writes and allow time for both the switch window and the command itself. Use a single YAML mapping. Explicit command-line flags override the file on startup and every reload.

| Setting | Behavior |
| --- | --- |
| `targets` | 1–256 separate deployments. Stable unique names are recommended. Omitted names default to `target-1`, `target-2`, etc. in file order. |
| `mode` | `parse` translates commands using the target's Go driver pool. At most one `forward` target can use a dedicated raw TCP connection per client. |
| `uri` | MongoDB URI for a parsed target. A forwarded target takes a plain host or replica set seeds with a set name. Do not embed credentials or TLS settings in a forward URI. |
| `priority` | Larger integers take precedence. File order breaks ties. |
| `write-target` | Exact target name. If omitted, the highest-priority target owns writes. A reload that changes this winner also triggers the write pause. |
| `read-percent` | Integer 0–100, default 0. Shares are allocated in priority order. The writer takes leftover points. |
| `switch-delay` | One write pause **including** drain, default `100ms`. Accepts Go durations from `0s` to `1h`. Zero requires an idle writer unless forced. |
| `read-timeout` | Timeout for driver-routed reads, default `10s`. |
| `auth-enabled` | Require application login on every connection, default `false`. Applies to both modes, with or without live switching. |
| `auth-file` | Local SCRAM verifier file, default `.mongo-adapter/users.json` relative to the working directory. |
| `admin-token-file` | Private bearer token for managing accounts. Requires `auth-enabled` and `http-listen`. Use a separate token from `reload-token-file`. |
| `reload-token-file` | Path to a file containing the private bearer token for `POST /reload`. Setting it enables live routing at startup. Requires a configuration file, multiple targets and an HTTP listener. Defaults to disabled. |
| `plugins`, `loglevel` | Optional `status,tps` logging and log level (default `INFO`). |
| `relay-idle-wake` | Optional local event-loop wake interval. Off by default, consumes additional CPU. |

Keep endpoints distinct even through SRV records, aliases and replica set discovery. For a static two-target deployment the old flag combination `-uri=... -mirror-uri=... -read-split=70:30` selects a forward writer and a parsed reader. Do not combine these flags with `targets`.

### Read splitting

After baseline verification and CDC catch-up, set `read-percent: 30` on `upgraded` and `read-percent: 10` on `reporting`. The writer receives the remaining 60%. Explicit requests of 70 and 40 become 70 and 30. A zero share is also valid for a future writer.

A weighted schedule across clients assigns each eligible initial `find`, `count`, `distinct` and supported read-only `aggregate` to one target. Reserved namespaces, causal reads, unsupported commands, DDL, `$out` and `$merge` stay with the writer. If a reader fails its background probe, new reads from its share go to the writer. A command already sent to a target is never resent elsewhere. A healthy reader can lag behind CDC. Leave read shares at zero for workloads requiring immediate read-after-write visibility.

For split reads, the original target owns subsequent batches across sockets and writer changes. Parsed cursors use synthetic IDs tied to their pool, namespace and session. Each pool retains up to 256 cursors and expires idle entries after five minutes. Mixed `killCursors` lists can span owners. Keep the old deployment available until outstanding cursors finish.

Raw responses and commands outside the split policy keep their native cursor IDs. A reloadable adapter remembers the 4,096 most recent native IDs and their owners. If two deployments issue the same native ID, the latest reply wins. An unknown native ID goes to the current writer. Finish long scans before cutover if these limits could apply.

### Application login

The default `auth-enabled: false` adds no adapter login requirement. Existing fixed forward connections still authenticate directly to MongoDB if required. Reloadable listeners without adapter authentication accept only clients without credentials. Keep those listeners private. Enable login for an authenticated forward migration or to protect parsed reads.

Add the following settings to the adapter YAML. The account API also works with a single target and no reload token.

```yaml
auth-enabled: true
auth-file: /var/lib/mongo-adapter/users.json
admin-token-file: /etc/mongo-adapter/accounts.token
http-listen: '127.0.0.1:8080'
```

Create a private random token of at least 16 non-whitespace characters. Mount the verifier **directory** writable by the adapter and persist it across restarts. A missing file starts with an empty registry that denies all application traffic. To run without an account API, supply an existing private, nonempty verifier file. Changes to login settings and token files require a restart. Neither reload nor `force` can change them.

The adapter stores usernames, authentication databases and salted SCRAM-SHA-256 and SCRAM-SHA-1 verifiers in a private file with mode `0600`. This file contains no plaintext passwords. Protect the file and its backups. Parsed backend URIs and HTTP tokens are managed separately.

Use `PUT /auth/users` to create an account or rotate its password. `POST` is also accepted. The JSON fields are `username`, `password` and optional `authSource` (default `admin`). The example prompts for a password without putting it in the command line, YAML or shell history. Use loopback or a trusted TLS terminator. The built-in HTTP listener has no TLS.

```sh
python3 - <<'PY'
import getpass, json, pathlib, urllib.request
token = pathlib.Path("/etc/mongo-adapter/accounts.token").read_text().strip()
body = {"username": "orders", "authSource": "admin", "password": getpass.getpass()}
req = urllib.request.Request("http://127.0.0.1:8080/auth/users", method="PUT",
    headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"},
    data=json.dumps(body).encode())
print(urllib.request.urlopen(req, timeout=10).status)
PY
```

For removal, use `DELETE /auth/users` with only `username` and `authSource`. Success returns HTTP 200. Rotation and deletion invalidate old logins, including queued writes, before their next dispatch. Already dispatched commands can finish. The API changes only the local registry. It never creates or modifies MongoDB users.

Applications use their existing MongoDB URI credentials, for example `mongodb://orders:<percent-encoded-password>@127.0.0.1:37017/shop?authSource=admin&directConnection=true&retryWrites=false`. Set [`authSource`](https://www.mongodb.com/docs/manual/reference/connection-string-options/#authentication-options) explicitly if the login database differs from the database in the URI. Discovery works before login. An unauthenticated command receives code 13, an unsuccessful login receives code 18, and a forbidden unacknowledged write closes the socket.

- **Forward writer.** Create the MongoDB user first. Enrollment checks the submitted credentials against the active source and refuses the update on failure. Each login uses native SCRAM on the client's dedicated source socket and verifies the authenticated username and database against the local registry. Register the account again after changing the source password or source endpoint. Keep the forward URI free of credentials.
- **Parsed writer.** The adapter checks local SCRAM verifiers. Every logged-in account uses the configured target URI's service identity, including for split reads. **Only enroll users who can share those database privileges.** MongoDB roles from the source are not copied. Keep backend credentials in the protected deployment configuration.
- **After a forward-to-parse switch.** Verified connections continue with their existing adapter login. New connections authenticate locally, without needing the old writer. A partial login cannot continue on a different writer. A fresh connection without a source login uses the parsed writer for any residual forward read share. See the [authentication design and tests](architecture/authenticated-cutover.md).

### Transaction support

| Writer and configuration | Application authentication | Explicit multi-document transactions |
| --- | --- | --- |
| Fixed `forward` | Native MongoDB login, plus local enrollment when enabled | Transaction commands and session IDs pass through to the writer. Transaction reads stay on that writer even with read splitting. |
| Fixed `parse` | Optional local SCRAM | Unsupported. Use a reloadable route for transaction session tracking. |
| Reloadable `forward` | Native SCRAM and local enrollment when enabled | Passes transaction frames unchanged to the writer until a writer change interrupts them. |
| Reloadable `parse` | Optional local SCRAM | Preserves the client session UUID and transaction fields for the current writer. Tested with simulated replica sets only. |

The fixed forward route retains the client's authentication socket. For a replica set it rewrites discovery to the adapter and retires sockets after an election. Use a reachable `expose` address. Disable compression for multi-target routing. For reloadable routes use `directConnection=true` without pinning a replica set name. The adapter advertises the current writer's replica set name when available and limits discovery to the adapter endpoint.

MongoDB binds a [transaction to its session](https://www.mongodb.com/docs/manual/core/transactions/#transactions-and-sessions). Replica set transactions require [feature compatibility version 4.0 or later](https://www.mongodb.com/docs/manual/core/transactions-production-consideration/#feature-compatibility). A 3.6 source cannot run multi-document transactions. Setting `retryWrites=false` does not enable transaction support.

### Transactions during a writer change

The adapter identifies [transaction commands](https://specifications.readthedocs.io/en/latest/transactions/transactions/#constructing-commands-within-a-transaction) by `autocommit:false`, a standard session UUID and an int64 `txnNumber`. It keeps the last transaction number and switch generation for up to 65,536 recently used session UUIDs in memory across client sockets. Send all commands for a session to one adapter. Unknown, evicted and pre-restart continuations fail closed. Transaction reads, `getMore`, cursor cleanup and writes all use the writer. Transaction commands do not trigger the retryable-write scan.

- Changing only read shares or failing preflight leaves transactions alone. Once the adapter closes write admission for a writer change, it interrupts outstanding statements. A client between statements receives error **251** on its next continuation, including commit or abort. These transactions stay invalid even if the switch fails. The adapter cannot send unsolicited replies or guarantee immediate cleanup of transaction state on the source.
- A first statement with `startTransaction:true` waits alongside ordinary writes. It runs once on the selected writer after the pause, including on the original writer after rollback. Use a new transaction number to start again. The selected server must support the transaction.
- A commit **already sent** might have succeeded. An interrupted commit returns error **11601**. Check the original writer before repeating any work. A missing acknowledgement, write concern error or `UnknownTransactionCommitResult` during drain blocks a normal switch. The adapter never resends the commit on another deployment. A forced switch accepts the risk of a late commit.

### Reload token

`reload-token-file` points to a file containing a single private random string of at least 16 non-whitespace characters. Operators send that string in the HTTP `Authorization: Bearer …` header. It authorizes only `POST /reload`, including forced reloads. MongoDB credentials are configured separately. Without the file setting the endpoint is disabled (HTTP 404).

The adapter reads the token once at startup. Restart the adapter to rotate it. Restrict file access to the service and authorized operators. Keep the HTTP listener on loopback or behind a private TLS endpoint. Mount the configuration **directory** if your editor replaces the YAML by rename.

### Safety scan

**The safety scan is a best-effort check. Operators remain responsible for checking every application instance, connection pool, adapter and other writer.** A clean result cannot establish that retries are disabled everywhere or that CDC has caught up.

The first [safety check](routing/safety.go) is `retryable_writes`. An application can use [retryable writes](https://specifications.readthedocs.io/en/latest/retryable-writes/retryable-writes/) in normal operation, including hours before a planned reload. If an old write succeeded but its acknowledgement was lost, a retry on another deployment may apply it again. For example, an increment already replicated by CDC could be counted twice.

- The adapter cannot see the application's connection string. It observes a top-level `txnNumber` on a non-transaction command and marks that client socket until disconnection. The first observation and the close send nonblocking notifications. A background worker aggregates counters without storing BSON, credentials or session IDs. The counters preserve observations if notifications coalesce.
- Before calling `POST /reload`, set `retryWrites=false` on **every application client**, replace the old pools and resolve outstanding or uncertain writes. There is no fixed waiting period. An idle connection that previously issued a retryable write remains flagged until closed. Clients that have not yet sent such a command, disconnected clients with pending retries and other adapter instances may escape detection. Observations are local and reset on restart.
- Inspect `GET /status` on each adapter. The last scan reports `routing.safety_scan.blocked` and the number of flagged connections in `routing.safety_scan.checks.retryable_writes`. Normal reloads include pending observations in the decision, even for read-only changes. A blocked request returns HTTP 409 with `check` set to `retryable_writes`. The current route stays active. A newly observed retryable write during cutover cancels the switch and releases held writes to the old writer.
- The `write_drain` check applies during a writer change. If old writes are still in flight at the deadline or an outcome becomes unknown during drain, the switch fails with HTTP 409 and `check` set to `write_drain`. The status counters `in_flight` and `unconfirmed` show activity. In-flight work alone does not block preflight.
- An authorized operator can use **`POST /reload?force=true`** to bypass both safety checks for one request. Observations remain intact. Authentication, configuration checks, allowed switch directions, concurrent reload exclusion, target validation, the delay and a CDC veto still apply. At the deadline the adapter switches even if old writes are still running or unconfirmed. It logs the override and includes `forced` in a successful response. **Old writes may finish after new ones. Concurrent writes to both deployments, missed changes and duplicate retries are possible.**

The independent `GET /compatibility` [rule scan](mirror/rules.go) reports command compatibility findings on multi-target routes. These advisory findings contain namespace names and counts, stay in memory and reset on restart. They do not block reloads.

## Live writer change

| Current writer | Requested writer | Behavior |
| --- | --- | --- |
| `forward` | `parse` | Drain during the pause, switch at the deadline |
| `parse` | Another `parse` | Drain during the pause, switch at the deadline |
| Any | A different `forward` | Reject before pausing |
| Unchanged | Same target | Replace read schedule and delay immediately |

1. Prepare matching data, indexes and validators. Run [MongoShake](https://github.com/alibaba/MongoShake) or another CDC tool outside the adapter. Check version support and replication lag. For a MongoDB 3.6 replica set source, evaluate MongoShake's `oplog` reader. A standalone source has no replication oplog. Validate your actual source and destination versions.
2. Configure the [reload token](#reload-token) at startup. Before the switch, disable application retries, rotate the pools and complete the operator checks in [Safety scan](#safety-scan).
3. Change `write-target: legacy` to `write-target: upgraded` in the same file. Set the old writer's read share to zero unless it will continue receiving changes. Ensure there are no independent writers and CDC is caught up. Apply the file with an empty POST.

```sh
printf 'Authorization: Bearer %s\n' "$(cat /etc/mongo-adapter/reload.token)" |
  curl --fail-with-body -X POST -H @- http://127.0.0.1:8080/reload
curl -fsS http://127.0.0.1:8080/status
```

4. Check the active writer and generation in the response. Verify final data and coordinate stopping or reversing the external CDC stream. To promote another parsed target, first synchronize it from the **current** writer. A former forward writer cannot be promoted by reload.

### What happens to a write during the switch

The adapter re-reads the original file and validates the complete plan. Target identities, URIs, modes, membership, listener settings and other startup options must remain fixed. Only the writer selection, priorities, read percentages and switch delay can change. The candidate must report a writable primary before admission closes.

Closing write admission starts the **new file's** `switch-delay` timer. Existing ordinary writes finish on their original deployment. Other workers hold their next write in memory. An independent read on another socket can still run. Later commands on the waiting socket cannot overtake the held write. If drain takes 60 ms of a 100 ms window, the remaining checks have 40 ms. At 100 ms the adapter publishes the writer and read schedule together and releases held writes once.

For a positive delay, the optional [CDC readiness hook](routing/plan.go) and a second candidate probe must finish within that same window. They run after drain on a normal switch and may run alongside outstanding writes on a forced switch. With zero delay the candidate is validated before the pause. A configured hook also runs before the pause and a normal switch verifies that the writer stayed idle throughout that check.

On failure or cancellation the original plan stays active and held writes resume there. [Interrupted transactions](#transactions-during-a-writer-change) remain invalid. An ordinary write with a lost acknowledgement is never retried by the adapter. The HTTP control budget includes an extra 30 seconds for work outside the pause. A concurrent reload returns HTTP 409. Inspect `/status` if the control connection is lost. Restore a rejected file before restarting, since startup reads the file again.

The wait holds one current request per socket and uses the normal bounded socket input buffer for pipelined traffic. It provides no crash recovery. Client disconnects, application deadlines, excessive buffering, unacknowledged writes, upstream faults and topology changes can still affect requests.

**100 ms cannot establish CDC consistency.** This release has no MongoShake checkpoint integration. The hook is an extension point in Go. For a strict cutover, establish and verify an external write fence and a final replication watermark, including any uncertain writes. A ping or writable-primary response proves neither authorization nor catch-up. Each adapter coordinates only its own sockets. Multiple adapter instances or other writers need a common external barrier.

### TODO

- [ ] Support distinct parsed service identities for applications that cannot share privileges. Verify role enforcement against isolated authenticated replica sets.
- [ ] Coordinate writer changes across multiple adapter instances. All instances must hold new writes and drain in-flight writes before checking the final CDC watermark. Release held writes only after a shared decision on the writer and routing generation. Prevent disconnected or restarting instances with stale configuration from writing to the previous target. Test delayed, failed and restarted instances to verify that the two targets never accept application writes concurrently.

## HTTP monitoring

`http-listen` is off by default. Keep monitoring private. GET endpoints require no token and exclude URIs and request bodies. Probes run in the background every five seconds with a three-second timeout. Polling never triggers a database operation.

| Endpoint | Result |
| --- | --- |
| `GET /health` | HTTP 200 when the writer is healthy, 503 on startup, writer probe failure or shutdown. An unhealthy reader does not take the writer offline. |
| `GET /status` | Uptime, traffic, `auth_enabled`, current writer and priority-sorted targets. Each includes `primary`, `ok`, requested and effective read percentages, initial reads, fallback and writer-command counts. |
| `GET /compatibility` | Multi-target advisory findings, sorted by frequency. |
| `POST /reload` | Bearer token required. Runs the safety scan and returns routing status on success. Disabled routes return 404. |
| `POST /reload?force=true` | Same authentication. Bypasses retry and drain checks once. Switches at the configured deadline if the other checks pass. |
| `PUT` or `POST /auth/users` | Create or rotate a local account with the admin bearer token. Disabled routes return 404. |
| `DELETE /auth/users` | Revoke a local account with the admin bearer token. |

Inspect `routing.generation`, `switch_delay_ms`, `switching_to`, `in_flight`, `waiting` and `unconfirmed` during migration. Writer commands include conservative fallbacks such as DDL and unclassified requests. The cumulative `unconfirmed` count includes writes with no reply. A new unknown outcome during drain vetoes a normal switch. Check earlier uncertain outcomes separately. Monitor external CDC lag independently.

## Docker Compose smoke workload

[Compose](compose.yaml) uses the [example file](deploy/adapter.example.yaml), two PyMongo clients and a standalone MongoDB 4.0 writer. Place the file at `deploy/local/adapter.yaml` and replace the URI placeholder with an isolated secondary target. The workload expects all reads and writes on `legacy`. It pauses if the active writer or read plan changes. Compose uses a read-only single file mount and leaves hot reload off by default.

The [disposable smoke test](e2e/compose_smoke.py) uses a second local 8.0 container and checks that this target stays empty without CDC. The [read-only comparison tool](e2e/compare-soak/main.go) remains available for separately synchronized copies of this workload. Stop independent writers and verify CDC catch-up before comparing. Historical mirror throughput and equality results do not describe the new router.

[Routing tests](network/routes_test.go) use simulated loopback upstreams. [Admission tests](routing/plan_test.go) cover drain deadlines, cancellation, forced promotion and stalled checks. [Session tests](network/retry_test.go) use the Go driver with simulated replica sets. [Transaction tests](network/transaction_test.go) cover queued starts, cross-socket continuation, interrupted commits and rollback. They do not establish transaction isolation, deduplication or cutover behavior on live databases.

## Translation mode compatibility and tests

The adapter accepts `OP_QUERY` commands on `<db>.$cmd` and `OP_MSG` with a single body plus write sequences for `insert`, `update`, `delete` and `bulkWrite`. It translates legacy PyMongo raw and exhaust queries, `OP_GET_MORE`, and unacknowledged insert, update and delete messages. The `getLastError` shim covers an immediately preceding legacy write on the same socket with the default acknowledgement.

The upstream driver embeds write sequences in one BSON command. To leave room for command metadata and array keys, the handshake advertises at most 16 MiB + 16 KiB per message and 1,000 operations per batch. Drivers can split larger writes. Smaller upstream limits still apply. Checksums, compression, sharded transactions and general legacy opcode support are outside this compatibility scope. The legacy `getnonce` reply provides no authentication.

Translation normally supplies its own upstream sessions. Use `retryWrites=false` for fixed parsed routes. On reloadable parsed routes, retryable writes and explicit transactions preserve the application's session UUID and transaction number using the pinned v1 driver's version-specific `XSession` interface. The driver does not guarantee [`RunCommand` behavior for transaction fields](https://pkg.go.dev/go.mongodb.org/mongo-driver@v1.17.4/mongo#Database.RunCommand). Recheck the actual wire commands before upgrading or using this path with a real replica set.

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
