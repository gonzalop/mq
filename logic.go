package mq

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/gonzalop/mq/internal/packets"
)

// logicLoop is the single-threaded state machine that manages all client state.
// This avoids the need for mutexes on the pending and subscriptions maps.
func (c *Client) logicLoop() {
	defer c.wg.Done()
	defer c.activeLoops.Add(-1)

	// Safety net for the flow control queue: it is normally drained when acks
	// free in-flight slots, but processPublishQueueLocked stops early when the
	// outgoing channel is full.
	queueTicker := time.NewTicker(5 * time.Second)
	defer queueTicker.Stop()

	for {
		select {
		case pkt := <-c.incoming:
			if b, ok := pkt.(*incomingBarrier); ok {
				c.barrierGen.Store(b.gen)
				select {
				case <-c.drainRequest: // unused: sendPackets never blocked
				default:
				}
				close(b.done)
				continue
			}
			toSend := c.handleIncoming(pkt)
			c.flushStore()
			c.sendPackets(toSend)

		case <-queueTicker.C:
			c.sessionLock.Lock()
			toSend := c.processPublishQueueLocked()
			c.sessionLock.Unlock()
			c.flushStore()
			c.sendPackets(toSend)

		case <-c.stop:
			c.opts.Logger.Debug("logicLoop stopped")
			c.sessionLock.Lock()
			for _, op := range c.pending {
				op.token.complete(ErrClientDisconnected)
			}
			// Complete tokens for queued publish requests
			for _, req := range c.publishQueue {
				req.token.complete(ErrClientDisconnected)
			}
			// Clear rather than nil the map: a late Publish racing with the
			// stop must not write into a nil map.
			clear(c.pending)
			c.publishQueue = nil
			c.sessionLock.Unlock()
			return
		}
	}
}

// stopped reports whether the client has been stopped by Disconnect.
func (c *Client) stopped() bool {
	select {
	case <-c.stop:
		return true
	default:
		return false
	}
}

// addPendingLocked adds a pending operation, numbering it so a reconnect can
// resend in the original order (packet IDs wrap around, so they cannot).
// Assumes sessionLock is HELD.
func (c *Client) addPendingLocked(packetID uint16, op *pendingOp) {
	op.seq = c.pendingSeq
	c.pendingSeq++
	c.pending[packetID] = op
}

// removePending removes a pending operation.
// Assumes sessionLock is HELD.
func (c *Client) removePending(packetID uint16) {
	delete(c.pending, packetID)
}

// internalResetState resets session state (e.g. on clean session reconnect).
// It acquires the session lock.
func (c *Client) internalResetState() {
	c.sessionLock.Lock()
	defer c.sessionLock.Unlock()
	c.receivedQoS2 = make(map[uint16]struct{})
	c.inboundUnacked = make(map[uint16]struct{})
	c.sessionEpoch.Add(1)
	c.pingPending.Store(false)
	select {
	case <-c.pingPendingCh:
	default:
	}
}

// sendPackets sends a slice of packets to the outgoing channel without holding
// the lock. It blocks while the channel is full: packets are only resent after
// a reconnect, so dropping a PUBREL, a PUBCOMP or a publish released from the
// flow control queue would stall that flow until then. A full channel means the
// network is slow, and blocking here pushes back on the read loop.
//
// After a disconnect nothing drains the channel, and the reconnect waits for
// logicLoop to reach its barrier (drainPreviousConnection). Until then
// sendPackets never blocks: packets that do not fit are dropped. The reconnect
// has not taken its resend yet, so publishes and PUBRELs in pending are resent,
// and the broker's own resends trigger the acks again.
func (c *Client) sendPackets(packets []packets.Packet) {
	epoch := c.sessionEpoch.Load()
	for _, pkt := range packets {
		pkt = tagInboundAck(pkt, epoch)
		if c.drainGen.Load() != c.barrierGen.Load() {
			select {
			case c.outgoing <- pkt:
			default:
			}
			continue
		}
		select {
		case c.outgoing <- pkt:
		case <-c.drainRequest: // a reconnect started draining: drop pkt
		case <-c.stop:
			return
		}
	}
}

