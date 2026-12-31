# mongo-adapter

English · [简体中文](README.zh-CN.md)

mongo-adapter forwards read and write requests from your application to a MongoDB database. It can help older applications work with newer versions of MongoDB and let you keep the same connection address when you move the database to a new server.

## Use cases

If any one of the following problems sounds familiar, consider the approach in that section.

### Third-party and older drivers

- **The connection succeeds, but queries fail.** [Skynet](https://github.com/cloudwu/skynet) has its own [MongoDB driver written in C and Lua](https://github.com/cloudwu/skynet/discussions/1619). Older Skynet releases, the unmaintained [mgo](https://github.com/go-mgo/mgo) and some older official drivers can use [query protocols that newer MongoDB servers reject](https://www.mongodb.com/docs/manual/legacy-opcodes/).
- **The application can't connect to the cloud.** [Atlas](https://www.mongodb.com/docs/atlas/driver-connection/), MongoDB's managed cloud database service, requires TLS encryption. Older Skynet MongoDB drivers lack built-in TLS, and mgo needs a [custom connection function](https://pkg.go.dev/gopkg.in/mgo.v2#DialInfo) for TLS.
- **TLS support can fall behind.** To benefit from the security features of [newer versions such as TLS 1.3](https://www.mongodb.com/docs/atlas/reference/faq/security/), each older application may need an updated driver, runtime or encryption library.
- **Recovery after an election takes time.** Older official drivers may take longer to [detect a new primary](https://www.mongodb.com/community/forums/t/mongodb-node-js-driver-3-6-0-released/7366). Support for [automatically retrying reads and writes](https://pymongo.readthedocs.io/en/3.12.3/changelog.html#changes-in-version-3-9-0) also varies by version.
- **Requests queue up or time out after maintenance.** When a pool runs out of available connections, slow reconnection can prolong an outage. Some [older drivers](https://pymongo.readthedocs.io/en/4.0/changelog.html) lack [`maxConnecting`](https://www.mongodb.com/docs/manual/administration/connection-pool-overview/), which controls how many connections a pool can open at once.
- **Pool settings vary by driver.** For example, the [current C++ driver documentation](https://www.mongodb.com/docs/languages/cpp/cpp-driver/current/connect/connection-pools/) omits `maxIdleTimeMS`, the limit on how long a connection can sit idle.

**Keep the existing driver and let the adapter translate requests**

Applications can connect directly to mongo-adapter using a standard MongoDB connection string (URI). For [compatible applications](#compatibility), changing the host and port is usually enough. **No code changes or driver upgrades are needed.** The adapter translates these legacy requests and lets you configure TLS and the database connection pool independently.

![Same-host example. An older application sends a query to the adapter, which translates it and connects to a newer MongoDB server over TLS.](architecture/use-cases/driver-compatibility.svg)

The diagram shows the adapter on the same machine as the application. You can also run it on a separate server and [protect the connection between the application and the adapter](#legacy-drivers-and-tls).

### Version upgrades and database migrations

- **Changing the production database feels too risky.** When several applications share a database, an upgrade or migration can disrupt all of them. If something goes wrong, can you roll back quickly without losing recent writes?
- **Which code needs to change?** Release notes describe what changed, but tracking down the affected applications and queries can take time.
- **A query still runs but returns different results.** Starting in [MongoDB 8.0](https://www.mongodb.com/docs/manual/release-notes/8.0-compatibility/), equality checks for `null` no longer match legacy `undefined` values. The same report can now count fewer orders.
- **The migration needs zero downtime.** Orders keep arriving while the data is being copied. The new database must receive the last order, and applications need to keep running without a coordinated restart.

**How can you migrate without the adapter?**

1. **Offline dump and restore.** Pause writes, move the data with [`mongodump` and `mongorestore`](https://www.mongodb.com/docs/atlas/architecture/current/migration/), then verify the new database before resuming writes. The pause covers the entire operation, which can make this impractical for large datasets with short maintenance windows.
2. **Replication alone.** This is a common first choice when a brief write pause is acceptable. A tool such as [MongoShake](https://github.com/alibaba/MongoShake) copies existing data and replicates changes while the old database stays online. At cutover, [pause writes and verify catch-up](https://www.mongodb.com/docs/mongosync/current/reference/cutover-process/) before redirecting applications. This makes downtime easier to control.
3. **Application dual writes plus a backfill.** Change the application to write new data to both databases while a tool copies historical data. This can allow a [migration without downtime](https://stripe.com/blog/online-migrations), but keeping both copies consistent takes care. If an order reaches only one database, for example, the application must complete the missing write without creating a duplicate on retry.

![Write availability during migration. Offline dump and restore pauses writes throughout. Replication alone pauses writes at cutover. Dual writes with a backfill can keep writes available throughout.](architecture/use-cases/migration-options.svg)

**Every MongoDB version upgrade requires compatibility checks, with or without the adapter.** Confirm that the driver and migration tool support both versions. Run the same requests against matching data and compare query results, write behavior and error handling.

- **Without the adapter**, you typically compare MongoDB release notes against request logs and application code to find affected operations. To try a small share of real queries on the new database before switching writes, you need to manage both steps in the application or your existing routing layer.
- **With the adapter**, use [`GET /compatibility`](#safety-scan) to identify databases, collections and commands that a version change might affect, then review the corresponding application code. Once the new database catches up, try a small share of real queries there. If the results look right, [switch writes online](#live-writer-change). Applications keep the same address throughout the trial and cutover.

**Migrate in stages with the adapter and rehearse rollback for each step**

mongo-adapter can connect to several MongoDB deployments, called targets. **Only one target receives application writes at a time. Any other target can serve a share of reads.** During a migration, use an external tool such as [MongoShake](https://github.com/alibaba/MongoShake) to synchronize the data. Keep reads and writes on the old database as you move applications to the adapter in batches.

If initial replication stalls, the old database keeps serving traffic. If a batch of applications has trouble connecting through the adapter, restore their direct connections. If trial reads fail, route all new queries back to the old database. **Once the new database accepts writes, use reverse replication to bring the old one up to date and verify its data before switching back.**

Check replication progress and key business records at every stage, including cutover and rollback, to help keep services available and bring both databases into agreement.

![The application keeps the same address while an external tool copies data. The adapter sends writes to the old database before cutover and the new one afterward.](architecture/use-cases/migration.svg)

![02B. In this 100 ms example on one adapter, the old write finishes at 60 ms. A write arriving at 30 ms waits about 70 ms before going to the new writer.](architecture/use-cases/cutover.svg)

Figure 02B shows the default 100 ms [switch window](#what-happens-to-a-write-during-the-switch) for a single adapter. You can adjust it with `switch-delay`. Check your replication tool separately to confirm that the new database has caught up.

<details>
<summary>Show the six illustrated migration steps (step 6 is optional)</summary>

**Step 1. Synchronize the databases**

![An external tool copies existing data and streams changes from the active database to the new database and an optional reporting copy.](architecture/use-cases/migration-1-sync.svg)

Use [MongoShake](https://github.com/alibaba/MongoShake) or another tool that supports change data capture (CDC) to copy existing data and continuously replicate inserts, updates and deletes. Check data, indexes and progress separately for each target. Keep all application reads and writes on the old database.

**The reporting database in the diagram is optional.** You can skip a separate deployment if your replication tool has a built-in reporting database or works without one. Configuring and maintaining it is outside the scope of mongo-adapter.

**Step 2. Move applications to the adapter in batches**

![Application A reaches the old database through the adapter while application B still connects directly.](architecture/use-cases/migration-2-connect.svg)

Start before or after replication catches up. In the [example configuration](#target-configuration), `legacy` is the old database. Set `write-target` to `legacy` and every other target's `read-percent` to `0`. Change connection strings one group at a time. If a group runs into trouble, restore its direct connection to the old database.

If you want to test the adapter before enabling command translation in `parse` mode, use `forward` with a compatible source. It forwards application messages unchanged. Compare error rates, latency and business results against direct connections. If a write times out, check whether it succeeded before retrying.

**Step 3. Check version differences and try real reads**

![In this two-target example, the old database serves all writes and 95% of eligible queries. The new one serves 5% of eligible queries.](architecture/use-cases/migration-3-reads.svg)

`GET /compatibility` flags changes in MongoDB behavior across releases. The same query can return different results even when you connect directly to the new database. Find the relevant code, check the expected results on both versions and adjust the application's queries or processing logic as needed.

After catch-up, you can set `read-percent` on `upgraded` to `5` and call [`POST /reload`](#configuration-reload) to send it 5% of eligible queries. **5% is just a suggested starting point.** Raise or lower the share as often as needed based on business requirements, latency and error rates. Call `POST /reload` after each change to apply it.

Read-only queries leave data unchanged but can return stale results. If problems appear, reset the share to `0` and reload. The old database now serves 100% of new queries. Existing cursors continue on their original targets.

**Step 4. Keep CDC running while switching writes**

![Applications stay connected to mongo-adapter. It holds new writes, drains old writes and rechecks the new primary. It switches writers only if checks pass. External CDC continues.](architecture/use-cases/migration-4-switch.svg)

**The application keeps the same address while mongo-adapter switches the writer.** During a normal switch window, the adapter holds incoming writes, waits for writes already sent to the old database to finish and rechecks the new primary. If the checks pass, it directs subsequent writes to the new database when the window closes. Otherwise, it keeps the old writer.

Each adapter can hold only the requests it receives. Once the full copy is complete, replication can keep up and compatibility issues are resolved, follow the [cutover checklist](#live-writer-change). Hold incoming writes across all entry points and block bypass writers. Use the replication tool to confirm that the last write to the old database has reached the new one.

**Keep CDC running from old to new throughout the switch.** Set `write-target` to the new database's target name, set `read-percent` to `0` for every target and call `POST /reload`. New reads and writes will switch to the new database together. Check `GET /status` on each adapter. Once all instances point to the new writer, change the replication direction in your synchronization tool.

**Step 5. Reverse replication, validate and prepare for rollback**

![Applications use the new writer. Reverse CDC keeps the old database up to date so it can be verified before rollback.](architecture/use-cases/migration-5-rollback.svg)

Verify the data, coordinate stopping the old-to-new stream and record the new database's position before it receives application writes. Start reverse CDC from that position. Once you confirm that it will capture every new write, release traffic. Check key records such as orders, error rates and latency.

To roll back, hold incoming writes again and drain writes on the new database. Confirm that the old database has caught up and verify its data. Set `write-target` back to `legacy`, call `POST /reload` and verify every adapter. Stop reverse CDC before resuming writes.

**Step 6 (optional). Connect directly to the new database in batches and retire the adapter**

![App A connects directly to the new database while App B still reaches it through the adapter. Once all applications connect directly and old connections drain, stop the adapter.](architecture/use-cases/migration-6-direct.svg)

Once the new database passes validation in step 5, you can keep using the adapter or move applications to direct connections at any time. As in step 2, change MongoDB connection strings (URIs) in batches. This time, replace the adapter address with the new database address.

First check that each application's driver, TLS settings and credentials support direct access. Test reads and writes after each batch. If anything goes wrong, point just that batch back to the adapter. **You can shut down the adapter once all applications connect directly, old connections have closed and outstanding requests have finished.**

Direct connections do not follow writer changes made through `POST /reload`. If you need to switch back to the old database, include those applications in the rollback procedure in step 5.

</details>

**Can I bypass the adapter if it fails at any stage?** Yes. At any step, you can point the application's MongoDB connection string (URI) directly at the current production database. **Connect to the old database** from step 1 until the switch takes effect in step 4. **Connect to the new database** from then on, including steps 5 and 6.

### Read scaling and disaster recovery drills

- **Analytics span clouds or regions.** Adding [secondary nodes to serve reads](https://www.mongodb.com/docs/manual/core/read-preference/) often suffices. If the primary database runs on AWS and analysts run reports on Alibaba Cloud or in another region, they may need a separate copy close to them.
- **Can you restore the backup?** How recent is the recovered data? Can the application still read and write it?
- **Do the results match the primary?** For example, does the same order have the same amount and status on both sides?

**Let the adapter route some queries to a read target or standby**

Once external replication catches up, use mongo-adapter to [split reads by percentage](#read-splitting). Start with a small share of real queries and check latency and error rates before increasing it. Writes and transactions stay on the writer.

**Choose a read target in the connection string (planned).** Applications connected to the same adapter instance currently share the same read percentages. We plan to let each application select a read target in its MongoDB connection string (URI). For example, a reporting app could query an analytics database, while an app running on Alibaba Cloud could use a read target in the same cloud.

![Reads currently follow configured percentages. Planned URI selection would route reports to an analytics database and Alibaba Cloud applications to a reader in that cloud. Cross-target comparison is also planned.](architecture/use-cases/read-routing.svg)

Each query goes to one database. During a drill, also restore a backup in an isolated environment, check the recovery point and test reads and writes with the application's permissions. Separately compare both databases at the same point in time.

## FAQ

**Why use an adapter?** A team maintaining several applications can implement protocol translation, database TLS and routing once. Reusing that work can save engineering days when upgrading each driver would require separate code changes and releases. Budget for the extra network hop, operating the proxy and testing each workload.

**Does adding the adapter affect performance?** Yes. When a database operation takes tens of milliseconds, the adapter typically adds only a small fraction of that time. For very fast queries or an adapter on a separate host, compare direct and proxied requests as shown in the [performance tests](#performance-tests).

**How do I change the application's connection string?** For example, change `mongodb://db.example.com:27017/shop` to `mongodb://adapter.example.com:37017/shop`. The database name stays `shop`. If the original address already points to the adapter and the login method and connection options are compatible, you can keep the application configuration unchanged.

**[Which mode should I use?](#compatibility)** Start with `parse` for normal operation. If you want to measure the effect of introducing the proxy before translating commands, use `forward` with a compatible source. It relays business frames over dedicated TCP sockets. Protect remote traffic with an external encrypted tunnel. You can [switch to a parsed destination](#live-writer-change) from either mode.

**Does the adapter guarantee zero downtime?** It offers a limited guarantee. The adapter can switch writers online while applications keep the same connection address. New writes may [briefly wait](#what-happens-to-a-write-during-the-switch) and [active transactions can be interrupted](#transactions-during-a-writer-change). To keep the application online, coordinate all writers, verify that the old database has stopped accepting writes and the new one has caught up, and rehearse timeouts and recovery.

**If the standby serves reads, can it take over?** You still need to check replication progress, write permissions and capacity under a realistic workload. The adapter never promotes a standby automatically.

**Do I still need to test?** Yes. Any tool, including this adapter, can have bugs. See [testing](#testing) for coverage, environments and limitations. Rehearse your actual commands, permissions, TLS, peak load, timeouts, cutover and recovery in an isolated environment before rollout.

## Compatibility

Use **`parse`** when a legacy driver needs translation or the database requires TLS. Use **`forward`** to keep existing requests intact when the driver already works with the database. Choose a mode per target, for example `forward` for the old database and `parse` for the new one.

| Feature | Translation (`parse`) | Forwarding (`forward`) |
| --- | --- | --- |
| Reads and writes | [Translate legacy requests](#translation-mode-limits-and-workarounds) and reply in the client's protocol. | [Relay requests unchanged](#forwarding-mode-limits-and-workarounds). The target must understand the original commands. |
| Connections | The Go driver manages a pool configurable in each target URI. | Each application connection uses a dedicated upstream TCP connection. |
| Database TLS | Enable TLS per target. | No built-in TLS. Use an encrypted tunnel across hosts. |
| [Application login](#application-login) | The adapter can verify SCRAM and use the enrolled or configured account on the target. | MongoDB authenticates the client. With application login enabled, the adapter also checks enrollment. |
| [Target configuration](#target-configuration) | Multiple targets with standard or SRV MongoDB URIs. | At most one target, specified as a single host or a seed list with a replica set name. |

**Features shared by both modes**

- **[Read splitting](#read-splitting) and [live writer changes](#live-writer-change).** One target receives application writes. Eligible queries can be split by percentage. Subsequent batches stay on the original target. An external tool handles replication.
- **Retryable writes and [transactions](#transaction-support).** Both modes preserve the application session ID and transaction number when the replica set supports them. All transaction operations use the writer. [Disable automatic write retries](#safety-scan) and finish open transactions before cutover.
- **[Compatibility warnings](#safety-scan) and [monitoring](#http-monitoring).** Use `GET /compatibility` to find known version differences, `GET /status` to check each target and [`POST /reload`](#configuration-reload) to apply configuration changes.

See [testing](#testing) for the drivers, server versions and workloads exercised.

### Limitations in both modes

- **TLS on the application listener.** The adapter does not terminate TLS. On the same host, bind the listener to `127.0.0.1`. Across hosts, protect the connection with an encrypted tunnel. If the application requires TLS, place a TLS termination proxy in front of the adapter. See [legacy drivers and TLS](#legacy-drivers-and-tls).
- **Compressed client messages.** Disable network compression in the client. For [PyMongo](https://www.mongodb.com/docs/languages/python/pymongo-driver/current/connect/connection-options/network-compression/), remove settings such as `compressors=zlib` from the URI and omit `compressors` from `MongoClient`. Reconnect after changing the options.
- **Checksummed `OP_MSG` requests.** If your client has a message checksum option, turn it off for connections to the adapter. Custom clients must clear the [`checksumPresent` flag](https://www.mongodb.com/docs/manual/reference/mongodb-wire-protocol/) and omit the trailing checksum. If checksums are mandatory, connect directly to the database.
- **Transactions on sharded clusters.** Bypass the adapter and run the entire transaction through the cluster's [`mongos`](https://www.mongodb.com/docs/manual/core/sharded-cluster-query-router/). For replica sets, see [transaction support](#transaction-support).

**Direct connections do not follow the adapter's writer changes.** Include these applications in the [cutover plan](#live-writer-change).

### Translation mode limits and workarounds

- **Unsupported legacy requests.** `parse` translates common `OP_QUERY` collection queries (including legacy PyMongo raw and exhaust queries), `OP_GET_MORE` cursor batches and unacknowledged `OP_INSERT`, `OP_UPDATE` and `OP_DELETE` writes. If a legacy query option fails, use a standard command such as `find` or upgrade the driver.
- **Legacy password authentication.** A `getnonce` response does not authenticate the client. Use a SCRAM-capable driver and configure [application login](#application-login).
- **Checking earlier writes with `getLastError`.** Only the immediately preceding legacy write on the same connection is available, with default acknowledgement. For individual results or a custom `writeConcern`, use acknowledged write commands.
- **Oversized batches.** The handshake advertises at most 16 MiB + 16 KiB per message and 1,000 operations per batch. Smaller upstream limits still apply. Let the driver split larger batches according to these limits. Custom clients should allow space for command fields and array keys.

Custom clients can send commands to `<db>.$cmd` using `OP_QUERY` or use `OP_MSG` with a single body. Document sequences are supported only for `insert`, `update`, `delete` and `bulkWrite`.

### Forwarding mode limits and workarounds

- **No protocol translation.** The adapter handles the handshake and checks commands and transaction fields. Accepted requests such as legacy `OP_QUERY` collection queries reach the target unchanged. If the target has dropped support for that query, set `mode: parse` on that target.
- **No native database TLS, SRV lookup or shared connection pool.** Use `parse` for these features. If the database requires TLS, enable `tls=true` in the parsed target's URI. Only one target can use `forward`. Use `parse` for the others.
- **Logins cannot move between connections.** Omit credentials from the forward target's URI and configuration fields. Each client authenticates with MongoDB over its dedicated connection. On a switch to an authenticated forward writer, clients without a login on that writer must reconnect. If a connection closes before a write acknowledgement arrives, check the result before retrying.

## Run

Use Go 1.25 or later. Save the [target configuration](#target-configuration) example as `adapter.yaml`, update its database addresses and prepare the admin token as described under [configuration reload](#configuration-reload). Keep the application and administration listeners private. The adapter always exposes authenticated configuration reload on its administration listener. Application SCRAM login is optional.

```sh
go build -o mongo-adapter .
./mongo-adapter -config=adapter.yaml
```

For a single parsed target you can also use `./mongo-adapter -uri='mongodb://127.0.0.1:27017' -listen=127.0.0.1:37017 -expose=127.0.0.1:37017`. A single target uses the same transaction and reload logic as a multi-target setup.

[Deployment diagram](architecture/normal.drawio.png) · [Cross-region diagram](architecture/cross-region.drawio.png)

### Legacy drivers and TLS

In `parse` mode the adapter advertises its own address during discovery. For example, it converts a supported [legacy collection query](protocol/legacy.go) into a `find` command. A separate [Go driver pool](network/credentials.go) executes it. The adapter encodes the reply for the original client and sets `responseTo` to the request ID. Check the [translation limits](#translation-mode-limits-and-workarounds) and the wire versions your driver accepts.

This example assumes a SCRAM-capable application and a database certificate signed by a trusted CA. Create the [admin token file](#configuration-reload) before startup, then [enroll the application account](#application-login) and grant it the necessary permissions on the target.

```yaml
listen: '127.0.0.1:37017'
expose: '127.0.0.1:37017'
http-listen: '127.0.0.1:8080'
admin-token-file: /etc/mongo-adapter/admin.token
auth-enabled: true
write-target: orders
targets:
  - name: orders
    mode: parse
    uri: 'mongodb://db-a.example.com,db-b.example.com/?replicaSet=orders&tls=true'
```

- **Application connection.** The adapter's application listener has no built-in TLS. On a shared host, use loopback as shown above and restrict access to the plaintext port. On a separate server, set `listen` to the adapter's local bind address and `expose` to an address the application can reach. Protect traffic between hosts with an encrypted tunnel or equivalent transport.
- **Database connection.** Enable [Go driver TLS](https://www.mongodb.com/docs/drivers/go/v1.x/fundamentals/connections/tls/) so the database can retain its TLS policy even when the old client cannot meet it. For a private CA, specify `tlsCAFile`. Keep [certificate and hostname validation](https://www.mongodb.com/docs/manual/reference/connection-string-options/#tls-options) enabled. Test that connections with a wrong hostname or untrusted certificate fail.
- **Post-quantum migration.** You can update the adapter's TLS stack independently. For example, [Go supports](https://go.dev/doc/go1.24#crypto/tls) hybrid `X25519MLKEM768` key exchange using [NIST-standardized ML-KEM](https://csrc.nist.gov/pubs/fips/203/final). What a connection negotiates depends on the build, runtime settings and peer. Verify the negotiated group on each TLS hop. See [testing](#testing) for coverage.

## Target configuration

This migration example uses a compatible legacy source and two independent parsed targets. It assumes a trusted local application without client-side authentication and a separately secured path to the raw source. Each parsed URI can have its own service credentials. For native database TLS on the source, use `mode: parse` and add `&tls=true` to its replica set URI.

```yaml
listen: '127.0.0.1:37017'
expose: '127.0.0.1:37017'
http-listen: '127.0.0.1:8080'
admin-token-file: /etc/mongo-adapter/admin.token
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
    uri: 'mongodb://new-a:27017,new-b:27017/?replicaSet=new&tls=true'
    priority: 50
    read-percent: 0
  - name: reporting
    mode: parse
    uri: 'mongodb://reports:27017/?directConnection=true&tls=true'
    priority: 10
    read-percent: 0
```

For cutover, connect clients to `mongodb://127.0.0.1:37017/?directConnection=true&retryWrites=false`. Before migration, applications can keep retryable writes enabled on an eligible replica set. See [Safety scan](#safety-scan) for when to disable them. Use acknowledged writes and allow time for both the switch window and the command itself. Use a single YAML mapping. Explicit command-line flags override the file on startup and every reload.

| Setting | Behavior |
| --- | --- |
| `targets` | 1–256 separate deployments. Stable unique names are recommended. Omitted names default to `target-1`, `target-2`, etc. in file order. |
| `mode` | `parse` translates commands using the target's Go driver pool. At most one `forward` target can use a dedicated raw TCP connection per client. |
| `uri` | MongoDB URI for a parsed target. A forwarded target takes a plain host or replica set seeds with a set name. Do not embed credentials or TLS settings in a forward URI. |
| `username`, `password` | Optional fields on each `parse` target. Each explicitly set field takes precedence over the URI and then the authenticated application account. See [Target credentials](#target-credentials). |
| `priority` | Larger integers take precedence. File order breaks ties. |
| `write-target` | Exact target name. If omitted, the highest-priority target owns writes. A reload that changes this winner also triggers the write pause. |
| `read-percent` | Integer 0–100, default 0. Shares are allocated in priority order. The writer takes leftover points. |
| `switch-delay` | One write pause **including** drain, default `100ms`. Accepts Go durations from `0s` to `1h`. Zero requires an idle writer unless forced. |
| `read-timeout` | Timeout for driver-routed reads, default `10s`. |
| `listen`, `expose` | Application listener (default `0.0.0.0:27017`) and address returned in discovery. Set a reachable `expose` address for remote clients. |
| `http-listen` | Shared administration and status address. Defaults to an ephemeral loopback port (`127.0.0.1:0`), reported at INFO level. |
| `admin-token-file` | One bearer token for reload and account management. The default `.mongo-adapter/admin.token` is generated privately on first use. Supply an existing file for a custom path. |
| `auth-enabled` | Require application login on every connection, default `false`. Admin authentication is always required for changes. |
| `auth-file` | Local account file, default `.mongo-adapter/users.json`. Persist its sibling `.key` file as well. |
| `plugins`, `loglevel` | Optional `status,tps` logging and log level (default `INFO`). |
| `relay-idle-wake` | Optional local event-loop wake interval. Off by default, consumes additional CPU. |

Keep endpoints distinct even through SRV records, aliases and replica set discovery. For a two-target deployment the old flag combination `-uri=... -mirror-uri=... -read-split=70:30` selects a forward writer and a parsed reader. Do not combine these flags with `targets`.

### Read splitting

After baseline verification and CDC catch-up, set `read-percent: 30` on `upgraded` and `read-percent: 10` on `reporting`. The writer receives the remaining 60%. Explicit requests of 70 and 40 become 70 and 30. A zero share is also valid for a future writer.

A weighted schedule across clients assigns each eligible initial `find`, `count`, `distinct` and supported read-only `aggregate` to one target. Reserved namespaces, causal reads, unsupported commands, DDL, `$out` and `$merge` stay with the writer. If a reader fails its background probe, new reads from its share go to the writer. A command already sent to a target is never resent elsewhere. A healthy reader can lag behind CDC. Leave read shares at zero for workloads requiring immediate read-after-write visibility.

**Standby drill.** Start with a small share. Watch each target's `reads`, `fallbacks` and `ok` in [`/status`](#http-monitoring) alongside latency, errors and external replication lag. Test write takeover and recovery separately. Read traffic alone cannot establish that a standby is ready to accept writes.

**Cross-target comparison (planned).** The goal is to compare results of the same query on different targets. Today, use an independent tool at a common replication position or on quiescent copies. Compare keys, fields and BSON types in stable order. The bundled comparison tool only covers the [Docker Compose smoke workload](#docker-compose-smoke-workload).

For split reads, the original target owns subsequent batches across sockets and writer changes. Parsed cursors use synthetic IDs tied to their pool, namespace, account and session. Each pool retains up to 256 cursors and expires idle entries after five minutes. Mixed `killCursors` lists can span owners. Keep the old deployment available until outstanding cursors finish.

Raw responses and commands outside the split policy keep their native cursor IDs. The adapter remembers the 4,096 most recent native IDs and their owners. If two deployments issue the same native ID, the latest reply wins. An unknown native ID goes to the current writer. Finish long scans before cutover if these limits could apply.

### Application login

With `auth-enabled: false`, clients of a single forward target can authenticate directly to MongoDB. Parsed and multi-target configurations require `auth-enabled: true` to use client credentials. Protect anonymous listeners against untrusted access.

To enable application login, set these keys in the top-level mapping. Both admin operations use the [same token](#configuration-reload).

```yaml
auth-enabled: true
auth-file: /var/lib/mongo-adapter/users.json
admin-token-file: /etc/mongo-adapter/admin.token
http-listen: '127.0.0.1:8080'
```

Mount the account **directory** writable by the adapter. A missing account file starts an empty registry and denies application access until enrollment. Each registration stores the username, authentication database, salted SCRAM verifiers and an [AES-GCM sealed credential](https://pkg.go.dev/crypto/cipher#NewGCMWithRandomNonce). The adapter creates a random 32-byte key at `<auth-file>.key`. Both files use mode `0600`. **Anyone with both files can recover the passwords.** Protect the directory and backups, and preserve the key across restarts. Opening a populated registry fails if its key is missing or incorrect.

Use `PUT /auth/users` to create an account or rotate its password. `POST` is also accepted. The JSON fields are `username`, `password` and optional `authSource` (default `admin`). The example prompts for a password without putting it in the command line, YAML or shell history. Use loopback or a trusted TLS terminator. The built-in HTTP listener has no TLS.

```sh
python3 - <<'PY'
import getpass, json, pathlib, urllib.request
token = pathlib.Path("/etc/mongo-adapter/admin.token").read_text().strip()
body = {"username": "orders", "authSource": "admin", "password": getpass.getpass()}
req = urllib.request.Request("http://127.0.0.1:8080/auth/users", method="PUT",
    headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"},
    data=json.dumps(body).encode())
print(urllib.request.urlopen(req, timeout=10).status)
PY
```

For removal, use `DELETE /auth/users` with only `username` and `authSource`. Success returns HTTP 200. Rotation and deletion invalidate old logins and retire their inherited pools. An account update and a reload are mutually exclusive. The API changes only the local registry. It never creates or modifies MongoDB users.

Applications use their existing MongoDB URI credentials, for example `mongodb://orders:<percent-encoded-password>@127.0.0.1:37017/shop?authSource=admin&directConnection=true&retryWrites=false`. Set [`authSource`](https://www.mongodb.com/docs/manual/reference/connection-string-options/#authentication-options) explicitly if the login database differs from the database in the URI. Discovery works before login. An unauthenticated command receives code 13, an unsuccessful login receives code 18, and a forbidden unacknowledged write closes the socket.

### Target credentials

A [SCRAM client](https://specifications.readthedocs.io/en/latest/auth/auth/) sends its username and a challenge response. Only the administrator supplies the password to the adapter during enrollment. The adapter uses that credential to start a separate login on each parsed target that needs it. Provision the corresponding users and permissions in MongoDB before using the route.

```yaml
auth-enabled: true
targets:
  - name: orders
    mode: parse
    uri: 'mongodb://orders-a,orders-b/?replicaSet=orders&tls=true'
    # Each application user gets an independent authenticated pool.
  - name: reports
    mode: parse
    uri: 'mongodb://reports/?authSource=admin&tls=true'
    username: report_reader
    password: 'REPLACE_IN_PRIVATE_CONFIG'
    read-percent: 20
```

| Target configuration | Identity used by the backend |
| --- | --- |
| Parsed, no credentials | With application login enabled, use the enrolled username, password and authentication database. Without it, use an anonymous connection. |
| Parsed, explicit credentials | Resolve username and password separately, first from target fields, then from URI user information, then from the enrolled account. With a complete target pair, all admitted clients share its privileges. Without application login, supply both fields or neither. |
| Parsed, `authSource` specified | The URI's `authSource` wins even with an inherited username or password. A fully configured pair otherwise uses the URI database or `admin`. |
| Forward | Keep the URI and target fields credential-free. Native authentication uses a dedicated raw socket. With application login enabled, enrollment verifies the credentials against the active forward writer. |

The same precedence applies to reads, writes, retryable commands and transactions. The driver negotiates SCRAM independently for each target. A failed inherited login cannot fall back to the anonymous control pool. The adapter never copies MongoDB roles. Check grants on each deployment. See the [authentication design](architecture/authenticated-cutover.md) and [functional tests](#functional-tests).

### Transaction support

Both `parse` and `forward` support explicit multi-document transactions with a capable replica set, including a single target, with or without adapter login. The adapter preserves the client session UUID, transaction number, `autocommit`, `startTransaction`, commit and abort commands. All statements use the writer even when readers have 100% of the read share. Use one adapter per session and `directConnection=true` without pinning a replica set name. The adapter advertises the writer's replica set capability when available. Disable compression.

MongoDB binds a [transaction to its session](https://www.mongodb.com/docs/manual/core/transactions/#transactions-and-sessions). Replica set transactions require [feature compatibility version 4.0 or later](https://www.mongodb.com/docs/manual/core/transactions-production-consideration/#feature-compatibility). A 3.6 source cannot run multi-document transactions. Setting `retryWrites=false` does not enable transaction support.

Translation normally supplies its own upstream sessions. On parsed routes, retryable writes and explicit transactions preserve the application's session UUID and transaction number using the pinned v1 driver's version-specific `XSession` interface. The driver does not guarantee [`RunCommand` behavior for transaction fields](https://pkg.go.dev/go.mongodb.org/mongo-driver@v1.17.4/mongo#Database.RunCommand). Recheck the actual wire commands before upgrading or using this path with a real replica set.

### Transactions during a writer change

The adapter identifies [transaction commands](https://specifications.readthedocs.io/en/latest/transactions/transactions/#constructing-commands-within-a-transaction) by `autocommit:false`, a standard session UUID and an int64 `txnNumber`. It keeps the last transaction number and switch generation for up to 65,536 recently used account and session UUID pairs in memory across client sockets. Send all commands for a session to one adapter. Unknown, evicted and pre-restart continuations fail closed. Transaction reads, `getMore`, cursor cleanup and writes all use the writer. Transaction commands do not trigger the retryable-write scan.

- Changing only read shares or failing preflight leaves transactions alone. Once the adapter closes write admission for a writer change, it interrupts outstanding statements. A client between statements receives error **251** on its next continuation, including commit or abort. These transactions stay invalid even if the switch fails. The adapter cannot send unsolicited replies or guarantee immediate cleanup of transaction state on the source.
- A first statement with `startTransaction:true` waits alongside ordinary writes. It runs once on the selected writer after the pause, including on the original writer after rollback. Use a new transaction number to start again. The selected server must support the transaction.
- A commit **already sent** might have succeeded. An interrupted commit returns error **11601**. Check the original writer before repeating any work. A missing acknowledgement, write concern error or `UnknownTransactionCommitResult` during drain blocks a normal switch. The adapter never resends the commit on another deployment. A forced switch accepts the risk of a late commit.

### Configuration reload

**`POST /reload` is always available**, including with one target or with application login disabled. The same HTTP listener and `Authorization: Bearer …` token protect `/reload`, `/reload?force=true` and `/auth/users`. Keep the token private. Use a random value of at least 16 non-whitespace characters. Empty listener and token paths are invalid. There is no separate reload token or enable flag.

Edit the file given to `-config` and send an empty POST using the current token. Every YAML setting can change. Explicit startup flags still take precedence. Without a YAML file the adapter reapplies the startup arguments and rereads the token file. To rotate the token, replace its contents or change its path and authenticate that reload with the previous token. Subsequent requests use the new token. Mount the configuration **directory** if your editor replaces the YAML by rename.

| Change | Effect |
| --- | --- |
| Target additions, removals, renames, modes, URIs, credentials, priorities or shares | Prepare the new pools first. Reuse unchanged pools and preserve their cursors across reordering. Finish scans before removing or replacing a pool. |
| Logging, plugins, timeouts, wake interval or advertised address | Apply the new settings without restarting. The next handshake returns the new address. |
| Application login or account file location | The next command uses the new login policy. Reconnect clients when enabling login or replacing the registry. |
| Application or HTTP listen address | Bind the replacement before retiring the old listener. Use the new endpoint afterward. Moving the application listener disconnects existing clients. The current HTTP request can finish on its old connection. |
| Writer name, writer host list, URI scheme or replica set name | Run the [writer change procedure](#live-writer-change), even when the same target name points to a different deployment. |

Ordinary updates skip the writer pause and retryable-write veto. Keep the same application endpoint and identity to continue existing transactions. A failed parse, token load, pool initialization or bind leaves the active configuration unchanged. A valid configuration does not guarantee that every backend or user can connect. Check `/status` and test application permissions. A simultaneous admin update returns HTTP 409.

### Safety scan

**The safety scan is a best-effort check. Operators remain responsible for checking every application instance, connection pool, adapter and other writer.** A clean result cannot establish that retries are disabled everywhere or that CDC has caught up.

The first [safety check](routing/safety.go) is `retryable_writes`. An application can use [retryable writes](https://specifications.readthedocs.io/en/latest/retryable-writes/retryable-writes/) in normal operation, including hours before a planned reload. If an old write succeeded but its acknowledgement was lost, a retry on another deployment may apply it again. For example, an increment already replicated by CDC could be counted twice.

- The adapter cannot see the application's connection string. It observes a top-level `txnNumber` on a non-transaction command and marks that client socket until disconnection. The first observation and the close send nonblocking notifications. A background worker aggregates counters without storing BSON, credentials or session IDs. The counters preserve observations if notifications coalesce.
- Before changing the writer, set `retryWrites=false` on **every application client**, replace the old pools and resolve outstanding or uncertain writes. There is no fixed waiting period. An idle connection that previously issued a retryable write remains flagged until closed. Clients that have not yet sent such a command, disconnected clients with pending retries and other adapter instances may escape detection. Observations are local and reset on restart.
- Inspect `GET /status` on each adapter. The last scan reports `routing.safety_scan.blocked` and the number of flagged connections in `routing.safety_scan.checks.retryable_writes`. Normal writer changes include pending observations in the decision. Other reloads retain observations for the next switch. A blocked request returns HTTP 409 with `check` set to `retryable_writes`. The current route stays active. A newly observed retryable write during cutover cancels the switch and releases held writes to the old writer.
- The `write_drain` check applies during a writer change. If old writes are still in flight at the deadline or an outcome becomes unknown during drain, the switch fails with HTTP 409 and `check` set to `write_drain`. The status counters `in_flight` and `unconfirmed` show activity. In-flight work alone does not block preflight.
- An authorized operator can use **`POST /reload?force=true`** to bypass both safety checks for one request. Observations remain intact. Authentication, configuration checks, concurrent reload exclusion, target validation, the delay and a CDC veto still apply. At the deadline the adapter switches even if old writes are still running or unconfirmed. It logs the override and includes `forced` in a successful response. **Old writes may finish after new ones. Concurrent writes to both deployments, missed changes and duplicate retries are possible.**

**Use `GET /compatibility` to investigate version changes.** In both modes, the adapter checks traffic against [known rules](mirror/rules.go), such as filters on `null` or projections of both a parent field and its child. Warnings include the database, collection, command and frequency to help locate the relevant application code. They never rewrite queries or block cutover. An empty report does not establish compatibility. Reports live in memory and reset on restart.

## Live writer change

For a version upgrade or migration between deployments, keep the application online behind a stable endpoint. Use `parse` on both sides for normal operation. To introduce the adapter in stages, start with `forward` on a compatible source and compare latency, errors and business results with direct access. The adapter still inspects commands and handles discovery. Protect all raw connections, including discovery, with an authenticated encrypted tunnel when crossing hosts. Use TLS for parsed targets and both ends of replication. Keep the management API on loopback or behind a trusted TLS terminator.

| Current writer | Requested writer | Behavior |
| --- | --- | --- |
| `forward` | `parse` | Drain during the pause, switch at the deadline |
| `parse` | Another `parse` | Drain during the pause, switch at the deadline |
| Any | A different `forward` | Use the same checks and pause. Clients without a valid raw login must reconnect when authentication is enabled. |
| Unchanged | Same target | Apply ordinary changes immediately |

1. **Start external replication.** Run a full copy and continuous change data capture (CDC) outside the adapter while the source serves traffic. Check data, indexes, validators and replication lag before trial reads. Validate your versions with [MongoShake](https://github.com/alibaba/MongoShake) or your chosen tool. For a MongoDB 3.6 replica set, evaluate MongoShake's `oplog` reader. A standalone source has no replication oplog.
2. **Connect in batches.** Move clients to the adapter once replication starts. Keep `write-target: legacy` and all other read shares at zero. Check the [administrator token](#configuration-reload), application accounts and target permissions. Identify any writers that bypass the adapter.
3. **Check compatibility and try reads.** Review `GET /compatibility` alongside application logs. After catch-up, [try a share of reads](#read-splitting) and monitor error rates and replication lag.
4. **Fence writes and verify the final position.** Disable application retries, replace old pools, finish transactions and follow the [safety checks](#safety-scan). For a strict cutover with the stock binary, buffer new writes upstream of every adapter, block bypass writers and drain outstanding writes. Verify that the destination has applied the final source position.

   **Switch and verify.** Change `write-target` to `upgraded` and all explicit read shares to zero. Apply the file with an empty POST. Check `writer` and `routing.generation` in `GET /status` on every instance. If results differ or a response is lost, keep holding writes until you resolve the active routes. Keep old-to-new CDC running and continue to hold writes throughout the switch and verification.

   ```sh
   printf 'Authorization: Bearer %s\n' "$(cat /etc/mongo-adapter/admin.token)" |
     curl --fail-with-body -X POST -H @- http://127.0.0.1:8080/reload
   curl -fsS http://127.0.0.1:8080/status
   ```

5. **Reverse replication, release writes and validate.** Confirm that all instances use the new writer and that the old one no longer accepts application writes. Verify the data, coordinate stopping the original stream and start reverse CDC from the pre-release position on the new database. Avoid replication loops. Resume traffic and check application errors, tail latency and key records. Retain the old database for outstanding cursors. Before rolling back, repeat the handoff and verify that the old database has caught up and can accept writes.
6. **Move to direct connections (optional).** Update application URIs and replace connection pools in batches. Verify reads and writes. Stop the adapter once all applications and scheduled jobs connect directly and the adapter has no remaining client connections or outstanding requests.

### What happens to a write during the switch

[Figure 02B](architecture/use-cases/cutover.svg) illustrates one adapter during cutover. Client deadlines must also cover any external buffering and the command's execution time.

The adapter validates the complete configuration and stages any new listeners and target pools. The candidate must report a writable primary before admission closes.

Closing write admission starts the **new file's** `switch-delay` timer. Existing ordinary writes finish on their original deployment. Other workers hold their next write in memory. An independent read on another socket can still run. Later commands on the waiting socket cannot overtake the held write. If drain takes 60 ms of a 100 ms window, the remaining checks have 40 ms. At 100 ms the adapter publishes the writer and read schedule together and releases held writes once.

For a positive delay, the optional [CDC readiness hook](routing/plan.go) and a second candidate probe must finish within that same window. They run after drain on a normal switch and may run alongside outstanding writes on a forced switch. With zero delay the candidate is validated before the pause. A configured hook also runs before the pause and a normal switch verifies that the writer stayed idle throughout that check.

On failure or cancellation the original plan stays active and held writes resume there. [Interrupted transactions](#transactions-during-a-writer-change) remain invalid. An ordinary write with a lost acknowledgement is never retried by the adapter. The HTTP control budget includes an extra 30 seconds for work outside the pause. A concurrent reload returns HTTP 409. Inspect `/status` if the control connection is lost. Restore a rejected file before restarting, since startup reads the file again.

The wait holds one current request per socket and uses the normal bounded socket input buffer for pipelined traffic. It provides no crash recovery. Client disconnects, application deadlines, excessive buffering, unacknowledged writes, upstream faults and topology changes can still affect requests.

**100 ms cannot establish CDC consistency.** This release has no MongoShake checkpoint integration. The hook is an extension point in Go. For a strict cutover, establish and verify an external write fence and a final replication watermark, including any uncertain writes. A ping or writable-primary response proves neither authorization nor catch-up. Each adapter coordinates only its own sockets. Multiple adapter instances or other writers need a common external barrier.

## HTTP monitoring

The default HTTP listener binds to loopback. Keep monitoring private. GET endpoints require no token and exclude URIs and request bodies. Probes run in the background every five seconds with a three-second timeout. Polling never triggers a database operation.

| Endpoint | Result |
| --- | --- |
| `GET /health` | HTTP 200 when the writer is healthy, 503 on startup, writer probe failure or shutdown. An unhealthy reader does not take the writer offline. |
| `GET /status` | Uptime, traffic, `auth_enabled`, current writer and priority-sorted targets. Each includes `primary`, `ok`, requested and effective read percentages, initial reads, fallback and writer-command counts. |
| `GET /compatibility` | Advisory findings, sorted by frequency. |
| `POST /reload` | Reload the entire configuration with the admin bearer token. Returns routing status on success. |
| `POST /reload?force=true` | Same authentication. Bypasses retry and drain checks once. Switches at the configured deadline if the other checks pass. |
| `PUT` or `POST /auth/users` | Create or rotate a local account with the admin bearer token. Returns 409 when application login is disabled. |
| `DELETE /auth/users` | Revoke a local account with the admin bearer token. |

Inspect `routing.generation`, `switch_delay_ms`, `switching_to`, `in_flight`, `waiting` and `unconfirmed` during migration. Writer commands include conservative fallbacks such as DDL and unclassified requests. The cumulative `unconfirmed` count includes writes with no reply. A new unknown outcome during drain vetoes a normal switch. Check earlier uncertain outcomes separately. Monitor external CDC lag independently.

## Testing

Functional and edge case tests use simulated servers. The PyMongo end-to-end suite uses a real standalone MongoDB server. Production replica sets, migration and disaster recovery still need separate verification.

[Functional tests](#functional-tests) · [Edge cases and failures](#edge-cases-and-failures) · [Performance](#performance-tests) · [PyMongo end-to-end tests](#pymongo-end-to-end-tests) · [Docker Compose](#docker-compose-smoke-workload) · [Remaining gaps](#remaining-gaps)

### Functional tests

The following checks passed in the default Go suite. It uses an in-memory mock or simulated MongoDB servers on ephemeral loopback ports. In the network tests, real clients connect to the adapter and the simulated servers supply controlled responses.

| Feature | What the tests checked |
| --- | --- |
| Driver connections | The [official Go driver and mgo](network/integration_test.go) connect, run `ping` and issue `count`. The Go driver also checks the address returned by the handshake. |
| Legacy requests and batches | The adapter translates [legacy reads and writes](protocol/legacy_test.go), preserves [batch write errors](protocol/command_test.go) and [matches replies to request IDs](protocol/server_test.go). |
| Read splitting and cutover | With [each mode as the original writer](network/routes_test.go), check read percentages, write destinations and cursor ownership after cutover. Also check [cursor ownership across reloads](live_test.go). |
| Login and accounts | [SCRAM-SHA-1 and SCRAM-SHA-256 in both modes](network/auth_test.go), credential precedence, per-account pool reuse, authenticated cutover and revocation. |
| Sessions and transactions | [Retryable writes](network/retry_test.go) preserve session IDs and transaction numbers. [Transactions](network/transaction_test.go) can continue on another socket and keep all reads and writes on the writer. |
| Compatibility and administration | [Compatibility rules](mirror/checker_test.go) flag projections, regular expressions and `null` predicates. [Status](status_test.go) and [reload](reload_test.go) tests cover health reporting, tokens and routing changes. |

Run these commands from the repository root. Network integration tests require Unix. No running MongoDB or Atlas account is needed.

```sh
go build ./...
go vet ./...
go test -race -cover ./...
```

### Edge cases and failures

The following cases also passed in the default Go suite using simulated failures.

- **Incomplete or invalid messages.** [Network tests](network/server_test.go) cover fragmentation, pipelining, slow readers and invalid lengths. [Protocol tests](protocol/command_test.go) cover duplicate or conflicting document sequences, invalid BSON and smaller upstream batch limits.
- **Requests that must stay on the writer.** [Routing tests](protocol/routing_test.go) check transactions, causal reads and aggregation pipelines that write data.
- **Cutover that cannot finish on time.** [Switch tests](routing/plan_test.go) exercise drain deadlines, cancellation and stalled checks. [Safety scans](routing/safety_test.go) cover retryable writes and forced switches. [Runtime tests](live_test.go) cover rollback and queued writes.
- **Interrupted transactions and connections.** [Transaction tests](network/transaction_test.go) check queued starts, interrupted transactions and uncertain commits. A [simulated replica set](network/replica_test.go) exercises primary changes and lost write acknowledgements.

### Performance tests

These tests ran against a simulated database on macOS amd64 with Go 1.27.4. Network distance, TLS, request size and concurrency affect actual latency.

**How much latency does the adapter add?** At revision `5a6adc1`, the [single-target translation test](network/translation_latency_test.go) measured `count` and an `insert` of seven small documents. Each pair included a direct request and a proxied request, alternating which went first. The test subtracted the direct round-trip time from the proxied time for each pair. The table shows the median of the three runs' medians.

| Requests per run | Added latency through the adapter |
| --- | --- |
| 400 pairs back-to-back | 56 µs for count, 57 µs for insert |
| 40 pairs spaced 100 ms apart | 221 µs for count, 234 µs for insert |

**Concurrent queries and command inspection** (revision `7d84af1`)

- **Eight clients querying at once.** The [loopback test](network/translation_latency_test.go) simulated 20 ms of database work per query. After one warm-up burst, peak concurrency reached eight and the median time to receive all eight replies across five bursts was **22.69 ms**.
- **Identifying retryable writes.** The [in-memory benchmark](protocol/routing_test.go) used messages with one and 1,000 documents. Across three runs, the median costs were **99.46 and 100.1 ns per operation**, respectively, with zero heap allocations. This measures only command inspection and excludes network and database work.

```sh
go test -tags=e2e -count=3 -v -run '^TestTranslationLatency$' ./network
go test -tags=e2e -count=1 -v -run '^TestTranslationBurst$' ./network
go test -run '^$' -bench '^BenchmarkLiveCommandInspection$' -benchmem -benchtime=200ms -count=3 ./protocol
```

<details>
<summary>Show historical single-target latency and allocation measurements</summary>

These historical measurements predate the unified routing and administration path.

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

</details>

### PyMongo end-to-end tests

In the [historical test report](e2e/RESULTS.md), seven PyMongo versions connected through translation mode to standalone MongoDB 8.0.38. **All 261 checks passed.** Labels such as 3.6 and 4.0 describe client eras. Every row used the same 8.0.38 server.

The [suite](e2e/pymongo_crud.py) checks stored data after CRUD operations, cursor batches, duplicate keys, partial write failures and an 18 MiB batch. This run used the `count` command and excluded aggregation pipelines, forwarding mode, authentication, TLS, transactions and online migration.

On Unix with local Docker, run the full matrix or a single era from the repository root. The runner uses [uv](https://docs.astral.sh/uv/) on PATH when available. Otherwise it uses `python3 -m pip` to install uv in a temporary directory for this run.

```sh
go test -tags=e2e -race -count=1 -timeout=25m -v -run '^TestPyMongoCRUD$' ./network
go test -tags=e2e -count=1 -v -run '^TestPyMongoCRUD$/^mongo3[.]6$' ./network
```

The runner starts a fresh standalone `mongo:8.0` container with temporary storage, publishes a random loopback port and binds the gnet adapter to `127.0.0.1:0`. Python receives only the adapter address. The runner removes the container on test cleanup. The first run may download the image, Python 3.9 and 3.12, and driver packages. Early drivers may build from source.

### Docker Compose smoke workload

Run the [isolated script](e2e/compose_smoke.py) with `python3 e2e/compose_smoke.py` on a machine with Docker Compose. It creates a temporary 4.0 writer and 8.0 reader and checks CRUD traffic from two PyMongo clients and the status API before and after an adapter restart. Without CDC or read splitting, the 8.0 orders collection should remain empty. These are the script's assertions. No passing run is recorded here for this revision.

To run [Compose](compose.yaml) manually, copy the [example file](deploy/adapter.example.yaml) to `deploy/local/adapter.yaml` and replace the URI placeholder with an isolated secondary target. The workload expects all reads and writes on `legacy`. It pauses if the active writer or read plan changes. Compose mounts a single read-only file. Edit it in place or switch to a directory bind mount. By default the adapter creates its admin token inside the container at `/var/lib/mongo-adapter/.mongo-adapter/admin.token`.

The [read-only comparison tool](e2e/compare-soak/main.go) only covers this workload. Stop other writers and verify external replication has caught up before comparing.

### Remaining gaps

- **Clients and deployments.** Verify compatibility with the actual Skynet application, Atlas, authenticated replica sets or sharded clusters. Check database TLS, hybrid key exchange and per-account roles in the target environment.
- **Online migration and disaster recovery.** Verify transaction isolation, retryable write deduplication, primary failure, external CDC catch-up, multi-instance cutover and rollback on real replica sets. Measure latency and throughput with production-scale data and workloads.

The [legacy mirror report](e2e/MIRROR.md) covers an earlier synchronous journal and replay implementation. Today's router relies on external replication. The report cannot establish cross-target consistency or cutover performance for this version.

## TODO

- [ ] Let applications select a read target in the MongoDB connection string for analytics or cloud-specific queries.
- [ ] Compare results of the same read across targets, accounting for replication lag.
- [ ] [Verify per-user role enforcement](#remaining-gaps) against isolated authenticated replica sets.
- [ ] Coordinate writer changes across multiple adapter instances. All instances must hold new writes and drain in-flight writes before checking the final CDC watermark. Release held writes only after a shared decision on the writer and routing generation. Prevent disconnected or restarting instances with stale configuration from writing to the previous target. Test delayed, failed and restarted instances to verify that the two targets never accept application writes concurrently.

## License

mongo-adapter is licensed under the [Apache License, Version 2.0](LICENSE).
