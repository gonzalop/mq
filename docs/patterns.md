# MQTT 5.0 Advanced Patterns

MQTT 5.0 is not just an update; it's a significant evolution of the protocol. This document covers advanced patterns made possible by v5.0 features in the `mq` library.

---

## 1. Request / Response

In MQTT 3.1.1, request/response required hardcoded topic conventions. MQTT 5.0 standardizes this using **Response Topic** and **Correlation Data**.

### The Requester

```go
// Optionally ask the broker for a response-topic prefix on connect:
//   mq.Dial(uri, mq.WithRequestResponseInformation(true))
//   prefix := client.ResponseInformation()
responseTopic := client.ResponseInformation() + "results/client-123"

corrID := uuid.New().Bytes()

client.Publish(context.Background(), "request/service", payload,
    mq.WithResponseTopic(responseTopic),
    mq.WithCorrelationData(corrID),
)

// Subscribe to the response topic
client.Subscribe(context.Background(), responseTopic, 1, func(ctx context.Context, c *mq.Client, msg mq.Message) {
    if bytes.Equal(msg.Properties.CorrelationData, corrID) {
        // This is the response to our specific request
    }
})
```

### The Responder

```go
client.Subscribe(context.Background(), "request/service", 1, func(ctx context.Context, c *mq.Client, msg mq.Message) {
    if msg.Properties.ResponseTopic != "" {
        // Send response back to the requested topic
        c.Publish(ctx, msg.Properties.ResponseTopic, responsePayload,
            mq.WithCorrelationData(msg.Properties.CorrelationData),
        )
    }
})
```

---

## 2. Topic Aliases (Bandwidth Optimization)

Topic aliases allow you to replace a long topic string with a 2-byte integer after the first message. This significantly reduces header overhead for small payloads.

- **Outgoing (client→server):** Opt in per publish with `mq.WithAlias()`. The library automatically assigns an alias on the first publish (up to the server's `TopicAliasMaximum`) and sends only the alias ID on subsequent publishes.
- **Incoming (server→client):** Advertise how many aliases you will accept with `mq.WithTopicAliasMaximum(n)`.

```go
client, _ := mq.Dial(uri,
    mq.WithTopicAliasMaximum(10), // Accept up to 10 server->client aliases
)

// First publish registers an alias; subsequent publishes send only the alias ID.
client.Publish(context.Background(), "very/long/topic/name/...", payload,
    mq.WithAlias(),
)
```

---

## 3. User Properties (Metadata)

User Properties are UTF-8 key-value pairs that can be attached to almost any packet. They are the "HTTP Headers" of MQTT.

### Use Cases:
*   **Routing**: Adding a `region` or `version` tag.
*   **Audit**: Adding a `user_id` or `request_id`.
*   **Application Logic**: Indicating the serialization format (if not using the built-in `PayloadFormat`).

```go
client.Publish(context.Background(), "logs", data,
    mq.WithUserProperty("priority", "high"),
    mq.WithUserProperty("component", "engine"),
)
```

---

## 4. Message Expiry

In v3.1.1, a message stayed in the broker until delivered (or the session expired). In v5.0, you can set a TTL (Time-To-Live) per message.

```go
// This message is useless if not delivered within 60 seconds
client.Publish(context.Background(), "alerts/temporary", data,
    mq.WithMessageExpiry(60),
)
```

---

## 5. Delayed Wills

You can now delay the "Last Will and Testament" (LWT) message. If the client reconnects within the delay, the LWT is never sent. This prevents "flapping" notifications during brief network drops.

```go
mq.Dial(uri,
    mq.WithWill("status/offline", []byte("dead"), 1, false,
        mq.WithWillDelayInterval(30), // Delay LWT by 30 seconds
    ),
)
```

---

## 6. Flow Control

MQTT 5.0 allows the server and client to negotiate the number of "in-flight" QoS 1 and 2 messages.

*   **Server Limit**: The client automatically throttles itself to respect the server's `ReceiveMaximum`.
*   **Client Limit**: You can tell the server to slow down if your application is overwhelmed.

```go
mq.Dial(uri,
    mq.WithReceiveMaximum(5, mq.LimitPolicyStrict), // Only allow 5 in-flight incoming messages
)
```

---

## 7. Handler Context and Cancellation

The `mq` library natively supports context cancellation for message handlers. Every `MessageHandler` receives a `ctx context.Context` parameter that is automatically cancelled if the handler exceeds the configured `HandlerTimeout` or when the handler returns.

This is incredibly powerful for preventing goroutine leaks when bridging MQTT messages to other slow or potentially blocking systems (like databases, external APIs, or long-running computations).

```go
client, _ := mq.Dial(uri,
    mq.WithHandlerTimeout(5 * time.Second), // Global timeout for all handlers
)

client.Subscribe(context.Background(), "orders/new", 1, func(ctx context.Context, c *mq.Client, msg mq.Message) {
    // Pass ctx to external calls.
    // If the HTTP request takes longer than 5 seconds, the request will be
    // automatically aborted.
    req, err := http.NewRequestWithContext(ctx, "POST", "https://api.example.com/process", bytes.NewReader(msg.Payload))
    if err != nil {
        return
    }
    
    resp, err := http.DefaultClient.Do(req)
    if err != nil {
        // err could be context.DeadlineExceeded or context.Canceled
        return
    }
    defer resp.Body.Close()
})
```
