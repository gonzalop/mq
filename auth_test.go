package mq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gonzalop/mq/internal/packets"
)

// Simple token authenticator for testing
type tokenAuthenticator struct {
	token          string
	mu             sync.Mutex
	challengeCount int
}

func (t *tokenAuthenticator) Method() string {
	return "TOKEN"
}

func (t *tokenAuthenticator) InitialData(_ context.Context) ([]byte, error) {
	return []byte(t.token), nil
}

func (t *tokenAuthenticator) HandleChallenge(_ context.Context, _ []byte, _ ReasonCode) ([]byte, error) {
	t.mu.Lock()
	t.challengeCount++
	t.mu.Unlock()
	return []byte("challenge-response"), nil
}

func (t *tokenAuthenticator) getChallengeCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.challengeCount
}

func (t *tokenAuthenticator) Complete(_ context.Context, _ []byte) error {
	return nil
}

func TestAuthenticatorInCONNECT(t *testing.T) {
	auth := &tokenAuthenticator{token: "test-token-123"}

	client := &Client{trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion: ProtocolV50,
			Authenticator:   auth,
			Logger:          testLogger(),
		},
	}

	pkt, err := client.buildConnectPacket(context.Background())
	if err != nil {
		t.Fatalf("buildConnectPacket: %v", err)
	}

	// Verify authentication method is set
	if pkt.Properties == nil {
		t.Fatal("expected properties to be set")
	}

	if pkt.Properties.AuthenticationMethod != "TOKEN" {
		t.Errorf("expected method TOKEN, got %s", pkt.Properties.AuthenticationMethod)
	}

	// Verify authentication data is set
	if string(pkt.Properties.AuthenticationData) != "test-token-123" {
		t.Errorf("expected data 'test-token-123', got %s", pkt.Properties.AuthenticationData)
	}
}

func TestHandleAuth(t *testing.T) {
	auth := &tokenAuthenticator{token: "test-token"}

	client := &Client{trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion: ProtocolV50,
			Authenticator:   auth,
			Logger:          testLogger(),
		},
		outgoing: make(chan packets.Packet, 1),
	}

	// Simulate AUTH challenge from server during active re-authentication
	client.reauthInProgress.Store(true)
	authPkt := &packets.AuthPacket{
		ReasonCode: packets.AuthReasonContinue,
		Properties: &packets.Properties{
			AuthenticationMethod: "TOKEN",
			AuthenticationData:   []byte("server-challenge"),
			Presence:             packets.PresAuthenticationMethod,
		},
		Version: 5,
	}

	_ = client.handleAuth(authPkt)

	// Verify response was sent
	select {
	case resp := <-client.outgoing:
		authResp, ok := resp.(*packets.AuthPacket)
		if !ok {
			t.Fatalf("expected AuthPacket, got %T", resp)
		}

		if authResp.ReasonCode != packets.AuthReasonContinue {
			t.Errorf("expected reason code %d, got %d", packets.AuthReasonContinue, authResp.ReasonCode)
		}

		if string(authResp.Properties.AuthenticationData) != "challenge-response" {
			t.Errorf("expected 'challenge-response', got %s", authResp.Properties.AuthenticationData)
		}

	case <-time.After(time.Second):
		t.Fatal("expected AUTH response to be sent")
	}

	// Verify HandleChallenge was called
	if auth.getChallengeCount() != 1 {
		t.Errorf("expected 1 challenge, got %d", auth.getChallengeCount())
	}
}

func TestReauthenticate(t *testing.T) {
	auth := &tokenAuthenticator{token: "refresh-token"}

	client := &Client{trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion: ProtocolV50,
			Authenticator:   auth,
			Logger:          testLogger(),
		},
		outgoing: make(chan packets.Packet, 1),
	}
	client.connected.Store(true)

	err := client.Reauthenticate(context.TODO())
	if err != nil {
		t.Fatalf("Reauthenticate failed: %v", err)
	}

	// Verify AUTH packet was sent
	select {
	case pkt := <-client.outgoing:
		authPkt, ok := pkt.(*packets.AuthPacket)
		if !ok {
			t.Fatalf("expected AuthPacket, got %T", pkt)
		}

		if authPkt.ReasonCode != packets.AuthReasonReauthenticate {
			t.Errorf("expected reason code %d, got %d", packets.AuthReasonReauthenticate, authPkt.ReasonCode)
		}

		if authPkt.Properties.AuthenticationMethod != "TOKEN" {
			t.Errorf("expected method TOKEN, got %s", authPkt.Properties.AuthenticationMethod)
		}

	default:
		t.Error("expected AUTH packet to be sent")
	}
}

func TestReauthenticateErrors(t *testing.T) {
	tests := []struct {
		name        string
		version     ProtocolVersion
		auth        Authenticator
		connected   bool
		expectError string
	}{
		{
			name:        "MQTT v3.1.1",
			version:     ProtocolV311,
			auth:        &tokenAuthenticator{},
			connected:   true,
			expectError: "requires MQTT v5.0",
		},
		{
			name:        "no authenticator",
			version:     ProtocolV50,
			auth:        nil,
			connected:   true,
			expectError: "no authenticator configured",
		},
		{
			name:        "not connected",
			version:     ProtocolV50,
			auth:        &tokenAuthenticator{},
			connected:   false,
			expectError: "not connected",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &Client{trie: newTopicTrie(),
				opts: &clientOptions{
					ProtocolVersion: tt.version,
					Authenticator:   tt.auth,
					Logger:          testLogger(),
				},
				outgoing: make(chan packets.Packet, 1),
			}
			client.connected.Store(tt.connected)

			err := client.Reauthenticate(context.TODO())
			if err == nil {
				t.Fatal("expected error, got nil")
			}

			if !strings.Contains(err.Error(), tt.expectError) {
				t.Errorf("expected error containing %q, got %q", tt.expectError, err.Error())
			}
		})
	}
}

