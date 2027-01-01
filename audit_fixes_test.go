package mq

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gonzalop/mq/internal/packets"
)

// Overlapping subscriptions must each get their own context, and one
// handler finishing must not cancel another's context.
func TestDispatch_MultipleHandlersOwnContext(t *testing.T) {
	c := newTestClient(nil)

	var started sync.WaitGroup
	started.Add(2)
	release := make(chan struct{})
	ctxs := make(chan context.Context, 2)
	errs := make(chan error, 1)

	firstCtx := make(chan context.Context, 1)
	first := func(ctx context.Context, _ *Client, _ Message) {
		ctxs <- ctx
		firstCtx <- ctx
		started.Done()
		// Return right away: this cancels only this handler's context.
	}
	second := func(ctx context.Context, _ *Client, _ Message) {
		ctxs <- ctx
		started.Done()
		<-release
		if ctx.Err() != nil {
			errs <- ctx.Err()
		}
		close(errs)
	}

	p := &packets.PublishPacket{Topic: "sensors/temp"}
	c.dispatchAndAcknowledge(p, Message{Topic: p.Topic}, []MessageHandler{first, second})

	started.Wait()
	select {
	case <-(<-firstCtx).Done(): // first returned and its ctx was cancelled
	case <-time.After(5 * time.Second):
		t.Fatal("first handler's context was never cancelled")
	}
	close(release)

	if err := <-errs; err != nil {
		t.Fatalf("second handler's context was cancelled: %v", err)
	}
	if a, b := <-ctxs, <-ctxs; a == b {
		t.Fatal("handlers shared the same context")
	}
}

func TestHandleSuback_RejectedTopicRemoved(t *testing.T) {
	c := newTestClient(nil)
	store := newMockSubscriptionStore()
	store.storedSubs["denied/#"] = &PersistedSubscription{}
	c.opts.SessionStore = store

	h := func(context.Context, *Client, Message) {}
	c.addSubscriptionLocked("ok/#", subscriptionEntry{handler: h, options: subscribeOptions{Persistence: true}})
	c.addSubscriptionLocked("denied/#", subscriptionEntry{handler: h, options: subscribeOptions{Persistence: true}})

	tok := newToken()
	c.pending[1] = &pendingOp{
		token:  tok,
		packet: &packets.SubscribePacket{Topics: []string{"ok/#", "denied/#"}},
	}
	c.handleSuback(&packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0x00, 0x80}})

	if tok.Error() == nil {
		t.Error("expected subscription error")
	}
	if _, ok := c.subscriptions["denied/#"]; ok {
		t.Error("rejected filter still in subscriptions")
	}
	if len(c.trie.Match("denied/x")) != 0 {
		t.Error("rejected filter still routed")
	}
	if _, ok := store.storedSubs["denied/#"]; ok {
		t.Error("rejected filter still persisted")
	}
	if _, ok := c.subscriptions["ok/#"]; !ok {
		t.Error("accepted filter was removed")
	}
}

func TestHandleSuback_FewerReturnCodesRemovesUnacknowledgedTopics(t *testing.T) {
	c := newTestClient(nil)
	store := newMockSubscriptionStore()
	store.storedSubs["trailing/#"] = &PersistedSubscription{}
	c.opts.SessionStore = store

	h := func(context.Context, *Client, Message) {}
	c.addSubscriptionLocked("first/#", subscriptionEntry{handler: h, options: subscribeOptions{Persistence: true}})
	c.addSubscriptionLocked("trailing/#", subscriptionEntry{handler: h, options: subscribeOptions{Persistence: true}})

	tok := newToken()
	c.pending[1] = &pendingOp{
		token:  tok,
		packet: &packets.SubscribePacket{Topics: []string{"first/#", "trailing/#"}},
	}
	// Server responds with only 1 return code for 2 requested topics
	c.handleSuback(&packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0x00}})

	if tok.Error() == nil {
		t.Error("expected subscription error due to return codes count mismatch")
	}
	if !errors.Is(tok.Error(), ErrSubscriptionFailed) {
		t.Errorf("expected ErrSubscriptionFailed, got: %v", tok.Error())
	}
	if _, ok := c.subscriptions["trailing/#"]; ok {
		t.Error("unacknowledged trailing topic filter still in subscriptions")
	}
	if len(c.trie.Match("trailing/item")) != 0 {
		t.Error("unacknowledged trailing topic filter still routed")
	}
	if _, ok := store.storedSubs["trailing/#"]; ok {
		t.Error("unacknowledged trailing topic filter still persisted")
	}
	// Note: because the overall operation errored, nothing from this batch should be newly persisted
	if _, ok := store.storedSubs["first/#"]; ok {
		t.Error("topics from partially-acknowledged batch should not be persisted on error")
	}
}

