# mongo-adapter

A Go proxy for MongoDB command traffic. [Configure targets](#target-configuration) to forward wire traffic or translate commands through the Go driver. The highest-priority target handles writes. Optional [mirror mode](#mirror-mode) replays acknowledged writes in order on each additional target. [Read splitting](#read-splitting) is optional. An [asynchronous checker](#compatibility-findings) records potential version differences.

## Docker Compose soak test

[Compose](compose.yaml) starts two PyMongo 3.7.2 clients, the adapter and a standalone MongoDB 4.0 primary. Both clients connect only to the adapter. The adapter replays acknowledged writes against the external MongoDB 8.0 target in your mounted configuration. **This writes and deletes real data on the target.** Use a dedicated, disposable Atlas cluster with an empty `mongo_adapter_soak` database, no other writers and an account limited to that database. Allow the adapter's outbound address and ensure the container can resolve SRV records and reach Atlas over TLS. Keep the default `100:0` split for this particular workload. Its assertions require immediate read-after-write visibility.

From a fresh checkout, create a private local configuration once.

```sh
mkdir -p -m 700 deploy/local
test -e deploy/local/adapter.yaml || install -m 644 deploy/adapter.example.yaml deploy/local/adapter.yaml
```

Replace `REPLACE_WITH_ATLAS_SRV_URI` in the second target's `uri` in `deploy/local/adapter.yaml`. Paste the Atlas SRV URI inside single quotes, with special characters in the credentials percent-encoded. The URI's default database does not redirect the workload. The commands select `mongo_adapter_soak.orders`.

```yaml
uri: 'mongodb+srv://USER:PASSWORD@CLUSTER.mongodb.net/?retryWrites=true&w=majority'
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

For a disposable local test, `python3 e2e/compose_smoke.py` supplies its own temporary 8.0 container and configuration, checks both HTTP endpoints on a random loopback port, restarts the workload and compares the two databases. This stack was tested on Linux amd64 with MongoDB 4.0.28 and 8.0.38 standalones. A separate isolated test used SRV and TXT records, required TLS with a temporary trusted CA and authenticated with SCRAM-SHA-256.

### Compare the stopped workload

The [read-only comparison tool](e2e/compare-soak/main.go) uses the two targets in the Compose example. It connects directly to both databases, checks the collection lists in `mongo_adapter_soak` and streams each collection in string `_id` order. It compares raw BSON, including field order and numeric types. Each cursor fetches up to `-batch-size` documents per batch. The tool reports missing, extra and changed documents separately and exits nonzero on any difference or incomplete read. Indexes, collection options and other databases are outside this check.

Stop both clients and wait for the mirror to drain as described above. Keep all writers stopped throughout the comparison. The two cursors do not share an atomic snapshot. Run from the repository root with the same Compose project and environment. The temporary container shares the adapter's network and mounts its configuration read-only.

```sh
(
  set -eu
  adapter=$(docker compose ps -q adapter)
  image=$(docker inspect -f '{{.Image}}' "$adapter")
  config=$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/etc/mongo-adapter.yaml"}}{{.Source}}{{end}}{{end}}' "$adapter")
  tmp=$(mktemp -d)
  trap 'rm -f "$tmp/compare-soak" && rmdir "$tmp"' EXIT
  CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') \
    go build -o "$tmp/compare-soak" ./e2e/compare-soak
  chmod 755 "$tmp/compare-soak"
  docker run --rm --read-only --network "container:$adapter" \
    --mount "type=bind,src=$config,dst=/etc/mongo-adapter.yaml,readonly" \
    --mount "type=bind,src=$tmp/compare-soak,dst=/compare-soak,readonly" \
    --entrypoint /compare-soak "$image" -batch-size 16
)
```

One live test used two PyMongo 3.7.2 clients at 2 TPS each, MongoDB 4.0.28 and Atlas 9.0.9 with all reads on the primary. After 46,258 verified writes, the comparison read three batches on each side and matched all 46 remaining orders. This run did not test sustained higher rates or multi-day operation.

## Target configuration

Run `./mongo-adapter -config=adapter.yaml`. Edit `targets` and restart to switch modes or adjust shares. For a single driver-backed target, use the following file.

```yaml
listen: '127.0.0.1:37017'
expose: '127.0.0.1:37017'
targets:
  - mode: parse
    uri: 'mongodb://127.0.0.1:47017/?directConnection=true'
    priority: 100
    read-percent: 100
```

To keep the existing primary connection and replay writes to a parsed target, use the following configuration. Only enable split reads on a [trusted listener](#read-splitting). Prepare matching data and indexes before starting.

```yaml
listen: '127.0.0.1:37017'
mirror-oplog: /var/lib/mongo-adapter/window-01
targets:
  - mode: forward
    uri: 'mongodb://127.0.0.1:27017'
    priority: 100
    read-percent: 70
  - mode: parse
    uri: 'mongodb://127.0.0.1:47017/?directConnection=true'
    priority: 50
    read-percent: 40
```

| Per-target key | Meaning |
| --- | --- |
| `mode` | Required. `forward` keeps the client's authenticated wire connection. `parse` translates commands with the target's driver and credentials. |
| `uri` | Required. Forwarding uses a plain host or [replica set seeds](#legacy-replica-set-source). Parsed targets use their own MongoDB URIs. Use separate deployments. |
| `priority` | Integer, default 0. Larger values come first. Ties keep YAML order. |
| `read-percent` | Integer 0–100, default 0. Requested percentage points of eligible initial reads. |

The first target after sorting is the primary. It can use either mode, including standalone forwarding without a journal. All subsequent targets must use `parse` because replay runs over independent driver connections. Each gets its own ordered copy of acknowledged writes, even with a zero read share. Only the primary determines the write response. Priority does not enable automatic promotion.

Allocate reads in priority order, capping each share at the remaining percentage. **70 and 40 become 70 and 30.** With three targets, 50, 35 and 30 become 50, 35 and 15. The primary takes any unallocated remainder. Omitting all shares sends all reads to the primary. To send all eligible reads to mirrors, set the primary share to 0 and request at least 100 in total on the remaining targets.

Existing flat YAML and CLI settings still work. `uri` alone selects one parsed target. Adding `mirror-uri` selects a forwarded primary and one parsed mirror, with the original `read-split` syntax. Choose either `targets` or these flat routing settings in a given invocation. Mixing them, including via flags, fails startup. Other settings such as `listen`, `plugins`, `mirror-oplog` and `mirror-timeout` stay at the top level. Explicit flags override these settings.

## Configuration and HTTP monitoring

`-config=PATH` reads one YAML mapping. See the [Compose example](deploy/adapter.example.yaml) for a two-target setup with all reads on the primary. To run the image independently, build it with `docker build -t mongo-adapter .`, mount the file at `/etc/mongo-adapter.yaml` and pass `-config=/etc/mongo-adapter.yaml`. Mount durable storage at `/var/lib/mongo-adapter` for mirror mode.

`-http-listen=127.0.0.1:8080` enables a separate, unauthenticated HTTP listener in either mode. It defaults to off outside Compose. Keep it private. Responses contain no URIs, credentials or request bodies.

| Endpoint | Result |
| --- | --- |
| `GET /health` | HTTP 200 once the listener has started and the configured databases pass their latest ping. HTTP 503 during startup, a failed ping, a mirror gap or shutdown. Check `primary_ok`, `target_ok` (mirror mode) and `gap`. |
| `GET /status` | HTTP 200 even when unhealthy. Includes health, `uptime_seconds`, `traffic` and `targets` in priority order. Each entry shows `primary`, `mode`, `priority`, `read_percent`, `effective_read_percent`, `ok` and its own `mirror` statistics when applicable. |
| `GET /compatibility` | Mirror mode only. In-memory risk findings, ordered by descending hit count. Includes database and collection names. |

Probes run in the background every five seconds with a three-second timeout. A ping does not establish write permissions or data agreement. `traffic.tps`, `avg_ms` and `max_ms` describe the last complete second. Request, success, failure and successful CRUD counts accumulate for the process lifetime. Mirror mode observes routed reads and captured writes. HTTP snapshots work independently of log plugins.

With exactly one mirror, the original top-level `mirror` field remains available. With multiple mirrors, use `targets[i].mirror`. Health requires every target to pass. Any stopped mirror sets `gap`. With multiple mirrors, `target_index` in logs and `target` in `/compatibility` refer to the same zero-based position in `/status.targets` (primary at 0). All times below are milliseconds.

| Field | Meaning |
| --- | --- |
| `seq`, `applied`, `checkpoint` | Last operation admitted, completed in memory and durably retired, respectively. Skipped operations also advance progress. |
| `pending`, `bytes`, `unflushed` | Operations held until checkpoint, retained byte budget and journal records awaiting commit. A request and its reply contribute two records. Progress alone can be dirty when `unflushed=0`. |
| `sync_lag_ms` | Age of the oldest acknowledged write still awaiting verified target replay. Zero when caught up. Increases even while the target is stuck. |
| `last_sync_ms`, `max_sync_ms` | Most recent and longest completed write since startup from receipt of the legacy acknowledgement through the successful target response and verification. Includes queueing, transport and retries. Excludes storage checkpoint time. |
| `sync_threshold_ms`, `sync_warning`, `slow_writes` | The goal is 1,000 ms. A nonempty warning identifies an outstanding or last completed write over the goal. The count of completed writes over the goal accumulates until restart. The warning alone does not fail health or alter routing. |
| `lag_ms` | Historical recheck delay estimate before replay, including the optional `-mirror-lag` floor. Use the two sync metrics above for write latency. |
| `reads` | Configured `target_percent`, `compare` mode, initial `legacy` and `target` reads, `target_while_pending`, stopped-window `fallback` and target `errors`. |
| `compatibility` | Background checker counts. See [compatibility findings](#compatibility-findings). |

After a crash, `seq` can fall back to the last committed sequence. Check `gap` and `stop` even when lag is zero. A stopped target can no longer converge. The primary relay remains available.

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
| `-uri` | Required without `targets` | Upstream MongoDB URI |
| `-listen` | `0.0.0.0:27017` | TCP bind address |
| `-expose` | `127.0.0.1:27017` | Address clients receive during discovery |
| `-loglevel` | `INFO` | `DEBUG`, `INFO`, `WARN`, `ERROR` |
| `-plugins` | Off | `status`, `tps`, or `status,tps` |
| `-relay-idle-wake` | 0s | Optional local event loop wake interval in either mode, off by default |

Metrics log at INFO once per active second. `status` reports request count, success rate and latency. `tps` counts successful `find`, `insert`, `update` and `delete` commands.

### Single-target concurrency

Use a single `parse` target or `-uri` alone for driver-based translation. The gnet loop frames input and runs completion hooks. Each client has its own worker for BSON processing, driver calls and legacy cursor state. A slow query or an exhaust cursor on one socket allows other sockets to keep running. Commands on the **same socket** execute in order, including pipelined writes followed by `getLastError`. Use separate client connections for parallel queries. The target's driver pool and server capacity still limit concurrency. A URI with `maxPoolSize=1` allows only one checked-out connection per server.

A client disconnect cancels a blocked query and releases its driver pool slot. An admitted write with no reply can finish after a disconnect. Shutdown cancels outstanding work and waits for worker cleanup before disconnecting the driver. A connection with more than two maximum-size messages of unread input (96,000,000 bytes) is closed to bound pipelined data. On Unix the worker uses one additional file descriptor per client for replies. If the descriptor cannot be duplicated, the event loop handles output. Allow for both client and driver descriptors when sizing the process limit.

For most commands the adapter preserves ordered BSON directly, removes client session and top-level `$` fields, and embeds document sequences as arrays for the driver. The driver still selects the server, authenticates and supplies its own session. Handshakes, legacy queries and special BSON cases use the typed decoder. The optional `-relay-idle-wake=250us` setting spends additional idle CPU to lower first-request latency on established connections. It sends no MongoDB probes.

## Mirror mode

Use a trusted, private listener and an **isolated, disposable target**. Prepare the target with matching data, indexes, collation and validators. Initial copies and catch-up synchronization belong to external tools such as MongoShake. Verify the tool's version and topology support separately. Stop the external writer at handover and keep all relevant writers on this route. Keep other applications, triggers and downstream side effects off the target. Use a separate target identity with only the permissions needed for the selected data. Keep all deployments distinct, including through aliases.

```sh
go build -o mongo-adapter .
./mongo-adapter -listen=127.0.0.1:37017 \
  -uri='mongodb://127.0.0.1:27017' \
  -mirror-uri='mongodb://127.0.0.1:47017/?directConnection=true' \
  -mirror-oplog=/var/lib/mongo-adapter/window-01
```

With a `forward` primary, each client gets a dedicated plain TCP connection to the legacy primary. Clients authenticate directly on this socket. Omit credentials, database names and TLS options from the source URI. Legacy traffic retains its original wire frames except for discovery rewriting and mixed cursor cleanup. The target uses Go Driver v2.11.0, its own identity and sessions. Target replies preserve the request's `responseTo` and omit target clocks.

For a fixed address, use one source host and port, optionally followed by `/?directConnection=true`. Connect the application to `mongodb://127.0.0.1:37017/?directConnection=true&retryWrites=false`. This mode leaves all handshakes unchanged and ignores `-expose`. Use the replica set configuration below to follow elections.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-mirror-uri` | Off | Enable ordered write replay to a separate target |
| `-read-split` | `100:0` | Legacy and target percentages, two integers totaling 100 |
| `-mirror-compare-reads` | false | Opt into the historical read comparison workflow. Requires `100:0`. |
| `-relay-idle-wake` | 0s | Optional local event loop wake interval for idle clients, off by default |
| `-mirror-oplog` | `.mongo-adapter` | Private, durable directory for a single source, target and verification window |
| `-mirror-queue` | 4096 | Maximum outstanding operations across sockets, including requests awaiting primary replies |
| `-mirror-bytes` | 134217728 | Budget in bytes for owned request and reply frames plus retained cursor data |
| `-mirror-flush-interval` | 10ms | Collection time from the first record in a batch |
| `-mirror-flush-records` | 64 | Flush when this many request or reply records are buffered |
| `-mirror-flush-bytes` | 1048576 | Flush when buffered records reach this many bytes |
| `-mirror-lag` | 0s | Minimum estimated lag for the second read |
| `-mirror-timeout` | 10s | Per-attempt SDK timeout |
| `-mirror-retries` | 2 | Extra attempts for read failures and writes known to have failed before dispatch |

### Read splitting

Use [per-target percentages](#target-configuration) in a `targets` list. For the legacy two-URI format, set `-read-split=30:70` on the CLI or `read-split: '30:70'` in YAML. A quoted space-separated pair such as `'30 70'` also works. Restart with the same journal to change the split. Only mirror mode can split reads.

| Legacy / Target | Behavior for eligible reads |
| --- | --- |
| `100:0` | Default. All reads go to legacy. No read replay. |
| `50:50` | Half go to each server. |
| `30:70` | Three of every ten go to legacy, seven to target. |
| `0:100` | All go to target. Handshakes, authentication and writes stay on legacy. |

**Access control.** Enabling target reads makes the permissions of each selected mirror's shared account available to every client with network access to the listener. Source-side authentication and per-user permissions do not protect target reads. Use only on a private, trusted, single-tenant listener with a narrowly scoped target account. Leave target reads off for clients with different privileges.

Weighted round robin applies across connections to initial `find`, `count`, `distinct` and supported finite read-only `aggregate` requests. Each gets one destination and one reply. Target reads use the driver pool independently of ordered write replay. The relay serializes commands per socket in split mode. It still needs legacy connectivity at `0:100`. A slow read on one socket can proceed concurrently with reads on other sockets, subject to pool capacity.

**Eventual consistency.** Target reads keep their share during replay lag, even immediately after a write. A stale result is possible. A target error is returned to the client without sending the query again. When a mirror stops with `gap=true`, its share of new reads goes to the primary. Healthy mirrors keep their shares. Reserved databases, system collections, transactions, causal or snapshot reads, streaming requests and unsupported pipelines stay on legacy. Keep compression disabled.

Cursor operations stay with the originating deployment, including across pooled client sockets. The adapter maps target cursors to random IDs, checks the namespace and session, and splits mixed `killCursors` lists. It retains up to 256 live cursors per mirror and expires idle entries after five minutes. These client cursors do not survive restart. Continuations do not consume split slots.

### Compatibility findings

The [built-in rules](mirror/rules.go) run on a separate queue for supported application reads and write selectors, including reads routed to either side. Findings are advisory. The checker issues no database commands, changes no queries and never stops replay. It uses the legacy handshake and target driver monitor to identify [wire version boundaries](https://github.com/mongodb/specifications/blob/master/source/wireversion-featurelist/wireversion-featurelist.md). When either version is unknown it checks all rules conservatively. A hit identifies a potential semantic difference. Confirm it against your data.

| Change | Rule IDs | Review |
| --- | --- | --- |
| [4.4 projection restrictions](https://www.mongodb.com/docs/manual/reference/limits/#projection-restrictions) | `projection_path_collision`, `projection_field_restrictions` | Parent/child projections, field names and positional projection operators |
| [6.1 regex engine](https://www.mongodb.com/docs/manual/reference/operator/query/regex/#pcre-versus-javascript) | `regex_engine_pcre2` | Query regular expressions that merit testing with PCRE2 |
| [8.0 null matching](https://www.mongodb.com/docs/manual/release-notes/8.0-compatibility/) | `null_matches_undefined`, `lookup_null_undefined` | Null equality, `$eq`, `$in` and field-based `$lookup` joins where BSON undefined could matter |

For example, inspect `curl -s http://127.0.0.1:8080/compatibility`. The cache groups by rule, command, database and collection. Each entry has `changed_in`, `count`, `first_seen` and `last_seen`. Request bodies, literal values and credentials are excluded from findings. The checker merges hits in memory, then writes changed groups in a dedicated bbolt bucket in `oplog.db` every second, at 128 new hits or on shutdown. Restarting with the same file restores counts and timestamps. A crash can lose unflushed hits.

The queue holds at most 1,024 jobs and 8 MiB of frames. The cache holds 4,096 groups. `mirror.compatibility.hits` and `findings` reflect the restored totals. `scanned`, `skipped`, `dropped`, `unflushed` and `flush_errors` are process-local. Overload drops checks or new groups and increments `dropped`. Extend the rule table with the documented version boundary, predicate, source link and positive and negative tests. No MongoDB change stream or server oplog access is required.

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

For a parsed primary, socket workers serialize mirrored writes across clients while reads can proceed concurrently. A driver error without a confirmed primary reply stops replay of an ambiguous write. With a forwarded primary, admission runs on the relay loop as described below. Each mirror has its own queue, byte budget, worker, journal, checker and checkpoint. Size memory and disk for the sum of these per-mirror resources.

The first journal is `mirror-oplog/oplog.db`. Additional journals live in `mirror-2/oplog.db`, `mirror-3/oplog.db` and so on under that directory, assigned by sorted URI. Keep the entire directory together. Reordering mirrors or changing read percentages preserves their identities. Switching between the legacy two-URI format and its equivalent target list preserves the original journal. Changing the primary, its mode or the mirror set requires realigning the data and opening a fresh window. If any writes occurred while a mirror was absent, realign it before enabling it again.


1. One gnet loop handles both directions across sockets. On a ready legacy connection it forwards the frame before capturing it in memory. The loop assigns a monotonic 64-bit `seq` to replayable operations and matches replies by socket and `responseTo`. Ordinary reads bypass the journal unless explicitly comparing results.
2. Acknowledged CRUD writes across sockets reach the primary one at a time. Only the preceding write's matching primary acknowledgement releases the next one during normal operation. Reads can overlap writes. When dialing or waiting for a preceding write, the relay queues the frame in socket order and shares its owned copy with the journal.
3. A single target worker takes the next acknowledged operation from memory immediately. A missing earlier reply blocks later writes. The replay worker updates `applied` in memory. Live forwarding, replay dispatch, retries and completion do not wait for disk. Only recovery of older entries reads them from the journal.
4. A background writer commits journal frames, completed progress and partial comparison cursor state to bbolt. The first pending change starts the timer. Flush defaults are 10 ms, 64 records or roughly 1 MiB, whichever comes first. A frame remains whole. Later requests never extend the timer. Completion after the corresponding frames have flushed can generate a progress-only batch. `checkpoint` advances only after successful commit.
5. The writer caps the batch thresholds at twice `-mirror-queue` and at `-mirror-bytes`. Budgets cover replay and outstanding durability work. Sustained storage or target stalls can exhaust those budgets and stop the mirror while legacy traffic continues.

On **graceful shutdown** the writer flushes the final partial batch. Restart with the **same mounted directory**, source configuration and target URI. Pending acknowledged operations and cursor state resume in order. Completed writes stay retired. A read without a primary reply is abandoned. Unanswered writes, potentially mutating aggregates without a reply and interrupted target writes stop replay to avoid repeating mutations such as `$inc`.

**Both client acknowledgement and target execution can precede journal durability.** Before accepting traffic or replaying anything, the adapter synchronously records a crash marker and reserves the entire remaining sequence range for dispatch. The reservation remains in force through retries and every batch. Only a clean shutdown with the final checkpoint verified on disk can release it. A crash can lose buffered operations or progress. On an unclean restart, replay stops with `gap=true` and `stop=unclean_shutdown` unless a more specific reason is known. Even an empty log cannot exclude an already executed mutation. [Realign the target and open a new verification window](#when-the-target-stops) before resuming replay.

The open-source process is replaceable. Its durable state lives in one exclusively owned volume. Provision the directory before use and verify the mount on every start. An empty directory starts a new sequence at 1. The default relative path depends on the working directory. The private `oplog.db` file contains **unencrypted business requests, responses and cursor data**. Protect the directory even after records are retired. Authentication exchanges are excluded and the deployment identity is stored as a digest. A different target URI, including changed credentials, fails the identity check. A locked, unreadable or invalid log prevents startup. There is no memory-only fallback.

### Recheck and limited repair

When `-mirror-compare-reads` detects a read mismatch, the worker waits **max(measured lag, configured lag) + 1 second** and repeats the same query once on the target against the saved primary result. Measured lag runs from receipt of the primary reply to the start of verification. Later target operations stay queued through the recheck, retries and repair. Transport retries use delays of 1, 2, 4 and then 8 seconds, capped at 8 seconds. Writes are eligible for transport retries only when the driver confirms they never started.

The worker logs the sequence, command, difference, target error code and any rule attempted. A repair changes only the target command. It must match the original primary result on the next comparison.

| Known difference | Automatic action |
| --- | --- |
| [MongoDB 8.0 null equality and BSON undefined](https://www.mongodb.com/docs/manual/reference/bson-types/migrate-undefined/) | After a second mismatch on a simple `find`, `count`, `distinct` or initial `$match`, include BSON undefined in direct null, `$eq: null` or `$in` predicates containing null. |
| Same change, single missed write | For `update`, `delete` or `findAndModify`, require one primary match, a definitive zero target matches and a selector with one explicit supported `_id` and one direct null field. Retry once with that ID and the BSON undefined type. Exclude multi-writes, upserts, write errors, collation and array filters. |
| [Parent and child projection conflict](https://www.mongodb.com/docs/manual/reference/limits/) | On target error 31249 or 31250 for a primary-accepted `find`, keep the later of two simple parent/child inclusion paths. Preserve an optional `_id` selector. |

### When the target stops

An unresolved discrepancy, failed correction, exhausted retry, uncertain mutation, unsafe capture gap or queue limit sets `gap=true` and disconnects the target. The primary and other mirrors continue. The adapter persists the stop reason and retains committed, unprocessed records. No timer or normal restart reopens this window. If a storage failure also prevents recording the stop marker, quarantine the volume before restarting.

1. Read `[MIRROR]` logs for the affected sequence and reason. Retain the old oplog for investigation and correct the cause.
2. Quiesce writers for handover. Rebuild or realign the isolated target externally, including changes made while the target was disconnected. Stop external synchronization at the agreed boundary.
3. Start the adapter with a **new, empty** `-mirror-oplog` directory and resume application traffic. Never replay the old backlog onto the freshly synchronized target.

### Verification scope

- Replay acknowledged `insert`, `update`, `delete` and `findAndModify` writes. Optional read comparison adds `find`, `count`, `distinct` and selected finite read-only `aggregate` pipelines. Large document sequences are split for the SDK, preserving ordered stop behavior and original operation indexes. Compare write counts, modification counts, upsert IDs, returned values, error indexes and codes.
- With read comparison enabled, join primary cursor batches across sockets before executing the full query on the target. The SDK manages target cursor IDs and batches independently. Compare BSON types, values, document field order and multiplicity. Compare result order for sorts containing `_id`. Skip unstable pages. A cursor interrupted by a relevant write, missing batch, kill, expiry or budget limit cannot count as a match. The worker retains up to 256 open scans, expires idle scans after five minutes and limits a collected result to 32 MiB including per-document overhead.
- Forward other traffic unchanged to the primary. Control commands, source rejections and unsupported reads can be skipped. Unobservable frames, compressed traffic, unacknowledged mutations, recognized DDL, transaction or retryable-write mutations and write pipelines such as `$out` or `$merge` can stop replay. Disable compression and retryable writes throughout the verification window.
- Every five seconds while active, `[MIRROR]` reports `seq`, `checkpoint`, `pending`, `unflushed`, retained bytes and the last verification lag. `matched` means first-pass agreement, `recovered` means agreement on recheck and `repaired` means a correction verified against the primary reply. The original mismatch remains counted in `different` or `suspect`. `drift` flags persistent differences on observed full-document point reads. Check `gap`, `stop`, `skipped`, `dropped`, `failed` and `uncertain` separately. Outcome counters restart with the process.
- The adapter oplog covers captured traffic only. There is no MongoDB oplog tailing, full-database consistency scan, automatic data replacement, atomic cross-cluster commit or promotion of the shadow. Concurrent reads can observe different snapshots. A match does not prove an application driver can connect directly to 8.0.

The [multi-target tests](network/targets_test.go) use simulated loopback servers for both primary modes, multiple mirrors, stopped-target fallback and cursor ownership. The [live Compose test](#compare-the-stopped-workload) covered one forwarded primary and one parsed mirror. Deployments with multiple live mirrors remain unverified. See [historical four-version acceptance results](e2e/MIRROR.md). To repeat the disposable standalone matrix, run the following command on Unix with Docker.

```sh
go test -tags=e2e -race -count=1 -timeout=10m -v -run '^TestMirror(Matrix|Restart)$' ./network
```

### Relay performance

The [sync test](network/sync_latency_test.go) sends 40 acknowledged inserts over one second to private loopback mocks using a real temporary journal. Run `go test -tags=e2e -run '^TestSyncLatency$' -count=3 -v ./network`. It checks write order and reports the last and maximum completed sync times and number of writes over one second. The result depends on network, target capacity and workload. A one-second alert threshold cannot guarantee live replication speed.

The historical [latency test](network/relay_latency_test.go) with read comparison enabled alternates direct and relayed requests to the same simulated two-member legacy replica set over loopback TCP. It measures a client write through receipt of the complete reply on warmed connections, with only one client command outstanding. Each sample subtracts the direct round trip from the relayed round trip. The target uses the driver mock through a separate loopback adapter. The journal uses a real temporary bbolt file. Each `insert` contains seven small documents.

In isolated mode the test waits for all replay checkpoints between samples, outside the timed interval. Continuous mode sends the next pair immediately and checks replay after each group. The following numbers are medians of three runs of 40 pairs per row on macOS amd64 with Go 1.27.4. All 960 relayed CRUD commands matched. A single isolated run on the synchronous version at `33255d6` measured added P50 of 86.25 ms for `count` and 86.64 ms for `insert`.

| Request pattern | Command | Default added P50 / P95 | With `-relay-idle-wake=250us` added P50 / P95 |
| --- | --- | ---: | ---: |
| Isolated | `count` | 133 / 225 µs | 40 / 63 µs |
| Isolated | `insert` | 116 / 226 µs | 44 / 96 µs |
| Continuous | `count` | 28 / 42 µs | 28 / 65 µs |
| Continuous | `insert` | 30 / 90 µs | 32 / 59 µs |

The optional `-relay-idle-wake=250us` setting periodically wakes the local gnet loop. A single ticker serves all clients, skips intervals with traffic, and stops when the last client disconnects. It sends no MongoDB probes. On this host the [idle CPU test](network/relay_idle_cpu_test.go) measured **18.46% of one CPU core** at 250 µs versus 0.05% with the default disabled, using the median of three three-second samples with one idle client. Leave the setting off unless the reduction in latency justifies that cost.

The tests do not establish a 50 µs upper bound or predict performance on a live replica set. Replay throughput still depends on storage and target latency. Monitor `pending` and `lag_ms` under sustained load.

Run the TCP tests without the race detector for timings. These commands require no Docker or existing databases. The last benchmark times the background writer through the final commit in each burst, excluding replay checkpoints. A burst of 32 request/reply pairs took one journal commit in this run.

```sh
go test -tags=e2e -count=3 -v -run '^TestRelay(IdleWake)?Latency$' ./network
go test -tags=e2e -count=3 -v -run '^TestRelayIdleCPU$' ./network  # macOS and Linux
go test ./network -run '^$' -bench '^BenchmarkRelayPing$' -benchmem -benchtime=300ms
go test ./mirror -run '^$' -bench '^BenchmarkRecordLoop$' -benchmem -benchtime=10x
```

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