// handleIncoming processes incoming packets from the server.
// Returns a slice of packets that should be sent in response.
func (c *Client) handleIncoming(pkt packets.Packet) []packets.Packet {
	switch p := pkt.(type) {
	case *packets.PublishPacket:
		return c.handlePublish(p)

	case *packets.PubackPacket:
		return c.handleAck(p.PacketID, p.ReasonCode, p.Properties, 1)

	case *packets.PubrecPacket:
		return c.handlePubrec(p)

	case *packets.PubrelPacket:
		return c.handlePubrel(p)

	case *packets.PubcompPacket:
		return c.handleAck(p.PacketID, p.ReasonCode, p.Properties, 2)

	case *packets.SubackPacket:
		return c.handleSuback(p)

	case *packets.UnsubackPacket:
		return c.handleUnsuback(p)

	case *packets.PingrespPacket:
		// Keepalive response - signal writeLoop that PINGRESP was received
		select {
		case c.pingPendingCh <- struct{}{}:
		default:
			// Channel full, which means writeLoop hasn't processed the previous signal yet
		}

	case *packets.DisconnectPacket:
		c.handleDisconnectPacket(p)

	case *packets.AuthPacket:
		return c.handleAuth(p)
	}
	return nil
}

// handlePublish processes an incoming PUBLISH packet.
func (c *Client) handlePublish(p *packets.PublishPacket) []packets.Packet {
	// 1. Process Topic Alias (MQTT v5.0)
	if err := c.processTopicAlias(p); err != nil {
		c.opts.Logger.Error("failed to process topic alias", "error", err)
		return nil
	}

	// 2. Enforce Receive Maximum (MQTT v5.0)
	if err := c.enforceReceiveMaximum(p); err != nil {
		c.opts.Logger.Error("failed to enforce receive maximum", "error", err)
		// Protocol error: server sent too many QoS 1/2 messages
		c.dropConnection(ReasonCodeReceiveMaximumExceeded)
		return nil
	}

	// 3. Handle QoS 2 Duplicate Detection
	if p.QoS == 2 {
		if ack, isDup := c.handleQoS2Duplicate(p.PacketID); isDup {
			return []packets.Packet{ack}
		}
		// The ID must be on disk before a handler runs: after a crash it
		// is what stops a resent PUBLISH from being delivered again.
		c.flushStore()
	}

	// 4. Find matching handlers
	handlers := c.matchHandlers(p.Topic)

	msg := Message{
		Topic:      p.Topic,
		Payload:    p.Payload,
		QoS:        QoS(p.QoS),
		Retained:   p.Retain,
		Duplicate:  p.Dup,
		Properties: toPublicProperties(p.Properties),
	}

	// 5. Dispatch to handlers and acknowledge
	return c.dispatchAndAcknowledge(p, msg, handlers)
}

// processTopicAlias handles MQTT v5.0 topic alias validation and resolution.
func (c *Client) processTopicAlias(p *packets.PublishPacket) error {
	if c.opts.ProtocolVersion < ProtocolV50 || p.Properties == nil || p.Properties.Presence&packets.PresTopicAlias == 0 {
		return nil
	}

	aliasID := p.Properties.TopicAlias

	// Validate alias ID
	if aliasID == 0 {
		c.dropConnection(ReasonCodeTopicAliasInvalid)
		return fmt.Errorf("server sent invalid topic alias 0")
	}

	// Check if server violated our declared maximum
	if aliasID > c.opts.TopicAliasMaximum {
		c.dropConnection(ReasonCodeTopicAliasInvalid)
		return fmt.Errorf("server sent topic alias %d above our maximum %d", aliasID, c.opts.TopicAliasMaximum)
	}

	if p.Topic == "" {
		// Alias-only message - resolve to topic
		c.receivedAliasesLock.RLock()
		topic, exists := c.receivedAliases[aliasID]
		c.receivedAliasesLock.RUnlock()

		if !exists {
			c.dropConnection(ReasonCodeMalformedPacket)
			return fmt.Errorf("server sent unknown topic alias %d", aliasID)
		}

		p.Topic = topic
		c.opts.Logger.Debug("resolved topic alias", "alias", aliasID, "topic", topic)
	} else {
		// Both topic and alias - register the mapping
		c.receivedAliasesLock.Lock()
		c.receivedAliases[aliasID] = p.Topic
		c.receivedAliasesLock.Unlock()
		c.opts.Logger.Debug("registered topic alias", "alias", aliasID, "topic", p.Topic)
	}

	return nil
}

