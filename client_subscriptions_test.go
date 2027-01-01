package mq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gonzalop/mq/internal/packets"
)

// MockSubscriptionSessionStore implements SessionStore for subscription testing.
type MockSubscriptionSessionStore struct {
	storedSubs map[string]*PersistedSubscription
}

func newMockSubscriptionStore() *MockSubscriptionSessionStore {
	return &MockSubscriptionSessionStore{
		storedSubs: make(map[string]*PersistedSubscription),
	}
}

func (m *MockSubscriptionSessionStore) SavePendingPublish(_ uint16, _ *PersistedPublish) error {
	return nil
}
func (m *MockSubscriptionSessionStore) DeletePendingPublish(_ uint16) error { return nil }
func (m *MockSubscriptionSessionStore) LoadPendingPublishes() (map[uint16]*PersistedPublish, error) {
	return nil, nil
}
func (m *MockSubscriptionSessionStore) SaveSubscription(topic string, sub *PersistedSubscription) error {
	if m.storedSubs == nil {
		m.storedSubs = make(map[string]*PersistedSubscription)
	}
	m.storedSubs[topic] = sub
	return nil
}
func (m *MockSubscriptionSessionStore) DeleteSubscription(topic string) error {
	delete(m.storedSubs, topic)
	return nil
}
func (m *MockSubscriptionSessionStore) LoadSubscriptions() (map[string]*PersistedSubscription, error) {
	result := make(map[string]*PersistedSubscription)
	maps.Copy(result, m.storedSubs)
	return result, nil
}
func (m *MockSubscriptionSessionStore) SaveReceivedQoS2(_ uint16) error   { return nil }
func (m *MockSubscriptionSessionStore) DeleteReceivedQoS2(_ uint16) error { return nil }
func (m *MockSubscriptionSessionStore) LoadReceivedQoS2() (map[uint16]struct{}, error) {
	return nil, nil
}
func (m *MockSubscriptionSessionStore) ClearReceivedQoS2() error { return nil }
func (m *MockSubscriptionSessionStore) Clear() error             { return nil }

func TestSubscribe(t *testing.T) {
	c := &Client{trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion: ProtocolV50,
			Logger:          testLogger(),
		},
		subscriptions: make(map[string]subscriptionEntry),
		outgoing:      make(chan packets.Packet, 1),
		pending:       make(map[uint16]*pendingOp),
		stop:          make(chan struct{}),
		nextPacketID:  1,
	}
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})

	topic := "test/topic"
	handler := func(_ context.Context, _ *Client, _ Message) {}

	// Test successful subscription request
	token := c.Subscribe(context.Background(), topic, 1, handler)

	select {
	case p := <-c.outgoing:
		req, ok := p.(*packets.SubscribePacket)
		if !ok {
			t.Errorf("Expected SubscribePacket, got %T", p)
		}
		if len(req.Topics) != 1 || req.Topics[0] != topic {
			t.Errorf("Request topic mismatch: %v", req.Topics)
		}
		// Verify pending op
		if op, ok := c.pending[req.PacketID]; !ok {
			t.Error("Pending op not found")
		} else if op.token != token {
			t.Error("Token mismatch")
		}
	case <-time.After(time.Second):
		t.Error("Timeout waiting for subscribe packet")
	}

	// Test invalid topic
	token = c.Subscribe(context.Background(), "#/invalid", 1, handler)
	select {
	case <-token.Done():
		if token.Error() == nil {
			t.Error("Expected error for invalid topic")
		}
	case <-time.After(time.Second):
		t.Error("Timeout waiting for invalid topic token completion")
	}
}

func TestUnsubscribe(t *testing.T) {
	c := &Client{trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion: ProtocolV50,
			Logger:          testLogger(),
		},
		subscriptions: make(map[string]subscriptionEntry),
		outgoing:      make(chan packets.Packet, 1),
		pending:       make(map[uint16]*pendingOp),
		stop:          make(chan struct{}),
		nextPacketID:  1,
	}
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})

	topic := "test/topic"

	// Test successful unsubscribe request
	token := c.Unsubscribe(context.Background(), topic)

	select {
	case p := <-c.outgoing:
		req, ok := p.(*packets.UnsubscribePacket)
		if !ok {
			t.Errorf("Expected UnsubscribePacket, got %T", p)
		}
		if len(req.Topics) != 1 || req.Topics[0] != topic {
			t.Errorf("Request topic mismatch: %v", req.Topics)
		}
		// Verify pending op
		if op, ok := c.pending[req.PacketID]; !ok {
			t.Error("Pending op not found")
		} else if op.token != token {
			t.Error("Token mismatch")
		}
	case <-time.After(time.Second):
		t.Error("Timeout waiting for unsubscribe packet")
	}
}

func TestResubscribeAll(t *testing.T) {
	c := &Client{trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion: ProtocolV50,
			Logger:          testLogger(),
		},
		subscriptions: map[string]subscriptionEntry{
			"topic1": {handler: nil, options: subscribeOptions{QoS: AtLeastOnce}},
		},
		outgoing:     make(chan packets.Packet, 1),
		pending:      make(map[uint16]*pendingOp),
		stop:         make(chan struct{}),
		nextPacketID: 1,
	}
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})

	c.resubscribeAll(nil)

	select {
	case p := <-c.outgoing:
		_, ok := p.(*packets.SubscribePacket)
		if !ok {
			t.Errorf("Expected SubscribePacket, got %T", p)
		}
	case <-time.After(time.Second):
		t.Error("Timeout waiting for resubscribe packet")
	}
}

