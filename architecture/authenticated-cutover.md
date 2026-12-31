# Authenticated forward cutover

**Research result.** An existing application socket can continue after a writer change if the adapter can map its verified identity to a separately authenticated, equivalently authorized pool on the new writer. A new application socket can authenticate against the new writer without contacting the old one. The [loopback prototype](../network/auth_proof_test.go) demonstrates this for one account and SCRAM-SHA-256. It is compiled only by Go tests. There is no production flag for this feature.

## Why simply allowing SASL is unsafe

MongoDB drivers [authenticate each application socket](https://specifications.readthedocs.io/en/latest/auth/auth/#authentication) and keep monitoring sockets separate. [SCRAM](https://www.mongodb.com/docs/manual/core/security-scram/) uses a fresh challenge and a per-user salt. Forwarding the conversation authenticates that particular upstream connection. It gives the adapter neither a reusable password nor a login on another server. Even matching usernames and passwords on both servers do not transfer an authenticated socket.

The current [live handshake](../protocol/message.go) builds a sanitized reply from a shared control client. [Live inspection](../protocol/live.go) refuses SASL and speculative authentication. The [routing worker](../network/routes.go) can send a read to a parsed pool before any forward write. Removing the refusal alone would let an anonymous connection use the pool's privileges. The HTTP bearer token authorizes routing changes only.

## Proposed first deployment

Use one application principal per private listener. Provision its application login on both deployments before migrating. Use the same application credentials if new clients must reconnect without a configuration change. Give every parsed target a dedicated pool with the approved permissions for that principal. Verify permissions independently on each deployment. Matching names do not establish equivalent access. A multi-user listener would need explicit mappings and separate pools for each authorized identity on each target.

| Stage | Required behavior |
| --- | --- |
| Discovery | Permit only a validated handshake before login, plus the authentication exchange. Advertise the adapter endpoint and compatible wire limits. Keep authentication payloads out of logs, metrics, compatibility analysis and error responses. |
| Authentication | Pin the conversation to a single socket on the current writer. Relay mechanism negotiation and SCRAM on that socket. The [handshake specification](https://specifications.readthedocs.io/en/latest/mongodb-handshake/handshake/#speculative-authentication) also permits omitting the speculative reply and completing authentication through ordinary SASL. |
| Identity check | Require successful completion and read [`connectionStatus.authInfo.authenticatedUsers`](https://www.mongodb.com/docs/manual/reference/command/connectionstatus/) on that same socket. Require exactly one allowed [authentication database and username](https://www.mongodb.com/docs/manual/core/security-users/#authentication-database). A claimed username in the handshake cannot authorize access. |
| Forward traffic | Keep using the authenticated socket for raw operations. Deny every data path until verification, including split reads, cursor commands, transactions, legacy operations and unacknowledged writes. A lost raw socket must never silently redial as an anonymous user. |
| Cutover | Complete account and target checks before pausing writes. Keep the verified identity on the downstream socket. Recheck its target mapping after the pause before dispatching any held work. Abort a partial login that crosses a writer change and require a new connection. Neither `force` nor a successful health check can override identity validation. |
| After promotion | New clients authenticate on a dedicated connection to the new writer. Close this authentication connection after verification and use the corresponding parsed pool. Existing verified clients can use that pool without replaying SCRAM. Retire the old deployment only after its remaining reads and cursors have ended. |

If a mapped account cannot be provisioned with acceptable permissions, keep the authenticated forward route fixed and arrange a client pool reconnect to the new deployment with its own credentials. Never turn off database access control to enable migration.

## Reproduce the experiment

From the repository root on Unix, run

```sh
go test -race ./network -run '^TestAuthenticatedCutoverProof$' -count=1
```

The test uses the Go driver and two in-memory wire servers on ephemeral loopback ports, with separate salts, per-socket SCRAM conversations and a single explicit mapping. It verifies the following results.

- Before promotion, an authenticated client writes on the original forward socket and reads through an authenticated parsed pool.
- An anonymous client, a different authenticated username and the same username in a different authentication database cannot use those routes.
- After promotion the existing client writes through the parsed pool without a second login. A fresh connection authenticates against the new writer. The source login count stays unchanged. An incorrect password or missing credentials cannot authorize a request.

The experiment uses direct local addresses, explicit SCRAM-SHA-256 and the ordinary SASL fallback. It models authentication and routing, without implementing MongoDB role enforcement. It does not establish compatibility with real deployments.

Before enabling this path in the binary, implement strict pre-authentication frame validation, protected transport including target TLS and discovery, mechanism negotiation for supported client versions, secret handling, identity-scoped cursors and sessions, and invalidation on logout, revocation or socket loss. Test failover and a switch between SASL steps. Use isolated authenticated replica sets to verify actual allowed **and denied** database, collection and command permissions before and after promotion. Require a defined revocation policy for already authenticated sockets.
