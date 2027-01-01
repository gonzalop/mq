package mq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gonzalop/mq/internal/packets"
	"github.com/gonzalop/mq/internal/trie"
)

// topicTrie is a type alias for the generic trie in internal/trie.
// This allows existing code and tests to work with minimal changes.
type topicTrie = trie.TopicTrie[MessageHandler]

func newTopicTrie() *topicTrie {
	return trie.New[MessageHandler]()
}

// Client represents an MQTT client connection.
type Client struct {
	// Configuration
	opts *clientOptions

	// Connection
	conn      net.Conn
	connDone  chan struct{} // Closed when conn is disconnected
	readDone  chan struct{} // Closed when conn's read loop has exited
	writeDone chan struct{} // Closed when conn's write loop has exited
	resubDone chan struct{} // Closed when conn's resubscribeAll has exited

	// sessionEpoch is bumped whenever the broker has no session for us. Acks
	// for messages from an earlier epoch are not sent (see inboundAck).
	sessionEpoch atomic.Uint64
	connLock     sync.RWMutex

	// Channels for goroutine communication
	outgoing          chan packets.Packet // Packets to send
	incoming          chan packets.Packet // Packets received
	drainRequest      chan struct{}       // Sent by drainPreviousConnection; see sendPackets
	drainGen          atomic.Uint64       // Bumped by each drainPreviousConnection
	barrierGen        atomic.Uint64       // gen of the last barrier logicLoop handled
	packetReceived    chan struct{}       // Signal when packet received (for keepalive)
	pingPendingCh     chan struct{}       // Signal when PINGRESP received
	stop              chan struct{}       // Shutdown signal
	disconnectFlushed chan struct{}       // Signal when DISCONNECT packet has been flushed
	pingPending       atomic.Bool         // True if PINGREQ sent but no PINGRESP received yet

	// Session State Lock guards:
	// - pending
	// - subscriptions
	// - receivedQoS2
	// - inFlightCount
	// - publishQueue
	// - nextPacketID
	sessionLock sync.Mutex

	// Session store writes are queued in order under sessionLock and run by
	// flushStore once it is released, so no disk I/O happens under
	// sessionLock and the store never sees two calls at once.
	storeQueue  []func()   // Protected by sessionLock
	storeLock   sync.Mutex // Held while running queued store writes or closing store
	storeClosed bool       // Protected by storeLock

	// Internal queues
	publishQueue []*publishRequest

	// State (managed by logicLoop to avoid races)
	nextPacketID  uint16
	pending       map[uint16]*pendingOp // Outgoing in-flight packets (PUBLISH QoS 1/2, SUBSCRIBE, UNSUBSCRIBE)
	pendingSeq    uint64                // Sequence number for the next pending op (resend order)
	subscriptions map[string]subscriptionEntry
	trie          *topicTrie          // Efficient topic matching
	receivedQoS2  map[uint16]struct{} // Track received QoS 2 packet IDs to prevent duplicates
	inFlightCount int                 // Number of QoS 1 special & QoS 2 packets currently in flight (outgoing)

	// Lifecycle
	connected   atomic.Bool
	wg          sync.WaitGroup
	publishWG   sync.WaitGroup // Tracks in-flight QoS > 0 publishes (including stop rollback)
	activeLoops atomic.Int32
	stopOnce    sync.Once // guards close(stop): Disconnect is idempotent

	// connState holds the server capabilities and connection properties (MQTT v5.0).
	// It is accessed atomically to prevent race conditions during reconnection.
	connState atomic.Pointer[connectionState]

	// requestedKeepAlive preserves the original user-requested keepalive value.
	// This is used to send the same request on reconnection, even if the server
	// overrode it in a previous connection.
	requestedKeepAlive time.Duration

	// Flow control (MQTT v5.0, server → client)
	inboundUnacked           map[uint16]struct{} // Packet IDs of received QoS 1/2 messages not yet acked
	receiveMaxExceededLogged bool                // Warn once per connection

	// Receive-side topic aliases (MQTT v5.0, server → client)
	receivedAliases     map[uint16]string // alias ID → topic
	receivedAliasesLock sync.RWMutex      // protect concurrent access (read-heavy)

	// Concurrency control for message handlers
	handlerSem chan struct{}

	// topicQueues holds a FIFO of pending deliveries per topic so handlers see
	// messages on a topic in arrival order (MQTT 4.6). A queue and its worker
	// goroutine exist only while it has work. Protected by dispatchLock.
	dispatchLock sync.Mutex
	topicQueues  map[string]*topicQueue

	// authExchangeCount tracks the number of AUTH packet exchanges
	// to prevent infinite authentication loops.
	authExchangeCount atomic.Uint32
	reauthInProgress  atomic.Bool
	authInFlight      atomic.Uint64
	authGen           atomic.Uint64

	// Session expiry interval (MQTT v5.0)
	requestedSessionExpiry uint32 // Original user request (preserved on reconnect)

	// Stats (atomic)
	packetsSent     atomic.Uint64
	packetsReceived atomic.Uint64
	bytesSent       atomic.Uint64
	bytesReceived   atomic.Uint64
	reconnectCount  atomic.Uint64

	// Connection timing (atomic Unix nano timestamp)
	connectedAt atomic.Int64

	// For reconnection
	disconnected chan struct{}

	// Last disconnect reason (if any) received from server via DISCONNECT packet
	lastDisconnectReason error

	// The wrapped publish function (including interceptors)
	publish PublishFunc

	// The wrapped default message handler (including interceptors)
	defaultHandler MessageHandler
}

