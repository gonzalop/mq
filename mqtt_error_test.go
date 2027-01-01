package mq

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/gonzalop/mq/internal/packets"
)

func TestError(t *testing.T) {
	t.Run("errors.Is", func(t *testing.T) {
		err := &Error{ReasonCode: ReasonCodeUnspecifiedError}
		if !errors.Is(err, ReasonCodeUnspecifiedError) {
			t.Error("errors.Is should return true for matching code")
		}
		if errors.Is(err, ReasonCodeMalformedPacket) {
			t.Error("errors.Is should return false for different code")
		}
		if errors.Is(errors.New("other"), ReasonCodeUnspecifiedError) {
			t.Error("errors.Is should return false for non-Error")
		}
	})

	t.Run("Error formatting", func(t *testing.T) {
		err := &Error{ReasonCode: ReasonCodeUnspecifiedError, ReasonString: "failed"}
		expected := "mqtt error (0x80): failed"
		if err.Error() != expected {
			t.Errorf("Expected %q, got %q", expected, err.Error())
		}

		errNoMsg := &Error{ReasonCode: ReasonCodeMalformedPacket}
		expectedNoMsg := "mqtt error (0x81)"
		if errNoMsg.Error() != expectedNoMsg {
			t.Errorf("Expected %q, got %q", expectedNoMsg, errNoMsg.Error())
		}
	})
}