// enforceReceiveMaximum checks if the incoming message exceeds the client's flow control limits.
func (c *Client) enforceReceiveMaximum(p *packets.PublishPacket) error {
	if c.opts.ProtocolVersion < ProtocolV50 || p.QoS == 0 {
		return nil
	}

	// Logging runs user slog.Handler code, so it happens after sessionLock
	// is released.
	limit := c.opts.ReceiveMaximum
	if limit == 0 {
		limit = 65535
	}
	exceeded, warn := false, false

	c.sessionLock.Lock()
	if _, exists := c.inboundUnacked[p.PacketID]; !exists {
		// New message. Check if we have capacity.
		if len(c.inboundUnacked) >= int(limit) {
			if c.opts.ReceiveMaximumPolicy == LimitPolicyStrict {
				exceeded = true
			} else if !c.receiveMaxExceededLogged {
				// Ignore policy: log warning once
				warn = true
				c.receiveMaxExceededLogged = true
			}
		}
		if !exceeded {
			c.inboundUnacked[p.PacketID] = struct{}{}
		}
	}
	c.sessionLock.Unlock()

	if exceeded {
		c.opts.Logger.Error("receive maximum exceeded", "limit", limit)
		// Returning error to trigger disconnect in caller
		return fmt.Errorf("receive maximum exceeded: %d", limit)
	}
	if warn {
		c.opts.Logger.Warn("receive maximum exceeded, ignoring (server is misbehaving)", "limit", limit)
	}
	return nil
}

// handleQoS2Duplicate checks if a QoS 2 message has already been received.
// Returns (ack, true) if it's a duplicate (processing should stop), or (nil, false) otherwise.
func (c *Client) handleQoS2Duplicate(packetID uint16) (packets.Packet, bool) {
	c.sessionLock.Lock()
	defer c.sessionLock.Unlock()

	if _, exists := c.receivedQoS2[packetID]; exists {
		// Duplicate QoS 2 message - send PUBREC but don't deliver again
		return &packets.PubrecPacket{PacketID: packetID}, true
	}
	c.receivedQoS2[packetID] = struct{}{}

	c.queueStoreLocked(func(s SessionStore) error { return s.SaveReceivedQoS2(packetID) },
		"failed to persist QoS2 ID", "packet_id", packetID)
	return nil, false
}

// matchHandlers finds all handlers that match the given topic.
func (c *Client) matchHandlers(topic string) []MessageHandler {
	c.sessionLock.Lock()
	handlers := c.trie.Match(topic)
	c.sessionLock.Unlock()

	// Use default handler if no matches found
	if len(handlers) == 0 && c.defaultHandler != nil {
		handlers = append(handlers, c.defaultHandler)
	}
	return handlers
}

// dispatchAndAcknowledge calls the handlers and sends the appropriate MQTT acknowledgment.
// Returns a slice containing the acknowledgment packet if it should be sent immediately
// (i.e. no handlers), or nil if handlers are processing the message asynchronously.
func (c *Client) runHandler(h MessageHandler, msg Message) bool {
	if c.handlerSem != nil {
		select {
		case c.handlerSem <- struct{}{}:
			defer func() { <-c.handlerSem }()
		case <-c.stop:
			return false
		}
	}

	var ctx context.Context
	var cancel context.CancelFunc
	if c.opts.HandlerTimeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), c.opts.HandlerTimeout)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	defer cancel()

	msg.Context = ctx
	h(c, msg)
	return true
}

func (c *Client) dispatchAndAcknowledge(p *packets.PublishPacket, msg Message, handlers []MessageHandler) []packets.Packet {
	if len(handlers) == 0 {
		ack := c.buildAckPacket(p)
		// Clean up state after building ack
		if p.QoS == 1 {
			c.sessionLock.Lock()
			delete(c.inboundUnacked, p.PacketID)
			c.sessionLock.Unlock()
		}
		if ack == nil {
			return nil // QoS 0: nothing to acknowledge
		}
		return []packets.Packet{ack}
	}

	// Capture the epoch at arrival so acks are dropped if the session resets before handlers finish.
	epoch := c.sessionEpoch.Load()
	c.enqueueDelivery(msg.Topic, func() {
		ran := true
		if len(handlers) == 1 {
			ran = c.runHandler(handlers[0], msg)
		} else {
			// Overlapping subscriptions run in parallel; the next message on
			// this topic waits for all of them.
			var wg sync.WaitGroup
			wg.Add(len(handlers))
			for _, h := range handlers {
				go func() {
					defer wg.Done()
					c.runHandler(h, msg)
				}()
			}
			wg.Wait()
			ran = !c.stopped()
		}
		if ran && p.QoS > 0 {
			c.sendAck(p, epoch)
		}
	})
	return nil
}

