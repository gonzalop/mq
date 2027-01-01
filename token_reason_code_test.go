package mq

import (
	"errors"
	"testing"
	"time"

	"github.com/gonzalop/mq/internal/packets"
)

func TestTokenReasonCode_Puback(t *testing.T) {
	setupV5Client := func() *Client {
		opts := defaultOptions("tcp://localhost:1883")
		opts.ProtocolVersion = ProtocolV50
		return &Client{trie: newTopicTrie(),
			pending: make(map[uint16]*pendingOp),
			opts:    opts,
		}
	}

	t.Run("success", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.PublishPacket{PacketID: 1, QoS: 1}, qos: 1}

		p := &packets.PubackPacket{PacketID: 1, ReasonCode: 0x00, Version: 5}
		c.handleAck(p.PacketID, p.ReasonCode, p.Properties, 1)

		if tok.ReasonCode() != ReasonCodeSuccess {
			t.Errorf("expected ReasonCodeSuccess, got 0x%02X", tok.ReasonCode())
		}
		if tok.Error() != nil {
			t.Errorf("expected nil error, got %v", tok.Error())
		}
	})

	t.Run("no matching subscribers", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.PublishPacket{PacketID: 1, QoS: 1}, qos: 1}

		p := &packets.PubackPacket{PacketID: 1, ReasonCode: 0x10, Version: 5}
		c.handleAck(p.PacketID, p.ReasonCode, p.Properties, 1)

		if tok.ReasonCode() != ReasonCodeNoMatchingSubscribers {
			t.Errorf("expected ReasonCodeNoMatchingSubscribers (0x10), got 0x%02X", tok.ReasonCode())
		}
		if tok.Error() != nil {
			t.Errorf("expected nil error for non-error reason code, got %v", tok.Error())
		}
	})

	t.Run("error reason code", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.PublishPacket{PacketID: 1, QoS: 1}, qos: 1}

		p := &packets.PubackPacket{PacketID: 1, ReasonCode: 0x80, Version: 5}
		c.handleAck(p.PacketID, p.ReasonCode, p.Properties, 1)

		if tok.ReasonCode() != ReasonCodeUnspecifiedError {
			t.Errorf("expected ReasonCodeUnspecifiedError (0x80), got 0x%02X", tok.ReasonCode())
		}
		if tok.Error() == nil {
			t.Error("expected error for reason code >= 0x80")
		}
	})

	t.Run("v3 does not set reason code", func(t *testing.T) {
		opts := defaultOptions("tcp://localhost:1883")
		opts.ProtocolVersion = ProtocolV311
		c := &Client{trie: newTopicTrie(),
			pending: make(map[uint16]*pendingOp),
			opts:    opts,
		}
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.PublishPacket{PacketID: 1, QoS: 1}, qos: 1}

		p := &packets.PubackPacket{PacketID: 1, ReasonCode: 0x10, Version: 4}
		c.handleAck(p.PacketID, p.ReasonCode, p.Properties, 1)

		if tok.ReasonCode() != ReasonCodeSuccess {
			t.Errorf("v3 should leave reason code as default (0x00), got 0x%02X", tok.ReasonCode())
		}
	})
}

func TestTokenReasonCode_Pubcomp(t *testing.T) {
	setupV5Client := func() *Client {
		opts := defaultOptions("tcp://localhost:1883")
		opts.ProtocolVersion = ProtocolV50
		return &Client{trie: newTopicTrie(),
			pending: make(map[uint16]*pendingOp),
			opts:    opts,
		}
	}

	t.Run("success", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.PubrelPacket{PacketID: 1}, qos: 2}
		c.inFlightCount = 1

		p := &packets.PubcompPacket{PacketID: 1, ReasonCode: 0x00}
		c.handleAck(p.PacketID, p.ReasonCode, p.Properties, 2)

		if tok.ReasonCode() != ReasonCodeSuccess {
			t.Errorf("expected ReasonCodeSuccess, got 0x%02X", tok.ReasonCode())
		}
	})

	t.Run("error reason code", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.PubrelPacket{PacketID: 1}, qos: 2}
		c.inFlightCount = 1

		p := &packets.PubcompPacket{PacketID: 1, ReasonCode: 0x92}
		c.handleAck(p.PacketID, p.ReasonCode, p.Properties, 2)

		if tok.ReasonCode() != ReasonCode(0x92) {
			t.Errorf("expected reason code 0x92, got 0x%02X", tok.ReasonCode())
		}
		if tok.Error() == nil {
			t.Error("expected error for reason code >= 0x80")
		}
	})
}

