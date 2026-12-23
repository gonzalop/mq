package mq

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gonzalop/mq/internal/packets"
)

func TestPerformHandshake_RejectsMissingOrWrongAuthMethod(t *testing.T) {
	tests := []struct {
		name  string
		props *packets.Properties
	}{
		{"nil_properties", nil},
		{"missing_method", &packets.Properties{AuthenticationData: []byte("chal")}},
		{"wrong_method", &packets.Properties{
			AuthenticationMethod: "OTHER",
			AuthenticationData:   []byte("chal"),
			Presence:             packets.PresAuthenticationMethod,
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli, srv := net.Pipe()
			defer cli.Close()
			go func() {
				defer srv.Close()
				_, _ = (&packets.AuthPacket{
					Version:    5,
					ReasonCode: packets.AuthReasonContinue,
					Properties: tt.props,
				}).WriteTo(srv)
			}()

			opts := defaultOptions("tcp://mock")
			opts.ProtocolVersion = ProtocolV50
			opts.Authenticator = &tokenAuthenticator{token: "t"}
			c := &Client{opts: opts}

			if _, err := c.performHandshake(context.Background(), cli, cli, cli); err == nil {
				t.Fatalf("expected handshake error for %s, got nil", tt.name)
			}
		})
	}
}

func TestHandleAuth_RejectsMissingAuthMethod(t *testing.T) {
	tests := []struct {
		name  string
		props *packets.Properties
	}{
		{"nil_properties", nil},
		{"missing_method", &packets.Properties{AuthenticationData: []byte("chal")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli, srv := net.Pipe()
			defer cli.Close()
			defer srv.Close()

			auth := &tokenAuthenticator{token: "t"}
			opts := defaultOptions("tcp://mock")
			opts.ProtocolVersion = ProtocolV50
			opts.Authenticator = auth
			c := &Client{
				trie:     newTopicTrie(),
				opts:     opts,
				outgoing: make(chan packets.Packet, 4),
				stop:     make(chan struct{}),
				conn:     cli,
				connDone: make(chan struct{}),
			}
			c.connected.Store(true)
			c.reauthInProgress.Store(true)

			c.handleAuth(&packets.AuthPacket{
				Version:    5,
				ReasonCode: packets.AuthReasonContinue,
				Properties: tt.props,
			})

			if c.IsConnected() {
				t.Fatalf("expected connection drop for %s", tt.name)
			}
			if auth.getChallengeCount() != 0 {
				t.Fatalf("HandleChallenge called %d times, want 0", auth.getChallengeCount())
			}
		})
	}
}

func TestNewFileStore_RejectsDotAndTraversalClientID(t *testing.T) {
	base := t.TempDir()
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "../escape"} {
		if _, err := NewFileStore(base, id); err == nil {
			t.Errorf("NewFileStore(base, %q) succeeded, want error", id)
		}
	}
}

