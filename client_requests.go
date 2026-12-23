package mq

import (
	"fmt"

	"github.com/gonzalop/mq/internal/packets"
)

// internalPublish processes a publish request synchronously with locking.
func (c *Client) internalPublish(req *publishRequest) {
	if c.stopped() {
		req.token.complete(ErrClientDisconnected)
		return
	}

	pkt := req.packet

	state := c.connState.Load()
	var caps serverCapabilities
	if state != nil {
		caps = state.caps
	} else {
		caps = extractServerCapabilities(nil)
	}

	// Validate packet size against server's maximum (fail-fast, lock-free)
	if caps.MaximumPacketSize > 0 {
		packetSize := uint32(pkt.EncodedSize())
		if pkt.UseAlias {
			// Room for the Topic Alias property the write loop may add.
			packetSize += 4
		}

		if packetSize > caps.MaximumPacketSize {
			req.token.complete(fmt.Errorf("%w: packet size %d bytes exceeds server maximum %d bytes",
				ErrPacketExceedsServerMax, packetSize, caps.MaximumPacketSize))
			return
		}
	}

	// Enforce RetainAvailable validation (fail-fast)
	if pkt.Retain && !caps.RetainAvailable {
		req.token.complete(ErrServerNoRetain)
		return
	}

	// Enforce MaximumQoS validation (fail-fast)
	if QoS(pkt.QoS) > caps.MaximumQoS {
		req.token.complete(fmt.Errorf("%w: requested QoS %d, server maximum is %d",
			ErrQoSExceedsServerMax, pkt.QoS, caps.MaximumQoS))
		return
	}

	if pkt.QoS == 0 {
		if c.opts.QoS0Policy == QoS0LimitPolicyBlock {
			select {
			case c.outgoing <- pkt:
				req.token.complete(nil)
			case <-req.ctx.Done():
				req.token.complete(req.ctx.Err())
			case <-c.stop:
				req.token.complete(ErrClientDisconnected)
			}
			return
		}

		// Default Drop behavior
		select {
		case c.outgoing <- pkt:
			req.token.complete(nil)
		case <-req.ctx.Done():
			req.token.complete(req.ctx.Err())
		case <-c.stop:
			req.token.complete(ErrClientDisconnected)
		default:
			// Channel full, drop QoS 0 message (at most once)
			req.token.dropped = true
			req.token.complete(nil)
		}
		return
	}

	c.sessionLock.Lock()
	if c.stopped() {
		c.sessionLock.Unlock()
		req.token.complete(ErrClientDisconnected)
		return
	}

	// Flow control for QoS > 0
	if state != nil && state.caps.ReceiveMaximum > 0 {
		if c.inFlightCount >= int(state.caps.ReceiveMaximum) {
			c.publishQueue = append(c.publishQueue, req)
			c.sessionLock.Unlock()
			return
		}
	}

	op, ok := c.queuePendingPublishLocked(req, true)
	if !ok {
		c.sessionLock.Unlock()
		return
	}
	c.publishWG.Add(1)
	defer c.publishWG.Done()

	c.sessionLock.Unlock()
	// The publish is on disk before it can reach the network.
	c.flushStore()

	rollback := func(err error) {
		c.sessionLock.Lock()
		c.removePending(pkt.PacketID)
		if pkt.QoS > 0 {
			c.inFlightCount--
		}
		c.deletePendingPublishLocked(pkt.PacketID)
		c.sessionLock.Unlock()
		c.flushStore()
		req.token.complete(err)
	}

	select {
	case c.outgoing <- pkt:
		op.sending.Store(false)
	case <-req.ctx.Done():
		rollback(req.ctx.Err())
	case <-c.stop:
		rollback(ErrClientDisconnected)
	}
}