func TestInternalSubscribe(t *testing.T) {
	c := &Client{trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion: ProtocolV50,
			Logger:          testLogger(),
		},
		subscriptions: make(map[string]subscriptionEntry),
		pending:       make(map[uint16]*pendingOp),
		outgoing:      make(chan packets.Packet, 10),
		nextPacketID:  1,
	}
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})

	topic := "test/topic"
	handler := func(_ context.Context, _ *Client, _ Message) {}

	pkt := &packets.SubscribePacket{
		Topics:  []string{topic},
		QoS:     []uint8{1},
		Version: uint8(ProtocolV50),
	}

	token := newToken()
	req := &subscribeRequest{
		ctx:     context.Background(),
		packet:  pkt,
		handler: handler,
		token:   token,
	}

	c.internalSubscribe(req)

	select {
	case p := <-c.outgoing:
		sent, ok := p.(*packets.SubscribePacket)
		if !ok {
			t.Errorf("Expected SubscribePacket, got %T", p)
		}
		if op, ok := c.pending[sent.PacketID]; !ok {
			t.Errorf("Pending op not created for PacketID %d", sent.PacketID)
		} else {
			if op.token != token {
				t.Error("Pending op token mismatch")
			}
		}
	case <-time.After(time.Second):
		t.Error("Timeout waiting for outgoing packet")
	}
}

func TestResubscribeBatching(t *testing.T) {
	tests := []struct {
		name            string
		numTopics       int
		expectedBatches int
	}{
		{"no subscriptions", 0, 0},
		{"single topic", 1, 1},
		{"exactly one batch", 100, 1},
		{"two batches", 150, 2},
		{"five batches", 500, 5},
		{"partial last batch", 250, 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{trie: newTopicTrie(),
				subscriptions: make(map[string]subscriptionEntry),
				pending:       make(map[uint16]*pendingOp),
				outgoing:      make(chan packets.Packet, 100),
				opts:          defaultOptions("tcp://test:1883"),
			}
			c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})

			for i := 0; i < tt.numTopics; i++ {
				topic := "test/topic/" + string(rune('a'+i%26)) + "/" + string(rune('0'+i/26))
				c.subscriptions[topic] = subscriptionEntry{handler: func(context.Context, *Client, Message) {}, options: subscribeOptions{QoS: AtLeastOnce}}
			}

			c.resubscribeAll(nil)

			actualBatches := len(c.outgoing)
			if actualBatches != tt.expectedBatches {
				t.Errorf("expected %d batches, got %d", tt.expectedBatches, actualBatches)
			}

			totalTopics := 0
			for i := range actualBatches {
				pkt := <-c.outgoing
				subPkt, ok := pkt.(*packets.SubscribePacket)
				if !ok {
					t.Fatalf("expected SubscribePacket, got %T", pkt)
				}

				batchSize := len(subPkt.Topics)
				if i < actualBatches-1 {
					if batchSize != 100 {
						t.Errorf("batch %d: expected 100 topics, got %d", i+1, batchSize)
					}
				} else {
					expectedLast := tt.numTopics % 100
					if expectedLast == 0 && tt.numTopics > 0 {
						expectedLast = 100
					}
					if batchSize != expectedLast {
						t.Errorf("last batch: expected %d topics, got %d", expectedLast, batchSize)
					}
				}
				totalTopics += batchSize
			}

			if totalTopics != tt.numTopics {
				t.Errorf("total topics mismatch: expected %d, got %d", tt.numTopics, totalTopics)
			}
		})
	}
}

func TestSubscribeWithUserProperties(t *testing.T) {
	c := &Client{trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion: ProtocolV50,
			Logger:          testLogger(),
		},
		subscriptions: make(map[string]subscriptionEntry),
		outgoing:      make(chan packets.Packet, 1),
		pending:       make(map[uint16]*pendingOp),
		stop:          make(chan struct{}),
		nextPacketID:  1,
	}
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})

	topic := "test/topic"
	handler := func(_ context.Context, _ *Client, _ Message) {}

	_ = c.Subscribe(context.Background(), topic, 1, handler,
		WithSubscribeUserProperty("key1", "value1"),
		WithSubscribeUserProperty("key2", "value2"),
	)

	select {
	case p := <-c.outgoing:
		req, ok := p.(*packets.SubscribePacket)
		if !ok {
			t.Fatalf("Expected SubscribePacket, got %T", p)
		}

		if req.Properties == nil {
			t.Fatal("Expected Properties in SubscribePacket")
		}

		props := make(map[string]string)
		for _, up := range req.Properties.UserProperties {
			props[up.Key] = up.Value
		}

		if props["key1"] != "value1" {
			t.Errorf("Expected key1=value1, got %s", props["key1"])
		}
		if props["key2"] != "value2" {
			t.Errorf("Expected key2=value2, got %s", props["key2"])
		}

	case <-time.After(time.Second):
		t.Error("Timeout waiting for subscribe packet")
	}
}

func TestEphemeralSubscription(t *testing.T) {
	store := newMockSubscriptionStore()
	c := &Client{trie: newTopicTrie(),
		opts:          defaultOptions("tcp://test:1883"),
		subscriptions: make(map[string]subscriptionEntry),
		pending:       make(map[uint16]*pendingOp),
		outgoing:      make(chan packets.Packet, 10),
		stop:          make(chan struct{}),
	}
	c.opts.SessionStore = store

	ephemeralTopic := "topic/ephemeral"
	reqEphemeral := &subscribeRequest{
		ctx: context.Background(),
		packet: &packets.SubscribePacket{
			Topics:   []string{ephemeralTopic},
			PacketID: 1,
		},
		persistence: false,
		token:       newToken(),
	}

	c.internalSubscribe(reqEphemeral)
	c.pending[1] = &pendingOp{packet: reqEphemeral.packet, token: reqEphemeral.token}
	c.handleSuback(&packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0}})

	if _, ok := store.storedSubs[ephemeralTopic]; ok {
		t.Errorf("Ephemeral topic %q was saved to store", ephemeralTopic)
	}

	persistentTopic := "topic/persistent"
	reqPersistent := &subscribeRequest{
		ctx: context.Background(),
		packet: &packets.SubscribePacket{
			Topics:   []string{persistentTopic},
			PacketID: 2,
		},
		persistence: true,
		token:       newToken(),
	}

	c.internalSubscribe(reqPersistent)
	c.pending[2] = &pendingOp{packet: reqPersistent.packet, token: reqPersistent.token}
	c.handleSuback(&packets.SubackPacket{PacketID: 2, ReturnCodes: []uint8{0}})

	if _, ok := store.storedSubs[persistentTopic]; !ok {
		t.Errorf("Persistent topic %q was NOT saved to store", persistentTopic)
	}
}