// PingPongAuthenticator implements a simple challenge-response mechanism
// for testing the MQTT v5.0 Enhanced Authentication flow.
type PingPongAuthenticator struct{}

func (a *PingPongAuthenticator) Method() string {
	return "PING-PONG"
}

func (a *PingPongAuthenticator) InitialData(_ context.Context) ([]byte, error) {
	// Client sends no initial data, just the method
	return nil, nil
}

func (a *PingPongAuthenticator) HandleChallenge(_ context.Context, data []byte, _ ReasonCode) ([]byte, error) {
	if string(data) == "PING" {
		return []byte("PONG"), nil
	}
	return nil, fmt.Errorf("unexpected challenge: %s", string(data))
}

func (a *PingPongAuthenticator) Complete(_ context.Context, _ []byte) error {
	return nil
}

func TestEnhancedAuthenticationFlow(t *testing.T) {
	// 1. Create a pipe to simulate network connection
	clientConn, serverConn := net.Pipe()

	// 2. Start Mock Server
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer serverConn.Close()

		// A. Read CONNECT
		pkt, err := packets.ReadPacket(serverConn, 5, 1024*1024)
		if err != nil {
			errCh <- fmt.Errorf("server read CONNECT: %w", err)
			return
		}
		connect, ok := pkt.(*packets.ConnectPacket)
		if !ok {
			errCh <- fmt.Errorf("expected CONNECT, got %T", pkt)
			return
		}

		// Verify Auth Method
		if connect.Properties == nil || connect.Properties.AuthenticationMethod != "PING-PONG" {
			errCh <- fmt.Errorf("expected AuthMethod 'PING-PONG', got properties: %+v", connect.Properties)
			return
		}

		// B. Send AUTH (Challenge)
		authChallenge := &packets.AuthPacket{
			Version:    5,
			ReasonCode: packets.AuthReasonContinue, // 0x18
			Properties: &packets.Properties{
				AuthenticationMethod: "PING-PONG",
				AuthenticationData:   []byte("PING"),
				Presence:             packets.PresAuthenticationMethod,
			},
		}
		if _, err := authChallenge.WriteTo(serverConn); err != nil {
			errCh <- fmt.Errorf("server write AUTH challenge: %w", err)
			return
		}

		// C. Read AUTH (Response)
		pkt, err = packets.ReadPacket(serverConn, 5, 1024*1024)
		if err != nil {
			errCh <- fmt.Errorf("server read AUTH response: %w", err)
			return
		}
		authResp, ok := pkt.(*packets.AuthPacket)
		if !ok {
			errCh <- fmt.Errorf("expected AUTH response, got %T", pkt)
			return
		}

		// Verify Response
		if authResp.ReasonCode != packets.AuthReasonContinue {
			errCh <- fmt.Errorf("expected AUTH ReasonCode 0x18, got 0x%02x", authResp.ReasonCode)
			return
		}
		// Section 3.15.2.2.2: omitting the Authentication Method in AUTH is a Protocol Error.
		if authResp.Properties.AuthenticationMethod != "PING-PONG" {
			errCh <- fmt.Errorf("expected AuthMethod 'PING-PONG' in AUTH response, got %q", authResp.Properties.AuthenticationMethod)
			return
		}
		if string(authResp.Properties.AuthenticationData) != "PONG" {
			errCh <- fmt.Errorf("expected AuthData 'PONG', got %q", authResp.Properties.AuthenticationData)
			return
		}

		// D. Send CONNACK (Success)
		connack := &packets.ConnackPacket{
			ReturnCode: packets.ConnAccepted,
			Properties: &packets.Properties{}, // Empty properties
		}
		if _, err := connack.WriteTo(serverConn); err != nil {
			errCh <- fmt.Errorf("server write CONNACK: %w", err)
			return
		}

		errCh <- nil
		go func() { _, _ = io.Copy(io.Discard, serverConn) }() // let the client's DISCONNECT through
		<-done
	}()

	// 3. Start Client
	// Use a custom dialer that returns our pipe connection
	dialer := DialFunc(func(_ context.Context, _ string, _ string) (net.Conn, error) {
		return clientConn, nil
	})

	client, err := Dial("tcp://mock-server:1883",
		WithClientID("auth-client"),
		WithProtocolVersion(ProtocolV50),
		WithAuthenticator(&PingPongAuthenticator{}),
		WithDialer(dialer),
		WithConnectTimeout(2*time.Second),
		WithAutoReconnect(false),
	)
	defer close(done)

	// Check server error first
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Mock Server failed: %v", err)
		}
	default:
	}

	if err != nil {
		t.Fatalf("Client Dial failed: %v", err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()

	// Verify connected state
	if !client.IsConnected() {
		t.Error("Client should be connected")
	}
}

func TestAuthExchangeLimit(t *testing.T) {
	// 1. Create a pipe to simulate network connection
	clientConn, serverConn := net.Pipe()

	// 2. Start Mock Server that keeps sending AUTH Continue
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer serverConn.Close()

		// A. Read CONNECT
		_, err := packets.ReadPacket(serverConn, 5, 1024*1024)
		if err != nil {
			errCh <- fmt.Errorf("server read CONNECT: %w", err)
			return
		}

		// B. Keep sending AUTH (Challenge) until limit (default 10)
		for range 15 {
			authChallenge := &packets.AuthPacket{
				Version:    5,
				ReasonCode: packets.AuthReasonContinue,
				Properties: &packets.Properties{
					AuthenticationMethod: "TOKEN",
					AuthenticationData:   []byte("PING"),
					Presence:             packets.PresAuthenticationMethod,
				},
			}
			if _, err := authChallenge.WriteTo(serverConn); err != nil {
				// This might fail once the client disconnects, which is expected
				break
			}

			// Read response
			_, err = packets.ReadPacket(serverConn, 5, 1024*1024)
			if err != nil {
				break
			}
		}

		errCh <- nil
		<-done
	}()

	// 3. Start Client
	dialer := DialFunc(func(_ context.Context, _ string, _ string) (net.Conn, error) {
		return clientConn, nil
	})

	_, err := Dial("tcp://mock-server:1883",
		WithClientID("limit-client"),
		WithProtocolVersion(ProtocolV50),
		WithAuthenticator(&tokenAuthenticator{token: "test"}),
		WithDialer(dialer),
		WithConnectTimeout(1*time.Second),
		WithAutoReconnect(false),
		WithMaxAuthExchanges(3), // Set a low limit for testing
	)
	defer close(done)

	if err == nil {
		t.Fatal("expected error due to auth exchange limit, got nil")
	}

	if !strings.Contains(err.Error(), "maximum authentication exchanges (3) exceeded") {
		t.Errorf("expected exchange limit error, got: %v", err)
	}
}

