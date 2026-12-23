package mq

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"time"

	"github.com/gonzalop/mq/internal/packets"
)

// runReadLoop continuously reads packets from conn. It closes readDone when
// it exits, after its last packet has been queued to incoming.
func (c *Client) runReadLoop(conn net.Conn, readDone chan struct{}) {
	defer c.wg.Done()
	defer c.activeLoops.Add(-1)
	defer close(readDone)
	defer c.handleDisconnect(conn)

	if conn == nil {
		return
	}

	// Wrap connection in buffered reader to reduce syscalls
	cr := &countingReader{Reader: conn, c: c}
	br := bufio.NewReader(cr)

	for {
		pkt, err := packets.ReadPacket(br, uint8(c.opts.ProtocolVersion), c.opts.MaxIncomingPacket)
		if err != nil {
			if _, ok := errors.AsType[*packets.ProtocolError](err); ok {
				c.opts.Logger.Error("protocol error, disconnecting", "error", err)
				// Section 4.13: receiver SHOULD send a DISCONNECT with Reason Code 0x82 (Protocol Error)
				c.dropConnection(ReasonCodeProtocolError)
			} else {
				c.opts.Logger.Debug("read error, disconnecting", "error", err)
			}
			return
		}
		c.packetsReceived.Add(1)

		c.opts.Logger.Debug("received packet", "type", packets.PacketNames[pkt.Type()])

		if p, ok := pkt.(*packets.DisconnectPacket); ok {
			c.handleDisconnectPacket(p)
			return
		}

		select {
		case c.packetReceived <- struct{}{}:
		default:
		}

		select {
		case c.incoming <- pkt:
		case <-c.stop:
			c.opts.Logger.Debug("readLoop stopped")
			return
		}
	}
}

// incomingBarrier is queued to incoming to find out when logicLoop has handled
// every packet queued before it. It is never written to the network.
type incomingBarrier struct {
	packets.Packet
	done chan struct{}
	gen  uint64 // drainGen of the drain that queued it
}

// drainPreviousConnection waits until the previous connection's read and write
// loops have exited and logicLoop has handled every packet it read. Only then
// can per-connection state such as topic aliases be reset: a stale alias-only
// PUBLISH would otherwise be resolved against the new, empty alias map. And
// only then can takeResendLocked drain outgoing without an old write loop
// taking packets from it.
func (c *Client) drainPreviousConnection(ctx context.Context) error {
	c.connLock.RLock()
	readDone, writeDone, resubDone := c.readDone, c.writeDone, c.resubDone
	c.connLock.RUnlock()
	if readDone == nil && writeDone == nil && resubDone == nil {
		return nil // first connection
	}

	for _, done := range []chan struct{}{readDone, writeDone, resubDone} {
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		case <-c.stop:
			return ErrClientDisconnected
		}
	}

	// Nobody drains outgoing any more: until logicLoop reaches the barrier,
	// sendPackets must not block on it (and one already blocked is woken).
	b := &incomingBarrier{done: make(chan struct{}), gen: c.drainGen.Add(1)}
	select {
	case c.drainRequest <- struct{}{}:
	default:
	}
	select {
	case c.incoming <- b:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stop:
		return ErrClientDisconnected
	}
	select {
	case <-b.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stop:
		return ErrClientDisconnected
	}
}