func TestTokenReasonCode_Pubrec(t *testing.T) {
	setupV5Client := func() *Client {
		opts := defaultOptions("tcp://localhost:1883")
		opts.ProtocolVersion = ProtocolV50
		return &Client{trie: newTopicTrie(),
			pending:  make(map[uint16]*pendingOp),
			opts:     opts,
			outgoing: make(chan packets.Packet, 10),
		}
	}

	t.Run("success sets reason code without completing token", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{
			token:  tok,
			qos:    2,
			packet: &packets.PublishPacket{PacketID: 1, QoS: 2},
		}

		c.handlePubrec(&packets.PubrecPacket{PacketID: 1, ReasonCode: 0x10, Version: 5})

		// Token should NOT be completed yet (QoS 2 flow continues with PUBREL/PUBCOMP)
		select {
		case <-tok.Done():
			t.Error("token should not be completed after PUBREC success")
		default:
		}

		// But reason code should be set
		if tok.reasonCode != ReasonCodeNoMatchingSubscribers {
			t.Errorf("expected ReasonCodeNoMatchingSubscribers (0x10), got 0x%02X", tok.reasonCode)
		}
	})

	t.Run("error completes token with reason code", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{
			token:  tok,
			qos:    2,
			packet: &packets.PublishPacket{PacketID: 1, QoS: 2},
		}
		c.inFlightCount = 1

		c.handlePubrec(&packets.PubrecPacket{PacketID: 1, ReasonCode: 0x80, Version: 5})

		if c.inFlightCount != 0 {
			t.Errorf("expected inFlightCount = 0 after rejected PUBREC, got %d", c.inFlightCount)
		}

		select {
		case <-tok.Done():
			if tok.ReasonCode() != ReasonCodeUnspecifiedError {
				t.Errorf("expected 0x80, got 0x%02X", tok.ReasonCode())
			}
			if tok.Error() == nil {
				t.Error("expected error")
			}
		case <-time.After(100 * time.Millisecond):
			t.Error("token should be completed")
		}
	})
}

func TestTokenReasonCode_Suback(t *testing.T) {
	setupV5Client := func() *Client {
		opts := defaultOptions("tcp://localhost:1883")
		opts.ProtocolVersion = ProtocolV50
		return &Client{trie: newTopicTrie(),
			pending:       make(map[uint16]*pendingOp),
			subscriptions: make(map[string]subscriptionEntry),
			opts:          opts,
		}
	}

	t.Run("granted QoS 0", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.SubscribePacket{Topics: []string{"t"}}}

		c.handleSuback(&packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0x00}, Version: 5})

		if tok.ReasonCode() != ReasonCodeGrantedQoS0 {
			t.Errorf("expected ReasonCodeGrantedQoS0 (0x00), got 0x%02X", tok.ReasonCode())
		}
	})

	t.Run("granted QoS 1", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.SubscribePacket{Topics: []string{"t"}}}

		c.handleSuback(&packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0x01}, Version: 5})

		if tok.ReasonCode() != ReasonCodeGrantedQoS1 {
			t.Errorf("expected ReasonCodeGrantedQoS1 (0x01), got 0x%02X", tok.ReasonCode())
		}
		if tok.Error() != nil {
			t.Errorf("expected nil error, got %v", tok.Error())
		}
	})

	t.Run("granted QoS 2", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.SubscribePacket{Topics: []string{"t"}}}

		c.handleSuback(&packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0x02}, Version: 5})

		if tok.ReasonCode() != ReasonCodeGrantedQoS2 {
			t.Errorf("expected ReasonCodeGrantedQoS2 (0x02), got 0x%02X", tok.ReasonCode())
		}
	})

	t.Run("subscription failure", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.SubscribePacket{Topics: []string{"t"}}}

		c.handleSuback(&packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0x87}, Version: 5})

		if tok.ReasonCode() != ReasonCodeNotAuthorized {
			t.Errorf("expected ReasonCodeNotAuthorized (0x87), got 0x%02X", tok.ReasonCode())
		}
		if tok.Error() == nil {
			t.Error("expected error for reason code >= 0x80")
		}
	})

	t.Run("v3 granted QoS", func(t *testing.T) {
		opts := defaultOptions("tcp://localhost:1883")
		opts.ProtocolVersion = ProtocolV311
		c := &Client{trie: newTopicTrie(),
			pending:       make(map[uint16]*pendingOp),
			subscriptions: make(map[string]subscriptionEntry),
			opts:          opts,
		}
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.SubscribePacket{Topics: []string{"t"}}}

		c.handleSuback(&packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0x01}, Version: 4})

		// v3 SUBACK return codes (0x00-0x02) are set regardless of version
		if tok.ReasonCode() != ReasonCodeGrantedQoS1 {
			t.Errorf("expected 0x01 even for v3, got 0x%02X", tok.ReasonCode())
		}
	})
}

