# Getting Started & Usage Guide

This guide covers the core operations of the `mq` library: connecting, publishing, subscribing, and proper resource management.

## Quick Start

```go
package main

import (
    "context"
    "fmt"
    "log/slog"
    "os"
    "time"

    "github.com/gonzalop/mq"
)

func main() {
    // 1. Connect to server
    client, err := mq.Dial(
        "tcp://localhost:1883",
        mq.WithClientID("my-client"),
        mq.WithKeepAlive(60*time.Second),
    )
    if err != nil {
        slog.Error("Failed to connect", "error", err)
        os.Exit(1)
    }
    defer client.Disconnect(context.Background())

    // 2. Subscribe to a topic
    token := client.Subscribe(context.Background(), "sensors/+/temperature", mq.AtLeastOnce, func(ctx context.Context, c *mq.Client, msg mq.Message) {
        fmt.Printf("Topic: %s, Payload: %s\n", msg.Topic, string(msg.Payload))
    })

    // Wait for subscription to complete
    if err := token.Wait(context.Background()); err != nil {
        slog.Error("Subscription failed", "error", err)
        os.Exit(1)
    }

    // 3. Publish a message
    pubToken := client.Publish(context.Background(), "sensors/living-room/temperature", []byte("22.5"), mq.WithQoS(mq.AtLeastOnce))
    pubToken.Wait(context.Background())

    time.Sleep(2 * time.Second)
}
```

## Connecting

The `Dial` and `DialContext` functions establish a connection to the MQTT server. They return a `Client` instance that is ready for use.

```go
client, err := mq.Dial(server, options...)
// OR
client, err := mq.DialContext(ctx, server, options...)
```

> [!TIP]
> **Pro-Tip: Reconnection Safety**
> For critical subscriptions, prefer using `mq.WithSubscription(topic, qos, handler)` within your `mq.Dial` options. This guarantees the handler is attached *before* the client connects to the broker, ensuring you don't miss any "immediate" messages delivered by the broker upon session resumption.

### Supported URI Schemes
- `tcp://` or `mqtt://` - Unencrypted (default port 1883)
- `tls://`, `ssl://`, or `mqtts://` - Encrypted with TLS (default port 8883)

### Connection Options
- `WithAutoReconnect(bool)` - Enable/disable auto-reconnect (default: true).
- `WithAutoProtocolVersion(bool)` - Enable/disable automatic protocol version negotiation (default: true; disabled when `WithAuthenticator` is set).
- `WithAuthenticator(authenticator)` - Set custom authenticator for MQTT v5.0 Enhanced Authentication. See **[Enhanced Authentication](auth.md)** for details.
- `WithCleanSession(bool)` - Set clean session flag (default: true).
- `WithClientID(id string)` - Set client identifier.
- `WithConnectTimeout(duration time.Duration)` - Set connection timeout (default: 30s).
- `WithConnectUserProperties(props map[string]string)` - Set user properties for the CONNECT packet (v5.0).
- `WithConnectUserProperty(key, value string)` - Add an ordered/duplicate user property for the CONNECT packet (v5.0).
- `WithCredentials(username, password string)` - Set authentication.
- `WithDefaultPublishHandler(handler)` - Set fallback handler for unexpected messages.
- `WithDialer(d ContextDialer)` - Set custom dialer (e.g. for WebSockets or proxy). Wrap a plain function with `mq.DialFunc`.
- `WithKeepAlive(duration time.Duration)` - Set MQTT keepalive interval (default: 60s).
- `WithHandlerInterceptor(interceptor)` - Add an interceptor for incoming messages. See **[Interceptors](interceptors.md)** for detailed usage.
- `WithHandlerTimeout(duration time.Duration)` - Set maximum time a message handler is allowed to run (default: 0/unlimited).
- `WithPublishInterceptor(interceptor)` - Add an interceptor for outgoing messages. See **[Interceptors](interceptors.md)** for detailed usage.
- `WithIncomingQueueSize(size int)` - Set internal incoming buffer size (default: 100).
- `WithOutgoingQueueSize(size int)` - Set internal outgoing buffer size (default: 1000).
- `WithLogger(logger *slog.Logger)` - Set custom `log/slog` Logger.
- `WithMaxAuthExchanges(limit int)` - Limit AUTH packet exchanges during enhanced authentication (default: 10).
- `WithMaxHandlerConcurrency(concurrency int)` - Limit the number of simultaneous message handler goroutines (default: 100).
- `WithMaxIncomingPacket(max int)` - Set maximum incoming packet size (default: 1MB) and advertise `MaximumPacketSize` in v5.0 CONNECT properties.
- `WithMaxPayloadSize(bytes int)` - Set maximum outgoing payload size (default: 1MB).
- `WithMaxTopicLength(bytes int)` - Set maximum topic length (default: 1024).
- `WithMinStableConnectionDuration(duration time.Duration)` - Set minimum uptime before a connection is deemed stable (default: 5s). Drops earlier escalate backoff; pass negative duration to disable.
- `WithOnConnect(func)` - Set callback for successful connection.
- `WithOnConnectionLost(func)` - Set callback for connection loss.
- `WithOnServerRedirect(func(c *mq.Client, serverURI string))` - Set callback when the server redirects via `ServerReference` (v5.0).
- `WithProtocolVersion(version ProtocolVersion)` - Set MQTT protocol version (default: v5.0).
  - `mq.ProtocolV311` (4) - MQTT v3.1.1
  - `mq.ProtocolV50` (5) - MQTT v5.0
