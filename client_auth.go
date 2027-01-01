package mq

import (
	"context"
	"fmt"
	"sync"

	"github.com/gonzalop/mq/internal/packets"
)

// Reauthenticate initiates re-authentication with the server (MQTT v5.0).
//
// This sends an AUTH packet with reason code 0x19 (Re-authenticate) to start
// a new authentication exchange. The authenticator's HandleChallenge method
// will be called for each challenge from the server.
//
// Re-authentication is useful for:
//   - Refreshing expired tokens
//   - Rotating credentials
//   - Periodic security validation
//
// Note: The Client and Server can continue to send and receive other Control
// Packets (such as PUBLISH) during the re-authentication exchange. The
// connection remains fully functional.
//
// This method returns immediately. Authentication happens asynchronously.
// Use the authenticator's Complete method to know when it succeeds.
//
// Returns an error if:
//   - Not using MQTT v5.0
//   - No authenticator configured
//   - Not connected
//
// Example:
//
//	// Refresh authentication periodically
//	ticker := time.NewTicker(30 * time.Minute)
//	go func() {
//	    for range ticker.C {
//	        if err := client.Reauthenticate(context.Background()); err != nil {
//	            log.Printf("Re-authentication failed: %v", err)
//	        }
//	    }
//	}()
func (c *Client) Reauthenticate(ctx context.Context) error {
	if c.opts.ProtocolVersion < ProtocolV50 {
		return fmt.Errorf("re-authentication requires MQTT v5.0")
	}

	if c.opts.Authenticator == nil {
		return fmt.Errorf("no authenticator configured")
	}

	if !c.IsConnected() {
		return fmt.Errorf("not connected")
	}

	if !c.reauthInProgress.CompareAndSwap(false, true) {
		return fmt.Errorf("re-authentication already in progress")
	}

	// Get initial data for re-auth
	initialData, err := c.opts.Authenticator.InitialData(ctx)
	if err != nil {
		c.reauthInProgress.Store(false)
		return fmt.Errorf("failed to get re-auth data: %w", err)
	}
	if err := checkAuthFieldLengths(c.opts.Authenticator.Method(), initialData); err != nil {
		c.reauthInProgress.Store(false)
		return fmt.Errorf("invalid re-auth data: %w", err)
	}

	// Send AUTH packet with Re-authenticate reason code
	authPkt := &packets.AuthPacket{
		ReasonCode: packets.AuthReasonReauthenticate, // Re-authenticate (0x19)
		Properties: &packets.Properties{
			AuthenticationMethod: c.opts.Authenticator.Method(),
			AuthenticationData:   initialData,
			Presence:             packets.PresAuthenticationMethod,
		},
		Version: uint8(c.opts.ProtocolVersion),
	}

	c.authExchangeCount.Store(0)
	select {
	case c.outgoing <- authPkt:
	case <-ctx.Done():
		c.reauthInProgress.Store(false)
		return ctx.Err()
	case <-c.stop:
		c.reauthInProgress.Store(false)
		return ErrClientDisconnected
	}
	c.opts.Logger.Debug("initiated re-authentication", "method", c.opts.Authenticator.Method())

	return nil
}