// publishRequest represents a request to publish a message.
type publishRequest struct {
	ctx    context.Context
	packet *packets.PublishPacket
	token  *token
}

// subscribeRequest represents a request to subscribe to a topic.
type subscribeRequest struct {
	ctx         context.Context
	packet      *packets.SubscribePacket
	handler     MessageHandler
	token       *token
	persistence bool
}

// unsubscribeRequest represents a request to unsubscribe from topics.
type unsubscribeRequest struct {
	ctx    context.Context
	packet *packets.UnsubscribePacket
	topics []string
	token  *token
}

// pendingOp tracks an in-flight operation (publish, subscribe, etc.)
type pendingOp struct {
	packet packets.Packet
	token  *token
	qos    uint8
	// sending is true while the caller that created the op is still handing
	// packet to outgoing. takeResendLocked skips such ops: the caller sends
	// the packet itself or, if its context ends first, removes the op. The
	// flag is cleared just after the send, so a reconnect that completes in
	// between leaves the packet for the following reconnect; it stays pending.
	sending atomic.Bool
	// resubscribe marks a SUBSCRIBE sent by resubscribeAll.
	resubscribe bool
	seq         uint64                       // Creation order, to resend in the original order
	removed     map[string]subscriptionEntry // Subscriptions removed by an in-flight UNSUBSCRIBE
}

// MessageHandler is called when a message is received on a subscribed topic.
// The provided ctx is cancelled if the handler exceeds the configured
// HandlerTimeout or after the handler returns.
type MessageHandler func(ctx context.Context, c *Client, msg Message)