// runWriteLoop continuously writes packets to conn and handles keepalive.
func (c *Client) runWriteLoop(conn net.Conn, connDone <-chan struct{}, keepAlive time.Duration) {
	defer c.wg.Done()
	defer c.activeLoops.Add(-1)

	if conn == nil {
		c.opts.Logger.Debug("writeLoop started but not connected")
		return
	}

	var ticker *time.Ticker
	var tickerCh <-chan time.Time

	if keepAlive > 0 {
		// Ticker runs 4 times per keepalive interval for better resolution.
		// Clamped to at least 1ms to prevent NewTicker(0) panics on sub-millisecond values.
		interval := max(keepAlive/4, time.Millisecond)
		ticker = time.NewTicker(interval)
		defer ticker.Stop()
		tickerCh = ticker.C
	}

	var writeTimeout time.Duration
	if c.opts != nil {
		writeTimeout = c.opts.WriteTimeout
	}
	cw := &countingWriter{Writer: conn, c: c, writeTimeout: writeTimeout}
	bw := bufio.NewWriter(cw)
	aliases := newTopicAliases(c.outgoingAliasLimit())
	lastReceived := time.Now()
	lastSent := lastReceived

	// Reset ping state and drain any stale PINGRESP signal from previous connection
	c.pingPending.Store(false)
	select {
	case <-c.pingPendingCh:
	default:
	}

	for {
		select {
		case pkt := <-c.outgoing:
			if pkt == nil || c.staleAck(pkt) {
				continue // This can happen in quick disconnect/reconnect
			}
			if a, ok := pkt.(*abortPacket); ok {
				if c.writeAbort(a, conn, bw) {
					return
				}
				continue
			}
			hasDisconnect := false
			if _, ok := pkt.(*packets.DisconnectPacket); ok {
				hasDisconnect = true
			}
			c.opts.Logger.Debug("sending packet", "type", packets.PacketNames[pkt.Type()])
			if _, err := aliases.prepare(pkt).WriteTo(bw); err != nil {
				c.opts.Logger.Debug("write error, disconnecting", "error", err)
				c.handleDisconnect(conn)
				return
			}
			c.packetsSent.Add(1)
			lastSent = time.Now()

			// Batching: try to drain channel to fill buffer. Nothing may be
			// sent after DISCONNECT [MQTT-3.14.4-1].
			count := len(c.outgoing)
			if hasDisconnect {
				count = 0
			}
			for range count {
				pkt := <-c.outgoing
				if pkt == nil || c.staleAck(pkt) {
					continue // This can happen in quick disconnect/reconnect
				}
				if a, ok := pkt.(*abortPacket); ok {
					if c.writeAbort(a, conn, bw) {
						return
					}
					continue
				}
				if _, ok := pkt.(*packets.DisconnectPacket); ok {
					hasDisconnect = true
				}
				c.opts.Logger.Debug("sending packet (batch)", "type", packets.PacketNames[pkt.Type()])
				if _, err := aliases.prepare(pkt).WriteTo(bw); err != nil {
					c.opts.Logger.Debug("write error (batch), disconnecting", "error", err)
					c.handleDisconnect(conn)
					return
				}
				c.packetsSent.Add(1)
				lastSent = time.Now()
				if hasDisconnect {
					break
				}
			}

			// Flush after batch
			if err := bw.Flush(); err != nil {
				c.opts.Logger.Debug("flush error, disconnecting", "error", err)
				c.handleDisconnect(conn)
				return
			}

			if hasDisconnect {
				if c.disconnectFlushed != nil {
					select {
					case c.disconnectFlushed <- struct{}{}:
					default:
					}
				}
				return
			}

		case <-c.packetReceived:
			// Update lastReceived timestamp when any packet arrives
			lastReceived = time.Now()

		case <-c.pingPendingCh:
			// PINGRESP received, clear pending flag
			c.pingPending.Store(false)

		case <-tickerCh:
			// Check if we've received anything recently (1.5x keepalive timeout)
			timeout := keepAlive + keepAlive/2 // 1.5x keepalive
			if time.Since(lastReceived) >= timeout {
				c.opts.Logger.Debug("keepalive timeout, no packets received",
					"timeout", timeout,
					"last_received", time.Since(lastReceived))
				c.handleDisconnect(conn)
				return
			}

			// Send PINGREQ if we haven't sent anything for 3/4 of the keepalive interval
			// OR if we haven't received anything for 3/4 of the keepalive interval.
			// This ensures we actively probe the connection even when publishing regularly.
			// Only send if no PINGREQ is currently pending (waiting for PINGRESP).
			threshold := keepAlive - (keepAlive / 4)
			timeSinceSent := time.Since(lastSent)
			timeSinceReceived := time.Since(lastReceived)

			if !c.pingPending.Load() && (timeSinceSent >= threshold || timeSinceReceived >= threshold) {
				// Determine reason for PINGREQ
				reason := "no receive"
				if timeSinceSent >= threshold && timeSinceReceived >= threshold {
					reason = "no activity"
				} else if timeSinceSent >= threshold {
					reason = "no send"
				}
				c.opts.Logger.Debug("sending PINGREQ",
					"reason", reason,
					"time_since_sent", timeSinceSent,
					"time_since_received", timeSinceReceived)

				ping := &packets.PingreqPacket{}
				if _, err := ping.WriteTo(bw); err != nil {
					c.handleDisconnect(conn)
					return
				}
				if err := bw.Flush(); err != nil {
					c.handleDisconnect(conn)
					return
				}
				lastSent = time.Now()
				c.pingPending.Store(true)
			}

		case <-connDone:
			c.opts.Logger.Debug("writeLoop stopped: connection closed")
			return

		case <-c.stop:
			c.opts.Logger.Debug("writeLoop stopped")
			// Flush any pending packets (such as DisconnectPacket) before exiting
			for {
				select {
				case pkt := <-c.outgoing:
					if pkt == nil || c.staleAck(pkt) {
						continue
					}
					if _, ok := pkt.(*abortPacket); ok {
						continue // the client is stopping: no reason to send
					}
					if _, err := aliases.prepare(pkt).WriteTo(bw); err != nil {
						return
					}
					c.packetsSent.Add(1)
					if _, ok := pkt.(*packets.DisconnectPacket); ok {
						_ = bw.Flush()
						if c.disconnectFlushed != nil {
							select {
							case c.disconnectFlushed <- struct{}{}:
							default:
							}
						}
						return
					}
				default:
					_ = bw.Flush()
					return
				}
			}
		}
	}
}