// handleAuth processes an AUTH packet from the server during authentication exchange.
// Returns a slice of packets to be sent in response.
func (c *Client) handleAuth(p *packets.AuthPacket) []packets.Packet {
	if c.opts.Authenticator == nil {
		c.opts.Logger.Warn("received AUTH packet but no authenticator configured")
		return nil
	}

	// Success (0x00) completes a client-initiated re-authentication.
	if p.ReasonCode == uint8(ReasonCodeSuccess) {
		if !c.reauthInProgress.CompareAndSwap(true, false) {
			c.opts.Logger.Error("received unsolicited AUTH success packet")
			c.dropConnection(ReasonCodeProtocolError)
			return nil
		}
		if c.authInFlight.Load() != 0 {
			c.opts.Logger.Error("received AUTH success while challenge is still in flight")
			c.dropConnection(ReasonCodeProtocolError)
			return nil
		}
		c.authExchangeCount.Store(0)
		var authData []byte
		if p.Properties != nil {
			authData = p.Properties.AuthenticationData
		}
		c.connLock.RLock()
		connDone := c.connDone
		c.connLock.RUnlock()

		go func() {
			completeCtx, cancel := c.connectionContext(connDone)
			defer cancel()

			err := c.opts.Authenticator.Complete(completeCtx, authData)
			if connDone != nil {
				select {
				case <-connDone:
					return
				default:
				}
			}
			if err != nil {
				c.opts.Logger.Error("authentication completion failed", "error", err)
				c.dropConnection(ReasonCodeNotAuthorized)
			}
		}()
		return nil
	}

	if !c.reauthInProgress.Load() {
		c.opts.Logger.Error("received unsolicited AUTH packet")
		c.dropConnection(ReasonCodeProtocolError)
		return nil
	}

	count := c.authExchangeCount.Add(1)
	if c.opts.MaxAuthExchanges > 0 && uint64(count) > uint64(c.opts.MaxAuthExchanges) {
		c.reauthInProgress.Store(false)
		c.opts.Logger.Error("maximum authentication exchanges exceeded", "limit", c.opts.MaxAuthExchanges)
		c.dropConnection(ReasonCodeBadAuthenticationMethod)
		return nil
	}

	// Verify authentication method is present and matches (MQTT v5.0 §3.15.2.2.2).
	if p.Properties == nil || p.Properties.Presence&packets.PresAuthenticationMethod == 0 ||
		p.Properties.AuthenticationMethod != c.opts.Authenticator.Method() {
		received := ""
		if p.Properties != nil {
			received = p.Properties.AuthenticationMethod
		}
		c.reauthInProgress.Store(false)
		c.opts.Logger.Error("authentication method missing or mismatch",
			"expected", c.opts.Authenticator.Method(),
			"received", received)
		c.dropConnection(ReasonCodeBadAuthenticationMethod)
		return nil
	}

	challengeData := p.Properties.AuthenticationData

	c.connLock.RLock()
	connDone := c.connDone
	c.connLock.RUnlock()

	gen := c.authGen.Add(1)
	if !c.authInFlight.CompareAndSwap(0, gen) {
		c.reauthInProgress.Store(false)
		c.opts.Logger.Error("concurrent AUTH challenge while previous challenge is in flight")
		c.dropConnection(ReasonCodeProtocolError)
		return nil
	}

	go func() {
		released := false
		release := func() {
			if !released {
				released = true
				c.authInFlight.CompareAndSwap(gen, 0)
			}
		}
		defer release()

		challengeCtx, cancel := c.connectionContext(connDone)
		defer cancel()

		responseData, err := c.opts.Authenticator.HandleChallenge(challengeCtx, challengeData, ReasonCode(p.ReasonCode))
		if err == nil {
			err = checkAuthFieldLengths(c.opts.Authenticator.Method(), responseData)
		}

		// If the connection that received this challenge already dropped,
		// do not touch the new connection's state or enqueue a stale AUTH.
		if connDone != nil {
			select {
			case <-connDone:
				return
			default:
			}
		}

		if err != nil {
			c.reauthInProgress.Store(false)
			c.opts.Logger.Error("authentication challenge failed", "error", err)
			c.dropConnection(ReasonCodeBadAuthenticationMethod)
			return
		}

		// Send AUTH response
		authResp := &packets.AuthPacket{
			ReasonCode: packets.AuthReasonContinue, // Continue authentication
			Properties: &packets.Properties{
				AuthenticationMethod: c.opts.Authenticator.Method(),
				AuthenticationData:   responseData,
				Presence:             packets.PresAuthenticationMethod,
			},
			Version: uint8(c.opts.ProtocolVersion),
		}

		// Release before sending so a fast broker's next AUTH challenge cannot
		// race with this goroutine's deferred cleanup.
		release()

		select {
		case c.outgoing <- authResp:
		case <-connDone:
		case <-c.stop:
		}
	}()

	return nil
}

// connectionContext returns a context that is cancelled when connDone or c.stop
// is closed, or when the returned cancel func is called.
func (c *Client) connectionContext(connDone <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-connDone:
			cancel()
		case <-c.stop:
			cancel()
		}
	}()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			close(done)
			cancel()
		})
	}
}

// checkAuthFieldLengths rejects authenticator output that is invalid UTF-8 or does
// not fit in an MQTT length-prefixed field (65535 bytes).
func checkAuthFieldLengths(method string, data []byte) error {
	if err := validateMQTTString("authentication method", method); err != nil {
		return err
	}
	if len(data) > maxFieldLength {
		return fmt.Errorf("authentication data length %d exceeds maximum %d", len(data), maxFieldLength)
	}
	return nil
}
