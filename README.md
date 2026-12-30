# mongo-adapter

A Go proxy for MongoDB command traffic. It accepts plain TCP from trusted clients and uses the MongoDB Go driver for the upstream connection, including TLS and credentials configured in the URI.

## Run

With Go 1.24+ and a MongoDB server on port 27017, run the adapter on a different port.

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

## Compatibility and tests

Supports `OP_QUERY` commands on `<db>.$cmd` and `OP_MSG` with one kind 0 document. Document sequences, checksums, compression and client transactions are unsupported. The legacy `getnonce` reply is for compatibility only.

```sh
go test -race -cover ./...
go vet ./...
```

Tests use a mock upstream. On Unix, the official Go driver and mgo also exercise the proxy over loopback TCP. No running MongoDB or Atlas account is required.

[Deployment diagram](architecture/normal.drawio.png) · [Cross-region diagram](architecture/cross-region.drawio.png) · Apache 2.0
