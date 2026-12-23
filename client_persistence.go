package mq

import (
	"fmt"
	"maps"
	"slices"

	"github.com/gonzalop/mq/internal/packets"
)

// loadSessionState loads the persisted session state into the client.
// This must be called BEFORE the CONNECT packet is sent.
func (c *Client) loadSessionState() error {
	if c.opts.SessionStore == nil {
		return nil
	}

	c.opts.Logger.Debug("loading persistent session state")

	// 1. Load Pending Publishes
	pending, err := c.opts.SessionStore.LoadPendingPublishes()
	if err != nil {
		return fmt.Errorf("failed to load pending publishes: %w", err)
	}

	c.pending = make(map[uint16]*pendingOp)
	c.inFlightCount = 0

	// Collect and sort keys numerically to preserve chronological order
	var ids []uint16
	for id := range pending {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	for _, id := range ids {
		pub := pending[id]
		op := c.convertFromPersistedPublish(pub)
		if pkt, ok := op.packet.(*packets.PublishPacket); ok {
			pkt.PacketID = id // Restore PacketID from map key
			if pkt.QoS > 0 {
				c.inFlightCount++
			}
		}
		c.addPendingLocked(id, op)
	}

	// 2. Load Subscriptions
	// note: handlers are lost, but we restore the subscription state
	// so we know what topics we are subscribed to.
	subs, err := c.opts.SessionStore.LoadSubscriptions()
	if err != nil {
		return fmt.Errorf("failed to load subscriptions: %w", err)
	}

	if c.subscriptions == nil {
		c.subscriptions = make(map[string]subscriptionEntry)
	}

	for topic, sub := range subs {
		entry := c.convertFromPersistedSubscription(sub)
		if initSub, ok := c.opts.InitialSubscriptions[topic]; ok {
			entry.handler = c.wrapHandler(initSub.handler)
			entry.options.Persistence = initSub.options.Persistence
		}
		c.addSubscriptionLocked(topic, entry)
	}

	// 3. Load Received QoS 2 IDs
	qos2, err := c.opts.SessionStore.LoadReceivedQoS2()
	if err != nil {
		return fmt.Errorf("failed to load qos2 IDs: %w", err)
	}
	if qos2 == nil {
		// A custom store may return nil; writing to a nil map panics.
		qos2 = make(map[uint16]struct{})
	}
	c.receivedQoS2 = qos2

	c.opts.Logger.Info("loaded session state",
		"pending", len(c.pending),
		"subscriptions", len(c.subscriptions),
		"qos2_received", len(c.receivedQoS2))

	return nil
}

// checkSessionPresent handles the Session Present flag from CONNACK.
// If valid, it keeps the loaded state.
// If invalid (false), it clears stale persistent state and resubscribes.
//
// NOTE: This runs in the connection/reconnection loop.
func (c *Client) checkSessionPresent(sessionPresent bool) error {
	if sessionPresent {
		c.opts.Logger.Debug("session present, keeping loaded state")
		return nil
	}

	c.opts.Logger.Debug("session not present (clean start), clearing stale state and resubscribing")

	// 1. Clear Stale Persistence State (Server doesn't know about it)
	// Only clear ephemeral state like QoS 2 received IDs.
	// Pending publishes and subscriptions are preserved for re-delivery/re-subscription.
	c.sessionLock.Lock()
	c.queueStoreLocked(SessionStore.ClearReceivedQoS2, "failed to clear stale QoS2 IDs")
	c.sessionLock.Unlock()
	c.flushStore()

	// 2. Trigger Logic Loop Reset
	// Safely clears c.receivedQoS2.
	c.internalResetState()

	// 3. finalizeConnection resubscribes once the connection is running.
	return nil
}

// --- Conversion Helpers ---

func (c *Client) convertToPersistedPublish(req *publishRequest) *PersistedPublish {
	p := &PersistedPublish{
		Topic:   req.packet.Topic,
		Payload: req.packet.Payload,
		QoS:     QoS(req.packet.QoS),
		Retain:  req.packet.Retain,
	}

	if req.packet.Properties != nil {
		p.Properties = &PublishProperties{
			MessageExpiry:   &req.packet.Properties.MessageExpiryInterval,
			ResponseTopic:   req.packet.Properties.ResponseTopic,
			CorrelationData: req.packet.Properties.CorrelationData,
			ContentType:     req.packet.Properties.ContentType,
		}

		if req.packet.Properties.Presence&packets.PresPayloadFormatIndicator != 0 {
			pf := PayloadFormat(req.packet.Properties.PayloadFormatIndicator)
			p.Properties.PayloadFormat = &pf
		}
		if req.packet.Properties.Presence&packets.PresMessageExpiryInterval == 0 {
			p.Properties.MessageExpiry = nil
		}

		if n := len(req.packet.Properties.UserProperties); n > 0 {
			p.Properties.UserPropertyList, p.Properties.UserProperties = fromPacketUserProperties(req.packet.Properties.UserProperties)
		}
	}

	return p
}

func (c *Client) convertFromPersistedPublish(p *PersistedPublish) *pendingOp {
	// Reconstruct the pending operation
	pkt := &packets.PublishPacket{
		Topic:    p.Topic,
		Payload:  p.Payload,
		QoS:      uint8(p.QoS),
		Retain:   p.Retain,
		PacketID: 0, // Will be set by caller
		Version:  uint8(c.opts.ProtocolVersion),
	}

	if p.Properties != nil {
		pkt.Properties = &packets.Properties{
			ResponseTopic:   p.Properties.ResponseTopic,
			CorrelationData: p.Properties.CorrelationData,
			ContentType:     p.Properties.ContentType,
		}

		if p.Properties.PayloadFormat != nil {
			pkt.Properties.PayloadFormatIndicator = uint8(*p.Properties.PayloadFormat)
			pkt.Properties.Presence |= packets.PresPayloadFormatIndicator
		}
		if p.Properties.MessageExpiry != nil {
			pkt.Properties.MessageExpiryInterval = *p.Properties.MessageExpiry
			pkt.Properties.Presence |= packets.PresMessageExpiryInterval
		}

		// Restore presence bits for strings and slices
		if pkt.Properties.ResponseTopic != "" {
			pkt.Properties.Presence |= packets.PresResponseTopic
		}
		if len(pkt.Properties.CorrelationData) > 0 {
			pkt.Properties.Presence |= packets.PresCorrelationData
		}
		if pkt.Properties.ContentType != "" {
			pkt.Properties.Presence |= packets.PresContentType
		}

		if ups := toPacketUserProperties(p.Properties.UserPropertyList, p.Properties.UserProperties); len(ups) > 0 {
			pkt.Properties.UserProperties = ups
		}
	}

	return &pendingOp{
		packet: pkt,
		token:  newToken(),
		qos:    uint8(p.QoS),
	}
}

func (c *Client) convertToPersistedSubscription(entry subscriptionEntry) *PersistedSubscription {
	opts := &PersistedSubscriptionOptions{
		NoLocal:           entry.options.NoLocal,
		RetainAsPublished: entry.options.RetainAsPublished,
		RetainHandling:    entry.options.RetainHandling,
		UserProperties:    maps.Clone(entry.options.UserProperties),
		UserPropertyList:  slices.Clone(entry.options.UserPropertyList),
	}

	if entry.options.SubscriptionID > 0 {
		id := uint32(entry.options.SubscriptionID)
		opts.SubscriptionID = &id
	}

	return &PersistedSubscription{
		QoS:     entry.options.QoS,
		Options: opts,
	}
}

func (c *Client) convertFromPersistedSubscription(sub *PersistedSubscription) subscriptionEntry {
	opts := subscribeOptions{
		QoS:         sub.QoS,
		Persistence: true,
	}
	if sub.Options != nil {
		opts.NoLocal = sub.Options.NoLocal
		opts.RetainAsPublished = sub.Options.RetainAsPublished
		opts.RetainHandling = sub.Options.RetainHandling
		opts.UserProperties = maps.Clone(sub.Options.UserProperties)
		opts.UserPropertyList = slices.Clone(sub.Options.UserPropertyList)

		if sub.Options.SubscriptionID != nil {
			opts.SubscriptionID = int(*sub.Options.SubscriptionID)
		}
	}

	return subscriptionEntry{
		options: opts,
		// handler is set by caller if available in the initial subscriptions
	}
}

// queueStoreLocked queues a session store write; flushStore runs it. Errors
// are logged with msg and args: the in-memory state stays authoritative.
// Assumes sessionLock is HELD.
func (c *Client) queueStoreLocked(write func(SessionStore) error, msg string, args ...any) {
	store := c.opts.SessionStore
	if store == nil {
		return
	}
	c.storeQueue = append(c.storeQueue, func() {
		if err := write(store); err != nil {
			c.opts.Logger.Warn(msg, append(args, "error", err)...)
		}
	})
}

// flushStore runs every queued store write, in order. When it returns, every
// write queued before the call has finished. Must be called without
// sessionLock held.
func (c *Client) flushStore() {
	if c.opts.SessionStore == nil {
		return
	}
	c.storeLock.Lock()
	defer c.storeLock.Unlock()
	if c.storeClosed {
		return
	}
	c.flushStoreLocked()
}

// flushStoreLocked drains and runs storeQueue. Assumes storeLock is HELD.
func (c *Client) flushStoreLocked() {
	for {
		c.sessionLock.Lock()
		writes := c.storeQueue
		c.storeQueue = nil
		c.sessionLock.Unlock()
		if len(writes) == 0 {
			return
		}
		for _, write := range writes {
			write()
		}
	}
}

// closeStore flushes pending store writes and closes the SessionStore at most once.
// Subsequent flushStore calls become no-ops so timed-out loops cannot write after Close.
func (c *Client) closeStore() error {
	if c.opts == nil || c.opts.SessionStore == nil {
		return nil
	}
	c.storeLock.Lock()
	defer c.storeLock.Unlock()
	if c.storeClosed {
		return nil
	}
	c.flushStoreLocked()
	c.storeClosed = true
	return closeSessionStore(c.opts.SessionStore)
}