func TestInitialSubscriptionsPersistence(t *testing.T) {
	store := newMockSubscriptionStore()
	topic := "initial/topic"
	opts := defaultOptions("tcp://localhost:1883")
	opts.CleanSession = false
	opts.SessionStore = store
	opts.InitialSubscriptions = map[string]subscriptionEntry{
		topic: {handler: func(_ context.Context, _ *Client, _ Message) {}},
	}

	c := &Client{trie: newTopicTrie(),
		opts:          opts,
		subscriptions: make(map[string]subscriptionEntry),
	}
	c.subscriptions[topic] = opts.InitialSubscriptions[topic]

	if err := c.loadSessionState(); err != nil {
		t.Fatalf("loadSessionState failed: %v", err)
	}

	if _, ok := c.subscriptions[topic]; !ok {
		t.Errorf("Initial subscription %q was lost", topic)
	}
}

func TestSharedSubscriptionNoLocalValidation(t *testing.T) {
	c := &Client{trie: newTopicTrie(),
		opts:          defaultOptions("tcp://localhost:1883"),
		subscriptions: make(map[string]subscriptionEntry),
		pending:       make(map[uint16]*pendingOp),
	}
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})
	c.opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	tests := []struct {
		name      string
		topic     string
		noLocal   bool
		wantError bool
	}{
		{"shared with NoLocal", "$share/group1/topic", true, true},
		{"shared without NoLocal", "$share/group1/topic", false, false},
		{"normal with NoLocal", "normal/topic", true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c.outgoing = make(chan packets.Packet, 10)
			token := c.Subscribe(context.Background(), tt.topic, 1, func(context.Context, *Client, Message) {}, WithNoLocal(tt.noLocal))
			err := token.Error()

			if tt.wantError {
				if err == nil {
					ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
					defer cancel()
					err = token.Wait(ctx)
				}
				if err == nil || !strings.Contains(err.Error(), "protocol error") {
					t.Errorf("expected protocol error for %s, got: %v", tt.name, err)
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestWithSubscriptionIdentifier(t *testing.T) {
	tests := []struct {
		name           string
		subscriptionID uint32
		wantError      bool
		errorContains  string
	}{
		{"none (0)", 0, false, ""},
		{"valid ID", 100, false, ""},
		{"max valid ID", 268435455, false, ""},
		{"too large ID", 268435456, true, "must be in range 0-268435455"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{trie: newTopicTrie(),
				opts: &clientOptions{
					ProtocolVersion: ProtocolV50,
					Logger:          testLogger(),
				},
				outgoing:      make(chan packets.Packet, 1),
				pending:       make(map[uint16]*pendingOp),
				subscriptions: make(map[string]subscriptionEntry),
				stop:          make(chan struct{}),
			}
			c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})

			token := c.Subscribe(context.Background(), "test/topic", AtLeastOnce, func(context.Context, *Client, Message) {}, WithSubscriptionIdentifier(tt.subscriptionID))

			if tt.wantError {
				select {
				case <-token.Done():
					err := token.Error()
					if err == nil || (tt.errorContains != "" && !strings.Contains(err.Error(), tt.errorContains)) {
						t.Errorf("expected error containing %q, got %v", tt.errorContains, err)
					}
				default:
					t.Error("expected immediate error")
				}
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
				defer cancel()
				_ = token.Wait(ctx)

				select {
				case p := <-c.outgoing:
					req := p.(*packets.SubscribePacket)
					if tt.subscriptionID > 0 && (req.Properties == nil || req.Properties.SubscriptionIdentifier[0] != tt.subscriptionID) {
						t.Error("SubscriptionIdentifier not correctly set in packet")
					}
				default:
					t.Error("expected packet")
				}
			}
		})
	}
}

func TestSubscriptionOverwriting(t *testing.T) {
	c := &Client{
		trie:          newTopicTrie(),
		subscriptions: make(map[string]subscriptionEntry),
	}

	var h1Count, h2Count int

	h1 := func(context.Context, *Client, Message) { h1Count++ }
	h2 := func(context.Context, *Client, Message) { h2Count++ }

	// Add first subscription
	c.addSubscriptionLocked("my/test/topic", subscriptionEntry{handler: h1})

	// Add second subscription (overwrite)
	c.addSubscriptionLocked("my/test/topic", subscriptionEntry{handler: h2})

	// Match and execute handlers
	handlers := c.trie.Match("my/test/topic")
	if len(handlers) != 1 {
		t.Fatalf("expected exactly 1 handler in trie, got %d", len(handlers))
	}

	for _, h := range handlers {
		h(context.Background(), c, Message{})
	}

	if h1Count != 0 {
		t.Errorf("expected h1Count to be 0 (overwritten), got %d", h1Count)
	}
	if h2Count != 1 {
		t.Errorf("expected h2Count to be 1, got %d", h2Count)
	}
}

// Regression test for Finding 10: resubscribe operations must be tracked in pending like
// every other pending operation, so they are resent after a reconnect.
func TestResubscribeAll_TrackedInPending(t *testing.T) {
	c := &Client{trie: newTopicTrie(), pending: map[uint16]*pendingOp{}, subscriptions: map[string]subscriptionEntry{},
		opts: defaultOptions("tcp://x"), outgoing: make(chan packets.Packet, 10), stop: make(chan struct{})}
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})
	c.subscriptions["a/b"] = subscriptionEntry{options: subscribeOptions{QoS: AtLeastOnce}}

	c.resubscribeAll(nil)

	if len(c.pending) != 1 {
		t.Errorf("pending=%d, want 1", len(c.pending))
	}
}