func TestHandleAuth_LimitEnforcement(t *testing.T) {
	auth := &tokenAuthenticator{token: "test-token"}

	client := &Client{trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion:  ProtocolV50,
			Authenticator:    auth,
			MaxAuthExchanges: 2,
			Logger:           testLogger(),
		},
		outgoing: make(chan packets.Packet, 10),
		stop:     make(chan struct{}),
	}
	conn, peer := net.Pipe()
	defer peer.Close()
	client.conn = conn
	client.connected.Store(true)
	client.reauthInProgress.Store(true)

	// First challenge
	authPkt := &packets.AuthPacket{
		ReasonCode: packets.AuthReasonContinue,
		Version:    5,
		Properties: &packets.Properties{
			AuthenticationMethod: "TOKEN",
			Presence:             packets.PresAuthenticationMethod,
		},
	}
	_ = client.handleAuth(authPkt)
	select {
	case <-client.outgoing:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for auth response")
	}
	if client.authExchangeCount.Load() != 1 {
		t.Errorf("expected count 1, got %d", client.authExchangeCount.Load())
	}

	// Second challenge
	_ = client.handleAuth(authPkt)
	select {
	case <-client.outgoing:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for auth response")
	}
	if client.authExchangeCount.Load() != 2 {
		t.Errorf("expected count 2, got %d", client.authExchangeCount.Load())
	}

	// Third challenge - should exceed limit (2)
	_ = client.handleAuth(authPkt)

	// The connection is dropped with DISCONNECT 0x8C, but the client is not stopped.
	if client.IsConnected() {
		t.Error("expected client to be disconnected after exceeding auth limit")
	}
	select {
	case pkt := <-client.outgoing:
		a, ok := pkt.(*abortPacket)
		if !ok || a.ReasonCode != uint8(ReasonCodeBadAuthenticationMethod) {
			t.Errorf("expected DISCONNECT 0x8C, got %#v", pkt)
		}
	default:
		t.Error("expected a DISCONNECT to be queued")
	}
	if client.stopped() {
		t.Error("exceeding the auth limit must not stop the client")
	}
}

func TestHandleAuth_SuccessReset(t *testing.T) {
	auth := &tokenAuthenticator{token: "test-token"}

	client := &Client{trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion:  ProtocolV50,
			Authenticator:    auth,
			MaxAuthExchanges: 5,
			Logger:           testLogger(),
		},
		outgoing: make(chan packets.Packet, 1),
	}
	client.authExchangeCount.Store(3)
	client.reauthInProgress.Store(true)

	// Success AUTH packet
	successPkt := &packets.AuthPacket{
		ReasonCode: uint8(ReasonCodeSuccess),
		Version:    5,
	}

	_ = client.handleAuth(successPkt)

	if client.authExchangeCount.Load() != 0 {
		t.Errorf("expected count reset to 0, got %d", client.authExchangeCount.Load())
	}
}

// Regression test for Finding 7: Reauthenticate must honor its context when outgoing is full.
func TestReauthenticate_HonorsContextWhenOutgoingFull(t *testing.T) {
	opts := defaultOptions("tcp://x")
	opts.Authenticator = &tokenAuthenticator{token: "test"}
	c := &Client{opts: opts, outgoing: make(chan packets.Packet, 1), stop: make(chan struct{})}
	c.connected.Store(true)
	c.outgoing <- &packets.PingreqPacket{} // full

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Reauthenticate(ctx) }()
	select {
	case <-done:
	case <-time.After(300 * time.Millisecond):
		<-c.outgoing // unblock the goroutine
		t.Error("Reauthenticate ignored its context and blocked on a full outgoing channel")
	}
}

