# Standalone mirror acceptance

On 2026-12-30 the [same integration test](../network/relay_e2e_test.go) passed with all four primary versions. Each run used two disposable Linux amd64 containers, tmpfs data directories and random loopback ports. The adapter and test client ran on macOS amd64 with Go 1.27.4 and the race detector. The client used Go Driver v1.17.4 plus a raw OP_MSG test. The verifier used Go Driver v2.11.0. No existing database supplied data or received traffic.

| Primary | Version seen through relay | Target | First-pass matches | Recovered | Persistent query difference | Injected drift | Failed or dropped |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: |
| 3.6.23 | 3.6.23 | 8.0.38 | 31 | 1 | 1 | 1 | 0 |
| 4.0.28 | 4.0.28 | 8.0.38 | 31 | 1 | 1 | 1 | 0 |
| 4.2.24 | 4.2.24 | 8.0.38 | 31 | 1 | 1 | 1 | 0 |
| 4.4.30 | 4.4.30 | 8.0.38 | 31 | 1 | 1 | 1 | 0 |

Rows show cumulative operation outcomes just after the target resumed. The check issued one unmirrored `buildInfo` command per primary. The intentionally missing document set `suspect=1`, `drift=1` and `gap=true` for each run. Drift counts the same suspect operation once. The three read rechecks per run are included in the outcomes. No operations or cursor bytes remained pending at that checkpoint.

## What the checks establish

- **Primary behavior.** The original version was visible through the relay. A separate [loopback test](../network/relay_test.go) compared raw request and response bytes across fragmentation and pipelining, including reversed reply order, an authentication envelope, a server error, an unsupported opcode and an unresponsive target.
- **Writes and reads.** The suite checked inserts, multi-update, delete, find-and-modify, upsert, ordered and unordered partial duplicate errors, distinct, multi-batch find and a multi-batch match/group/sort pipeline. Direct reads of the disposable databases confirmed the stored documents. Sixteen concurrent increments of the same field produced the expected value of 25 on both sides.
- **Large batch.** One 18 MiB OP_MSG sequence contained a duplicate key at index 3 and a valid trailing document. The primary returned error 11000 at index 3. The target retained four successful inserts and the reconstructed response compared equal.
- **Real version difference.** A query constrained to a document containing BSON `undefined` compared that field with `null`. The old releases matched one document and 8.0 matched zero, as described in the [8.0 compatibility notes](https://www.mongodb.com/docs/manual/release-notes/8.0-compatibility/). The identical target query still differed on recheck. A later primary insert completed while its target copy waited behind the recheck.
- **Transient discrepancy and data drift.** A target value restored during the wait counted as recovered. A full-document point read of a document deleted only on the target counted as suspected drift after the second check.
- **Failure isolation.** While the test target was paused, a primary insert and point read completed within a two-second test deadline. The verifier caught up after resume. The [worker tests](../mirror/verifier_test.go) also simulate exhausted retries, ambiguous writes, queue limits, interrupted cursors, cancellation and a measured 2.5-second queue delay followed by a 3.5-second recheck wait.

## Reproduce

```sh
go test -tags=e2e -race -count=1 -timeout=10m -v -run '^TestMirrorMatrix$' ./network
```

The Docker tags follow each release series. Inspect the logged server patch versions when repeating the test. The [separate translation-mode regression](RESULTS.md) also passed all 261 PyMongo checks. The mirror matrix does not establish replica set, sharding, failover, TLS, authentication, transaction or production throughput compatibility. No full-database drift scan or continuous replication was tested.