// DialContext establishes a connection to an MQTT server with a context and returns a Client.
//
// The context is used to control the initial connection establishment, including
// the network dial, TLS handshake, and MQTT CONNECT handshake. If the context
// is cancelled or expires before the handshake completes, DialContext returns an error.
//
// When using DialContext, the WithConnectTimeout option is ignored for the initial
// connection (as the provided context takes precedence), but it is still used
// for subsequent automatic reconnection attempts.
//
// Once the initial connection is established, the context's expiration has no
// effect on the ongoing connection or background maintenance.
//
// Example:
//
//	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
//	defer cancel()
//
//	client, err := mq.DialContext(ctx, "tcp://localhost:1883",
//	    mq.WithClientID("my-client"))
func DialContext(ctx context.Context, server string, opts ...Option) (*Client, error) {
	options := defaultOptions(server)
	for _, opt := range opts {
		opt(options)
	}

	if err := validateClientOptions(options); err != nil {
		return nil, fmt.Errorf("invalid options: %w", err)
	}

	if options.Logger == nil {
		options.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	options.Logger = options.Logger.With("lib", "mq")

	c := &Client{
		trie:     newTopicTrie(),
		opts:     options,
		outgoing: make(chan packets.Packet, options.OutgoingQueueSize),
		incoming: make(chan packets.Packet, options.IncomingQueueSize),
		// Asks a sendPackets blocked on a dead connection to give up.
		drainRequest: make(chan struct{}, 1),

		packetReceived:     make(chan struct{}, 1),
		pingPendingCh:      make(chan struct{}, 1),
		stop:               make(chan struct{}),
		disconnectFlushed:  make(chan struct{}, 1),
		pending:            make(map[uint16]*pendingOp),
		subscriptions:      make(map[string]subscriptionEntry),
		receivedAliases:    make(map[uint16]string),
		receivedQoS2:       make(map[uint16]struct{}),
		inboundUnacked:     make(map[uint16]struct{}),
		disconnected:       make(chan struct{}, 1),
		requestedKeepAlive: options.KeepAlive,
	}
	c.connState.Store(&connectionState{
		caps: extractServerCapabilities(nil),
	})

	if options.MaxHandlerConcurrency > 0 {
		c.handlerSem = make(chan struct{}, options.MaxHandlerConcurrency)
	}

	c.publish = applyPublishInterceptors(c.basePublish, options.PublishInterceptors)
	c.defaultHandler = c.wrapHandler(options.DefaultPublishHandler)

	for topic, sub := range options.InitialSubscriptions {
		if err := validateSubscribeOptions(topic, &sub.options, c.opts); err != nil {
			return nil, err
		}
		sub.handler = c.wrapHandler(sub.handler)
		c.addSubscriptionLocked(topic, sub)
	}

	if !c.opts.CleanSession {
		// Connecting with a session that was only partly restored would
		// silently drop pending publishes or subscriptions.
		if err := c.loadSessionState(); err != nil {
			return nil, fmt.Errorf("failed to load session state: %w", err)
		}
	} else if c.opts.SessionStore != nil {
		if err := c.opts.SessionStore.Clear(); err != nil {
			c.opts.Logger.Warn("failed to clear session store", "error", err)
		}
	}

	if err := c.connect(ctx); err != nil {
		// Version negotiation: if v5.0 fails with "unacceptable protocol", try v3.1.1.
		// Never downgrade when an Authenticator is configured: MQTT v3.1.1 has no
		// enhanced authentication, so retrying would silently skip authentication.
		if c.opts.AutoProtocolVersion && c.opts.ProtocolVersion == ProtocolV50 && c.opts.Authenticator == nil {
			isProtoError := false
			if errors.Is(err, ErrUnacceptableProtocolVersion) {
				isProtoError = true
			} else if mqErr, ok := err.(*Error); ok && mqErr.ReasonCode == ReasonCode(packets.ConnRefusedUnacceptableProtocol) {
				// Some servers might return 0x01 even in v5.0-like responses
				isProtoError = true
			}

			if isProtoError {
				c.opts.Logger.Debug("v5.0 connection refused with unacceptable protocol, falling back to v3.1.1")
				c.opts.ProtocolVersion = ProtocolV311
				if err := c.connect(ctx); err != nil {
					return nil, err
				}
			} else {
				return nil, err
			}
		} else {
			return nil, err
		}
	}

	c.wg.Add(1)
	c.activeLoops.Add(1)
	go c.logicLoop()

	if options.AutoReconnect {
		c.wg.Add(1)
		c.activeLoops.Add(1)
		go c.reconnectLoop()
	}

	return c, nil
}

// Dial establishes a connection to an MQTT server and returns a Client.
//
// It is a wrapper around DialContext that uses the configured connection
// timeout (see WithConnectTimeout) to control the initial handshake.
//
// The server parameter specifies the server address with scheme and port.
// Supported schemes:
//   - tcp://  or mqtt://  - Unencrypted connection (default port 1883)
//   - tls://, ssl://, or mqtts:// - TLS encrypted connection (default port 8883)
//
// Options can be provided to configure the client behavior. Common options include
// WithClientID, WithCredentials, WithKeepAlive, WithTLS, and WithAutoReconnect.
//
// The function performs the MQTT handshake and starts background goroutines for
// reading, writing, and managing the connection. If AutoReconnect is enabled
// (default: true), the client will automatically reconnect on connection loss.
//
// Example (basic connection):
//
//	client, err := mq.Dial("tcp://localhost:1883",
//	    mq.WithClientID("my-client"))
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer client.Disconnect(context.Background())
//
// Example (with authentication):
//
//	client, err := mq.Dial("tcp://server:1883",
//	    mq.WithClientID("secure-client"),
//	    mq.WithCredentials("username", "password"))
//
// Example (TLS connection):
//
//	client, err := mq.Dial("tls://server:8883",
//	    mq.WithClientID("tls-client"),
//	    mq.WithTLS(&tls.Config{
//	        InsecureSkipVerify: false,
//	    }))
//
// Example (all options):
//
//	client, err := mq.Dial("tcp://server:1883",
//	    mq.WithClientID("full-client"),
//	    mq.WithCredentials("user", "pass"),
//	    mq.WithKeepAlive(60*time.Second),
//	    mq.WithCleanSession(true),
//	    mq.WithAutoReconnect(true),
//	    mq.WithConnectTimeout(30*time.Second),
//	    mq.WithWill("status/offline", []byte("disconnected"), 1, true))
func Dial(server string, opts ...Option) (*Client, error) {
	// Parse options purely to get the ConnectTimeout
	options := defaultOptions(server)
	for _, opt := range opts {
		opt(options)
	}

	ctx, cancel := context.WithTimeout(context.Background(), options.ConnectTimeout)
	defer cancel()

	return DialContext(ctx, server, opts...)
}

// connect establishes the TCP connection and performs MQTT handshake.
func (c *Client) connect(ctx context.Context) error {
	c.opts.Logger.Debug("connecting to MQTT server", "server", c.opts.Server)

	// Validate configuration for MQTT compliance
	// MQTT 3.1.1: Empty ClientID requires CleanSession=true
	// MQTT 5.0: Empty ClientID with CleanStart=false is allowed if SessionExpiryInterval > 0
	//           (server will assign a ClientID)
	if c.opts.ClientID == "" && !c.opts.CleanSession &&
		!(c.opts.ProtocolVersion >= ProtocolV50 && c.opts.SessionExpirySet && c.opts.SessionExpiryInterval > 0) {
		return fmt.Errorf("MQTT requires a non-empty ClientID when CleanSession is false")
	}
	// [MQTT-3.1.2-22]: if the username flag is 0, the password flag must be 0
	// too. Sending a password without a username produces a malformed CONNECT.
	if c.opts.Password != "" && c.opts.Username == "" {
		return fmt.Errorf("a password requires a username ([MQTT-3.1.2-22])")
	}

	if err := c.drainPreviousConnection(ctx); err != nil {
		return err
	}
	c.prepareConnectionState()

	conn, err := c.dialServer(ctx)
	if err != nil {
		return err
	}

	c.connLock.Lock()
	c.conn = conn
	c.lastDisconnectReason = nil
	c.connLock.Unlock()

	// Cancelling ctx (its timeout, or Disconnect during a reconnect) must
	// interrupt the handshake: its reads only honour the context's deadline.
	stopClose := context.AfterFunc(ctx, func() { conn.Close() })

	cr := &countingReader{Reader: conn, c: c}
	cw := &countingWriter{Writer: conn, c: c}

	clearConn := func() {
		c.connLock.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.connLock.Unlock()
	}

	// 1. Send CONNECT
	if err := c.sendConnectPacket(ctx, cw); err != nil {
		stopClose()
		clearConn()
		conn.Close()
		return err
	}

	// 2. Handshake (CONNACK / AUTH)
	connack, err := c.performHandshake(ctx, conn, cr, cw)
	if !stopClose() && err == nil {
		// ctx was cancelled and conn closed right as the handshake finished.
		err = fmt.Errorf("connect cancelled: %w", ctx.Err())
	}
	if err != nil {
		clearConn()
		return err
	}

	// 3. Validate CONNACK
	if err := c.validateConnack(conn, connack); err != nil {
		clearConn()
		return err
	}

	// 4. Complete Enhanced Authentication (if configured)
	if c.opts.Authenticator != nil {
		var authData []byte
		if connack.Properties != nil {
			authData = connack.Properties.AuthenticationData
		}
		if err := c.opts.Authenticator.Complete(ctx, authData); err != nil {
			clearConn()
			conn.Close()
			return fmt.Errorf("authentication completion failed: %w", err)
		}
	}

	// 5. Initialize Session
	return c.finalizeConnection(connack)
}

type countingReader struct {
	io.Reader
	c *Client
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.c.bytesReceived.Add(uint64(n))
	}
	return n, err
}