func TestError_v5_v3_Compatibility(t *testing.T) {
	setupClient := func(version ProtocolVersion) *Client {
		return &Client{trie: newTopicTrie(),
			opts: &clientOptions{
				ProtocolVersion: version,
				Logger:          defaultOptions("").Logger,
			},
			pending:  make(map[uint16]*pendingOp),
			outgoing: make(chan packets.Packet, 10),
		}
	}

	t.Run("handlePuback MQTT v5 error", func(t *testing.T) {
		c := setupClient(ProtocolV50)
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.PublishPacket{PacketID: 1, QoS: 1}, qos: 1}

		puback := &packets.PubackPacket{PacketID: 1, ReasonCode: 0x80, Version: 5}
		c.handleAck(puback.PacketID, puback.ReasonCode, puback.Properties, 1)

		err := tok.Error()
		if err == nil {
			t.Fatal("Expected error for v5 PUBACK with reason code 0x80, got nil")
		}
		if !errors.Is(err, ReasonCodeUnspecifiedError) {
			t.Errorf("Expected ReasonCodeUnspecifiedError, got %v", err)
		}
	})

	t.Run("handlePuback MQTT v3 ignored reason", func(t *testing.T) {
		c := setupClient(ProtocolV311)
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.PublishPacket{PacketID: 1, QoS: 1}, qos: 1}

		// In v3, the byte at offset 2 is not a reason code (packet is shorter)
		// But our internal struct might have it. Let's ensure logic uses version.
		puback := &packets.PubackPacket{PacketID: 1, ReasonCode: 0x80, Version: 4}
		c.handleAck(puback.PacketID, puback.ReasonCode, puback.Properties, 1)

		if err := tok.Error(); err != nil {
			t.Errorf("Expected nil error for v3 PUBACK, got %v", err)
		}
	})

	t.Run("handleSuback MQTT v5 error", func(t *testing.T) {
		c := setupClient(ProtocolV50)
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.SubscribePacket{PacketID: 1, Topics: []string{"t"}}}

		suback := &packets.SubackPacket{
			PacketID:    1,
			ReturnCodes: []uint8{0x80},
			Version:     5,
		}
		c.handleSuback(suback)

		err := tok.Error()
		if err == nil {
			t.Fatal("Expected error for v5 SUBACK with 0x80")
		}
		if !errors.Is(err, ReasonCodeUnspecifiedError) {
			t.Errorf("Expected ReasonCodeUnspecifiedError, got %v", err)
		}
		if !errors.Is(err, ErrSubscriptionFailed) {
			t.Errorf("Expected error to wrap ErrSubscriptionFailed, got %v", err)
		}
	})

	t.Run("handleSuback MQTT v3 generic error", func(t *testing.T) {
		c := setupClient(ProtocolV311)
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.SubscribePacket{PacketID: 1, Topics: []string{"t"}}}

		suback := &packets.SubackPacket{
			PacketID:    1,
			ReturnCodes: []uint8{0x80}, // 0x80 is Failure in v3 too
			Version:     4,
		}
		c.handleSuback(suback)

		err := tok.Error()
		if err == nil {
			t.Fatal("Expected error")
		}
		if errors.Is(err, ReasonCodeUnspecifiedError) {
			t.Error("Should NOT be Error for v3.1.1")
		}
		if err != ErrSubscriptionFailed {
			t.Errorf("Expected ErrSubscriptionFailed, got %v", err)
		}
	})

	t.Run("handleUnsuback MQTT v5 error", func(t *testing.T) {
		c := setupClient(ProtocolV50)
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.UnsubscribePacket{PacketID: 1, Topics: []string{"t"}}}

		unsuback := &packets.UnsubackPacket{
			PacketID:    1,
			ReasonCodes: []uint8{0x80},
			Version:     5,
		}
		c.handleUnsuback(unsuback)

		err := tok.Error()
		if err == nil {
			t.Fatal("Expected error")
		}
		if !errors.Is(err, ReasonCodeUnspecifiedError) {
			t.Errorf("Expected ReasonCodeUnspecifiedError, got %v", err)
		}
	})

	t.Run("Error with ReasonString", func(t *testing.T) {
		// This simulates the logic in client_connection.go for CONNACK
		err := &Error{
			ReasonCode:   ReasonCodeUnspecifiedError,
			ReasonString: "server busy",
			Parent:       ErrConnectionRefused,
		}

		if err.Error() != "mqtt error (0x80): server busy" {
			t.Errorf("Unexpected error message: %v", err.Error())
		}
		if !errors.Is(err, ErrConnectionRefused) {
			t.Error("Should wrap ErrConnectionRefused")
		}
	})

	t.Run("DisconnectError UserPropertyList", func(t *testing.T) {
		c := setupClient(ProtocolV50)
		c.handleDisconnectPacket(&packets.DisconnectPacket{
			Version:    5,
			ReasonCode: uint8(ReasonCodeServerMoved),
			Properties: &packets.Properties{
				ServerReference: "mqtt://other:1883",
				Presence:        packets.PresServerReference,
				UserProperties: []packets.UserProperty{
					{Key: "route", Value: "a"},
					{Key: "note", Value: "ok"},
					{Key: "route", Value: "b"},
				},
			},
		})

		wantList := []UserProperty{
			{Key: "route", Value: "a"},
			{Key: "note", Value: "ok"},
			{Key: "route", Value: "b"},
		}
		dErr, ok := c.lastDisconnectReason.(*DisconnectError)
		if !ok {
			t.Fatalf("expected *DisconnectError, got %T: %v", c.lastDisconnectReason, c.lastDisconnectReason)
		}
		if !slices.Equal(dErr.UserPropertyList, wantList) {
			t.Fatalf("UserPropertyList = %v, want %v", dErr.UserPropertyList, wantList)
		}
		if dErr.UserProperties["route"] != "b" || dErr.UserProperties["note"] != "ok" {
			t.Fatalf("UserProperties = %v, unexpected values", dErr.UserProperties)
		}
	})
}

type pipeDialer struct {
	conn net.Conn
}

func (d pipeDialer) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	return d.conn, nil
}

