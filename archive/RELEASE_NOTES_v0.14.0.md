# Release v0.14.0

This release focuses on security and reliability hardening as we let the API and implementation bake ahead of `v1.0.0`. It prevents silent MQTT v3.1.1 authentication downgrades, hardens MQTT v5.0 `AUTH` handling and `FileStore` path validation, tightens packet/ACK validation and shutdown/reconnect edge cases, and fixes several bugs in examples and tests.

---

## 🔒 Security

- **No v3.1.1 Downgrade with `WithAuthenticator`**: When `WithAuthenticator` is configured, `DialContext` with `WithAutoProtocolVersion(true)` no longer falls back from MQTT v5.0 to v3.1.1 if the broker rejects v5.0, preventing silent bypass of enhanced authentication.
- **Hardened MQTT v5.0 `AUTH` State Handling**: Tracks client-initiated re-authentication and connection-scoped in-flight challenges so overlapping `Reauthenticate` calls return an error, and unsolicited, concurrent, or malformed server `AUTH` packets (such as alternating `AUTH(0x18)`/`AUTH(0x00)` floods or `AUTH(Success)` mid-challenge) drop the connection with `ProtocolError` instead of resetting counters or spawning unbounded goroutines. In-flight `HandleChallenge` goroutines are scoped to the active connection, and queued `AUTH` packets are skipped on reconnect resend so stale responses cannot leak into a new session.
- **Strict `AuthenticationMethod` Validation (MQTT v5.0 §3.15.2.2.2)**: Both the initial handshake and ongoing `AUTH` handling now require `AuthenticationMethod` to be present and match the configured `Authenticator`.
- **`FileStore` Client ID Path Validation**: `NewFileStore` now rejects `"."`, path separators (`/` and `\`), and traversal segments (`..`), and verifies that the resolved store directory remains a direct child of `baseDir`.

---

## 🐛 Bug Fixes

### Protocol Compliance & Packet Validation

- **Pending Operation Type & QoS Validation on Server ACKs**: `PUBACK`, `PUBREC`, `SUBACK`, and `UNSUBACK` handlers now validate the pending operation's packet type and QoS so mismatched server ACKs cannot corrupt `inFlightCount` or drop unrelated pending operations.
- **Stricter Packet & Property Validation**:
  - `FixedHeader.WriteTo` rejects `RemainingLength` values outside `[0, 268435455]`.
  - Invalid `0`/`1` byte property values (`>1`) and forbidden zero values for `ReceiveMaximum`, `MaximumPacketSize`, and `SubscriptionIdentifier` are rejected as `*packets.ProtocolError` (so v5.0 clients send `DISCONNECT 0x82`).
  - v3.1.1 `UNSUBACK` rejects trailing bytes, and `ReadPacket` validates the packet type before allocating or reading the packet body.

### Connection Lifecycle, Persistence & Options

- **Safe `SessionStore` Shutdown & In-Flight Publish Rollbacks**: Tracks in-flight QoS > 0 publishes so `Disconnect` waits for rollbacks before closing the store, and guards `SessionStore` flush and close so the store is closed at most once.
- **Preserved `AssignedClientID` & `SessionExpiryInterval` Across Reconnects**: MQTT v5.0 `AssignedClientID` and `SessionExpiryInterval` are now preserved when a `CONNACK` carries empty (`nil`) properties.
- **Handshake Failure & Write Loop Cleanup**: `c.conn` is cleared under `connLock` when `performHandshake` or `validateConnack` fails, and stale inbound ACKs from prior sessions are skipped during `writeLoop` shutdown flush.
- **Option Safety & Deep Cloning**:
  - `DialContext` defaults a `nil` logger (`WithLogger(nil)`) to a discard logger instead of panicking.
  - `WithWill` preserves a prior `WillDelayInterval` when called after `WithWillDelayInterval`.
  - `WithProperties`, `WithWill`, and `WithDisconnectProperties` deep-clone caller `*Properties` to prevent aliasing and data races.

---

## 📚 Documentation, Examples & Testing

- **Documentation**: Updated [`docs/auth.md`](../docs/auth.md) and [`docs/getting_started.md`](../docs/getting_started.md) to document the no-downgrade rule and re-authentication constraints.
- **Examples**: Fixed `ConnectTimeout` units (`2s` vs `2µs`) in `examples/errors`, preserved credentials and guarded channel close with `sync.Once` in `examples/persistent`, validated and capped PBKDF2 iterations in `examples/scram_auth`, and fixed a handler channel send leak in `examples/websocket`.
- **Tests & CI**: Added unit tests covering all auth, packet, and lifecycle fixes (`auth_test.go`, `p1_fixes_test.go`, `p2_fixes_test.go`, `internal/packets/p2_fixes_test.go`) and an integration test verifying `AssignedClientID` and `SessionExpiryInterval` persistence across reconnects. Replaced racy sleeps and tight timeouts with deterministic synchronization, enabled `check-latest` in CI `setup-go`, and updated integration test module dependencies (`integration/go.mod`, `integration/go.sum`).

---

## 📦 Installation

```bash
go get github.com/gonzalop/mq@v0.14.0
```