func TestAckHandlers_IgnoreMismatchedPendingPacketType(t *testing.T) {
	tests := []struct {
		name       string
		pending    packets.Packet
		pendingQoS uint8
		ack        packets.Packet
	}{
		{
			name:    "puback_for_subscribe",
			pending: &packets.SubscribePacket{PacketID: 1, Topics: []string{"a"}},
			ack:     &packets.PubackPacket{PacketID: 1, Version: 5},
		},
		{
			name:       "puback_for_qos2_publish",
			pending:    &packets.PublishPacket{PacketID: 1, QoS: 2},
			pendingQoS: 2,
			ack:        &packets.PubackPacket{PacketID: 1, Version: 5},
		},
		{
			name:       "pubcomp_for_qos1_publish",
			pending:    &packets.PublishPacket{PacketID: 1, QoS: 1},
			pendingQoS: 1,
			ack:        &packets.PubcompPacket{PacketID: 1, Version: 5},
		},
		{
			name:       "pubcomp_for_qos2_before_pubrec",
			pending:    &packets.PublishPacket{PacketID: 1, QoS: 2},
			pendingQoS: 2,
			ack:        &packets.PubcompPacket{PacketID: 1, Version: 5},
		},
		{
			name:    "pubrec_for_subscribe",
			pending: &packets.SubscribePacket{PacketID: 1, Topics: []string{"a"}},
			ack:     &packets.PubrecPacket{PacketID: 1, ReasonCode: 0x80, Version: 5},
		},
		{
			name:       "pubrec_for_qos1_publish",
			pending:    &packets.PublishPacket{PacketID: 1, QoS: 1},
			pendingQoS: 1,
			ack:        &packets.PubrecPacket{PacketID: 1, Version: 5},
		},
		{
			name:       "suback_for_qos1_publish",
			pending:    &packets.PublishPacket{PacketID: 1, QoS: 1},
			pendingQoS: 1,
			ack:        &packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0x00}, Version: 5},
		},
		{
			name:       "unsuback_for_qos1_publish",
			pending:    &packets.PublishPacket{PacketID: 1, QoS: 1},
			pendingQoS: 1,
			ack:        &packets.UnsubackPacket{PacketID: 1, ReasonCodes: []uint8{0x00}, Version: 5},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := defaultOptions("tcp://mock")
			opts.ProtocolVersion = ProtocolV50
			c := &Client{
				trie:          newTopicTrie(),
				opts:          opts,
				pending:       make(map[uint16]*pendingOp),
				subscriptions: make(map[string]subscriptionEntry),
			}
			tok := newToken()
			c.pending[1] = &pendingOp{packet: tt.pending, token: tok, qos: tt.pendingQoS}
			wantInFlight := 0
			if tt.pendingQoS > 0 {
				wantInFlight = 1
			}
			c.inFlightCount = wantInFlight

			c.handleIncoming(tt.ack)

			op, ok := c.pending[1]
			if !ok {
				t.Fatalf("pending op removed by mismatched %T", tt.ack)
			}
			if op.packet != tt.pending {
				t.Fatalf("pending op packet mutated from %T to %T", tt.pending, op.packet)
			}
			if c.inFlightCount != wantInFlight {
				t.Fatalf("inFlightCount = %d, want %d", c.inFlightCount, wantInFlight)
			}
			select {
			case <-tok.Done():
				t.Fatalf("token completed by mismatched %T", tt.ack)
			default:
			}
		})
	}
}

type countingCloseStore struct {
	*FileStore
	closeCount atomic.Int32
}

func (s *countingCloseStore) Close() error {
	s.closeCount.Add(1)
	return nil
}

func TestDisconnect_ClosesStoreOnceAndWaitsForPublishRollback(t *testing.T) {
	fs, err := NewFileStore(t.TempDir(), "c1")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	async := NewAsyncStore(fs, 16)
	opts := defaultOptions("tcp://mock")
	opts.SessionStore = async

	c := &Client{
		trie:          newTopicTrie(),
		opts:          opts,
		outgoing:      make(chan packets.Packet, 1),
		stop:          make(chan struct{}),
		pending:       make(map[uint16]*pendingOp),
		subscriptions: make(map[string]subscriptionEntry),
	}
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})

	// Fill outgoing so internalPublish persists the publish then blocks on c.outgoing <- pkt.
	c.outgoing <- &packets.PingreqPacket{}

	req := &publishRequest{
		ctx:    context.Background(),
		packet: &packets.PublishPacket{Topic: "a/b", Payload: []byte("hi"), QoS: 1},
		token:  newToken(),
	}

	pubDone := make(chan struct{})
	go func() {
		defer close(pubDone)
		c.internalPublish(req)
	}()

	// Wait until the publish has been registered in pending (and persisted).
	deadline := time.Now().Add(time.Second)
	for {
		c.sessionLock.Lock()
		n := len(c.pending)
		c.sessionLock.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for internalPublish to register pending op")
		}
		time.Sleep(time.Millisecond)
	}

	// Disconnect concurrently from two goroutines.
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			_ = c.Disconnect(context.Background())
		}()
	}
	wg.Wait()
	<-pubDone

	pending, err := fs.LoadPendingPublishes()
	if err != nil {
		t.Fatalf("LoadPendingPublishes: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected rollback to delete persisted publish before store closed, found %d", len(pending))
	}

	// Verify closeStore only invokes Close() once under concurrent Disconnect.
	fs2, err := NewFileStore(t.TempDir(), "c2")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	cs := &countingCloseStore{FileStore: fs2}
	c2 := &Client{
		opts: &clientOptions{SessionStore: cs, Logger: testLogger()},
		stop: make(chan struct{}),
	}
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			_ = c2.Disconnect(context.Background())
		}()
	}
	wg.Wait()
	if got := cs.closeCount.Load(); got != 1 {
		t.Fatalf("Close() called %d times, want 1", got)
	}
}

func TestDialContext_WithNilLoggerDoesNotPanic(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if _, err := DialContext(ctx, "tcp://127.0.0.1:1", WithLogger(nil), WithAutoReconnect(false)); err == nil {
		t.Fatal("expected dial error to unreachable port")
	}
}