type blockingAuth struct{ block chan struct{} }

func (a *blockingAuth) Method() string                                { return "TEST" }
func (a *blockingAuth) InitialData(_ context.Context) ([]byte, error) { return nil, nil }
func (a *blockingAuth) Complete(_ context.Context, _ []byte) error    { return nil }
func (a *blockingAuth) HandleChallenge(_ context.Context, _ []byte, _ ReasonCode) ([]byte, error) {
	if a.block != nil {
		<-a.block
	}
	return nil, nil
}

// Regression test for Finding 8: a slow Authenticator.HandleChallenge must not stall handleIncoming
// (and therefore the logic loop).
func TestAuth_ChallengeDoesNotBlockLogicLoop(t *testing.T) {
	opts := defaultOptions("tcp://x")
	auth := &blockingAuth{block: make(chan struct{})}
	defer close(auth.block)
	opts.Authenticator = auth
	c := &Client{opts: opts, outgoing: make(chan packets.Packet, 10), stop: make(chan struct{})}
	c.reauthInProgress.Store(true)

	done := make(chan struct{})
	go func() {
		c.handleIncoming(&packets.AuthPacket{
			ReasonCode: packets.AuthReasonContinue,
			Properties: &packets.Properties{
				AuthenticationMethod: "TEST",
				Presence:             packets.PresAuthenticationMethod,
			},
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Error("handleIncoming blocked on a slow Authenticator.HandleChallenge")
	}
}

type failingAuth struct {
	method  string
	err     error
	initErr error
}

func (f *failingAuth) Method() string { return f.method }
func (f *failingAuth) InitialData(_ context.Context) ([]byte, error) {
	if f.initErr != nil {
		return nil, f.initErr
	}
	return nil, nil
}
func (f *failingAuth) Complete(_ context.Context, _ []byte) error { return nil }
func (f *failingAuth) HandleChallenge(_ context.Context, _ []byte, _ ReasonCode) ([]byte, error) {
	return nil, f.err
}

func TestAuth_MethodMismatchDropsConnection(t *testing.T) {
	opts := defaultOptions("tcp://x")
	opts.ProtocolVersion = ProtocolV50
	opts.Authenticator = &failingAuth{method: "EXPECTED"}
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	c := &Client{
		opts:     opts,
		outgoing: make(chan packets.Packet, 10),
		stop:     make(chan struct{}),
		conn:     clientConn,
		connDone: make(chan struct{}),
	}
	c.reauthInProgress.Store(true)

	c.handleIncoming(&packets.AuthPacket{
		ReasonCode: packets.AuthReasonContinue,
		Properties: &packets.Properties{
			AuthenticationMethod: "DIFFERENT",
			Presence:             packets.PresAuthenticationMethod,
		},
		Version: 5,
	})

	select {
	case pkt := <-c.outgoing:
		abort, ok := pkt.(*abortPacket)
		if !ok {
			t.Fatalf("expected *abortPacket, got %T", pkt)
		}
		if abort.DisconnectPacket.ReasonCode != uint8(ReasonCodeBadAuthenticationMethod) {
			t.Errorf("expected ReasonCode %d, got %d", ReasonCodeBadAuthenticationMethod, abort.DisconnectPacket.ReasonCode)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for dropConnection on method mismatch")
	}
}

func TestAuth_ChallengeErrorDropsConnection(t *testing.T) {
	opts := defaultOptions("tcp://x")
	opts.ProtocolVersion = ProtocolV50
	opts.Authenticator = &failingAuth{method: "TEST", err: fmt.Errorf("challenge failed")}
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	c := &Client{
		opts:     opts,
		outgoing: make(chan packets.Packet, 10),
		stop:     make(chan struct{}),
		conn:     clientConn,
		connDone: make(chan struct{}),
	}
	c.reauthInProgress.Store(true)

	c.handleIncoming(&packets.AuthPacket{
		ReasonCode: packets.AuthReasonContinue,
		Properties: &packets.Properties{
			AuthenticationMethod: "TEST",
			Presence:             packets.PresAuthenticationMethod,
		},
		Version: 5,
	})

	select {
	case pkt := <-c.outgoing:
		abort, ok := pkt.(*abortPacket)
		if !ok {
			t.Fatalf("expected *abortPacket, got %T", pkt)
		}
		if abort.DisconnectPacket.ReasonCode != uint8(ReasonCodeBadAuthenticationMethod) {
			t.Errorf("expected ReasonCode %d, got %d", ReasonCodeBadAuthenticationMethod, abort.DisconnectPacket.ReasonCode)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for dropConnection on challenge error")
	}
}

func TestDial_InitialAuthDataErrorAbortsBeforeWrite(t *testing.T) {
	wantErr := fmt.Errorf("credential store unavailable")
	var wrote atomic.Bool
	dialer := DialFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
		cli, srv := net.Pipe()
		go func() {
			defer srv.Close()
			buf := make([]byte, 1)
			if n, _ := srv.Read(buf); n > 0 {
				wrote.Store(true)
			}
		}()
		return cli, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_, err := DialContext(ctx, "tcp://127.0.0.1:1883",
		WithProtocolVersion(ProtocolV50),
		WithDialer(dialer),
		WithAutoReconnect(false),
		WithAuthenticator(&failingAuth{method: "SCRAM", initErr: wantErr}),
	)
	if err == nil {
		t.Fatal("expected DialContext error when InitialData fails, got nil")
	}
	if !strings.Contains(err.Error(), wantErr.Error()) {
		t.Errorf("error = %v, want %q", err, wantErr.Error())
	}
	if wrote.Load() {
		t.Error("client wrote bytes to socket despite InitialData error")
	}
}

func TestDialContext_NoV311FallbackWithAuthenticator(t *testing.T) {
	tests := []struct {
		name       string
		reasonCode uint8
	}{
		{"v5_unsupported_protocol", 0x84},
		{"v3_unacceptable_protocol", packets.ConnRefusedUnacceptableProtocol},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dials atomic.Int32
			var completed atomic.Bool
			auth := &trackingAuth{
				method:     "SCRAM-SHA-256",
				onComplete: func() { completed.Store(true) },
			}

			dialer := DialFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
				dials.Add(1)
				cli, srv := net.Pipe()
				go func() {
					defer srv.Close()
					if _, err := packets.ReadPacket(srv, 5, 1024*1024); err != nil {
						return
					}
					_, _ = (&packets.ConnackPacket{
						ReturnCode: tt.reasonCode,
						Properties: &packets.Properties{},
					}).WriteTo(srv)
				}()
				return cli, nil
			})

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			_, err := DialContext(ctx, "tcp://mock-server:1883",
				WithDialer(dialer),
				WithAutoReconnect(false),
				WithAuthenticator(auth),
			)
			if err == nil {
				t.Fatal("expected DialContext to fail without v3.1.1 fallback")
			}
			if got := dials.Load(); got != 1 {
				t.Errorf("dial attempts = %d, want 1 (must not fall back to v3.1.1)", got)
			}
			if completed.Load() {
				t.Error("Authenticator.Complete() must not be called on failed connect")
			}
		})
	}
}

