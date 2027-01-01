package mq

import "context"

// Authenticator handles the authentication exchange for a specific authentication method.
//
// Users implement this interface to provide custom authentication logic for
// MQTT v5.0 Enhanced Authentication (AUTH packet flow). This enables support for
// challenge/response mechanisms such as SCRAM, OAuth, Kerberos, or custom methods.
//
// The authentication flow:
//  1. InitialData(ctx) is called to get data for CONNECT (or re-auth AUTH)
//  2. HandleChallenge(ctx, data, code) is called for each AUTH packet from server
//  3. Complete() is called when CONNACK (or AUTH success) is received
//
// Example implementation (simple token):
//
//	type TokenAuth struct {
//	    token string
//	}
//
//	func (t *TokenAuth) Method() string {
//	    return "TOKEN"
//	}
//
//	func (t *TokenAuth) InitialData(ctx context.Context) ([]byte, error) {
//	    return []byte(t.token), nil
//	}
//
//	func (t *TokenAuth) HandleChallenge(ctx context.Context, data []byte, code mq.ReasonCode) ([]byte, error) {
//	    return nil, fmt.Errorf("unexpected challenge")
//	}
//
//	func (t *TokenAuth) Complete(_ context.Context, _ []byte) error {
//	    return nil
//	}
type Authenticator interface {
	// Method returns the authentication method name.
	//
	// This is sent in the CONNECT packet's AuthenticationMethod property.
	// Common values: "SCRAM-SHA-1", "SCRAM-SHA-256", "OAUTH2", "KERBEROS".
	//
	// The method name should match what the server expects.
	Method() string

	// InitialData returns the initial authentication data to send in CONNECT
	// (or in the initiating AUTH packet during Reauthenticate).
	//
	// This data is included in the packet's AuthenticationData property.
	// Return nil or empty slice if no initial data is needed.
	//
	// For SCRAM, this would be the client-first-message.
	// For OAuth, this might be an access token.
	//
	// During the initial connection, ctx is the DialContext context (bounded by
	// ConnectTimeout when using Dial or auto-reconnect). During Reauthenticate,
	// ctx is the caller's context.
	InitialData(ctx context.Context) ([]byte, error)

	// HandleChallenge processes a challenge from the server and returns response data.
	//
	// This method is called when the client receives a continuation AUTH packet
	// from the server during the authentication exchange (reasonCode is typically
	// 0x18, ReasonCodeContinueAuthentication). Final success packets (CONNACK or
	// AUTH with reason code 0x00) are delivered to Complete instead.
	//
	// Return the response data to send back to the server in an AUTH packet.
	// Return an error if the challenge cannot be processed or authentication fails.
	//
	// During the initial connection, this method is called synchronously as part of
	// the handshake with the DialContext context (bounded by ConnectTimeout when
	// using Dial or auto-reconnect).
	//
	// During re-authentication, it is called in its own goroutine and does not block
	// processing of PUBLISH, PUBACK, and other packets; ctx is cancelled if the
	// connection drops or the client stops. Because it runs on a goroutine owned by
	// the client, any state it shares with the rest of your code must be safe for
	// concurrent use.
	HandleChallenge(ctx context.Context, challengeData []byte, reasonCode ReasonCode) ([]byte, error)

	// Complete is called when the server signals authentication success (CONNACK
	// on initial connect, or AUTH with reason code 0x00 during re-authentication).
	//
	// authData is the Authentication Data property carried in the CONNACK or
	// AUTH(Success) packet, or nil if absent. Mutual-authentication mechanisms
	// such as SCRAM-SHA-256 use authData to verify the server's final signature.
	//
	// During the initial connection, Complete is called synchronously with the
	// DialContext context (bounded by ConnectTimeout when using Dial or
	// auto-reconnect). Returning a non-nil error closes the connection and fails
	// Dial.
	//
	// After a successful re-authentication, Complete is called in its own
	// goroutine with a context cancelled if the connection drops or the client
	// stops. Returning a non-nil error drops the connection with
	// ReasonCodeNotAuthorized.
	Complete(ctx context.Context, authData []byte) error
}