func TestRejectedConnackProperties(t *testing.T) {
	t.Run("validateConnack preserves ServerReference, UserProperties, and calls OnServerRedirect", func(t *testing.T) {
		redirected := make(chan string, 1)
		opts := defaultOptions("tcp://localhost:1883")
		opts.ProtocolVersion = ProtocolV50
		opts.OnServerRedirect = func(_ *Client, serverURI string) {
			redirected <- serverURI
		}

		c := &Client{trie: newTopicTrie(), opts: opts}
		clientConn, serverConn := net.Pipe()
		defer serverConn.Close()

		connack := &packets.ConnackPacket{
			ReturnCode: uint8(ReasonCodeUseAnotherServer),
			Properties: &packets.Properties{
				Presence:        packets.PresReasonString | packets.PresServerReference,
				ReasonString:    "use regional broker",
				ServerReference: "mqtts://eu-west.example.com:8883",
				UserProperties: []packets.UserProperty{
					{Key: "region", Value: "eu-west"},
					{Key: "region", Value: "eu-central"},
					{Key: "hint", Value: "tls"},
				},
			},
		}

		err := c.validateConnack(clientConn, connack)
		var mErr *Error
		if !errors.As(err, &mErr) {
			t.Fatalf("expected *Error, got %T: %v", err, err)
		}
		if !errors.Is(err, ReasonCodeUseAnotherServer) {
			t.Errorf("errors.Is(err, ReasonCodeUseAnotherServer) = false, err = %v", err)
		}
		if !errors.Is(err, ErrConnectionRefused) {
			t.Errorf("errors.Is(err, ErrConnectionRefused) = false, err = %v", err)
		}
		if mErr.ReasonString != "use regional broker" {
			t.Errorf("ReasonString = %q, want %q", mErr.ReasonString, "use regional broker")
		}
		if mErr.ServerReference != "mqtts://eu-west.example.com:8883" {
			t.Errorf("ServerReference = %q, want %q", mErr.ServerReference, "mqtts://eu-west.example.com:8883")
		}
		if c.ServerReference() != "mqtts://eu-west.example.com:8883" {
			t.Errorf("client.ServerReference() = %q, want %q", c.ServerReference(), "mqtts://eu-west.example.com:8883")
		}

		wantList := []UserProperty{
			{Key: "region", Value: "eu-west"},
			{Key: "region", Value: "eu-central"},
			{Key: "hint", Value: "tls"},
		}
		if !slices.Equal(mErr.UserPropertyList, wantList) {
			t.Errorf("UserPropertyList = %v, want %v", mErr.UserPropertyList, wantList)
		}
		if mErr.UserProperties["region"] != "eu-central" || mErr.UserProperties["hint"] != "tls" {
			t.Errorf("UserProperties = %v, unexpected map contents", mErr.UserProperties)
		}

		select {
		case gotURI := <-redirected:
			if gotURI != "mqtts://eu-west.example.com:8883" {
				t.Errorf("OnServerRedirect got %q, want %q", gotURI, "mqtts://eu-west.example.com:8883")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for OnServerRedirect callback")
		}
	})

	t.Run("validateConnack leaves properties empty when absent", func(t *testing.T) {
		opts := defaultOptions("tcp://localhost:1883")
		opts.ProtocolVersion = ProtocolV50
		called := make(chan string, 1)
		opts.OnServerRedirect = func(_ *Client, serverURI string) {
			called <- serverURI
		}

		c := &Client{trie: newTopicTrie(), opts: opts}
		clientConn, serverConn := net.Pipe()
		defer serverConn.Close()

		err := c.validateConnack(clientConn, &packets.ConnackPacket{
			ReturnCode: uint8(ReasonCodeNotAuthorized),
		})
		var mErr *Error
		if !errors.As(err, &mErr) {
			t.Fatalf("expected *Error, got %T: %v", err, err)
		}
		if mErr.ServerReference != "" {
			t.Errorf("ServerReference = %q, want empty", mErr.ServerReference)
		}
		if mErr.UserProperties != nil || mErr.UserPropertyList != nil {
			t.Errorf("expected nil UserProperties/UserPropertyList, got %v / %v", mErr.UserProperties, mErr.UserPropertyList)
		}
		select {
		case uri := <-called:
			t.Errorf("unexpected OnServerRedirect call with %q", uri)
		case <-time.After(20 * time.Millisecond):
		}
	})

	t.Run("DialContext returns ServerReference and UserProperties on ServerMoved CONNACK", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		defer serverConn.Close()

		serverErr := make(chan error, 1)
		go func() {
			pkt, err := packets.ReadPacket(serverConn, 5, 0)
			if err != nil {
				serverErr <- err
				return
			}
			if _, ok := pkt.(*packets.ConnectPacket); !ok {
				serverErr <- errors.New("expected CONNECT packet")
				return
			}
			connack := &packets.ConnackPacket{
				ReturnCode: uint8(ReasonCodeServerMoved),
				Properties: &packets.Properties{
					Presence:        packets.PresReasonString | packets.PresServerReference,
					ReasonString:    "moved permanently",
					ServerReference: "tcp://new-broker.example.com:1883",
					UserProperties: []packets.UserProperty{
						{Key: "route", Value: "primary"},
						{Key: "route", Value: "secondary"},
					},
				},
			}
			_, err = connack.WriteTo(serverConn)
			serverErr <- err
		}()

		redirected := make(chan string, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		client, err := DialContext(ctx, "tcp://old-broker.example.com:1883",
			WithProtocolVersion(ProtocolV50),
			WithDialer(pipeDialer{conn: clientConn}),
			WithOnServerRedirect(func(_ *Client, serverURI string) {
				redirected <- serverURI
			}),
		)
		if client != nil {
			t.Fatalf("expected nil client on rejected CONNACK, got %v", client)
		}
		if sErr := <-serverErr; sErr != nil {
			t.Fatalf("mock server error: %v", sErr)
		}

		var mErr *Error
		if !errors.As(err, &mErr) {
			t.Fatalf("expected *Error, got %T: %v", err, err)
		}
		if !errors.Is(err, ReasonCodeServerMoved) {
			t.Errorf("errors.Is(err, ReasonCodeServerMoved) = false, err = %v", err)
		}
		if mErr.ReasonString != "moved permanently" {
			t.Errorf("ReasonString = %q, want %q", mErr.ReasonString, "moved permanently")
		}
		if mErr.ServerReference != "tcp://new-broker.example.com:1883" {
			t.Errorf("ServerReference = %q, want %q", mErr.ServerReference, "tcp://new-broker.example.com:1883")
		}
		wantList := []UserProperty{
			{Key: "route", Value: "primary"},
			{Key: "route", Value: "secondary"},
		}
		if !slices.Equal(mErr.UserPropertyList, wantList) {
			t.Errorf("UserPropertyList = %v, want %v", mErr.UserPropertyList, wantList)
		}
		if mErr.UserProperties["route"] != "secondary" {
			t.Errorf("UserProperties[route] = %q, want %q", mErr.UserProperties["route"], "secondary")
		}

		select {
		case gotURI := <-redirected:
			if gotURI != "tcp://new-broker.example.com:1883" {
				t.Errorf("OnServerRedirect got %q, want %q", gotURI, "tcp://new-broker.example.com:1883")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for OnServerRedirect callback")
		}
	})
}

func TestReasonCodeSpecValues(t *testing.T) {
	tests := []struct {
		name string
		got  ReasonCode
		want uint8
	}{
		{"ServerUnavailable", ReasonCodeServerUnavailable, 0x88},
		{"TopicFilterInvalid", ReasonCodeTopicFilterInvalid, 0x8F},
		{"TopicNameInvalid", ReasonCodeTopicNameInvalid, 0x90},
		{"PacketIdentifierInUse", ReasonCodePacketIdentifierInUse, 0x91},
		{"PacketIdentifierNotFound", ReasonCodePacketIdentifierNotFound, 0x92},
		{"ReceiveMaximumExceeded", ReasonCodeReceiveMaximumExceeded, 0x93},
		{"ConnectionRateExceeded", ReasonCodeConnectionRateExceeded, 0x9F},
		{"SubscriptionIDNotSupported", ReasonCodeSubscriptionIDNotSupported, 0xA1},
		{"WildcardSubNotSupported", ReasonCodeWildcardSubNotSupported, 0xA2},
	}
	for _, tt := range tests {
		if uint8(tt.got) != tt.want {
			t.Errorf("%s = 0x%02X, want 0x%02X", tt.name, uint8(tt.got), tt.want)
		}
		if _, ok := disconnectReasonCodeNames[tt.got]; !ok {
			t.Errorf("%s (0x%02X) missing from disconnectReasonCodeNames", tt.name, uint8(tt.got))
		}
	}
}

func TestDisconnectErrorSessionExpiryInterval(t *testing.T) {
	setupClient := func() *Client {
		return &Client{
			trie:     newTopicTrie(),
			opts:     &clientOptions{ProtocolVersion: ProtocolV50, Logger: defaultOptions("").Logger},
			pending:  make(map[uint16]*pendingOp),
			outgoing: make(chan packets.Packet, 10),
		}
	}

	t.Run("omitted is nil", func(t *testing.T) {
		c := setupClient()
		c.handleDisconnectPacket(&packets.DisconnectPacket{
			Version:    5,
			ReasonCode: uint8(ReasonCodeNormalDisconnect),
			Properties: &packets.Properties{},
		})
		dErr, ok := c.lastDisconnectReason.(*DisconnectError)
		if !ok {
			t.Fatalf("expected *DisconnectError, got %T", c.lastDisconnectReason)
		}
		if dErr.SessionExpiryInterval != nil {
			t.Fatalf("SessionExpiryInterval = %v, want nil", *dErr.SessionExpiryInterval)
		}
	})

	t.Run("explicit zero is non-nil pointer to 0", func(t *testing.T) {
		c := setupClient()
		c.handleDisconnectPacket(&packets.DisconnectPacket{
			Version:    5,
			ReasonCode: uint8(ReasonCodeNormalDisconnect),
			Properties: &packets.Properties{
				SessionExpiryInterval: 0,
				Presence:              packets.PresSessionExpiryInterval,
			},
		})
		dErr, ok := c.lastDisconnectReason.(*DisconnectError)
		if !ok {
			t.Fatalf("expected *DisconnectError, got %T", c.lastDisconnectReason)
		}
		if dErr.SessionExpiryInterval == nil || *dErr.SessionExpiryInterval != 0 {
			t.Fatalf("SessionExpiryInterval = %v, want pointer to 0", dErr.SessionExpiryInterval)
		}
	})

	t.Run("non-zero value preserved", func(t *testing.T) {
		c := setupClient()
		c.handleDisconnectPacket(&packets.DisconnectPacket{
			Version:    5,
			ReasonCode: uint8(ReasonCodeServerMoved),
			Properties: &packets.Properties{
				SessionExpiryInterval: 120,
				Presence:              packets.PresSessionExpiryInterval,
			},
		})
		dErr, ok := c.lastDisconnectReason.(*DisconnectError)
		if !ok {
			t.Fatalf("expected *DisconnectError, got %T", c.lastDisconnectReason)
		}
		if dErr.SessionExpiryInterval == nil || *dErr.SessionExpiryInterval != 120 {
			t.Fatalf("SessionExpiryInterval = %v, want pointer to 120", dErr.SessionExpiryInterval)
		}
	})
}

func TestConnackErrorSentinelWrapping(t *testing.T) {
	tests := []struct {
		name     string
		v3Code   uint8
		v5Code   ReasonCode
		sentinel error
	}{
		{"UnacceptableProtocol", packets.ConnRefusedUnacceptableProtocol, ReasonCodeUnsupportedProtocol, ErrUnacceptableProtocolVersion},
		{"IdentifierRejected", packets.ConnRefusedIdentifierRejected, ReasonCodeClientIdentifierInvalid, ErrIdentifierRejected},
		{"ServerUnavailable", packets.ConnRefusedServerUnavailable, ReasonCodeServerUnavailable, ErrServerUnavailable},
		{"BadUsernameOrPassword", packets.ConnRefusedBadUsernameOrPassword, ReasonCodeBadUsernameOrPassword, ErrBadUsernameOrPassword},
		{"NotAuthorized", packets.ConnRefusedNotAuthorized, ReasonCodeNotAuthorized, ErrNotAuthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c3 := &Client{trie: newTopicTrie(), opts: &clientOptions{ProtocolVersion: ProtocolV311}}
			err3 := c3.validateConnack(nil, &packets.ConnackPacket{ReturnCode: tt.v3Code})
			if !errors.Is(err3, tt.sentinel) {
				t.Errorf("v3.1.1 errors.Is(%v, %v) = false", err3, tt.sentinel)
			}
			if !errors.Is(err3, ErrConnectionRefused) {
				t.Errorf("v3.1.1 errors.Is(%v, ErrConnectionRefused) = false", err3)
			}

			c5 := &Client{trie: newTopicTrie(), opts: &clientOptions{ProtocolVersion: ProtocolV50}}
			err5 := c5.validateConnack(nil, &packets.ConnackPacket{ReturnCode: uint8(tt.v5Code)})
			if !errors.Is(err5, tt.sentinel) {
				t.Errorf("v5.0 errors.Is(%v, %v) = false", err5, tt.sentinel)
			}
			if !errors.Is(err5, ErrConnectionRefused) {
				t.Errorf("v5.0 errors.Is(%v, ErrConnectionRefused) = false", err5)
			}
			if !errors.Is(err5, tt.v5Code) {
				t.Errorf("v5.0 errors.Is(%v, 0x%02X) = false", err5, uint8(tt.v5Code))
			}
		})
	}
}
