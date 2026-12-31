# Authenticated forward cutover

Enable [application login](../README.md#application-login) before migrating a source that requires SCRAM. The same client URI works across a forward-to-parse switch. Existing verified sockets retain their login, and new sockets authenticate locally once the parsed writer takes over.

## Provisioning

1. Provide at least one identical SCRAM account on the adapter and every target. Match the username, password, authentication database and mechanism. Check privileges independently. Use SCRAM-SHA-256 where available.
2. Configure the forward endpoint with plain host addresses and the replica set name where applicable. Configure each parsed URI with the service identity that should execute commands. All admitted applications share that target's service privileges, including for split reads. Use separate deployments of the adapter if the applications require different privileges.
3. Enable `auth-enabled` and set the verifier path, account management token file and private HTTP listener. Use a separate reload token. These are startup settings. A reload, including a forced one, cannot change them.
4. Register each application account with `PUT /auth/users` on each adapter. With a forward writer, the adapter first signs in through a short-lived Go driver connection and checks the resulting identity. A failed check leaves the registry unchanged. With a parsed writer, enrollment is local. The API never modifies the database's users or roles.
5. Test permission boundaries before assigning reads to another deployment and again before switching. A successful login or health probe alone cannot establish the permissions required by a workload.

Protect the account API with loopback access or a trusted TLS terminator. The built-in HTTP listener receives the password in the request body. Keep it out of request logs. Protect application and forward traffic on a private network or encrypted tunnel. The raw forward endpoint uses plain TCP. Parsed targets can use TLS through their URIs.

## How a socket becomes authorized

MongoDB drivers [authenticate individual sockets](https://specifications.readthedocs.io/en/latest/auth/auth/). A [SCRAM](https://www.mongodb.com/docs/manual/core/security-scram/) proof answers one server challenge. Even servers with identical accounts can have different salts. A proof from a client cannot be reused to sign in to a different backend.

The [wire protocol handler](../protocol/auth.go) validates the command and rebuilds discovery requests before contacting a shared driver. The handshake can negotiate SCRAM mechanisms. Omitting the [speculative reply](https://specifications.readthedocs.io/en/latest/mongodb-handshake/handshake/#speculative-authentication) lets drivers start ordinary SASL on the application socket. A username supplied during discovery grants no access.

| Active writer | Login and dispatch |
| --- | --- |
| Forward | The [socket worker](../network/auth.go) opens a dedicated source connection, performs discovery and forwards the client's SCRAM exchange on it. After successful completion, the worker checks [connectionStatus](https://www.mongodb.com/docs/manual/reference/command/connectionstatus/) on that same socket. Exactly one authenticated username and database must match an account enrolled for this source. Raw operations continue on that socket. |
| Parse | The adapter verifies the client's SCRAM proof against the [local registry](../auth/store.go). Parsed commands use the existing target pools. No application password is needed to check out a connection. |

The [router](../network/routes.go) checks the login before selecting a read destination, continuing a cursor, observing a command or admitting a write or transaction. Unauthenticated commands receive code 13. A failed login clears any previous authorization and returns code 18. If a forbidden write cannot receive a reply, the adapter closes the connection. Authentication payloads stay outside the compatibility observer.

## Switching and revocation

- The router checks the account again when a held write or first transaction statement leaves the queue. A forced switch cannot bypass the login check. Existing transactions follow the [normal interruption rules](../README.md#transactions-during-a-writer-change).
- If the writer changes during SASL, the client must start a new login. A verified application socket can continue on parsed pools after promotion. No proof is replayed.
- An existing authenticated source socket can finish source reads and cursors. A new local login has no source socket. Its residual forward read share falls back to the parsed writer. An operation requiring a specific raw cursor cannot use an anonymous connection. Set the source read share to zero and finish outstanding cursors before retiring the source.
- Rotate the password with another `PUT`, or revoke access with `DELETE /auth/users`. Both invalidate the affected account on the adapter before its next dispatch. Commands already sent can finish. Source-side changes do not synchronize automatically. Coordinate changes on each adapter and database, and enroll again if the forward endpoint changes.
- The private JSON file contains usernames, authentication databases, independent random salts, iteration counts, SCRAM stored keys and server keys, plus a source identifier for forward enrollments. Updates replace the file atomically with mode `0600`. Keep it and its backups private. The registry contains no plaintext passwords. Parsed URI secrets and HTTP tokens require their own protection.

## Verification

Run the focused suite from the repository root on Unix.

```sh
go test -race ./auth ./network ./protocol . -run 'Test(PrivateStore|RejectBadStoreAndCredentials|SingleTargetLoginURI|AuthenticatedCutover|RevokeHeldWrite|InspectLogin|AuthenticatedUser|AccountAdministration|AuthConfigAndReload)$' -count=1
```

The [socket tests](../network/auth_test.go) use the Go driver and simulated MongoDB wire servers on ephemeral loopback ports. They cover SCRAM-SHA-256 and SCRAM-SHA-1 in both modes, split reads, promotion, transaction interruption and queueing, rejected logins, rotation and revocation. The tests use independent salts and model an authenticated connection per socket. Real MongoDB role enforcement, TLS termination and production failover remain unverified.