// abortPacket is a DISCONNECT queued by dropConnection. It carries the
// connection it was meant for, so a write loop of a later connection skips it
// instead of closing the new connection.
type abortPacket struct {
	*packets.DisconnectPacket
	conn net.Conn
}

// writeAbort sends an abortPacket taken from outgoing and closes the
// connection. It reports whether the write loop must exit; an abort queued for
// an earlier connection is dropped.
func (c *Client) writeAbort(a *abortPacket, conn net.Conn, bw *bufio.Writer) bool {
	if a.conn != conn {
		return false
	}
	if _, err := a.WriteTo(bw); err == nil {
		_ = bw.Flush()
	}
	c.handleDisconnect(conn)
	return true
}

// dropConnection closes the current connection after a protocol violation by
// the server. On MQTT v5.0 it first tries to send a DISCONNECT with reasonCode.
// Unlike Disconnect it does not stop the client: OnConnectionLost runs and the
// reconnect loop takes over.
func (c *Client) dropConnection(reasonCode ReasonCode) {
	c.connLock.RLock()
	conn := c.conn
	connDone := c.connDone
	c.connLock.RUnlock()
	if conn == nil {
		return
	}

	if c.opts.ProtocolVersion >= ProtocolV50 {
		pkt := &abortPacket{
			DisconnectPacket: &packets.DisconnectPacket{
				Version:    uint8(c.opts.ProtocolVersion),
				ReasonCode: uint8(reasonCode),
			},
			conn: conn,
		}
		// Best effort: the write loop sends it and closes the connection.
		// Give it a moment, then close the connection ourselves.
		timeout := time.After(50 * time.Millisecond)
		select {
		case c.outgoing <- pkt:
			select {
			case <-connDone:
			case <-timeout:
			}
		case <-connDone:
		case <-timeout:
		}
	}
	c.handleDisconnect(conn)
}

// handleDisconnect handles connection loss for the given connection.
func (c *Client) handleDisconnect(conn net.Conn) {
	c.connLock.Lock()
	if c.conn != conn || conn == nil {
		c.connLock.Unlock()
		return // Stale or already disconnected
	}

	c.conn = nil
	if c.connDone != nil {
		close(c.connDone)
		c.connDone = nil
	}
	c.pingPending.Store(false)
	select {
	case <-c.pingPendingCh:
	default:
	}
	// Check if we have a specific disconnect reason from the server
	reason := fmt.Errorf("connection lost")
	if c.lastDisconnectReason != nil {
		reason = c.lastDisconnectReason
		c.lastDisconnectReason = nil // Clear it after use
	}
	c.connLock.Unlock()
	// Closed outside connLock: a TLS close writes a close_notify alert.
	conn.Close()

	if !c.connected.Swap(false) {
		return // Already disconnected
	}

	if c.opts.OnConnectionLost != nil {
		go func() {
			c.opts.OnConnectionLost(c, reason)
		}()
	}

	// Signal reconnect loop
	select {
	case c.disconnected <- struct{}{}:
	default:
	}
}