type trackingAuth struct {
	method      string
	onComplete  func()
	onChallenge func()
}

func (a *trackingAuth) Method() string                                { return a.method }
func (a *trackingAuth) InitialData(_ context.Context) ([]byte, error) { return []byte("init"), nil }
func (a *trackingAuth) HandleChallenge(_ context.Context, _ []byte, _ ReasonCode) ([]byte, error) {
	if a.onChallenge != nil {
		a.onChallenge()
	}
	return []byte("resp"), nil
}
func (a *trackingAuth) Complete(_ context.Context, _ []byte) error {
	if a.onComplete != nil {
		a.onComplete()
	}
	return nil
}

func TestHandleAuth_UnsolicitedAndAlternatingFlood(t *testing.T) {
	tests := []struct {
		name           string
		startReauth    bool
		packets        []uint8
		wantComplete   int32
		wantChallenges int32
	}{
		{
			name:           "unsolicited_success",
			startReauth:    false,
			packets:        []uint8{uint8(ReasonCodeSuccess)},
			wantComplete:   0,
			wantChallenges: 0,
		},
		{
			name:           "unsolicited_continue",
			startReauth:    false,
			packets:        []uint8{packets.AuthReasonContinue},
			wantComplete:   0,
			wantChallenges: 0,
		},
		{
			name:           "alternating_continue_success_continue_drops",
			startReauth:    true,
			packets:        []uint8{packets.AuthReasonContinue, uint8(ReasonCodeSuccess), packets.AuthReasonContinue},
			wantComplete:   1,
			wantChallenges: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var completes, challenges atomic.Int32
			completeDone := make(chan struct{}, 2)
			auth := &trackingAuth{
				method:      "TOKEN",
				onComplete:  func() { completes.Add(1); completeDone <- struct{}{} },
				onChallenge: func() { challenges.Add(1) },
			}

			cli, srv := net.Pipe()
			defer cli.Close()
			defer srv.Close()

			c := &Client{
				trie: newTopicTrie(),
				opts: &clientOptions{
					ProtocolVersion:  ProtocolV50,
					Authenticator:    auth,
					MaxAuthExchanges: 5,
					Logger:           testLogger(),
				},
				outgoing: make(chan packets.Packet, 10),
				stop:     make(chan struct{}),
				conn:     cli,
				connDone: make(chan struct{}),
			}
			c.connected.Store(true)
			c.authExchangeCount.Store(3)
			if tt.startReauth {
				c.reauthInProgress.Store(true)
			}

			for _, rc := range tt.packets {
				c.handleAuth(&packets.AuthPacket{
					Version:    5,
					ReasonCode: rc,
					Properties: &packets.Properties{
						AuthenticationMethod: "TOKEN",
						Presence:             packets.PresAuthenticationMethod,
					},
				})
				if rc == packets.AuthReasonContinue && tt.startReauth && c.reauthInProgress.Load() {
					select {
					case <-c.outgoing:
					case <-time.After(time.Second):
						t.Fatal("timed out waiting for AUTH response")
					}
				}
			}

			if tt.wantComplete > 0 {
				select {
				case <-completeDone:
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for Complete()")
				}
			}

			if c.IsConnected() {
				t.Error("expected connection to be dropped on unsolicited AUTH")
			}

			var sawProtocolErr bool
			for len(c.outgoing) > 0 {
				if abort, ok := (<-c.outgoing).(*abortPacket); ok && abort.ReasonCode == uint8(ReasonCodeProtocolError) {
					sawProtocolErr = true
				}
			}
			if !sawProtocolErr {
				t.Error("expected DISCONNECT with ReasonCodeProtocolError")
			}
			if got := completes.Load(); got != tt.wantComplete {
				t.Errorf("Complete() calls = %d, want %d", got, tt.wantComplete)
			}
			if got := challenges.Load(); got != tt.wantChallenges {
				t.Errorf("HandleChallenge() calls = %d, want %d", got, tt.wantChallenges)
			}
			if !tt.startReauth && c.authExchangeCount.Load() != 3 {
				t.Errorf("unsolicited AUTH modified authExchangeCount to %d, want 3", c.authExchangeCount.Load())
			}
		})
	}
}