// queuePendingPublishLocked allocates a packet ID, registers the pending operation,
// updates in-flight accounting, and queues persistence for a QoS 1/2 publish.
// Assumes sessionLock is HELD.
func (c *Client) queuePendingPublishLocked(req *publishRequest, sending bool) (*pendingOp, bool) {
	pkt := req.packet

	pkt.PacketID = c.nextID()
	if pkt.PacketID == 0 {
		req.token.complete(ErrNoPacketIDsAvailable)
		return nil, false
	}

	op := &pendingOp{
		packet: pkt,
		token:  req.token,
		qos:    pkt.QoS,
	}
	if sending {
		op.sending.Store(true)
	}
	c.addPendingLocked(pkt.PacketID, op)

	if pkt.QoS > 0 {
		c.inFlightCount++
	}

	c.savePendingPublishLocked(req)
	return op, true
}

// preparePublishLocked prepares a publish packet for sending while holding the lock.
// It assigns a packet ID, updates pending state, and performs persistence.
// Returns the prepared packet and true if successful, or nil/false if failed.
// Assumes sessionLock is HELD.
func (c *Client) preparePublishLocked(req *publishRequest) (*packets.PublishPacket, bool) {
	if _, ok := c.queuePendingPublishLocked(req, false); !ok {
		return nil, false
	}
	return req.packet, true
}

// internalSubscribe processes a subscribe request synchronously with locking.
func (c *Client) internalSubscribe(req *subscribeRequest) {
	if c.stopped() {
		req.token.complete(ErrClientDisconnected)
		return
	}

	pkt := req.packet

	// Capability checks for QoS, wildcards, etc. are handled in Subscribe() pre-flight.
	// We still check packet size here because it depends on the final serialized form.
	state := c.connState.Load()
	if state != nil && state.caps.MaximumPacketSize > 0 {
		packetSize := uint32(pkt.EncodedSize())
		if packetSize > state.caps.MaximumPacketSize {
			req.token.complete(fmt.Errorf("%w: packet size %d bytes exceeds server maximum %d bytes",
				ErrPacketExceedsServerMax, packetSize, state.caps.MaximumPacketSize))
			return
		}
	}

	c.sessionLock.Lock()
	if c.stopped() {
		c.sessionLock.Unlock()
		req.token.complete(ErrClientDisconnected)
		return
	}

	pkt.PacketID = c.nextID()
	if pkt.PacketID == 0 {
		c.sessionLock.Unlock()
		req.token.complete(ErrNoPacketIDsAvailable)
		return
	}

	op := &pendingOp{
		packet: pkt,
		token:  req.token,
	}
	op.sending.Store(true)
	c.addPendingLocked(pkt.PacketID, op)

	// Register before receiving SUBACK to avoid racing
	// with the server since it might sent messages right away
	// before we get a SUBACK.
	//
	// Entries this request replaces are kept so that a request cancelled
	// before its SUBSCRIBE is queued puts them back: the server never saw the
	// new SUBSCRIBE and still holds the earlier subscription.
	var replaced map[string]subscriptionEntry
	for i, topic := range pkt.Topics {
		if prev, ok := c.subscriptions[topic]; ok && prev.owner != op {
			if replaced == nil {
				replaced = make(map[string]subscriptionEntry)
			}
			replaced[topic] = prev
		}

		var subOpts subscribeOptions
		subOpts.Persistence = req.persistence

		if pkt.Version >= 5 {
			if i < len(pkt.NoLocal) {
				subOpts.NoLocal = pkt.NoLocal[i]
			}
			if i < len(pkt.RetainAsPublished) {
				subOpts.RetainAsPublished = pkt.RetainAsPublished[i]
			}
			if i < len(pkt.RetainHandling) {
				subOpts.RetainHandling = RetainHandling(pkt.RetainHandling[i])
			}

			if pkt.Properties != nil {
				if len(pkt.Properties.SubscriptionIdentifier) > 0 {
					subOpts.SubscriptionID = pkt.Properties.SubscriptionIdentifier[0]
				}
				if len(pkt.Properties.UserProperties) > 0 {
					subOpts.UserPropertyList, subOpts.UserProperties = fromPacketUserProperties(pkt.Properties.UserProperties)
				}
			}
		}

		if i < len(pkt.QoS) {
			subOpts.QoS = QoS(pkt.QoS[i])
		}

		c.addSubscriptionLocked(topic, subscriptionEntry{
			handler: c.wrapHandler(req.handler),
			options: subOpts,
			owner:   op,
		})
	}

	c.sessionLock.Unlock()

	rollback := func(err error) {
		c.sessionLock.Lock()
		c.removePending(pkt.PacketID)
		for _, topic := range pkt.Topics {
			// Another Subscribe or Unsubscribe got to this filter while
			// the send was blocked: the entry is no longer ours to undo.
			if cur, ok := c.subscriptions[topic]; !ok || cur.owner != op {
				continue
			}
			if prev, ok := replaced[topic]; ok {
				c.addSubscriptionLocked(topic, prev)
			} else {
				c.removeSubscriptionLocked(topic)
			}
		}
		c.sessionLock.Unlock()
		req.token.complete(err)
	}

	select {
	case c.outgoing <- pkt:
		op.sending.Store(false)
	case <-req.ctx.Done():
		rollback(req.ctx.Err())
	case <-c.stop:
		rollback(ErrClientDisconnected)
	}
}