func TestResubscribeAll_CleansUpOnPacketIDExhaustion(t *testing.T) {
	c := &Client{
		trie:          newTopicTrie(),
		pending:       make(map[uint16]*pendingOp),
		subscriptions: make(map[string]subscriptionEntry),
		opts:          defaultOptions("tcp://x"),
		outgoing:      make(chan packets.Packet, 10),
		stop:          make(chan struct{}),
	}
	c.opts.ProtocolVersion = ProtocolV50
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})

	// Pre-fill pending with 65534 entries so only ID 65535 is free
	for i := uint16(1); i <= 65534; i++ {
		c.pending[i] = &pendingOp{qos: 1}
	}

	// Two subscriptions with different SubscriptionIDs so they form two groups
	c.subscriptions["topic/1"] = subscriptionEntry{options: subscribeOptions{QoS: AtLeastOnce, SubscriptionID: 1}}
	c.subscriptions["topic/2"] = subscriptionEntry{options: subscribeOptions{QoS: AtLeastOnce, SubscriptionID: 2}}

	c.resubscribeAll(nil)

	// If packet ID exhaustion occurred on the second group, the first group's pending op must be cleaned up
	if len(c.pending) != 65534 {
		t.Errorf("expected pending length 65534 after cleanup, got %d", len(c.pending))
	}
	if _, exists := c.pending[65535]; exists {
		t.Errorf("packet ID 65535 leaked in pending map")
	}
}