func TestHandleAuth_ConcurrentChallengeDropped(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	var calls atomic.Int32
	auth := &trackingAuth{
		method: "TOKEN",
		onChallenge: func() {
			if calls.Add(1) == 1 {
				close(started)
			}
			<-release
		},
	}

	cli, srv := net.Pipe()
	defer cli.Close()
	defer srv.Close()

	c := &Client{
		trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion:  ProtocolV50,
			Authenticator:    auth,
			MaxAuthExchanges: 10,
			Logger:           testLogger(),
		},
		outgoing: make(chan packets.Packet, 10),
		stop:     make(chan struct{}),
		conn:     cli,
		connDone: make(chan struct{}),
	}
	c.connected.Store(true)
	c.reauthInProgress.Store(true)

	pkt := &packets.AuthPacket{
		Version:    5,
		ReasonCode: packets.AuthReasonContinue,
		Properties: &packets.Properties{
			AuthenticationMethod: "TOKEN",
			Presence:             packets.PresAuthenticationMethod,
		},
	}
	c.handleAuth(pkt)
	<-started

	// Second AUTH while first HandleChallenge is still running must drop connection
	// without spawning another HandleChallenge goroutine.
	c.handleAuth(pkt)

	if c.IsConnected() {
		t.Error("expected connection drop on concurrent AUTH challenge")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("HandleChallenge calls = %d, want 1", got)
	}
	select {
	case out := <-c.outgoing:
		abort, ok := out.(*abortPacket)
		if !ok || abort.ReasonCode != uint8(ReasonCodeProtocolError) {
			t.Errorf("expected abortPacket(ProtocolError), got %#v", out)
		}
	default:
		t.Error("expected abortPacket queued")
	}
}

func TestReauthenticate_RejectsConcurrentAndResetsOnCancel(t *testing.T) {
	opts := defaultOptions("tcp://x")
	opts.Authenticator = &tokenAuthenticator{token: "test"}
	c := &Client{opts: opts, outgoing: make(chan packets.Packet), stop: make(chan struct{})}
	c.connected.Store(true)

	// Cancelled context when outgoing blocks must clear reauthInProgress.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Reauthenticate(cancelCtx); err != context.Canceled {
		t.Fatalf("cancelled Reauthenticate = %v, want context.Canceled", err)
	}

	// Follow-up Reauthenticate must succeed once outgoing has room.
	c.outgoing = make(chan packets.Packet, 2)
	if err := c.Reauthenticate(context.Background()); err != nil {
		t.Fatalf("first Reauthenticate: %v", err)
	}
	if err := c.Reauthenticate(context.Background()); err == nil {
		t.Fatal("expected error on overlapping Reauthenticate")
	}
	// Resetting connection state allows re-authentication again.
	c.prepareConnectionState()
	if err := c.Reauthenticate(context.Background()); err != nil {
		t.Fatalf("Reauthenticate after prepareConnectionState: %v", err)
	}
}

func TestHandleAuth_SuccessWhileChallengeInFlightDrops(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	var completes atomic.Int32
	auth := &trackingAuth{
		method:     "TOKEN",
		onComplete: func() { completes.Add(1) },
		onChallenge: func() {
			close(started)
			<-release
		},
	}

	cli, srv := net.Pipe()
	defer cli.Close()
	defer srv.Close()

	c := &Client{
		trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion:  ProtocolV50,
			Authenticator:    auth,
			MaxAuthExchanges: 5,
			Logger:           testLogger(),
		},
		outgoing: make(chan packets.Packet, 10),
		stop:     make(chan struct{}),
		conn:     cli,
		connDone: make(chan struct{}),
	}
	c.connected.Store(true)
	c.reauthInProgress.Store(true)

	c.handleAuth(&packets.AuthPacket{
		Version:    5,
		ReasonCode: packets.AuthReasonContinue,
		Properties: &packets.Properties{AuthenticationMethod: "TOKEN", Presence: packets.PresAuthenticationMethod},
	})
	<-started

	c.handleAuth(&packets.AuthPacket{
		Version:    5,
		ReasonCode: uint8(ReasonCodeSuccess),
	})

	if c.IsConnected() {
		t.Error("expected connection drop when AUTH(Success) arrives mid-challenge")
	}
	if got := completes.Load(); got != 0 {
		t.Errorf("Complete() calls = %d, want 0", got)
	}
}