// topicQueue is the FIFO of pending deliveries for one topic.
type topicQueue struct {
	jobs []func()
}

// enqueueDelivery appends job to the topic's queue without blocking, starting
// a worker goroutine if the topic has none. Jobs on one topic run one at a
// time in the order they were queued; different topics run concurrently.
func (c *Client) enqueueDelivery(topic string, job func()) {
	c.dispatchLock.Lock()
	if q, ok := c.topicQueues[topic]; ok {
		q.jobs = append(q.jobs, job)
		c.dispatchLock.Unlock()
		return
	}
	if c.topicQueues == nil {
		c.topicQueues = make(map[string]*topicQueue)
	}
	q := &topicQueue{jobs: []func(){job}}
	c.topicQueues[topic] = q
	c.dispatchLock.Unlock()

	go c.runTopicQueue(topic, q)
}

// runTopicQueue runs q's jobs until it is empty, then removes q.
func (c *Client) runTopicQueue(topic string, q *topicQueue) {
	for {
		c.dispatchLock.Lock()
		if len(q.jobs) == 0 {
			delete(c.topicQueues, topic)
			c.dispatchLock.Unlock()
			return
		}
		job := q.jobs[0]
		q.jobs[0] = nil
		q.jobs = q.jobs[1:]
		c.dispatchLock.Unlock()

		job()
	}
}

func (c *Client) buildAckPacket(p *packets.PublishPacket) packets.Packet {
	switch p.QoS {
	case 1:
		return &packets.PubackPacket{PacketID: p.PacketID}
	case 2:
		return &packets.PubrecPacket{PacketID: p.PacketID}
	default:
		return nil
	}
}

func (c *Client) sendAck(p *packets.PublishPacket, epoch uint64) {
	ack := c.buildAckPacket(p)
	if ack == nil {
		return
	}

	select {
	case c.outgoing <- tagInboundAck(ack, epoch):
		if p.QoS == 1 {
			c.sessionLock.Lock()
			// In a new session the packet ID may belong to another message.
			if c.sessionEpoch.Load() == epoch {
				delete(c.inboundUnacked, p.PacketID)
			}
			c.sessionLock.Unlock()
		}
	case <-c.stop:
	}
}

// inboundAck is a PUBACK, PUBREC or PUBCOMP for a message the broker sent,
// tagged with the session epoch the message arrived in. Once the broker has
// dropped that session, its packet ID may already name a different message,
// so the write loop drops the ack instead of acknowledging the wrong one.
type inboundAck struct {
	packets.Packet
	epoch uint64
}

// tagInboundAck wraps acks for inbound messages in an inboundAck. Other
// packets are returned unchanged.
func tagInboundAck(pkt packets.Packet, epoch uint64) packets.Packet {
	switch pkt.(type) {
	case *packets.PubackPacket, *packets.PubrecPacket, *packets.PubcompPacket:
		return &inboundAck{Packet: pkt, epoch: epoch}
	}
	return pkt
}

// staleAck reports whether pkt is an ack from a session the broker no longer
// has. The epoch only changes between connections, while no write loop runs.
func (c *Client) staleAck(pkt packets.Packet) bool {
	a, ok := pkt.(*inboundAck)
	return ok && a.epoch != c.sessionEpoch.Load()
}

// finishPublishLocked completes a pending publish, cleans up tracking and store,
// and drains the publish queue.
// Assumes sessionLock is HELD.
func (c *Client) finishPublishLocked(op *pendingOp, packetID uint16, err error) []packets.Packet {
	op.token.complete(err)
	c.removePending(packetID)

	c.deletePendingPublishLocked(packetID)

	c.inFlightCount--
	return c.processPublishQueueLocked()
}