// Regression test for Finding 5: resubscribeAll must not hold sessionLock while blocked on a full
// outgoing channel.
func TestResubscribeAll_DoesNotBlockUnderLock(t *testing.T) {
	c := &Client{trie: newTopicTrie(), pending: map[uint16]*pendingOp{}, subscriptions: map[string]subscriptionEntry{},
		opts: defaultOptions("tcp://x"), outgoing: make(chan packets.Packet, 1), stop: make(chan struct{})}
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})
	c.subscriptions["a/b"] = subscriptionEntry{options: subscribeOptions{QoS: AtLeastOnce}}
	c.outgoing <- &packets.PingreqPacket{} // full, nobody drains
	defer close(c.stop)

	go c.resubscribeAll(nil)

	// resubscribeAll adds the SUBSCRIBE to pending under sessionLock right
	// before the send that blocks on the full outgoing channel. Seeing that
	// pending op from under sessionLock proves the lock is not held across
	// the blocked send.
	seen := make(chan struct{})
	go func() {
		for {
			c.sessionLock.Lock()
			n := len(c.pending)
			c.sessionLock.Unlock()
			if n > 0 {
				close(seen)
				return
			}
			select {
			case <-c.stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	select {
	case <-seen:
	case <-time.After(2 * time.Second):
		t.Error("sessionLock held while resubscribeAll is blocked sending to outgoing")
	}
}

// Regression test for Finding 9: a cancelled Unsubscribe that never reached the network must keep
// the local subscription.
func TestUnsubscribe_CancelledKeepsHandler(t *testing.T) {
	c := &Client{trie: newTopicTrie(), pending: map[uint16]*pendingOp{}, subscriptions: map[string]subscriptionEntry{},
		opts: defaultOptions("tcp://x"), outgoing: make(chan packets.Packet, 1), stop: make(chan struct{})}
	c.addSubscriptionLocked("a/b", subscriptionEntry{handler: func(context.Context, *Client, Message) {}, options: subscribeOptions{QoS: AtLeastOnce}})
	c.outgoing <- &packets.PingreqPacket{} // full, so the send cannot happen

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tok := newToken()
	c.internalUnsubscribe(&unsubscribeRequest{ctx: ctx, packet: &packets.UnsubscribePacket{Topics: []string{"a/b"}}, topics: []string{"a/b"}, token: tok})

	if tok.Error() == nil {
		t.Fatal("expected the unsubscribe token to fail with the context error")
	}
	if _, ok := c.subscriptions["a/b"]; !ok || len(c.trie.Match("a/b")) == 0 {
		t.Error("local subscription removed although UNSUBSCRIBE was never sent")
	}
}

// TestSharedSubscriptionRouting checks that a shared subscription
// ($share/<group>/<filter>) receives messages published on <filter>, and that
// removing it does not take away the handler of a plain subscription to the
// same filter.
func TestSharedSubscriptionRouting(t *testing.T) {
	c := newTestClient(nil)
	var shared, plain atomic.Int32
	c.addSubscriptionLocked("$share/workers/jobs/#", subscriptionEntry{handler: func(context.Context, *Client, Message) { shared.Add(1) }})
	c.addSubscriptionLocked("jobs/#", subscriptionEntry{handler: func(context.Context, *Client, Message) { plain.Add(1) }})

	call := func() {
		for _, h := range c.matchHandlers("jobs/1") {
			h(context.Background(), c, Message{})
		}
	}

	call()
	if shared.Load() != 1 || plain.Load() != 1 {
		t.Fatalf("jobs/1: shared=%d plain=%d, want 1 and 1", shared.Load(), plain.Load())
	}

	c.removeSubscriptionLocked("$share/workers/jobs/#")
	call()
	if shared.Load() != 1 || plain.Load() != 2 {
		t.Errorf("after removing shared: shared=%d plain=%d, want 1 and 2", shared.Load(), plain.Load())
	}

	if _, ok := c.subscriptions["$share/workers/jobs/#"]; ok {
		t.Error("shared subscription still in the subscriptions map")
	}
}

func TestTrieFilter(t *testing.T) {
	tests := map[string]string{
		"jobs/#":                "jobs/#",
		"$share/g/jobs/#":       "jobs/#",
		"$share/g/a/+/b":        "a/+/b",
		"$SYS/broker/uptime":    "$SYS/broker/uptime",
		"$share/g":              "$share/g", // malformed: left as is
		"$sharex/g/jobs/#":      "$sharex/g/jobs/#",
		"$share/workers/$SYS/x": "$SYS/x",
	}
	for in, want := range tests {
		if got := trieFilter(in); got != want {
			t.Errorf("trieFilter(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestResubscribeAll_SkipsForbiddenTopicsKeepsAlignment checks that topics the
// server does not accept are left out of the resubscription, and that QoS and
// options stay matched to the right topic for the ones that are sent.
func TestResubscribeAll_SkipsForbiddenTopicsKeepsAlignment(t *testing.T) {
	opts := defaultOptions("tcp://x:1883")
	opts.ProtocolVersion = ProtocolV50
	opts.Logger = testLogger()
	c := newTestClient(opts)
	st := &connectionState{caps: extractServerCapabilities(nil)}
	st.caps.WildcardAvailable = false
	c.connState.Store(st)

	c.subscriptions["a/b"] = subscriptionEntry{options: subscribeOptions{QoS: AtLeastOnce, NoLocal: true, RetainHandling: 1}}
	c.subscriptions["c/#"] = subscriptionEntry{options: subscribeOptions{QoS: ExactlyOnce, RetainAsPublished: true}}
	c.subscriptions["d/e"] = subscriptionEntry{options: subscribeOptions{QoS: AtMostOnce, RetainHandling: 2}}

	c.resubscribeAll(nil)

	var pkt *packets.SubscribePacket
	select {
	case p := <-c.outgoing:
		pkt = p.(*packets.SubscribePacket)
	case <-time.After(time.Second):
		t.Fatal("no SUBSCRIBE sent")
	}
	if len(c.outgoing) != 0 {
		t.Fatalf("expected one SUBSCRIBE, %d more queued", len(c.outgoing))
	}

	type sub struct {
		qos            uint8
		noLocal, rap   bool
		retainHandling uint8
	}
	want := map[string]sub{
		"a/b": {qos: 1, noLocal: true, retainHandling: 1},
		"d/e": {qos: 0, retainHandling: 2},
	}
	if len(pkt.Topics) != len(want) {
		t.Fatalf("topics = %v, want a/b and d/e", pkt.Topics)
	}
	for i, topic := range pkt.Topics {
		w, ok := want[topic]
		if !ok {
			t.Errorf("unexpected topic %q in resubscription", topic)
			continue
		}
		got := sub{pkt.QoS[i], pkt.NoLocal[i], pkt.RetainAsPublished[i], pkt.RetainHandling[i]}
		if got != w {
			t.Errorf("%s: got %+v, want %+v", topic, got, w)
		}
	}
}

// resubscribeAll must give up when its connection drops instead of waiting
// for a later connection to drain outgoing.
func TestResubscribeAll_StopsWhenConnectionDrops(t *testing.T) {
	c := &Client{trie: newTopicTrie(), pending: map[uint16]*pendingOp{}, subscriptions: map[string]subscriptionEntry{},
		opts: defaultOptions("tcp://x"), outgoing: make(chan packets.Packet, 1), stop: make(chan struct{})}
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})
	c.subscriptions["a/b"] = subscriptionEntry{options: subscribeOptions{QoS: AtLeastOnce}}
	c.outgoing <- &packets.PingreqPacket{} // full, nobody drains
	defer close(c.stop)

	connDone := make(chan struct{})
	returned := make(chan struct{})
	go func() {
		c.resubscribeAll(connDone)
		close(returned)
	}()
	close(connDone)

	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("resubscribeAll still blocked after its connection dropped")
	}
	c.sessionLock.Lock()
	defer c.sessionLock.Unlock()
	if len(c.pending) != 1 {
		t.Errorf("pending = %d, want the unsent SUBSCRIBE kept for resend", len(c.pending))
	}
}

// A connection resubscribes exactly when the broker has no session for it.
func TestConnect_ResubscribesWithoutBrokerSession(t *testing.T) {
	tests := []struct {
		name           string
		cleanSession   bool
		sessionPresent bool
		wantSubscribe  bool
	}{
		{"clean session", true, false, true},
		{"persistent, session lost", false, false, true},
		{"persistent, session kept", false, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotSubscribe := make(chan struct{}, 1)
			dialer := DialFunc(func(context.Context, string, string) (net.Conn, error) {
				cli, srv := net.Pipe()
				go func() {
					defer srv.Close()
					if _, err := packets.ReadPacket(srv, 5, 0); err != nil {
						return
					}
					connack := &packets.ConnackPacket{ReturnCode: packets.ConnAccepted, SessionPresent: tt.sessionPresent, Properties: &packets.Properties{}}
					if _, err := connack.WriteTo(srv); err != nil {
						return
					}
					for {
						pkt, err := packets.ReadPacket(srv, 5, 0)
						if err != nil {
							return
						}
						if _, ok := pkt.(*packets.SubscribePacket); ok {
							select {
							case gotSubscribe <- struct{}{}:
							default:
							}
						}
					}
				}()
				return cli, nil
			})

			c, err := Dial("tcp://mock:1883",
				WithClientID("resub"),
				WithProtocolVersion(ProtocolV50),
				WithDialer(dialer),
				WithAutoReconnect(false),
				WithCleanSession(tt.cleanSession),
				WithSubscription("a/b", AtMostOnce, func(context.Context, *Client, Message) {}),
			)
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			defer c.Disconnect(context.Background())

			wait := 300 * time.Millisecond
			if !tt.wantSubscribe {
				wait = 50 * time.Millisecond
			}
			select {
			case <-gotSubscribe:
				if !tt.wantSubscribe {
					t.Error("resubscribed although the broker kept the session")
				}
			case <-time.After(wait):
				if tt.wantSubscribe {
					t.Error("did not resubscribe")
				}
			}
		})
	}
}

// TestReconnectDoesNotDuplicateSubscribes checks that a reconnect sends each
// subscription once. Left over from the previous connection are a SUBSCRIBE
// from Subscribe still waiting for its SUBACK and an unacked SUBSCRIBE from an
// interrupted resubscribeAll, also still queued in outgoing. That one includes
// old/t, unsubscribed since: a new broker session must not get it back.
func TestReconnectDoesNotDuplicateSubscribes(t *testing.T) {
	for _, sessionPresent := range []bool{false, true} {
		t.Run(fmt.Sprintf("sessionPresent=%v", sessionPresent), func(t *testing.T) {
			c := newTestClient(defaultOptions("tcp://x"))
			c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})
			c.subscriptions["a/b"] = subscriptionEntry{options: subscribeOptions{QoS: AtLeastOnce}}
			c.subscriptions["x/y"] = subscriptionEntry{options: subscribeOptions{QoS: AtLeastOnce}}

			c.sessionLock.Lock()
			c.addPendingLocked(1, &pendingOp{packet: &packets.SubscribePacket{PacketID: 1, Topics: []string{"x/y"}}, token: newToken()})
			stale := &packets.SubscribePacket{PacketID: 2, Topics: []string{"a/b", "old/t"}}
			c.addPendingLocked(2, &pendingOp{packet: stale, token: newToken(), resubscribe: true})
			c.outgoing <- stale
			sent := c.takeResendLocked(!sessionPresent)
			c.sessionLock.Unlock()
			if !sessionPresent {
				c.resubscribeAll(nil)
			}
			for len(c.outgoing) > 0 {
				sent = append(sent, <-c.outgoing)
			}

			count := map[string]int{}
			for _, p := range sent {
				if sub, ok := p.(*packets.SubscribePacket); ok {
					for _, topic := range sub.Topics {
						count[topic]++
					}
				}
			}
			if count["a/b"] != 1 || count["x/y"] != 1 {
				t.Errorf("SUBSCRIBEs per topic = %v, want each topic once", count)
			}
			if !sessionPresent && count["old/t"] != 0 {
				t.Errorf("unsubscribed topic old/t sent %d times to a new session", count["old/t"])
			}
			if len(c.pending) != 2 {
				t.Errorf("pending = %d, want 2", len(c.pending))
			}
		})
	}
}