func TestHandleUnsuback_FailureKeepsPersistedSubscription(t *testing.T) {
	opts := defaultOptions("tcp://localhost:1883")
	opts.ProtocolVersion = ProtocolV50
	c := newTestClient(opts)
	store := newMockSubscriptionStore()
	store.storedSubs["t"] = &PersistedSubscription{}
	c.opts.SessionStore = store

	c.pending[1] = &pendingOp{
		token:  newToken(),
		packet: &packets.UnsubscribePacket{Topics: []string{"t"}},
	}
	c.handleUnsuback(&packets.UnsubackPacket{PacketID: 1, ReasonCodes: []uint8{0x87}, Version: 5})

	if _, ok := store.storedSubs["t"]; !ok {
		t.Error("subscription deleted from store although unsubscribe failed")
	}
}

func TestHandleUnsuback_FailureRestoresSubscriptionAndRouting(t *testing.T) {
	opts := defaultOptions("tcp://localhost:1883")
	opts.ProtocolVersion = ProtocolV50
	c := newTestClient(opts)
	store := newMockSubscriptionStore()
	store.storedSubs["t"] = &PersistedSubscription{QoS: AtLeastOnce}
	c.opts.SessionStore = store

	c.sessionLock.Lock()
	c.addSubscriptionLocked("t", subscriptionEntry{
		handler: func(context.Context, *Client, Message) {},
		options: subscribeOptions{QoS: AtLeastOnce, Persistence: true},
	})
	c.sessionLock.Unlock()

	tok := c.Unsubscribe(context.Background(), "t")
	var unsubPkt *packets.UnsubscribePacket
	select {
	case p := <-c.outgoing:
		unsubPkt = p.(*packets.UnsubscribePacket)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for UNSUBSCRIBE packet")
	}

	c.handleUnsuback(&packets.UnsubackPacket{
		PacketID:    unsubPkt.PacketID,
		ReasonCodes: []uint8{uint8(ReasonCodeNotAuthorized)},
		Version:     5,
	})

	if !errors.Is(tok.Error(), ReasonCodeNotAuthorized) {
		t.Fatalf("token error = %v, want ReasonCodeNotAuthorized", tok.Error())
	}
	c.sessionLock.Lock()
	_, inMap := c.subscriptions["t"]
	matches := len(c.trie.Match("t"))
	c.sessionLock.Unlock()
	if !inMap || matches != 1 {
		t.Errorf("restored subscription state: inMap=%v, trie matches=%d; want true, 1", inMap, matches)
	}
	if _, ok := store.storedSubs["t"]; !ok {
		t.Error("subscription deleted from store although unsubscribe failed")
	}
}

func TestHandleUnsuback_FailureDoesNotOverwriteNewerSubscribe(t *testing.T) {
	opts := defaultOptions("tcp://localhost:1883")
	opts.ProtocolVersion = ProtocolV50
	c := newTestClient(opts)

	c.sessionLock.Lock()
	c.addSubscriptionLocked("t", subscriptionEntry{
		handler: func(context.Context, *Client, Message) {},
		options: subscribeOptions{QoS: AtLeastOnce},
	})
	c.sessionLock.Unlock()

	_ = c.Unsubscribe(context.Background(), "t")
	unsubPkt := (<-c.outgoing).(*packets.UnsubscribePacket)

	// A newer Subscribe arrives while UNSUBSCRIBE is still awaiting UNSUBACK.
	_ = c.Subscribe(context.Background(), "t", ExactlyOnce, func(context.Context, *Client, Message) {})
	<-c.outgoing

	c.handleUnsuback(&packets.UnsubackPacket{
		PacketID:    unsubPkt.PacketID,
		ReasonCodes: []uint8{uint8(ReasonCodeNotAuthorized)},
		Version:     5,
	})

	c.sessionLock.Lock()
	entry, ok := c.subscriptions["t"]
	c.sessionLock.Unlock()
	if !ok || entry.options.QoS != ExactlyOnce {
		t.Errorf("subscription = (%v, QoS %d), want newer QoS %d kept", ok, entry.options.QoS, ExactlyOnce)
	}
}