// newAckError constructs an *Error for a rejected v5.0 ACK packet,
// populating ReasonString and UserProperties when present.
func newAckError(reasonCode ReasonCode, parent error, props *packets.Properties) *Error {
	err := &Error{
		ReasonCode: reasonCode,
		Parent:     parent,
	}
	if props != nil {
		if props.Presence&packets.PresReasonString != 0 {
			err.ReasonString = props.ReasonString
		}
		if len(props.UserProperties) > 0 {
			err.UserPropertyList, err.UserProperties = fromPacketUserProperties(props.UserProperties)
		}
	}
	return err
}

// handleAck processes a PUBACK (expectedQoS == 1) or PUBCOMP (expectedQoS == 2) packet.
func (c *Client) handleAck(packetID uint16, reasonCode uint8, props *packets.Properties, expectedQoS uint8) []packets.Packet {
	c.sessionLock.Lock()
	defer c.sessionLock.Unlock()

	if op, ok := c.pending[packetID]; ok {
		switch expectedQoS {
		case 1:
			pub, isPub := op.packet.(*packets.PublishPacket)
			if !isPub || pub.QoS != 1 {
				return nil
			}
		case 2:
			if _, isPubrel := op.packet.(*packets.PubrelPacket); !isPubrel {
				return nil
			}
		default:
			return nil
		}

		var err error
		if c.opts.ProtocolVersion >= ProtocolV50 {
			op.token.reasonCode = ReasonCode(reasonCode)
			op.token.properties = toPublicProperties(props)
			if reasonCode >= 0x80 {
				err = newAckError(ReasonCode(reasonCode), nil, props)
			}
		}
		return c.finishPublishLocked(op, packetID, err)
	}
	return nil
}

// handlePubrec processes a PUBREC packet (QoS 2, step 1).
// Returns a slice containing the PUBREL packet to be sent in response.
func (c *Client) handlePubrec(p *packets.PubrecPacket) []packets.Packet {
	c.sessionLock.Lock()
	defer c.sessionLock.Unlock()

	if op, ok := c.pending[p.PacketID]; ok {
		switch pkt := op.packet.(type) {
		case *packets.PublishPacket:
			if pkt.QoS != 2 {
				return nil
			}
		case *packets.PubrelPacket:
			// Duplicate PUBREC for an already-acknowledged QoS 2 publish.
		default:
			return nil
		}

		if c.opts.ProtocolVersion >= ProtocolV50 {
			op.token.reasonCode = ReasonCode(p.ReasonCode)
			if p.ReasonCode >= 0x80 {
				op.token.properties = toPublicProperties(p.Properties)
				return c.finishPublishLocked(op, p.PacketID, newAckError(ReasonCode(p.ReasonCode), nil, p.Properties))
			}
		}

		pubrel := &packets.PubrelPacket{PacketID: p.PacketID, Version: uint8(c.opts.ProtocolVersion)}
		// Update pending operation to track PUBREL for retransmission
		op.packet = pubrel
		return []packets.Packet{pubrel}
	}
	return nil
}

// handlePubrel processes a PUBREL packet (QoS 2, step 2).
// Returns a slice containing the PUBCOMP packet to be sent in response.
func (c *Client) handlePubrel(p *packets.PubrelPacket) []packets.Packet {
	c.sessionLock.Lock()
	defer c.sessionLock.Unlock()

	delete(c.inboundUnacked, p.PacketID)
	delete(c.receivedQoS2, p.PacketID)

	c.queueStoreLocked(func(s SessionStore) error { return s.DeleteReceivedQoS2(p.PacketID) },
		"failed to delete QoS2 ID", "packet_id", p.PacketID)

	return []packets.Packet{&packets.PubcompPacket{PacketID: p.PacketID}}
}