// A Subscribe cancelled before its SUBSCRIBE is queued never reached the
// server, so it must leave an earlier subscription to the same filter in
// place, and must not leave a new filter behind.
func TestSubscribeCancelledRestoresReplacedSubscription(t *testing.T) {
	c := newTestClient(defaultOptions("tcp://x"))
	c.outgoing = make(chan packets.Packet) // unbuffered: the send blocks

	var h1Count, h2Count int
	c.sessionLock.Lock()
	c.addSubscriptionLocked("a", subscriptionEntry{
		handler: func(context.Context, *Client, Message) { h1Count++ },
		options: subscribeOptions{QoS: AtLeastOnce},
	})
	c.sessionLock.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tok := newToken()
	c.internalSubscribe(&subscribeRequest{
		ctx:     ctx,
		packet:  &packets.SubscribePacket{Topics: []string{"a", "b"}, QoS: []uint8{0, 0}},
		handler: func(context.Context, *Client, Message) { h2Count++ },
		token:   tok,
	})
	if err := tok.Error(); !errors.Is(err, context.Canceled) {
		t.Fatalf("token error = %v, want context.Canceled", err)
	}

	c.sessionLock.Lock()
	defer c.sessionLock.Unlock()
	if len(c.pending) != 0 {
		t.Errorf("pending = %d, want 0", len(c.pending))
	}
	entry, ok := c.subscriptions["a"]
	if !ok {
		t.Fatal("existing subscription to \"a\" was dropped")
	}
	if entry.options.QoS != AtLeastOnce {
		t.Errorf("restored QoS = %d, want %d", entry.options.QoS, AtLeastOnce)
	}
	if _, ok := c.subscriptions["b"]; ok {
		t.Error("cancelled subscription to \"b\" was left registered")
	}
	for _, h := range c.trie.Match("a") {
		h(context.Background(), c, Message{})
	}
	if h1Count != 1 || h2Count != 0 {
		t.Errorf("handler calls: original=%d cancelled=%d, want 1 and 0", h1Count, h2Count)
	}
	if got := len(c.trie.Match("b")); got != 0 {
		t.Errorf("trie matches for \"b\" = %d, want 0", got)
	}
}

// lockProbeHandler records whether sessionLock was held when a record was logged.
type lockProbeHandler struct {
	c       *Client
	records atomic.Int32
	held    atomic.Int32
}

func (h *lockProbeHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *lockProbeHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *lockProbeHandler) WithGroup(string) slog.Handler            { return h }
func (h *lockProbeHandler) Handle(context.Context, slog.Record) error {
	h.records.Add(1)
	if h.c.sessionLock.TryLock() {
		h.c.sessionLock.Unlock()
	} else {
		h.held.Add(1)
	}
	return nil
}

// resubscribeAll must not run the user's slog.Handler while holding sessionLock.
func TestResubscribeAll_LogsOutsideSessionLock(t *testing.T) {
	opts := defaultOptions("tcp://x")
	opts.ProtocolVersion = ProtocolV50
	c := &Client{trie: newTopicTrie(), pending: map[uint16]*pendingOp{}, subscriptions: map[string]subscriptionEntry{},
		opts: opts, outgoing: make(chan packets.Packet, 10), stop: make(chan struct{})}
	probe := &lockProbeHandler{c: c}
	c.opts.Logger = slog.New(probe)

	caps := extractServerCapabilities(nil)
	caps.WildcardAvailable = false
	c.connState.Store(&connectionState{caps: caps})

	h := func(context.Context, *Client, Message) {}
	c.addSubscriptionLocked("plain", subscriptionEntry{handler: h})
	c.addSubscriptionLocked("wild/#", subscriptionEntry{handler: h}) // skipped: logs a warning

	c.resubscribeAll(make(chan struct{}))

	if probe.records.Load() == 0 {
		t.Error("no log records, the probe saw nothing")
	}
	if got := probe.held.Load(); got != 0 {
		t.Errorf("%d log records were emitted while holding sessionLock", got)
	}
}