- `WithQoS0LimitPolicy(policy)` - Set reliability policy for QoS 0 (default: Drop).
  - `mq.QoS0LimitPolicyDrop` - Drop messages if buffer is full (non-blocking).
  - `mq.QoS0LimitPolicyBlock` - Block until space is available (reliable).
- `WithReceiveMaximum(max uint16, policy LimitPolicy)` - Set maximum concurrent unacknowledged messages (Flow Control) (v5.0).
  - `mq.LimitPolicyIgnore` (Default/Recommended) - Log warning on overflow.
  - `mq.LimitPolicyStrict` - Disconnect on overflow.
- `WithReconnectBackoff(initial, max time.Duration, jitter bool)` - Set auto-reconnection initial backoff, max ceiling, and Full Jitter (defaults: 1s, 2m, true).
- `WithRequestProblemInformation(bool)` - Request extended error details (v5.0).
- `WithRequestResponseInformation(bool)` - Request response topic info (v5.0).
- `WithSessionExpiryInterval(seconds)` - Set session expiration time (v5.0).
- `WithSessionStore(store)` - Set storage backend for persistence.
- `WithSubscription(topic, qos, handler, opts...)` - Register persistent subscription.
- `WithTLS(config)` - Set TLS configuration.
- `WithTopicAliasMaximum(max)` - Set max topic aliases to accept (v5.0).
- `WithWill(topic, payload, qos, retained, opts...)` - Set Last Will and Testament (supports `WithWillProperties`, `WithWillDelayInterval`).
- `WithWriteTimeout(duration time.Duration)` - Set write deadline for outgoing packets (default: 30s).

### Example with Limits
```go
client, err := mq.Dial("tcp://localhost:1883",
    mq.WithClientID("my-client"),
    mq.WithProtocolVersion(mq.ProtocolV50),
    mq.WithMaxPayloadSize(1024*1024),          // Limit to 1MB payloads
    mq.WithReceiveMaximum(100, mq.LimitPolicyIgnore), // Limit concurrent incoming messages
    mq.WithOutgoingQueueSize(5000),             // Increase internal buffer for bursts
    mq.WithQoS0LimitPolicy(mq.QoS0LimitPolicyBlock), // Ensure zero drops for QoS 0
)
```

## Interceptors (Middleware)

The library supports an interceptor pattern (middleware) for both incoming and outgoing messages. This is useful for cross-cutting concerns like logging, metrics, or tracing (OpenTelemetry).

For a detailed guide and more examples, see **[Interceptors & Middleware](interceptors.md)**.

```go
// Handler Interceptor (Incoming)
loggingInterceptor := func(next mq.MessageHandler) mq.MessageHandler {
    return func(ctx context.Context, c *mq.Client, m mq.Message) {
        log.Printf("Received: %s", m.Topic)
        next(ctx, c, m)
    }
}

// Publish Interceptor (Outgoing)
tracingInterceptor := func(next mq.PublishFunc) mq.PublishFunc {
    return func(ctx context.Context, topic string, payload []byte, opts ...mq.PublishOption) mq.Token {
        // Add tracing headers or audit logging
        return next(ctx, topic, payload, opts...)
    }
}

client, _ := mq.Dial(uri,
    mq.WithHandlerInterceptor(loggingInterceptor),
    mq.WithPublishInterceptor(tracingInterceptor),
)
```

## Publishing

```go
token := client.Publish(ctx, topic, payload, options...)
```

### Options
- `WithQoS(qos QoS)` - Set QoS level (`mq.AtMostOnce`, `mq.AtLeastOnce`, or `mq.ExactlyOnce`). Default is `mq.AtMostOnce`.
- `WithRetain(bool)` - Set retain flag. Default is false.

### MQTT v5.0 Options

For details on advanced patterns using these options, see **[MQTT 5.0 Advanced Patterns](patterns.md)**.