// handleSuback processes a SUBACK packet.
func (c *Client) handleSuback(p *packets.SubackPacket) []packets.Packet {
	c.sessionLock.Lock()
	op, ok := c.pending[p.PacketID]
	if !ok {
		c.sessionLock.Unlock()
		return nil
	}
	subPkt, isSub := op.packet.(*packets.SubscribePacket)
	if !isSub {
		c.sessionLock.Unlock()
		return nil
	}

	// Check for subscription failures
	var err error
	for _, code := range p.ReturnCodes {
		if code >= 0x80 {
			if c.opts.ProtocolVersion >= ProtocolV50 {
				err = newAckError(ReasonCode(code), ErrSubscriptionFailed, p.Properties)
			} else {
				err = ErrSubscriptionFailed
			}
			break
		}
	}

	countMismatch := len(p.ReturnCodes) != len(subPkt.Topics)
	if countMismatch {
		if err == nil {
			err = fmt.Errorf("%w: return codes count mismatch (expected %d, got %d)",
				ErrSubscriptionFailed, len(subPkt.Topics), len(p.ReturnCodes))
		}
	}

	// Set reason code from the first return code (Subscribe operates on a single topic)
	if len(p.ReturnCodes) > 0 {
		op.token.reasonCode = ReasonCode(p.ReturnCodes[0])
	}
	if c.opts.ProtocolVersion >= ProtocolV50 {
		op.token.properties = toPublicProperties(p.Properties)
	}

	// Drop filters the server rejected or failed to acknowledge, so they are not routed or
	// resubscribed on every reconnect. Store writes are collected here and
	// run after the lock is released.
	var toDelete []string
	toSave := map[string]*PersistedSubscription{}
	for i, topic := range subPkt.Topics {
		if i >= len(p.ReturnCodes) {
			c.removeSubscriptionLocked(topic)
			toDelete = append(toDelete, topic)
			continue
		}
		if p.ReturnCodes[i] >= 0x80 {
			c.removeSubscriptionLocked(topic)
			toDelete = append(toDelete, topic)
			continue
		}
		// Only persist if every topic succeeded and persistence is enabled (default is true)
		if entry, ok := c.subscriptions[topic]; ok && err == nil && entry.options.Persistence {
			toSave[topic] = c.convertToPersistedSubscription(entry)
		}
	}

	for _, topic := range toDelete {
		c.deleteSubscriptionLocked(topic)
	}
	for topic, sub := range toSave {
		c.queueStoreLocked(func(s SessionStore) error { return s.SaveSubscription(topic, sub) },
			"failed to persist subscription", "topic", topic)
	}
	c.removePending(p.PacketID)
	toSend := c.processPublishQueueLocked()
	c.sessionLock.Unlock()
	if countMismatch { // logged outside sessionLock: it runs the user's slog.Handler
		c.opts.Logger.Warn("SUBACK return codes count mismatch",
			"expected", len(subPkt.Topics), "got", len(p.ReturnCodes))
	}
	c.flushStore()

	// Completed after the store writes, so a caller that waits on the token
	// and then disconnects does not close the store before they run.
	op.token.complete(err)
	return toSend
}

// canRestoreSubscriptionLocked reports whether rolling back or rejecting an
// unsubscribe at seq may put topic back without overwriting a later change.
// Assumes sessionLock is HELD.
func (c *Client) canRestoreSubscriptionLocked(topic string, seq uint64) bool {
	if _, ok := c.subscriptions[topic]; ok {
		return false
	}
	for _, other := range c.pending {
		if other.seq <= seq {
			continue
		}
		switch pkt := other.packet.(type) {
		case *packets.SubscribePacket:
			if slices.Contains(pkt.Topics, topic) {
				return false
			}
		case *packets.UnsubscribePacket:
			if slices.Contains(pkt.Topics, topic) {
				return false
			}
		}
	}
	return true
}