type countingWriter struct {
	io.Writer
	c            *Client
	writeTimeout time.Duration
	deadline     time.Time // last write deadline set on the conn
}

func (w *countingWriter) Write(p []byte) (int, error) {
	if w.writeTimeout > 0 {
		if dw, ok := w.Writer.(interface{ SetWriteDeadline(time.Time) error }); ok {
			// Setting a deadline is costly, so only push it forward once
			// less than half the timeout is left. A stalled write is then
			// detected after between writeTimeout/2 and writeTimeout.
			now := time.Now()
			if w.deadline.Sub(now) < w.writeTimeout/2 {
				w.deadline = now.Add(w.writeTimeout)
				_ = dw.SetWriteDeadline(w.deadline)
			}
		}
	}
	n, err := w.Writer.Write(p)
	if n > 0 {
		w.c.bytesSent.Add(uint64(n))
	}
	return n, err
}

func validateClientOptions(opts *clientOptions) error {
	if err := validateMQTTString("client ID", opts.ClientID); err != nil {
		return err
	}
	if err := validateMQTTString("username", opts.Username); err != nil {
		return err
	}
	// Password is MQTT Binary Data, not a UTF-8 string.
	if len(opts.Password) > maxFieldLength {
		return fmt.Errorf("password length %d exceeds maximum %d", len(opts.Password), maxFieldLength)
	}
	if err := validateUserProperties("connect", opts.ConnectUserPropertyList, opts.ConnectUserProperties); err != nil {
		return err
	}
	if opts.will != nil {
		if err := validatePublishTopic(opts.will.Topic, opts); err != nil {
			return fmt.Errorf("invalid will topic: %w", err)
		}
		if len(opts.will.Payload) > maxFieldLength {
			return fmt.Errorf("will payload length %d exceeds maximum %d", len(opts.will.Payload), maxFieldLength)
		}
		if err := validatePropertiesFieldLengths(opts.will.Properties); err != nil {
			return fmt.Errorf("invalid will properties: %w", err)
		}
	}
	return nil
}
