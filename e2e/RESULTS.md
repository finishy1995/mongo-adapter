# PyMongo CRUD against MongoDB 8.0

On 2026-12-30 the same [CRUD suite](pymongo_crud.py) ran against the original
adapter at `5e46c9d` and the revised adapter. **All 261 checks passed after
the fixes.** The server was a disposable standalone MongoDB 8.0.38 container
(Linux amd64) and the clients ran on macOS amd64. The adapter also passed
this matrix with the Go race detector enabled.

| Client era | PyMongo | Python | Tests | Original failures | Remaining failures |
| --- | --- | --- | ---: | ---: | ---: |
| MongoDB 3.6 | 3.6.1 | 3.9.6 | 36 | 17 | 0 |
| MongoDB 4.0 | 3.7.2 | 3.9.6 | 36 | 29 | 0 |
| MongoDB 4.2 | 3.9.0 | 3.9.6 | 36 | 29 | 0 |
| MongoDB 4.4 | 3.11.4 | 3.9.6 | 37 | 30 | 0 |
| 2022 | 4.3.3 | 3.9.6 | 37 | 28 | 0 |
| 2024 | 4.10.1 | 3.9.6 | 39 | 30 | 0 |
| Latest at test time | 4.20.3 | 3.12.16 | 40 | 31 | 0 |
| **Total** | | | **261** | **194** | **0** |

Each row counts unittest methods. A method with several failing subtests
counts once. The suite enables version-specific APIs only on drivers that
provide them. The initial 203 checks exposed 138 failures. The table uses a
second run on the original revision after additional boundary cases were added.

## What failed

- From 3.7.2 onward in this matrix, even single writes used OP_MSG document
  sequences. The adapter closed the socket on the first sequence. This also
  blocked mixed writes and the two-sequence client-level bulkWrite request.
- 3.6.1 used legacy opcodes for unacknowledged writes. An ordered mixed bulk
  also needed getLastError to decide whether to continue. The four 3.x clients
  used collection OP_QUERY for raw batches and exhaust cursors.
- Server errors lost codes and partial write results. Duplicate keys, immutable
  identifiers, conflicting updates, invalid filters, invalid write concern
  and missing cursors could no longer be distinguished reliably. Nested BSON
  key order varied because replies were decoded into unordered maps.
- An 18 MiB insert batch exposed two size limits. Older command envelopes can
  exceed 16 MiB even when each document fits. Newer clients can send a sequence
  too large to embed in one upstream command. The adapter now distinguishes
  document and command limits and advertises smaller batch limits.

## Original failures by request

Each row groups methods with the same set of failing clients in the expanded
baseline. Version ranges refer only to the tested releases in the table above.

| Affected PyMongo clients | Cases per client | Requests |
| --- | ---: | --- |
| All seven | 15 | Invalid filters, missing cursor, duplicate key, immutable ID, 18 MiB batch, partial insert errors, invalid write concern, raw query error, three unacknowledged write types, ordered unacknowledged bulk success and failure, unordered bulk errors, conflicting updates |
| 3.7.2 through 4.20.3 | 11 | Single BSON insert, large frames, separate namespaces, ordered mixed bulk, replacements, session and concerns, arrays, multi-update with collation, single update and no-op, upsert, deletes |
| All four 3.x releases | 2 | Raw batches and exhaust reads |
| 3.7.2, 3.9.0, 3.11.4 | 1 | Legacy CRUD helpers |
| 3.11.4 through 4.20.3 | 1 | Write hints |
| All three 4.x releases | 1 | Write variables and comments |
| 4.10.1 and 4.20.3 | 2 | Client bulk writes and partial failures |
| 4.20.3 | 1 | Sorted update and replacement |

## Scope

The tests exercise inserted IDs, BSON round trips, projections, sorting,
pagination, raw and exhaust reads, getMore, killCursors, count, distinct,
find-and-modify operations, update operators and array filters, upserts,
replacements, deletes, sessions, acknowledged and unacknowledged writes,
partial failures, and bulk writes across namespaces. Reads check the state
left by writes. The suite sends no aggregation pipelines.

[Run the matrix](../README.md#pymongo-end-to-end-tests) to see the exact
driver and server patch versions selected on a later run. This evidence
covers the listed standalone environment. Replica sets, sharding, transactions,
authentication and TLS were outside this run.