func TestHandleAuth_StaleChallengeAfterReconnectIgnored(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})

	auth := &trackingAuth{
		method: "TOKEN",
		onChallenge: func() {
			close(started)
			<-release
			close(done)
		},
	}

	oldDone := make(chan struct{})
	c := &Client{
		trie: newTopicTrie(),
		opts: &clientOptions{
			ProtocolVersion:  ProtocolV50,
			Authenticator:    auth,
			MaxAuthExchanges: 5,
			Logger:           testLogger(),
		},
		outgoing: make(chan packets.Packet, 4),
		stop:     make(chan struct{}),
		connDone: oldDone,
	}
	c.connected.Store(true)
	c.reauthInProgress.Store(true)

	c.handleAuth(&packets.AuthPacket{
		Version:    5,
		ReasonCode: packets.AuthReasonContinue,
		Properties: &packets.Properties{AuthenticationMethod: "TOKEN", Presence: packets.PresAuthenticationMethod},
	})
	<-started

	// Simulate disconnect + reconnect state reset while HandleChallenge is still running.
	close(oldDone)
	c.prepareConnectionState()
	c.connDone = make(chan struct{})

	close(release)
	<-done
	// Give the goroutine a moment to exit its post-challenge check.
	time.Sleep(10 * time.Millisecond)

	if len(c.outgoing) != 0 {
		t.Errorf("stale AUTH response was enqueued onto new connection: len=%d", len(c.outgoing))
	}
	if !c.IsConnected() {
		t.Error("stale AUTH goroutine dropped new connection")
	}
}

func TestTakeResendLocked_SkipsAuthPackets(t *testing.T) {
	c := &Client{
		opts:     defaultOptions("tcp://x"),
		outgoing: make(chan packets.Packet, 4),
		pending:  make(map[uint16]*pendingOp),
	}
	authPkt := &packets.AuthPacket{Version: 5, ReasonCode: packets.AuthReasonReauthenticate}
	pubPkt := &packets.PublishPacket{Topic: "a/b", Payload: []byte("hi")}
	c.outgoing <- authPkt
	c.outgoing <- pubPkt

	c.sessionLock.Lock()
	resend := c.takeResendLocked(false)
	c.sessionLock.Unlock()

	if len(resend) != 1 || resend[0] != pubPkt {
		t.Fatalf("takeResendLocked = %#v, want only non-AUTH publish packet", resend)
	}
}

type ctxCapturingAuth struct {
	mu           sync.Mutex
	initCtx      context.Context
	challengeCtx context.Context
	onChallenge  func(ctx context.Context)
}

func (a *ctxCapturingAuth) Method() string { return "CTX" }

func (a *ctxCapturingAuth) InitialData(ctx context.Context) ([]byte, error) {
	a.mu.Lock()
	a.initCtx = ctx
	a.mu.Unlock()
	return []byte("init"), nil
}

func (a *ctxCapturingAuth) HandleChallenge(ctx context.Context, _ []byte, _ ReasonCode) ([]byte, error) {
	a.mu.Lock()
	a.challengeCtx = ctx
	cb := a.onChallenge
	a.mu.Unlock()
	if cb != nil {
		cb(ctx)
	}
	return []byte("resp"), nil
}

func (a *ctxCapturingAuth) Complete(_ context.Context, _ []byte) error { return nil }

func TestAuthenticator_ContextPropagation(t *testing.T) {
	type ctxKey struct{}

	t.Run("connect and handshake receive caller context", func(t *testing.T) {
		auth := &ctxCapturingAuth{}
		c := &Client{
			trie: newTopicTrie(),
			opts: &clientOptions{
				ProtocolVersion: ProtocolV50,
				Authenticator:   auth,
				ConnectTimeout:  5 * time.Second,
				Logger:          testLogger(),
			},
		}

		ctx := context.WithValue(context.Background(), ctxKey{}, "dial-val")
		if _, err := c.buildConnectPacket(ctx); err != nil {
			t.Fatalf("buildConnectPacket: %v", err)
		}
		if auth.initCtx == nil || auth.initCtx.Value(ctxKey{}) != "dial-val" {
			t.Fatalf("InitialData ctx value = %v, want dial-val", auth.initCtx)
		}

		cli, srv := net.Pipe()
		defer cli.Close()
		defer srv.Close()

		go func() {
			authPkt := &packets.AuthPacket{
				Version:    5,
				ReasonCode: packets.AuthReasonContinue,
				Properties: &packets.Properties{
					AuthenticationMethod: "CTX",
					AuthenticationData:   []byte("c1"),
					Presence:             packets.PresAuthenticationMethod,
				},
			}
			_, _ = authPkt.WriteTo(srv)
			_, _ = packets.ReadPacket(srv, 5, 0)
			connack := &packets.ConnackPacket{ReturnCode: 0, Properties: &packets.Properties{}}
			_, _ = connack.WriteTo(srv)
		}()

		if _, err := c.performHandshake(ctx, cli, cli, cli); err != nil {
			t.Fatalf("performHandshake: %v", err)
		}
		if auth.challengeCtx == nil || auth.challengeCtx.Value(ctxKey{}) != "dial-val" {
			t.Fatalf("HandleChallenge ctx value = %v, want dial-val", auth.challengeCtx)
		}
	})

	t.Run("reauthenticate passes caller ctx and cancels challenge on disconnect", func(t *testing.T) {
		ctxCancelled := make(chan struct{})
		started := make(chan struct{})
		auth := &ctxCapturingAuth{
			onChallenge: func(ctx context.Context) {
				close(started)
				<-ctx.Done()
				close(ctxCancelled)
			},
		}

		connDone := make(chan struct{})
		opts := defaultOptions("tcp://x")
		opts.ProtocolVersion = ProtocolV50
		opts.Authenticator = auth
		opts.Logger = testLogger()
		c := &Client{
			opts:     opts,
			outgoing: make(chan packets.Packet, 4),
			stop:     make(chan struct{}),
			connDone: connDone,
		}
		c.connected.Store(true)

		reauthCtx := context.WithValue(context.Background(), ctxKey{}, "reauth-val")
		if err := c.Reauthenticate(reauthCtx); err != nil {
			t.Fatalf("Reauthenticate: %v", err)
		}
		if auth.initCtx == nil || auth.initCtx.Value(ctxKey{}) != "reauth-val" {
			t.Fatalf("Reauthenticate InitialData ctx = %v, want reauth-val", auth.initCtx)
		}

		c.handleAuth(&packets.AuthPacket{
			Version:    5,
			ReasonCode: packets.AuthReasonContinue,
			Properties: &packets.Properties{
				AuthenticationMethod: "CTX",
				Presence:             packets.PresAuthenticationMethod,
			},
		})
		<-started

		close(connDone)
		select {
		case <-ctxCancelled:
		case <-time.After(time.Second):
			t.Fatal("HandleChallenge context was not cancelled when connection dropped")
		}
	})
}