func TestTokenReasonCode_Unsuback(t *testing.T) {
	setupV5Client := func() *Client {
		opts := defaultOptions("tcp://localhost:1883")
		opts.ProtocolVersion = ProtocolV50
		return &Client{trie: newTopicTrie(),
			pending: make(map[uint16]*pendingOp),
			opts:    opts,
		}
	}

	t.Run("success", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{
			token:  tok,
			packet: &packets.UnsubscribePacket{Topics: []string{"t"}},
		}

		c.handleUnsuback(&packets.UnsubackPacket{PacketID: 1, ReasonCodes: []uint8{0x00}, Version: 5})

		if tok.ReasonCode() != ReasonCodeSuccess {
			t.Errorf("expected ReasonCodeSuccess, got 0x%02X", tok.ReasonCode())
		}
	})

	t.Run("no subscription existed", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{
			token:  tok,
			packet: &packets.UnsubscribePacket{Topics: []string{"t"}},
		}

		c.handleUnsuback(&packets.UnsubackPacket{PacketID: 1, ReasonCodes: []uint8{0x11}, Version: 5})

		if tok.ReasonCode() != ReasonCodeNoSubscriptionExisted {
			t.Errorf("expected ReasonCodeNoSubscriptionExisted (0x11), got 0x%02X", tok.ReasonCode())
		}
		if tok.Error() != nil {
			t.Errorf("expected nil error for non-error reason code, got %v", tok.Error())
		}
	})

	t.Run("error reason code", func(t *testing.T) {
		c := setupV5Client()
		tok := newToken()
		c.pending[1] = &pendingOp{
			token:  tok,
			packet: &packets.UnsubscribePacket{Topics: []string{"t"}},
		}

		c.handleUnsuback(&packets.UnsubackPacket{PacketID: 1, ReasonCodes: []uint8{0x80}, Version: 5})

		if tok.ReasonCode() != ReasonCodeUnspecifiedError {
			t.Errorf("expected 0x80, got 0x%02X", tok.ReasonCode())
		}
		if tok.Error() == nil {
			t.Error("expected error")
		}
	})
}

func TestTokenReasonCode_Default(t *testing.T) {
	tok := newToken()
	if tok.ReasonCode() != ReasonCodeSuccess {
		t.Errorf("new token should have default reason code 0x00, got 0x%02X", tok.ReasonCode())
	}
	if tok.Properties() != nil {
		t.Errorf("new token should have nil properties, got %+v", tok.Properties())
	}
}