// internalUnsubscribe processes an unsubscribe request synchronously with locking.
func (c *Client) internalUnsubscribe(req *unsubscribeRequest) {
	if c.stopped() {
		req.token.complete(ErrClientDisconnected)
		return
	}

	pkt := req.packet

	// Validate packet size against server's maximum
	state := c.connState.Load()
	if state != nil && state.caps.MaximumPacketSize > 0 {
		packetSize := uint32(pkt.EncodedSize())
		if packetSize > state.caps.MaximumPacketSize {
			req.token.complete(fmt.Errorf("%w: packet size %d bytes exceeds server maximum %d bytes",
				ErrPacketExceedsServerMax, packetSize, state.caps.MaximumPacketSize))
			return
		}
	}

	c.sessionLock.Lock()
	if c.stopped() {
		c.sessionLock.Unlock()
		req.token.complete(ErrClientDisconnected)
		return
	}

	pkt.PacketID = c.nextID()
	if pkt.PacketID == 0 {
		c.sessionLock.Unlock()
		req.token.complete(ErrNoPacketIDsAvailable)
		return
	}

	var removed map[string]subscriptionEntry
	for _, topic := range req.topics {
		if prev, ok := c.subscriptions[topic]; ok {
			if removed == nil {
				removed = make(map[string]subscriptionEntry, len(req.topics))
			}
			removed[topic] = prev
			c.removeSubscriptionLocked(topic)
		}
	}

	op := &pendingOp{
		packet:  pkt,
		token:   req.token,
		removed: removed,
	}
	op.sending.Store(true)
	c.addPendingLocked(pkt.PacketID, op)

	c.sessionLock.Unlock()
	c.opts.Logger.Debug("unsubscribing", "packet_id", pkt.PacketID, "topics", req.topics)

	rollback := func(err error) {
		c.sessionLock.Lock()
		c.removePending(pkt.PacketID)
		for topic, prev := range removed {
			if c.canRestoreSubscriptionLocked(topic, op.seq) {
				c.addSubscriptionLocked(topic, prev)
			}
		}
		c.sessionLock.Unlock()
		req.token.complete(err)
	}

	select {
	case c.outgoing <- pkt:
		op.sending.Store(false)
	case <-req.ctx.Done():
		rollback(req.ctx.Err())
	case <-c.stop:
		rollback(ErrClientDisconnected)
	}
}

// savePendingPublishLocked queues storing a QoS 1/2 publish.
// Assumes sessionLock is HELD.
func (c *Client) savePendingPublishLocked(req *publishRequest) {
	pkt := req.packet
	if c.opts.SessionStore == nil || pkt.QoS == 0 {
		return
	}
	pub := c.convertToPersistedPublish(req)
	c.queueStoreLocked(func(s SessionStore) error { return s.SavePendingPublish(pkt.PacketID, pub) },
		"failed to persist publish", "packet_id", pkt.PacketID)
}

// deletePendingPublishLocked queues removing a stored publish.
// Assumes sessionLock is HELD.
func (c *Client) deletePendingPublishLocked(packetID uint16) {
	c.queueStoreLocked(func(s SessionStore) error { return s.DeletePendingPublish(packetID) },
		"failed to delete pending publish", "packet_id", packetID)
}