- `WithAlias()` - Enable topic alias optimization (Client-side).
- `WithContentType(contentType string)` - Set MIME content type.
- `WithCorrelationData(data []byte)` - Set correlation data for matching requests/responses.
- `WithMessageExpiry(seconds uint32)` - Set message expiry interval.
- `WithPayloadFormat(format PayloadFormat)` - Set payload format (`mq.PayloadFormatBytes` or `mq.PayloadFormatUTF8`).
- `WithProperties(props *mq.Properties)` - Set multiple properties at once.
- `WithResponseTopic(topic string)` - Set response topic for request/response pattern.
- `WithUserProperty(key, value string)` - Add custom user property.

### Example with Properties
```go
client.Publish(context.Background(), "sensors/temp", []byte("22.5"),
    mq.WithQoS(1),
    mq.WithContentType("text/plain"),
    mq.WithUserProperty("sensor-id", "temp-01"),
    mq.WithMessageExpiry(300),
)
```

## Subscribing

```go
token := client.Subscribe(ctx, topic, qos, handler, options...)
```

The handler receives messages:
```go
func(ctx context.Context, c *mq.Client, msg mq.Message) {
    // Process message
}
```

### Options
- `WithPersistence(bool)` - Set persistence (default: true). If false, subscription is ephemeral.
- `WithNoLocal(bool)` - Prevent receiving own messages (v5.0).
- `WithRetainAsPublished(bool)` - Keep Retain flag when forwarding (v5.0).
- `WithRetainHandling(handling RetainHandling)` - Control when to receive retained messages (`mq.RetainHandlingSend`, `mq.RetainHandlingSendIfNew`, `mq.RetainHandlingDoNotSend`) (v5.0).
- `WithSubscriptionIdentifier(id uint32)` - Set numeric identifier for this subscription (v5.0).
- `WithSubscribeUserProperty(key, value string)` - Add user property (v5.0).

### Wildcard Support
- `+` - Single-level wildcard (e.g., `sensors/+/temperature`)
- `#` - Multi-level wildcard (e.g., `sensors/#`)

You can also test topic filters locally with `mq.MatchTopic(filter, topic)`.

### Examples
```go
// Don't receive own messages (NoLocal)
client.Subscribe(context.Background(), "chat/room", 1, handler, mq.WithNoLocal(true))

// Control when to receive retained messages (RetainHandling: 2=Never)
client.Subscribe(context.Background(), "status/+", 1, handler, mq.WithNoLocal(false), mq.WithRetainHandling(2))
```

## Unsubscribing

```go
token := client.Unsubscribe(context.Background(), "sensors/temperature")
token.Wait(context.Background())
```

### Options (MQTT v5.0)

```go
// Unsubscribe with User Properties
token := client.Unsubscribe(context.Background(), "logs", mq.WithUnsubscribeUserProperty("reason", "done"))
token.Wait(context.Background())
```

## Disconnecting

`Disconnect` sends a DISCONNECT packet after any packets already queued, then
closes the connection. How long it waits for that packet to be written depends
on `ctx`:

- **`ctx` has a deadline:** it waits up to that deadline.
- **`ctx` has no deadline** (e.g. `context.Background()`): it waits at most
  1 second, so a stalled connection cannot block shutdown.

If the connection is closed before the DISCONNECT is written, the broker sees
an unexpected drop and publishes your Last Will. If you publish a burst right
before disconnecting over a slow link, give `Disconnect` more time:

```go
ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()
err := client.Disconnect(ctx)
```

```go
// Basic disconnect
err := client.Disconnect(ctx)

// MQTT v5.0 Disconnect with Reason Code, Session Expiry, and Properties
err := client.Disconnect(ctx,
    mq.WithReason(mq.ReasonCodeNormalDisconnect),
    mq.WithDisconnectSessionExpiry(3600),
    mq.WithDisconnectProperties(&mq.Properties{
        ReasonString: "Application shutting down",
    }),
)
```

## Token Interface

All async operations return a `Token` that supports `context.Context` and `select`.

```go
type Token interface {
    Wait(ctx context.Context) error // Block until complete
    Done() <-chan struct{}          // Channel for select statements
    Error() error                   // Get error after completion
    ReasonCode() ReasonCode         // MQTT v5.0 acknowledgment reason code
    Properties() *Properties        // MQTT v5.0 acknowledgment properties (nil if none or v3.1.1)
    Dropped() bool                  // True if dropped due to full QoS 0 buffer (QoS0LimitPolicyDrop)
}
```

Use `mq.NewCompletedToken(err)` when writing test doubles or returning an early result from a `PublishInterceptor`.

### Example with Select
```go
token := client.Publish(context.Background(), "topic", []byte("data"), mq.WithQoS(mq.AtLeastOnce))

select {
case <-token.Done():
    if err := token.Error(); err != nil {
        slog.Error("Publish failed", "error", err)
    } else if token.ReasonCode() == mq.ReasonCodeNoMatchingSubscribers {
        slog.Info("Message accepted with no active subscribers")
    }
case <-time.After(5 * time.Second):
    slog.Warn("Timeout")
}
```