func TestToken_Properties(t *testing.T) {
	setupClient := func(ver ProtocolVersion) *Client {
		opts := defaultOptions("tcp://localhost:1883")
		opts.ProtocolVersion = ver
		return &Client{
			trie:     newTopicTrie(),
			pending:  make(map[uint16]*pendingOp),
			outgoing: make(chan packets.Packet, 10),
			opts:     opts,
		}
	}

	ackProps := &packets.Properties{
		ReasonString: "quota warning",
		Presence:     packets.PresReasonString,
		UserProperties: []packets.UserProperty{
			{Key: "trace", Value: "a"},
			{Key: "trace", Value: "b"},
		},
	}

	checkProps := func(t *testing.T, props *Properties) {
		t.Helper()
		if props == nil {
			t.Fatal("expected non-nil Properties")
		}
		if props.ReasonString != "quota warning" {
			t.Errorf("ReasonString = %q, want %q", props.ReasonString, "quota warning")
		}
		if props.UserProperties["trace"] != "b" {
			t.Errorf("UserProperties[trace] = %q, want %q", props.UserProperties["trace"], "b")
		}
		if len(props.UserPropertyList) != 2 || props.UserPropertyList[0].Value != "a" || props.UserPropertyList[1].Value != "b" {
			t.Errorf("UserPropertyList = %+v, want [{trace a} {trace b}]", props.UserPropertyList)
		}
	}

	checkErrProps := func(t *testing.T, err error, wantRC ReasonCode) {
		t.Helper()
		var mqErr *Error
		if !errors.As(err, &mqErr) {
			t.Fatalf("expected *Error, got %T: %v", err, err)
		}
		if mqErr.ReasonCode != wantRC {
			t.Errorf("Error.ReasonCode = 0x%02X, want 0x%02X", mqErr.ReasonCode, wantRC)
		}
		if mqErr.ReasonString != "quota warning" {
			t.Errorf("Error.ReasonString = %q, want %q", mqErr.ReasonString, "quota warning")
		}
		if len(mqErr.UserPropertyList) != 2 || mqErr.UserProperties["trace"] != "b" {
			t.Errorf("Error user properties = %+v / %+v", mqErr.UserProperties, mqErr.UserPropertyList)
		}
	}

	t.Run("PUBACK success and error", func(t *testing.T) {
		c := setupClient(ProtocolV50)
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.PublishPacket{QoS: 1}}
		c.inFlightCount = 1
		c.handleAck(1, 0x00, ackProps, 1)
		checkProps(t, tok.Properties())

		tokErr := newToken()
		c.pending[2] = &pendingOp{token: tokErr, packet: &packets.PublishPacket{QoS: 1}}
		c.inFlightCount = 1
		c.handleAck(2, 0x97, ackProps, 1)
		checkProps(t, tokErr.Properties())
		checkErrProps(t, tokErr.Error(), ReasonCodeQuotaExceeded)
	})

	t.Run("PUBREC error and PUBCOMP success", func(t *testing.T) {
		c := setupClient(ProtocolV50)
		tokErr := newToken()
		c.pending[1] = &pendingOp{token: tokErr, packet: &packets.PublishPacket{QoS: 2}}
		c.inFlightCount = 1
		c.handlePubrec(&packets.PubrecPacket{PacketID: 1, ReasonCode: 0x87, Properties: ackProps, Version: 5})
		checkProps(t, tokErr.Properties())
		checkErrProps(t, tokErr.Error(), ReasonCodeNotAuthorized)

		tokComp := newToken()
		c.pending[2] = &pendingOp{token: tokComp, packet: &packets.PubrelPacket{PacketID: 2}}
		c.inFlightCount = 1
		c.handleAck(2, 0x00, ackProps, 2)
		checkProps(t, tokComp.Properties())
	})

	t.Run("SUBACK and UNSUBACK", func(t *testing.T) {
		c := setupClient(ProtocolV50)
		subTok := newToken()
		c.pending[1] = &pendingOp{token: subTok, packet: &packets.SubscribePacket{Topics: []string{"t"}}}
		c.handleSuback(&packets.SubackPacket{PacketID: 1, ReturnCodes: []uint8{0x87}, Properties: ackProps, Version: 5})
		checkProps(t, subTok.Properties())
		checkErrProps(t, subTok.Error(), ReasonCodeNotAuthorized)

		unsubTok := newToken()
		c.pending[2] = &pendingOp{token: unsubTok, packet: &packets.UnsubscribePacket{Topics: []string{"t"}}}
		c.handleUnsuback(&packets.UnsubackPacket{PacketID: 2, ReasonCodes: []uint8{0x80}, Properties: ackProps, Version: 5})
		checkProps(t, unsubTok.Properties())
		checkErrProps(t, unsubTok.Error(), ReasonCodeUnspecifiedError)
	})

	t.Run("v3.1.1 leaves properties nil", func(t *testing.T) {
		c := setupClient(ProtocolV311)
		tok := newToken()
		c.pending[1] = &pendingOp{token: tok, packet: &packets.PublishPacket{QoS: 1}}
		c.inFlightCount = 1
		c.handleAck(1, 0x00, ackProps, 1)
		if tok.Properties() != nil {
			t.Errorf("v3.1.1 should leave Properties nil, got %+v", tok.Properties())
		}
	})
}
