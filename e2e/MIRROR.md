# Standalone mirror acceptance

The Docker matrix below records the earlier synchronous journal implementation. The current [asynchronous relay](../README.md#admission-order-and-restart) has separate loopback and recovery checks. The Docker matrix has not been repeated with asynchronous capture.

On 2026-12-30 the [integration suite](../network/relay_e2e_test.go) passed with all four primary versions using the same raw relay, adapter oplog and target worker. Each run used two disposable Linux amd64 containers, tmpfs database directories, a private adapter log directory and random loopback ports. The adapter and test client ran on macOS amd64 with Go 1.27.4 and the race detector. The client used Go Driver v1.17.4 plus a raw OP_MSG test. The verifier used Go Driver v2.11.0. No existing database supplied data or received traffic.

| Primary | Version seen through relay | Target | First-pass matches | Recovered | Verified repairs | Seq / checkpoint | Failed or dropped |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: |
| 3.6.23 | 3.6.23 | 8.0.38 | 31 | 1 | 5 | 45 / 45 | 0 |
| 4.0.28 | 4.0.28 | 8.0.38 | 31 | 1 | 5 | 45 / 45 | 0 |
| 4.2.24 | 4.2.24 | 8.0.38 | 31 | 1 | 5 | 45 / 45 | 0 |
| 4.4.30 | 4.4.30 | 8.0.38 | 31 | 1 | 4 | 44 / 44 | 0 |

Rows show the checkpoint after the target resumed, before injecting unrecoverable drift. Each run had `pending=0`, `bytes=0`, `gap=false` and one skipped `buildInfo`. The sequence includes individual cursor batches. A multi-batch query contributes one comparison outcome. Repairs are successful operations, with the original discrepancy also counted in `different`. The last deliberately divergent operation in each run then stopped replay and remained pending at the next sequence.

## What the checks establish

- **Primary behavior and admission order.** The original version was visible through the relay. Separate [loopback tests](../network/relay_test.go) compared raw request and response bytes across fragmentation and pipelining, including reversed reply order, an authentication envelope, a server error, an unsupported opcode and an unresponsive target. Two sockets submitted updates with the same request ID. A reply with a different ID and a reply with the same ID on a third socket both left the second update blocked. Only the matching primary reply released it.
- **Writes and reads.** The suite checked inserts, multi-update, delete, find-and-modify, upsert, ordered and unordered partial duplicate errors, distinct, multi-batch find and a multi-batch match/group/sort pipeline. Direct reads of the disposable databases confirmed the stored documents. Sixteen concurrent increments of the same field produced the expected value of 25 on both sides.
- **Large batch.** One 18 MiB OP_MSG sequence contained a duplicate key at index 3 and a valid trailing document. The primary returned error 11000 at index 3. The target retained four successful inserts and the reconstructed response compared equal.
- **BSON undefined.** A `count` compared one document's BSON `undefined` field with `null`. All four old releases matched one document and 8.0 matched zero, as described in the [8.0 compatibility notes](https://www.mongodb.com/docs/manual/release-notes/8.0-compatibility/). A later primary insert completed while its target copy waited behind the recheck. The identical query still differed on recheck. The target-only [predicate correction](https://www.mongodb.com/docs/manual/reference/bson-types/migrate-undefined/) matched the saved primary count.
- **Single-write recovery.** An `update`, a `findAndModify` and a `delete` each matched one primary document and zero on 8.0. Each correction used the original `_id` and the BSON undefined type. Direct target reads verified counter values 1 and 2 after the two increments, followed by absence after deletion. [Negative tests](../mirror/repair_test.go) reject unsafe selectors, multi-writes, upserts, partial errors and ambiguous replies. A correction that still fails comparison stops replay.
- **Parent/child projection.** The 3.6, 4.0 and 4.2 primaries accepted inclusion of `size` followed by `size.h`. The target returned code 31249. Keeping the later path reproduced the primary result. This pre-4.4 case was excluded from the 4.4 run. See [MongoDB projection restrictions](https://www.mongodb.com/docs/manual/reference/limits/).
- **Transient discrepancy and data drift.** A target value restored during the wait counted as recovered. After deleting a different document only on the target, a second failed point read set `suspect=1`, `drift=1`, `gap=true` and `stop=unresolved_result_count`. A subsequent insert reached only the primary and left the log sequence unchanged on all four versions.
- **Failure isolation.** While the test target was paused, a primary insert and point read completed within a two-second test deadline. The verifier caught up after resume. The [worker tests](../mirror/verifier_test.go) also simulate exhausted retries, ambiguous writes, queue limits, interrupted cursors, cancellation and a measured 2.5-second queue delay followed by a 3.5-second recheck wait.

## Restart and durable order

- **Real servers, process components restarted.** `TestMirrorRestart` used a separate 4.0 and 8.0 pair. After one completed insert, the target was paused. A primary read, `$inc: 1` and `$mul: 4` completed while target work remained queued. The relay and verifier closed with `seq=4 checkpoint=1 pending=3`. Reopening the same log after unpausing the target produced three matches, `checkpoint=4 pending=0` and the expected value `(2 + 1) × 4 = 12` on both servers. A subsequent unknown mismatch stopped at sequence 5. A second restart kept the target disconnected and allowed primary-only writes.
- **Asynchronous capture, simulated executor.** The current [oplog tests](../mirror/oplog_test.go) verify that a normal shutdown flushes a partial batch. A restart then retires the pending operations in request order and continues the sequence. A child process exits with both a write and its reply still in memory. Reopening detects the unclean shutdown, even with no requests visible on disk, and keeps replay stopped across two restarts. Separate tests cover incomplete cursors and uncertain primary and target writes.
- **Blocked storage.** The [buffer tests](../mirror/async_test.go) hold the bbolt writer lock while 16 requests and 16 replies arrive on independent streams in opposite orders. After release, replay matches all 16 operations in admission order. The [relay tests](../network/relay_test.go) check both socket sends before journal capture, including immediate socket failures.
- **Capacity and damage.** Exceeding the operation or byte budget stopped new capture. Reopening preserved the previous two requests and the stop reason. Separately, a changed byte in a saved request or reply caused startup to fail without replacing the log. These tests do not simulate a failed disk or power loss. Recovery of a disconnected target requires a new external sync and a fresh adapter log as described in the [operator steps](../README.md#when-the-target-stops).

## Reproduce

```sh
go test -race -cover ./...
go test -tags=e2e -race -count=1 -timeout=10m -v -run '^TestMirror(Matrix|Restart)$' ./network
```

The Docker tags follow each release series. Inspect the logged server patch versions when repeating the test. The [separate translation-mode regression](RESULTS.md) previously passed all 261 PyMongo checks. The mirror matrix does not establish replica set, sharding, failover, TLS, authentication, transaction or production throughput compatibility. Initial synchronization, external tool compatibility, full-database consistency checks and continuous replication are outside this suite.