func TestHandleUnsuback_PendingUnsubscribePreventsRestore(t *testing.T) {
	opts := defaultOptions("tcp://localhost:1883")
	opts.ProtocolVersion = ProtocolV50
	c := newTestClient(opts)

	c.sessionLock.Lock()
	c.addSubscriptionLocked("t", subscriptionEntry{
		handler: func(context.Context, *Client, Message) {},
		options: subscribeOptions{QoS: AtLeastOnce},
	})
	c.sessionLock.Unlock()

	_ = c.Unsubscribe(context.Background(), "t")
	unsubPkt1 := (<-c.outgoing).(*packets.UnsubscribePacket)

	_ = c.Subscribe(context.Background(), "t", ExactlyOnce, func(context.Context, *Client, Message) {})
	<-c.outgoing

	// A second unsubscribe removes "t" from c.subscriptions while pending.
	_ = c.Unsubscribe(context.Background(), "t")
	<-c.outgoing

	c.handleUnsuback(&packets.UnsubackPacket{
		PacketID:    unsubPkt1.PacketID,
		ReasonCodes: []uint8{uint8(ReasonCodeNotAuthorized)},
		Version:     5,
	})

	c.sessionLock.Lock()
	_, inMap := c.subscriptions["t"]
	matches := len(c.trie.Match("t"))
	c.sessionLock.Unlock()
	if inMap || matches != 0 {
		t.Errorf("first UNSUBACK restored subscription despite pending newer UNSUBSCRIBE: inMap=%v, matches=%d", inMap, matches)
	}
}

func TestHandleUnsuback_MissingReasonCodeRestoresSubscription(t *testing.T) {
	opts := defaultOptions("tcp://localhost:1883")
	opts.ProtocolVersion = ProtocolV50
	c := newTestClient(opts)
	store := newMockSubscriptionStore()
	store.storedSubs["t"] = &PersistedSubscription{QoS: AtLeastOnce}
	c.opts.SessionStore = store

	c.sessionLock.Lock()
	c.addSubscriptionLocked("t", subscriptionEntry{
		handler: func(context.Context, *Client, Message) {},
		options: subscribeOptions{QoS: AtLeastOnce, Persistence: true},
	})
	c.sessionLock.Unlock()

	tok := c.Unsubscribe(context.Background(), "t")
	unsubPkt := (<-c.outgoing).(*packets.UnsubscribePacket)

	c.handleUnsuback(&packets.UnsubackPacket{
		PacketID: unsubPkt.PacketID,
		Version:  5,
	})

	if tok.Error() == nil {
		t.Fatal("expected error for UNSUBACK with missing reason code")
	}
	c.sessionLock.Lock()
	_, inMap := c.subscriptions["t"]
	matches := len(c.trie.Match("t"))
	c.sessionLock.Unlock()
	if !inMap || matches != 1 {
		t.Errorf("subscription not restored on missing reason code: inMap=%v, matches=%d", inMap, matches)
	}
	if _, ok := store.storedSubs["t"]; !ok {
		t.Error("subscription deleted from store despite missing UNSUBACK reason code")
	}
}