## Error Handling

Errors returned by `Dial`, `Token.Wait`, `Token.Error`, and `OnConnectionLost` work with standard `errors.Is` and `errors.As`:

- **Protocol & Server Errors (`*mq.Error`)**: Includes `ReasonCode`, `ReasonString`, `ServerReference`, `UserProperties`, and `UserPropertyList`. Matches both `mq.ReasonCode` constants and sentinel errors via `errors.Is`.
- **Server-Initiated Disconnects (`*mq.DisconnectError`)**: Delivered to `OnConnectionLost` when an MQTT v5.0 broker sends a `DISCONNECT` packet (with `ReasonCode`, `ReasonString`, `SessionExpiryInterval`, `ServerReference`, and user properties).
- **Sentinel Errors**: Check common conditions with `errors.Is`, including `ErrConnectionRefused`, `ErrUnacceptableProtocolVersion`, `ErrIdentifierRejected`, `ErrServerUnavailable`, `ErrBadUsernameOrPassword`, `ErrNotAuthorized`, `ErrSubscriptionFailed`, `ErrClientDisconnected`, `ErrNoPacketIDsAvailable`, and server capability errors (`ErrServerNoWildcards`, `ErrServerNoRetain`, `ErrServerNoSharedSubs`, `ErrQoSExceedsServerMax`, `ErrPacketExceedsServerMax`).

```go
if err := token.Wait(ctx); err != nil {
    var mqErr *mq.Error
    if errors.As(err, &mqErr) {
        slog.Error("Broker rejected operation",
            "reason_code", mqErr.ReasonCode,
            "reason_string", mqErr.ReasonString,
        )
    }
    if errors.Is(err, mq.ErrNotAuthorized) {
        // Handle authorization failure (works on both v3.1.1 and v5.0)
    }
}
```

For a runnable walkthrough, see [examples/errors](../examples/errors).

## QoS Levels

The library supports all three MQTT QoS levels:
- **QoS 0** (`mq.AtMostOnce`): Fire and forget.
- **QoS 1** (`mq.AtLeastOnce`): Acknowledged delivery. (Recommended)
- **QoS 2** (`mq.ExactlyOnce`): Assured delivery.

```go
client.Subscribe(context.Background(), "sensors/temp", mq.AtLeastOnce, handler)
```

## Protocol Compatibility

- **Automatic Negotiation (Default)**: The library automatically attempts to connect using MQTT v5.0. If the server rejects the version, it falls back to MQTT v3.1.1.
- **Explicit Version**: To force a specific version, use `mq.WithProtocolVersion(mq.ProtocolV311)` or `mq.ProtocolV50`.
- **Graceful Degradation**: v5.0 features (Reason Codes, Properties) are safely ignored when connected to a v3.1.1 server.

## Monitoring & Stats

The client exposes connection status, uptime metrics, and atomic throughput statistics suitable for health checks and production monitoring.

```go
// Connection status and uptime
if client.IsConnected() {
    fmt.Printf("Connected at: %s\n", client.ConnectedAt().Format(time.RFC3339))
    fmt.Printf("Current uptime: %v\n", client.Uptime())
}

// Throughput and event statistics
stats := client.Stats()

fmt.Printf("Connected: %v\n", stats.Connected)
fmt.Printf("Packets: %d sent / %d received\n", stats.PacketsSent, stats.PacketsReceived)
fmt.Printf("Bytes: %d sent / %d received\n", stats.BytesSent, stats.BytesReceived)
fmt.Printf("Reconnects: %d\n", stats.ReconnectCount)
```

### Connection & Server Inspection

After connecting, you can query negotiated protocol details and MQTT v5.0 `CONNACK` properties:

- `client.ProtocolVersion()` - Negotiated protocol version (`ProtocolV311` or `ProtocolV50`).
- `client.AssignedClientID()` - Server-assigned client ID when connecting with an empty ID (v5.0).
- `client.ServerCapabilities()` - Server limits and features (`MaximumPacketSize`, `ReceiveMaximum`, `TopicAliasMaximum`, `MaximumQoS`, `RetainAvailable`, `WildcardAvailable`, `SubscriptionIDAvailable`, `SharedSubscriptionAvailable`).
- `client.ServerKeepAlive()` - Server-overridden keepalive interval, or `0` if unchanged (v5.0).
- `client.SessionExpiryInterval()` - Negotiated session expiry interval in seconds (v5.0).
- `client.ResponseInformation()` - Server-suggested response topic prefix when `WithRequestResponseInformation(true)` is set (v5.0).
- `client.ServerReference()` - Server redirect URI if provided in `CONNACK` (v5.0).
- `client.ConnectionUserProperties()` / `client.ConnectionUserPropertyList()` - User properties received in `CONNACK` (v5.0).