type completeAuth struct {
	method   string
	complete func(ctx context.Context, authData []byte) error
}

func (a *completeAuth) Method() string                                { return a.method }
func (a *completeAuth) InitialData(_ context.Context) ([]byte, error) { return []byte("init"), nil }
func (a *completeAuth) HandleChallenge(_ context.Context, _ []byte, _ ReasonCode) ([]byte, error) {
	return nil, nil
}
func (a *completeAuth) Complete(ctx context.Context, authData []byte) error {
	if a.complete != nil {
		return a.complete(ctx, authData)
	}
	return nil
}

func TestAuthenticator_CompleteDataAndFailure(t *testing.T) {
	type ctxKey struct{}

	t.Run("connect passes CONNACK authData and ctx, and fails Dial on error", func(t *testing.T) {
		var gotData []byte
		var gotVal any
		wantErr := errors.New("bad server signature")

		dialer := DialFunc(func(context.Context, string, string) (net.Conn, error) {
			cli, srv := net.Pipe()
			go func() {
				defer srv.Close()
				if _, err := packets.ReadPacket(srv, uint8(ProtocolV50), 0); err != nil {
					return
				}
				connack := &packets.ConnackPacket{
					ReturnCode: packets.ConnAccepted,
					Properties: &packets.Properties{
						AuthenticationMethod: "SCRAM",
						AuthenticationData:   []byte("v=server-sig"),
						Presence:             packets.PresAuthenticationMethod,
					},
				}
				_, _ = connack.WriteTo(srv)
			}()
			return cli, nil
		})

		auth := &completeAuth{
			method: "SCRAM",
			complete: func(ctx context.Context, authData []byte) error {
				gotVal = ctx.Value(ctxKey{})
				gotData = append([]byte(nil), authData...)
				return wantErr
			},
		}

		ctx := context.WithValue(context.Background(), ctxKey{}, "dial-val")
		_, err := DialContext(ctx, "tcp://mock:1883",
			WithProtocolVersion(ProtocolV50),
			WithDialer(dialer),
			WithAutoReconnect(false),
			WithAuthenticator(auth),
		)
		if !errors.Is(err, wantErr) {
			t.Fatalf("DialContext err = %v, want wrapping %v", err, wantErr)
		}
		if gotVal != "dial-val" {
			t.Errorf("Complete ctx value = %v, want dial-val", gotVal)
		}
		if string(gotData) != "v=server-sig" {
			t.Errorf("Complete authData = %q, want %q", gotData, "v=server-sig")
		}
	})

	t.Run("reauth passes AUTH success authData and drops connection on error", func(t *testing.T) {
		gotDataCh := make(chan []byte, 1)
		cli, srv := net.Pipe()
		defer cli.Close()
		defer srv.Close()

		opts := defaultOptions("tcp://x")
		opts.ProtocolVersion = ProtocolV50
		opts.Logger = testLogger()
		opts.Authenticator = &completeAuth{
			method: "SCRAM",
			complete: func(_ context.Context, authData []byte) error {
				gotDataCh <- append([]byte(nil), authData...)
				return errors.New("invalid server proof")
			},
		}

		c := &Client{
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
			ReasonCode: packets.AuthReasonSuccess,
			Properties: &packets.Properties{
				AuthenticationMethod: "SCRAM",
				AuthenticationData:   []byte("v=reauth-sig"),
				Presence:             packets.PresAuthenticationMethod,
			},
		})

		select {
		case got := <-gotDataCh:
			if string(got) != "v=reauth-sig" {
				t.Errorf("Complete authData = %q, want %q", got, "v=reauth-sig")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for Complete")
		}

		select {
		case pkt := <-c.outgoing:
			abort, ok := pkt.(*abortPacket)
			if !ok {
				t.Fatalf("expected *abortPacket, got %T", pkt)
			}
			if abort.ReasonCode != uint8(ReasonCodeNotAuthorized) {
				t.Errorf("abort ReasonCode = 0x%02x, want 0x%02x", abort.ReasonCode, ReasonCodeNotAuthorized)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for disconnect on Complete error")
		}
	})
}