func TestProcessPublishQueue_SkipsExpired(t *testing.T) {
	c := newTestClient(nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	expired := &publishRequest{ctx: ctx, packet: &packets.PublishPacket{Topic: "a", QoS: 1}, token: newToken()}
	live := &publishRequest{ctx: context.Background(), packet: &packets.PublishPacket{Topic: "b", QoS: 1}, token: newToken()}
	c.publishQueue = []*publishRequest{expired, live}

	toSend := c.processPublishQueueLocked()

	if !errors.Is(expired.token.Error(), context.Canceled) {
		t.Errorf("expired request error = %v, want context.Canceled", expired.token.Error())
	}
	if len(toSend) != 1 || toSend[0].(*packets.PublishPacket).Topic != "b" {
		t.Fatalf("toSend = %v, want only topic b", toSend)
	}
	if c.inFlightCount != 1 {
		t.Errorf("inFlightCount = %d, want 1", c.inFlightCount)
	}
}

// TestProcessPublishQueue_PrunesExpiredWhenFlowControlSaturated verifies that
// expired/cancelled publish requests in publishQueue are pruned even when in-flight quota
// is fully exhausted (c.inFlightCount >= limit).
func TestProcessPublishQueue_PrunesExpiredWhenFlowControlSaturated(t *testing.T) {
	c := newTestClient(nil)
	c.connState.Store(&connectionState{
		caps: serverCapabilities{
			ReceiveMaximum: 1, // Only 1 in-flight allowed
		},
	})
	c.inFlightCount = 1 // Already at limit

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // expired request
	expired := &publishRequest{ctx: ctx, packet: &packets.PublishPacket{Topic: "expired", QoS: 1}, token: newToken()}
	live := &publishRequest{ctx: context.Background(), packet: &packets.PublishPacket{Topic: "live", QoS: 1}, token: newToken()}
	c.publishQueue = []*publishRequest{expired, live}

	toSend := c.processPublishQueueLocked()

	// No packets should be sent because flow control is at capacity
	if len(toSend) != 0 {
		t.Fatalf("expected 0 packets sent, got %d", len(toSend))
	}
	// Expired request should have been pruned and failed with context.Canceled
	if !errors.Is(expired.token.Error(), context.Canceled) {
		t.Errorf("expired request error = %v, want context.Canceled", expired.token.Error())
	}
	// Live request should remain in queue waiting for flow control
	if len(c.publishQueue) != 1 || c.publishQueue[0] != live {
		t.Errorf("publishQueue should contain only the live request, has %d items", len(c.publishQueue))
	}
}

func TestToPublishProperties_DropsReasonString(t *testing.T) {
	props := toPublishProperties(&Properties{ReasonString: "x", ContentType: "text/plain"})
	if props.Presence&packets.PresReasonString != 0 || props.ReasonString != "" {
		t.Error("ReasonString should not be sent on PUBLISH")
	}
	if props.ContentType != "text/plain" {
		t.Error("other properties should be kept")
	}
	if toPublishProperties(nil) != nil {
		t.Error("nil in should give nil out")
	}
}

// With HandlerTimeout set, a handler that outlives it sees its context
// cancelled with DeadlineExceeded.
func TestDispatch_HandlerTimeoutCancelsContext(t *testing.T) {
	opts := defaultOptions("tcp://x")
	opts.HandlerTimeout = 20 * time.Millisecond
	c := newTestClient(opts)

	errs := make(chan error, 1)
	h := func(ctx context.Context, _ *Client, _ Message) {
		select {
		case <-ctx.Done():
			errs <- ctx.Err()
		case <-time.After(5 * time.Second):
			errs <- nil
		}
	}

	p := &packets.PublishPacket{Topic: "sensors/temp"}
	c.dispatchAndAcknowledge(p, Message{Topic: p.Topic}, []MessageHandler{h})

	if err := <-errs; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("handler context error = %v, want DeadlineExceeded", err)
	}
}

func TestDispatch_SingleHandlerQoS1ReleasesSemBeforeAck(t *testing.T) {
	opts := defaultOptions("tcp://x")
	c := newTestClient(opts)
	c.handlerSem = make(chan struct{}, 1)
	c.outgoing = make(chan packets.Packet, 1)
	c.outgoing <- &packets.PingreqPacket{} // full so sendAck blocks on PUBACK

	h1Done := make(chan struct{})
	h2Done := make(chan struct{})

	p1 := &packets.PublishPacket{Topic: "t/1", QoS: 1, PacketID: 11}
	c.dispatchAndAcknowledge(p1, Message{Topic: p1.Topic}, []MessageHandler{
		func(context.Context, *Client, Message) { close(h1Done) },
	})

	select {
	case <-h1Done:
	case <-time.After(time.Second):
		t.Fatal("first handler never ran")
	}

	// Second handler requires c.handlerSem while PUBACK is blocked on outgoing.
	p2 := &packets.PublishPacket{Topic: "t/2", QoS: 0}
	c.dispatchAndAcknowledge(p2, Message{Topic: p2.Topic}, []MessageHandler{
		func(context.Context, *Client, Message) { close(h2Done) },
	})

	select {
	case <-h2Done:
	case <-time.After(time.Second):
		t.Fatal("second handler starved: handlerSem was still held while sendAck blocked")
	}

	// Drain PingreqPacket and verify the queued PUBACK now arrives.
	<-c.outgoing
	select {
	case pkt := <-c.outgoing:
		if wrapped, ok := pkt.(*inboundAck); ok {
			pkt = wrapped.Packet
		}
		ack, ok := pkt.(*packets.PubackPacket)
		if !ok || ack.PacketID != 11 {
			t.Fatalf("ack = %T (%+v), want PubackPacket ID 11", pkt, pkt)
		}
	case <-time.After(time.Second):
		t.Fatal("PUBACK was never sent")
	}
	close(c.stop)
}