// A cancelled Subscribe must not undo what another caller did to the same
// filter while its send was blocked.
func TestSubscribeCancelledLeavesLaterChangesAlone(t *testing.T) {
	later := subscribeOptions{QoS: ExactlyOnce}
	tests := map[string]struct {
		change func(c *Client)
		want   *subscribeOptions // nil: the filter must stay removed
	}{
		"unsubscribed": {
			change: func(c *Client) { c.removeSubscriptionLocked("a") },
		},
		"resubscribed": {
			change: func(c *Client) {
				c.addSubscriptionLocked("a", subscriptionEntry{handler: func(context.Context, *Client, Message) {}, options: later, owner: &pendingOp{}})
			},
			want: &later,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestClient(defaultOptions("tcp://x"))
			c.outgoing = make(chan packets.Packet) // unbuffered: the send blocks
			c.sessionLock.Lock()
			c.addSubscriptionLocked("a", subscriptionEntry{handler: func(context.Context, *Client, Message) {}, options: subscribeOptions{QoS: AtLeastOnce}})
			c.sessionLock.Unlock()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				c.internalSubscribe(&subscribeRequest{
					ctx:     ctx,
					packet:  &packets.SubscribePacket{Topics: []string{"a"}, QoS: []uint8{0}},
					handler: func(context.Context, *Client, Message) {},
					token:   newToken(),
				})
				close(done)
			}()

			deadline := time.Now().Add(5 * time.Second)
			for {
				c.sessionLock.Lock()
				n := len(c.pending)
				if n == 1 {
					tc.change(c)
				}
				c.sessionLock.Unlock()
				if n == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("request never reached the send")
				}
				time.Sleep(time.Millisecond)
			}
			cancel()
			<-done

			c.sessionLock.Lock()
			defer c.sessionLock.Unlock()
			entry, ok := c.subscriptions["a"]
			switch {
			case tc.want == nil && ok:
				t.Error("cancelled Subscribe brought back an unsubscribed filter")
			case tc.want != nil && !ok:
				t.Error("cancelled Subscribe removed a later subscription")
			case tc.want != nil && entry.options.QoS != tc.want.QoS:
				t.Errorf("QoS = %d, want the later subscription's %d", entry.options.QoS, tc.want.QoS)
			}
		})
	}
}

// failingLoadStore fails the Load method named by fail.
type failingLoadStore struct {
	*MockSubscriptionSessionStore
	fail string
}

var errLoadFailed = errors.New("load failed")

func (s *failingLoadStore) LoadPendingPublishes() (map[uint16]*PersistedPublish, error) {
	if s.fail == "pending" {
		return nil, errLoadFailed
	}
	return s.MockSubscriptionSessionStore.LoadPendingPublishes()
}

func (s *failingLoadStore) LoadSubscriptions() (map[string]*PersistedSubscription, error) {
	if s.fail == "subscriptions" {
		return nil, errLoadFailed
	}
	return s.MockSubscriptionSessionStore.LoadSubscriptions()
}

func (s *failingLoadStore) LoadReceivedQoS2() (map[uint16]struct{}, error) {
	if s.fail == "qos2" {
		return nil, errLoadFailed
	}
	return s.MockSubscriptionSessionStore.LoadReceivedQoS2()
}

// A Load error from the session store must fail the connection attempt.
func TestLoadSessionState_LoadErrors(t *testing.T) {
	for _, fail := range []string{"pending", "subscriptions", "qos2"} {
		t.Run(fail, func(t *testing.T) {
			store := &failingLoadStore{MockSubscriptionSessionStore: newMockSubscriptionStore(), fail: fail}

			c := newTestClient(defaultOptions("tcp://x"))
			c.opts.SessionStore = store
			if err := c.loadSessionState(); !errors.Is(err, errLoadFailed) {
				t.Errorf("loadSessionState error = %v, want the store's error", err)
			}

			// Dial fails on the load, before it touches the network.
			_, err := Dial("tcp://127.0.0.1:1", WithClientID("load-errors"), WithSessionStore(store), WithCleanSession(false))
			if !errors.Is(err, errLoadFailed) {
				t.Errorf("Dial error = %v, want the store's error", err)
			}
		})
	}
}

// Packet handlers must not run the user's slog.Handler while holding sessionLock.
func TestPacketHandlers_LogOutsideSessionLock(t *testing.T) {
	tests := map[string]func(c *Client){
		"SUBACK count mismatch": func(c *Client) {
			c.pending[1] = &pendingOp{token: newToken(), packet: &packets.SubscribePacket{Topics: []string{"a", "b"}}}
			c.handleSuback(&packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0}})
		},
		"receive maximum, strict": func(c *Client) {
			c.opts.ReceiveMaximumPolicy = LimitPolicyStrict
			c.inboundUnacked[1] = struct{}{}
			if err := c.enforceReceiveMaximum(&packets.PublishPacket{QoS: 1, PacketID: 2}); err == nil {
				t.Error("expected an error over the limit with the strict policy")
			}
			if _, ok := c.inboundUnacked[2]; ok {
				t.Error("rejected packet was recorded as unacked")
			}
		},
		"receive maximum, ignore": func(c *Client) {
			c.inboundUnacked[1] = struct{}{}
			if err := c.enforceReceiveMaximum(&packets.PublishPacket{QoS: 1, PacketID: 2}); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if _, ok := c.inboundUnacked[2]; !ok {
				t.Error("accepted packet was not recorded as unacked")
			}
		},
	}
	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			opts := defaultOptions("tcp://x")
			opts.ProtocolVersion = ProtocolV50
			opts.ReceiveMaximum = 1
			c := newTestClient(opts)
			probe := &lockProbeHandler{c: c}
			c.opts.Logger = slog.New(probe)

			run(c)

			if probe.records.Load() == 0 {
				t.Error("no log records, the probe saw nothing")
			}
			if got := probe.held.Load(); got != 0 {
				t.Errorf("%d log records were emitted while holding sessionLock", got)
			}
		})
	}
}

