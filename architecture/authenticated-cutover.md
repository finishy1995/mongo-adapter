# Authenticated writer changes

[Application login](../README.md#application-login) and [configuration reload](../README.md#configuration-reload) have separate roles. The application signs in on a MongoDB socket. The administrator uses one private HTTP listener and one bearer token for both account management and reload. Turning off application login leaves reload and its authentication in place.

## Provisioning

1. Provision the MongoDB accounts and grants on each deployment. A parsed target without credentials uses each application's enrolled username and password. For a shared service account, provide both credentials on that target. Check the resulting permissions before assigning reads or writes.
2. Configure a forward endpoint with plain host addresses and a replica set name where applicable. Keep its URI free of credentials. Set `auth-enabled: true`, a writable private account directory and a private administration listener.
3. Register each application account with `PUT /auth/users` on every adapter. A forward writer verifies the submitted credentials through a short-lived Go driver connection before saving them. With a parsed writer, enrollment is local. The API leaves MongoDB users and grants unchanged.
4. Protect the account API with loopback access or a trusted TLS terminator. Its built-in HTTP listener receives the password in the request body. Exclude request bodies and authorization headers from logs. Use a private network or encrypted tunnel for application and raw forward traffic. Parsed targets can use TLS through their URIs.

## Credentials and connection pools

MongoDB drivers [authenticate individual sockets](https://specifications.readthedocs.io/en/latest/auth/auth/). A [SCRAM](https://www.mongodb.com/docs/manual/core/security-scram/) proof answers a particular challenge. Two servers can use different salts for identical accounts. The application keeps its plaintext password and the adapter cannot replay the proof on another server.

The [account registry](../auth/store.go) creates independent salted SCRAM verifiers at enrollment. It also [encrypts the credential](../auth/secrets.go) with AES-256-GCM and a random nonce. The authentication database, username, forward source identifier and enrollment salt bind the ciphertext to that account. The adapter creates a separate random local key at `<auth-file>.key`. The registry and key use mode `0600`. Restrict access to both and their backups. **Possession of both files permits password recovery.** HTTP token rotation leaves this key unchanged.

For [parsed targets](../network/credentials.go), the target's explicit fields take precedence over URI credentials. Missing values come from the authenticated enrollment. A URI `authSource` can select another authentication database. When a credential depends on the enrollment, the worker lazily opens a separate driver pool per target and enrollment. The driver negotiates a fresh login with that deployment. A separate client handles discovery and health probes. A probe cannot establish application privileges.

## How a socket becomes authorized

The [wire handler](../protocol/auth.go) validates the actual command and rebuilds discovery requests before contacting a shared driver. Omitting the [speculative reply](https://specifications.readthedocs.io/en/latest/mongodb-handshake/handshake/#speculative-authentication) lets drivers start ordinary SASL on the application socket. A username supplied during discovery grants no access.

| Writer | Login and dispatch |
| --- | --- |
| Forward | The [socket worker](../network/auth.go) opens a dedicated connection and forwards SCRAM. It checks [connectionStatus](https://www.mongodb.com/docs/manual/reference/command/connectionstatus/) on that connection. Exactly one authenticated username and database must match an enrolled account. When the enrollment came from another writer, the worker also verifies the saved credential against the current source. |
| Parse | The adapter checks the client's proof against its local registry. The worker selects the appropriate parsed pool for each operation, including reads, retries and transactions. |

The [router](../network/routes.go) checks login before choosing a destination, continuing a cursor or admitting a write. Unauthenticated commands receive code 13. A rejected login clears previous authorization and returns code 18. A forbidden unacknowledged write closes the socket. Authentication payloads stay outside the compatibility observer.

## Switching and revocation

- A route change uses the [normal transaction rules](../README.md#transactions-during-a-writer-change). A queued write or first transaction statement checks the current configuration and account before dispatch. Read-share changes leave active transactions on the writer.
- A partial SASL login must start again if the backend changes. A verified socket can continue on parsed pools after promotion. When switching to a forward writer, clients without an authenticated raw connection to it must reconnect.
- A fresh local login has no raw source connection. Its residual forward read share falls back to the parsed writer. Finish source cursors before removing or replacing their owner.
- Rotate a password with `PUT` or revoke access with `DELETE /auth/users`. Both invalidate that enrollment and retire its inherited pools. Coordinate password changes on each adapter and database. Admin mutations are serialized with reloads.

## Verification

Run the focused suite from the repository root on Unix.

```sh
go test -race ./auth ./network ./protocol . -run 'Test(PrivateStore|SealedCredential|RejectBadStoreAndCredentials|SingleTargetLoginURI|AuthenticatedCutover|InheritedCutover|InheritedTargetCredentials|TargetCredentialPriority|RevokeHeldWrite|InspectLogin|AuthenticatedUser|AccountAdministration|AuthConfigAndReload|FullConfigurationReload|TransactionAcrossReloadAndQueuedWrite)$' -count=1
```

The [socket tests](../network/auth_test.go) use the Go driver and simulated servers on ephemeral loopback ports. They cover SCRAM-SHA-256 and SCRAM-SHA-1, separate salts, per-user pool reuse, explicit overrides, split reads, writer changes in both directions and revocation. Real MongoDB role enforcement, TLS termination and production failover remain unverified.