// handleUnsuback processes an UNSUBACK packet.
func (c *Client) handleUnsuback(p *packets.UnsubackPacket) []packets.Packet {
	c.sessionLock.Lock()
	op, ok := c.pending[p.PacketID]
	if !ok {
		c.sessionLock.Unlock()
		return nil
	}
	unsubPkt, isUnsub := op.packet.(*packets.UnsubscribePacket)
	if !isUnsub {
		c.sessionLock.Unlock()
		return nil
	}

	var err error
	if c.opts.ProtocolVersion >= ProtocolV50 {
		// Set reason code from the first reason code (Unsubscribe operates on a single topic)
		if len(p.ReasonCodes) > 0 {
			op.token.reasonCode = ReasonCode(p.ReasonCodes[0])
		}
		op.token.properties = toPublicProperties(p.Properties)
		for _, code := range p.ReasonCodes {
			if code >= 0x80 {
				err = newAckError(ReasonCode(code), nil, p.Properties)
				break
			}
		}
	}

	if c.opts.ProtocolVersion >= ProtocolV50 && len(p.ReasonCodes) != len(unsubPkt.Topics) && err == nil {
		err = fmt.Errorf("unsuback reason codes count mismatch (expected %d, got %d)",
			len(unsubPkt.Topics), len(p.ReasonCodes))
	}
	for i, topic := range unsubPkt.Topics {
		succeeded := c.opts.ProtocolVersion < ProtocolV50 || (i < len(p.ReasonCodes) && p.ReasonCodes[i] < 0x80)
		if succeeded {
			c.deleteSubscriptionLocked(topic)
		} else if prev, hadPrev := op.removed[topic]; hadPrev && c.canRestoreSubscriptionLocked(topic, op.seq) {
			c.addSubscriptionLocked(topic, prev)
		}
	}

	c.removePending(p.PacketID)
	toSend := c.processPublishQueueLocked()
	c.sessionLock.Unlock()
	c.flushStore()

	op.token.complete(err)
	return toSend
}

// takeResendLocked returns what a new connection must send first: every
// in-flight packet once, in its original order (a reconnect is the only time
// MQTT allows a resend, [MQTT-4.4.0-1]), followed by the untracked packets
// (QoS 0, acks) still queued in outgoing. Queued copies of in-flight packets
// are dropped, since the resend replaces them. PUBLISH packets are resent as
// copies with DUP set, so a stored packet is never modified. Ops whose caller
// is still sending them (pendingOp.sending) are left to that caller.
// With resubscribing set, the connection will run resubscribeAll, so the
// SUBSCRIBEs of an earlier resubscribeAll are dropped instead of resent.
// Assumes sessionLock is HELD and no write loop is running.
func (c *Client) takeResendLocked(resubscribing bool) []packets.Packet {
	tracked := make(map[packets.Packet]struct{}, len(c.pending))
	if resubscribing {
		maps.DeleteFunc(c.pending, func(_ uint16, op *pendingOp) bool {
			if op.resubscribe {
				tracked[op.packet] = struct{}{} // drops queued copies too
			}
			return op.resubscribe
		})
	}

	ops := slices.SortedFunc(maps.Values(c.pending), func(a, b *pendingOp) int {
		return cmp.Compare(a.seq, b.seq)
	})

	ver := uint8(c.opts.ProtocolVersion)
	toSend := make([]packets.Packet, 0, len(ops))
	for _, op := range ops {
		if op.sending.Load() {
			continue
		}
		tracked[op.packet] = struct{}{}
		if pub, ok := op.packet.(*packets.PublishPacket); ok {
			pub.Version = ver
			if ver < 5 {
				pub.Properties = nil
				pub.UseAlias = false
			}
			dup := *pub
			dup.Dup = true
			toSend = append(toSend, &dup)
		} else {
			toSend = append(toSend, op.packet)
		}
	}

	for range len(c.outgoing) {
		select {
		case pkt := <-c.outgoing:
			if _, isAuth := pkt.(*packets.AuthPacket); isAuth {
				continue
			}
			if _, ok := tracked[pkt]; !ok && pkt != nil {
				toSend = append(toSend, pkt)
			}
		default:
		}
	}
	return toSend
}

// nextID generates the next packet ID (1-65535, cycling).
// Returns 0 if all possible packet IDs are currently in use.
func (c *Client) nextID() uint16 {
	if len(c.pending) >= 65535 {
		return 0
	}

	for range 65535 {
		c.nextPacketID++
		if c.nextPacketID == 0 {
			c.nextPacketID = 1
		}
		if _, used := c.pending[c.nextPacketID]; !used {
			return c.nextPacketID
		}
	}
	return 0
}