func TestSubscribeAndUnsubscribeUserPropertyList(t *testing.T) {
	c := newTestClient(defaultOptions("tcp://test:1883"))
	c.opts.ProtocolVersion = ProtocolV50
	c.connState.Store(&connectionState{caps: extractServerCapabilities(nil)})

	wantList := []UserProperty{
		{Key: "dup", Value: "first"},
		{Key: "single", Value: "val"},
		{Key: "dup", Value: "second"},
	}
	wantWire := []packets.UserProperty{
		{Key: "dup", Value: "first"},
		{Key: "single", Value: "val"},
		{Key: "dup", Value: "second"},
	}

	_ = c.Subscribe(context.Background(), "t/1", 1, func(context.Context, *Client, Message) {},
		WithSubscribeUserProperty("dup", "first"),
		WithSubscribeUserProperty("single", "val"),
		WithSubscribeUserProperty("dup", "second"),
	)

	recvOutgoing := func() packets.Packet {
		t.Helper()
		select {
		case p := <-c.outgoing:
			return p
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for outgoing packet")
			return nil
		}
	}

	pkt := recvOutgoing().(*packets.SubscribePacket)
	if pkt.Properties == nil || !slices.Equal(pkt.Properties.UserProperties, wantWire) {
		t.Fatalf("SUBSCRIBE UserProperties = %v, want %v", pkt.Properties, wantWire)
	}
	c.handleSuback(&packets.SubackPacket{PacketID: pkt.PacketID, ReturnCodes: []uint8{1}, Version: 5})

	c.sessionLock.Lock()
	entry := c.subscriptions["t/1"]
	c.sessionLock.Unlock()
	if !slices.Equal(entry.options.UserPropertyList, wantList) {
		t.Fatalf("stored UserPropertyList = %v, want %v", entry.options.UserPropertyList, wantList)
	}

	// Verify persistence round-trip preserves order and duplicates.
	persisted := c.convertToPersistedSubscription(entry)
	restored := c.convertFromPersistedSubscription(persisted)
	if !slices.Equal(restored.options.UserPropertyList, wantList) {
		t.Fatalf("restored UserPropertyList = %v, want %v", restored.options.UserPropertyList, wantList)
	}

	// Register a second subscription with the same key/values in reversed duplicate order;
	// resubscribeAll must keep them in separate packets.
	c.subscriptions["t/2"] = subscriptionEntry{
		options: subscribeOptions{
			QoS:              1,
			Persistence:      true,
			UserProperties:   map[string]string{"dup": "first", "single": "val"},
			UserPropertyList: []UserProperty{{Key: "dup", Value: "second"}, {Key: "single", Value: "val"}, {Key: "dup", Value: "first"}},
		},
	}
	c.resubscribeAll(nil)

	p1 := recvOutgoing().(*packets.SubscribePacket)
	p2 := recvOutgoing().(*packets.SubscribePacket)
	if len(p1.Topics) != 1 || len(p2.Topics) != 1 {
		t.Fatalf("expected 2 separate resubscribe packets, got topic counts %d and %d", len(p1.Topics), len(p2.Topics))
	}

	// Verify Unsubscribe preserves order and duplicate keys.
	_ = c.Unsubscribe(context.Background(), "t/1",
		WithUnsubscribeUserProperty("dup", "first"),
		WithUnsubscribeUserProperty("single", "val"),
		WithUnsubscribeUserProperty("dup", "second"),
	)
	unsubPkt := recvOutgoing().(*packets.UnsubscribePacket)
	if unsubPkt.Properties == nil || !slices.Equal(unsubPkt.Properties.UserProperties, wantWire) {
		t.Fatalf("UNSUBSCRIBE UserProperties = %v, want %v", unsubPkt.Properties, wantWire)
	}
}

type blockingResubscribeLogHandler struct {
	entered     chan struct{}
	release     chan struct{}
	enteredOnce atomic.Bool
}

func (h *blockingResubscribeLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *blockingResubscribeLogHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *blockingResubscribeLogHandler) WithGroup(string) slog.Handler            { return h }
func (h *blockingResubscribeLogHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "resubscribing to topics" && h.enteredOnce.CompareAndSwap(false, true) {
		close(h.entered)
		<-h.release
	}
	return nil
}

func TestFinalizeConnection_DisconnectWaitsForResubscribeAll(t *testing.T) {
	lh := &blockingResubscribeLogHandler{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	opts := defaultOptions("tcp://localhost:1883")
	opts.Logger = slog.New(lh)
	c := newTestClient(opts)
	c.addSubscriptionLocked("a/b", subscriptionEntry{handler: func(context.Context, *Client, Message) {}, options: subscribeOptions{QoS: AtLeastOnce}})

	cli, srv := net.Pipe()
	defer srv.Close()
	go func() { _, _ = io.Copy(io.Discard, srv) }()

	c.connLock.Lock()
	c.conn = cli
	c.connLock.Unlock()

	if err := c.finalizeConnection(&packets.ConnackPacket{ReturnCode: packets.ConnAccepted}); err != nil {
		t.Fatalf("finalizeConnection: %v", err)
	}

	select {
	case <-lh.entered:
	case <-time.After(time.Second):
		t.Fatal("resubscribeAll never started")
	}

	discErrCh := make(chan error, 1)
	go func() {
		discErrCh <- c.Disconnect(context.Background())
	}()

	select {
	case err := <-discErrCh:
		t.Fatalf("Disconnect returned early while resubscribeAll was still running (err=%v)", err)
	case <-time.After(20 * time.Millisecond):
	}

	close(lh.release)

	select {
	case err := <-discErrCh:
		if err != nil {
			t.Fatalf("Disconnect: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Disconnect timed out waiting for resubscribeAll")
	}

	if got := c.activeLoops.Load(); got != 0 {
		t.Errorf("activeLoops = %d after Disconnect, want 0", got)
	}
}

func TestResubscribeAll_ExitsEarlyWhenStopped(t *testing.T) {
	c := newTestClient(defaultOptions("tcp://localhost:1883"))
	c.addSubscriptionLocked("a/b", subscriptionEntry{handler: func(context.Context, *Client, Message) {}, options: subscribeOptions{QoS: AtLeastOnce}})
	close(c.stop)

	c.resubscribeAll(make(chan struct{}))

	if len(c.pending) != 0 {
		t.Errorf("pending = %d, want 0 when client is already stopped", len(c.pending))
	}
	if len(c.outgoing) != 0 {
		t.Errorf("outgoing = %d, want 0 when client is already stopped", len(c.outgoing))
	}
}

func TestResubscribeAll_DoesNotSendWhenConnDoneEvenIfOutgoingHasRoom(t *testing.T) {
	for range 50 {
		c := newTestClient(defaultOptions("tcp://localhost:1883"))
		c.addSubscriptionLocked("a/b", subscriptionEntry{handler: func(context.Context, *Client, Message) {}, options: subscribeOptions{QoS: AtLeastOnce}})
		connDone := make(chan struct{})
		close(connDone)

		c.resubscribeAll(connDone)

		if len(c.outgoing) != 0 {
			t.Fatalf("outgoing = %d, want 0 when connDone is already closed", len(c.outgoing))
		}
	}
}