// reconnectLoop handles automatic reconnection.
func (c *Client) reconnectLoop() {
	defer c.wg.Done()
	defer c.activeLoops.Add(-1)

	baseBackoff := c.opts.ReconnectBackoff
	maxBackoff := c.opts.MaxReconnectBackoff
	if baseBackoff <= 0 {
		baseBackoff = time.Second
	}
	if maxBackoff <= 0 {
		maxBackoff = 2 * time.Minute
	}

	minStable := c.opts.MinStableConnectionDuration
	if minStable == 0 {
		minStable = max(2*baseBackoff, 2*time.Second)
	}

	backoff := baseBackoff

	for {
		select {
		case <-c.disconnected:
			// If this disconnection followed an established connection, check its uptime.
			if connAt := c.connectedAt.Swap(0); connAt > 0 {
				uptime := time.Since(time.Unix(0, connAt))
				if minStable > 0 && uptime < minStable {
					// Connection died prematurely (flapping): escalate backoff.
					backoff = min(backoff*2, maxBackoff)
					c.opts.Logger.Debug("connection severed below stable threshold, escalating backoff",
						"uptime", uptime, "threshold", minStable, "backoff", backoff)
				} else {
					// Connection was stable: reset backoff to base.
					backoff = baseBackoff
				}
			}

			sleepDuration := backoff
			if c.opts.EnableJitter && backoff > 0 {
				sleepDuration = time.Duration(rand.N(int64(backoff)))
			}

			// Wait before reconnecting with interruptible sleep
			select {
			case <-time.After(sleepDuration):
			case <-c.stop:
				return
			}

			c.reconnectCount.Add(1)

			// Attempt to reconnect
			// Disconnect cancels an attempt in progress.
			ctx, cancel := context.WithTimeout(context.Background(), c.opts.ConnectTimeout)
			go func() {
				select {
				case <-c.stop:
					cancel()
				case <-ctx.Done():
				}
			}()
			err := c.connect(ctx)
			cancel()

			if err != nil {
				// Exponential backoff
				backoff = min(backoff*2, maxBackoff)

				// Signal disconnected again to retry
				select {
				case c.disconnected <- struct{}{}:
				default:
				}
				continue
			}

			// finalizeConnection (inside connect above) is responsible for
			// setting c.connectedAt, resetting clean session state and
			// resubscribing: it does it directly for clean sessions and through
			// checkSessionPresent for persistent ones.
			//
			// Note: backoff is NOT reset here. It will only reset if the newly
			// established connection remains alive for at least minStable duration.

		case <-c.stop:
			c.opts.Logger.Debug("reconnectLoop stopped")
			return
		}
	}
}

func (c *Client) processPublishQueueLocked() []packets.Packet {
	var toSend []packets.Packet
	if len(c.publishQueue) == 0 {
		return nil
	}

	state := c.connState.Load()
	if state == nil {
		return nil
	}

	limit := 0
	if state.caps.ReceiveMaximum > 0 {
		limit = int(state.caps.ReceiveMaximum)
	}

	// Process queue
	for len(c.publishQueue) > 0 {
		req := c.publishQueue[0]

		// The caller gave up while the request waited for flow control credit.
		// Prune cancelled requests immediately without requiring available in-flight quota.
		if req.ctx != nil {
			if err := req.ctx.Err(); err != nil {
				c.publishQueue[0] = nil // release the request for GC
				c.publishQueue = c.publishQueue[1:]
				req.token.complete(err)
				continue
			}
		}

		if limit > 0 && c.inFlightCount >= limit {
			break
		}

		if cap(c.outgoing) > 0 && len(c.outgoing) == cap(c.outgoing) {
			break
		}

		// Pop active request from queue
		c.publishQueue[0] = nil // release the request for GC
		c.publishQueue = c.publishQueue[1:]

		// Try to prepare
		pkt, ok := c.preparePublishLocked(req)
		if !ok {
			// preparePublishLocked already completed req.token with ErrNoPacketIDsAvailable
			break
		}

		toSend = append(toSend, pkt)
	}
	return toSend
}
