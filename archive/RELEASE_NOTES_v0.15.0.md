# Release v0.15.0

This is the pre-`v1.0.0` API finalization release. It delivers a comprehensive pass for Go idioms, MQTT v5.0 spec compliance, and API consistency across handlers, options, tokens, authentication, persistence, and error types so the public surface is ready to freeze for `v1.0.0`.

---

## ⚠️ Breaking Changes

### Handlers & Context

- **`MessageHandler` Signature**: Moved the per-handler `context.Context` out of `Message.Context` and into the first parameter of `MessageHandler`:
  ```go
  // Before
  func(c *mq.Client, msg mq.Message) { ctx := msg.Context }

  // After
  func(ctx context.Context, c *mq.Client, msg mq.Message) { ... }
  ```
  `Message.Context` has been removed so `Message` is a pure data value and `HandlerInterceptor` chains can propagate context directly.

### Options & Subscriptions

- **`WithWill` Uses `WillOption`**: Replaced `WithWill`'s variadic `...*Properties` and the top-level `WithWillDelayInterval` `Option` with `WillOption` (`WithWillProperties` and `WithWillDelayInterval`):
  ```go
  mq.WithWill("status/offline", []byte("dead"), mq.AtLeastOnce, true,
      mq.WithWillDelayInterval(30),
      mq.WithWillProperties(props),
  )
  ```
- **`WithSubscription` Positional QoS**: Added a positional `qos QoS` parameter to `WithSubscription(topic, qos, handler, opts...)` to match `Client.Subscribe`, and removed `WithSubscriptionQoS`.
- **Option & Callback Polish**:
  - `WithOnServerRedirect` callback now receives `(c *Client, serverURI string)` to match `WithOnConnect` and `WithOnConnectionLost`.
  - `WithMaxAuthExchanges` now takes `int` instead of `uint16`.
  - `WithPermissions` renamed to `WithFileStorePermissions`.
  - `WithSubscriptionIdentifier` and `Properties.SubscriptionIdentifier` now use `uint32` instead of `int`.

### Client Accessors, Tokens & Persistence

- **`Client.GetStats` → `Client.Stats`**: Renamed to follow Go getter conventions.
- **`Client.ServerKeepAlive()` Return Type**: Changed from `uint16` to `time.Duration`.
- **`Token.Properties()`**: Added `Properties() *Properties` to the `Token` interface to expose MQTT v5.0 acknowledgment properties (`PUBACK`, `PUBREC`, `PUBCOMP`, `SUBACK`, `UNSUBACK`). Custom `Token` implementations must add this method (or use `mq.NewCompletedToken` for test doubles).
- **`PersistedPublish.Properties`**: Removed the duplicate `PublishProperties` struct in favor of `*Properties`.

### Enhanced Authentication (`Authenticator`)

- **Context & Mutual Auth Support**:
  - `InitialData(ctx context.Context) ([]byte, error)` and `HandleChallenge(ctx context.Context, challengeData []byte, reasonCode ReasonCode) ([]byte, error)` now accept a `context.Context`.
  - `Complete(ctx context.Context, authData []byte) error` now receives `ctx` and the server's final `AuthenticationData` and returns an `error` so mutual-authentication mechanisms can verify server proofs; returning an error fails `Dial` or drops the connection with `ReasonCodeNotAuthorized`.

### Errors & MQTT v5.0 Reason Codes

- **`MqttError` → `Error`**: Renamed `mq.MqttError` to `mq.Error` and renamed `Error.Message` to `Error.ReasonString` to match `DisconnectError` and `Properties`.
- **`DisconnectError.SessionExpiryInterval`**: Changed from `uint32` to `*uint32` so an explicit `0` is distinguishable from an omitted property (`nil`).
- **MQTT v5.0 `ReasonCode` Spec Fixes**:
  - Fixed `0x88` to `ReasonCodeServerUnavailable` (was `ReasonCodeServerMovedConnack`).
  - Fixed off-by-one codes `0x8F`–`0x91` (`ReasonCodeTopicFilterInvalid`, `ReasonCodeTopicNameInvalid`, `ReasonCodePacketIdentifierInUse`), added `0x92` (`ReasonCodePacketIdentifierNotFound`), and removed the non-standard `ReasonCodeTopicAliasExceeded`.
  - Un-truncated `ReasonCodeReceiveMaximumExceeded`, `ReasonCodeConnectionRateExceeded`, `ReasonCodeSubscriptionIDNotSupported`, and `ReasonCodeWildcardSubNotSupported`.

---

## ✨ Improvements & Bug Fixes

- **Unified Connection Refusal Errors**: The five connection-refusal sentinel errors (`ErrUnacceptableProtocolVersion`, `ErrIdentifierRejected`, `ErrServerUnavailable`, `ErrBadUsernameOrPassword`, `ErrNotAuthorized`) now wrap `ErrConnectionRefused`, and MQTT v5.0 `CONNACK` codes `0x84`–`0x88` map to them consistently.
- **Populated ACK Error Properties**: Rejected MQTT v5.0 `PUBACK`, `PUBREC`, `SUBACK`, and `UNSUBACK` packets now populate `ReasonString` and user properties on `*mq.Error`.
- **Integration Test Stability**: Eliminated parallel port-collision flakes when starting Mosquitto containers in `integration/setup_test.go` by binding `:0`, tracking allocated ports under a mutex, and retrying container startup on ephemeral port collisions.

---

## 📚 Documentation

- Aligned `doc.go`, `docs/getting_started.md`, `docs/patterns.md`, `docs/observability.md`, `docs/interceptors.md`, `docs/persistence.md`, `docs/auth.md`, and `docs/client_configuration_best_practices.md` with the finalized API.
- Fixed `UserProperties` map iteration in `docs/observability.md` and added `mq.WithAlias()` to the outgoing Topic Aliases example in `docs/patterns.md`.
- Added Error Handling and Connection & Server Inspection sections to `docs/getting_started.md`, and documented `NewCompletedToken`, `WithFileStorePermissions`, `DialFunc`, and `MatchTopic`.

---

## 📦 Installation

```bash
go get github.com/gonzalop/mq@v0.15.0
```