// handleDisconnectPacket processes a DISCONNECT packet from the server.
func (c *Client) handleDisconnectPacket(p *packets.DisconnectPacket) {
	reason := "Unknown"
	if name, ok := disconnectReasonCodeNames[ReasonCode(p.ReasonCode)]; ok {
		reason = name
	}

	attrs := []any{
		"reason_code", p.ReasonCode,
		"reason", reason,
	}

	if p.Properties != nil && p.Properties.Presence&packets.PresReasonString != 0 {
		attrs = append(attrs, "reason_string", p.Properties.ReasonString)
	}

	c.opts.Logger.Warn("received DISCONNECT from server", attrs...)

	err := &DisconnectError{
		ReasonCode: ReasonCode(p.ReasonCode),
	}

	if p.Properties != nil {
		if p.Properties.Presence&packets.PresReasonString != 0 {
			err.ReasonString = p.Properties.ReasonString
		}
		if p.Properties.Presence&packets.PresSessionExpiryInterval != 0 {
			v := p.Properties.SessionExpiryInterval
			err.SessionExpiryInterval = &v
		}
		if p.Properties.Presence&packets.PresServerReference != 0 {
			err.ServerReference = p.Properties.ServerReference
		}
		if len(p.Properties.UserProperties) > 0 {
			err.UserPropertyList, err.UserProperties = fromPacketUserProperties(p.Properties.UserProperties)
		}
	}

	// Store for handleDisconnect to pick up
	c.connLock.Lock()
	c.lastDisconnectReason = err
	c.connLock.Unlock()
}

// disconnectReasonCodeNames maps MQTT v5.0 reason codes to human-readable strings for DISCONNECT packets.
var disconnectReasonCodeNames = map[ReasonCode]string{
	ReasonCodeNormalDisconnect:           "Normal disconnect",
	ReasonCodeDisconnectWithWill:         "Disconnect with Will Message",
	ReasonCodeUnspecifiedError:           "Unspecified error",
	ReasonCodeMalformedPacket:            "Malformed Packet",
	ReasonCodeProtocolError:              "Protocol Error",
	ReasonCodeImplementationError:        "Implementation specific error",
	ReasonCodeUnsupportedProtocol:        "Unsupported Protocol Version",
	ReasonCodeClientIdentifierInvalid:    "Client Identifier not valid",
	ReasonCodeBadUsernameOrPassword:      "Bad User Name or Password",
	ReasonCodeNotAuthorized:              "Not authorized",
	ReasonCodeServerUnavailable:          "Server unavailable",
	ReasonCodeServerBusy:                 "Server busy",
	ReasonCodeBanned:                     "Banned",
	ReasonCodeServerShuttingDown:         "Server shutting down",
	ReasonCodeBadAuthenticationMethod:    "Bad authentication method",
	ReasonCodeKeepAliveTimeout:           "Keep Alive timeout",
	ReasonCodeSessionTakenOver:           "Session taken over",
	ReasonCodeTopicFilterInvalid:         "Topic Filter invalid",
	ReasonCodeTopicNameInvalid:           "Topic Name invalid",
	ReasonCodePacketIdentifierInUse:      "Packet Identifier in use",
	ReasonCodePacketIdentifierNotFound:   "Packet Identifier not found",
	ReasonCodeReceiveMaximumExceeded:     "Receive Maximum exceeded",
	ReasonCodeTopicAliasInvalid:          "Topic Alias invalid",
	ReasonCodePacketTooLarge:             "Packet too large",
	ReasonCodeMessageRateTooHigh:         "Message rate too high",
	ReasonCodeQuotaExceeded:              "Quota exceeded",
	ReasonCodeAdministrativeAction:       "Administrative action",
	ReasonCodePayloadFormatInvalid:       "Payload format invalid",
	ReasonCodeRetainNotSupported:         "Retain not supported",
	ReasonCodeQoSNotSupported:            "QoS not supported",
	ReasonCodeUseAnotherServer:           "Use another server",
	ReasonCodeServerMoved:                "Server moved",
	ReasonCodeSharedSubNotSupported:      "Shared Subscriptions not supported",
	ReasonCodeConnectionRateExceeded:     "Connection rate exceeded",
	ReasonCodeMaximumConnectTime:         "Maximum connect time",
	ReasonCodeSubscriptionIDNotSupported: "Subscription Identifiers not supported",
	ReasonCodeWildcardSubNotSupported:    "Wildcard Subscriptions not supported",
}

// deleteSubscriptionLocked queues removing a stored subscription.
// Assumes sessionLock is HELD.
func (c *Client) deleteSubscriptionLocked(topic string) {
	c.queueStoreLocked(func(s SessionStore) error { return s.DeleteSubscription(topic) },
		"failed to delete subscription", "topic", topic)
}
