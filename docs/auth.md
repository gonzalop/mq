# Enhanced Authentication (MQTT 5.0)

MQTT 5.0 introduced **Enhanced Authentication**, allowing for challenge-response mechanisms like SCRAM, Kerberos, or OAuth. This is a significant improvement over the simple username/password model used in MQTT 3.1.1.

## The `Authenticator` Interface

To implement a custom authentication mechanism, you must satisfy the `Authenticator` interface:

```go
type Authenticator interface {
    // Method returns the name of the authentication method (e.g., "SCRAM-SHA-256").
    Method() string

    // InitialData returns the data to be sent in the CONNECT packet
    // (or initiating AUTH packet during re-authentication).
    // Return nil if no initial data is required.
    InitialData(ctx context.Context) ([]byte, error)

    // HandleChallenge processes an AUTH packet from the server and returns 
    // the data for the client's AUTH response.
    HandleChallenge(ctx context.Context, challengeData []byte, reasonCode mq.ReasonCode) ([]byte, error)

    // Complete is called when authentication succeeds (CONNACK or AUTH success).
    // authData contains the server's final Authentication Data property, if any.
    Complete(ctx context.Context, authData []byte) error
}
```

---

## How the Flow Works

1.  **CONNECT**: The client sends a `CONNECT` packet containing the `Authentication Method` and optional `InitialData`.
2.  **Challenge**: If the server requires a challenge, it responds with an `AUTH` packet (Reason Code `0x18 - Continue authentication`).
3.  **Response**: The client calls `HandleChallenge` and sends back a new `AUTH` packet.
4.  **Completion**: This can repeat multiple times until the server sends a `CONNACK` (Success) or disconnects the client.

---

## Usage Example

```go
client, err := mq.Dial("tcp://broker:1883",
    mq.WithProtocolVersion(mq.ProtocolV50),
    mq.WithAuthenticator(myScramAuthenticator),
)
```

---

## Built-in Security Features

The `mq` library provides several protections for enhanced authentication:

### 1. Exchange Limits
To prevent "Auth Loops" or DoS attacks from a malicious server, you can limit the number of AUTH exchanges:

```go
mq.Dial(...,
    mq.WithMaxAuthExchanges(3), // Fail if more than 3 AUTH packets are exchanged
)
```

### 2. Timeout
Enhanced authentication must complete within the `ConnectTimeout` period.

### 3. Reason Code Mapping
The library passes the MQTT Reason Code into `HandleChallenge`, allowing your authenticator to distinguish between different types of server challenges or intermediate errors.

### 4. No v3.1.1 Downgrade
When `WithAuthenticator` is configured, `WithAutoProtocolVersion(true)` will not fall back to MQTT v3.1.1 if the broker rejects v5.0, preventing silent authentication bypass.

## Re-authentication

MQTT 5.0 also allows a client to re-authenticate *after* the connection is established (e.g., to rotate tokens).

```go
// Trigger a new authentication flow on an existing connection
if err := client.Reauthenticate(ctx); err != nil {
    // Re-auth failed, the connection might be closed by the server
}
```

This will trigger `Authenticator.InitialData(ctx)` and start a new `AUTH` exchange over the current connection. During re-authentication, `HandleChallenge` receives a context that is cancelled if the connection drops or the client stops. Only one re-authentication exchange can be active at a time (overlapping `Reauthenticate` calls return an error), and unsolicited or overlapping server `AUTH` packets drop the connection with `ProtocolError`.
