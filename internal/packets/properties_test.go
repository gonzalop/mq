package packets

import (
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestProperties(t *testing.T) {
	tests := []struct {
		name     string
		props    *Properties
		expected *Properties // If nil, expect same as props
	}{
		{
			name:  "Nil properties",
			props: nil,
		},
		{
			name:  "Empty properties",
			props: &Properties{},
		},
		{
			name: "Basic properties",
			props: &Properties{
				PayloadFormatIndicator: 1,
				MessageExpiryInterval:  60,
				ContentType:            "application/json",
				ReasonString:           "user desc",
				Presence:               PresPayloadFormatIndicator | PresMessageExpiryInterval | PresContentType | PresReasonString,
			},
		},
		{
			name: "User properties",
			props: &Properties{
				UserProperties: []UserProperty{
					{Key: "key1", Value: "val1"},
					{Key: "key2", Value: "val2"},
				},
			},
		},
		{
			name: "All properties",
			props: &Properties{
				PayloadFormatIndicator:          1,
				MessageExpiryInterval:           3600,
				ContentType:                     "text/plain",
				ResponseTopic:                   "resp/topic",
				CorrelationData:                 []byte("12345"),
				SubscriptionIdentifier:          []uint32{1, 2},
				SessionExpiryInterval:           7200,
				AssignedClientIdentifier:        "client-assigned",
				ServerKeepAlive:                 120,
				AuthenticationMethod:            "oauth",
				AuthenticationData:              []byte("token"),
				RequestProblemInformation:       1,
				WillDelayInterval:               30,
				RequestResponseInformation:      0,
				ResponseInformation:             "resp-info",
				ServerReference:                 "server-ref",
				ReasonString:                    "reason",
				ReceiveMaximum:                  100,
				TopicAliasMaximum:               10,
				TopicAlias:                      5,
				MaximumQoS:                      1,
				RetainAvailable:                 true,
				UserProperties:                  []UserProperty{{Key: "k", Value: "v"}},
				MaximumPacketSize:               1024,
				WildcardSubscriptionAvailable:   true,
				SubscriptionIdentifierAvailable: true,
				SharedSubscriptionAvailable:     true,
				Presence: PresPayloadFormatIndicator |
					PresMessageExpiryInterval |
					PresContentType |
					PresResponseTopic |
					PresSessionExpiryInterval |
					PresAssignedClientIdentifier |
					PresServerKeepAlive |
					PresAuthenticationMethod |
					PresRequestProblemInformation |
					PresWillDelayInterval |
					PresRequestResponseInformation |
					PresResponseInformation |
					PresServerReference |
					PresReasonString |
					PresReceiveMaximum |
					PresTopicAliasMaximum |
					PresTopicAlias |
					PresMaximumQoS |
					PresRetainAvailable |
					PresMaximumPacketSize |
					PresWildcardSubscriptionAvailable |
					PresSubscriptionIdentifierAvailable |
					PresSharedSubscriptionAvailable |
					PresCorrelationData |
					PresAuthenticationData,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Encode
			encoded := encodeProperties(tt.props)
			if got, want := tt.props.encodedSize(), len(encoded); got != want {
				t.Errorf("encodedSize() = %d, want %d", got, want)
			}

			// Decode
			// Handle nil/empty case: encode returns nil or empty slice, decode should handle it
			if len(encoded) == 0 {
				if tt.props != nil && !isEmpty(tt.props) {
					t.Fatal("encoded bytes empty but props not empty")
				}
				// Decoding empty/nil byte slice depends on how decodeProperties handles it.
				// decodeProperties expects [Length] [Props...].
				// encodeProperties adds Length.
				// If props is nil, encodeProperties returns nil.
				if tt.props == nil && encoded != nil {
					t.Errorf("expected nil encoded for nil props, got %v", encoded)
				}
				return
			}

			decoded, n, err := decodeProperties(encoded)
			if err != nil {
				t.Fatalf("failed to decode: %v", err)
			}
			if n != len(encoded) {
				t.Errorf("decoded length = %d, want %d", n, len(encoded))
			}

			// Compare
			expected := tt.expected
			if expected == nil {
				expected = tt.props
			}

			if !compareProperties(decoded, expected) {
				// Special case: if expected is nil but decoded is empty struct (all fields nil/zero), treat as equal
				if expected == nil && isEmpty(decoded) {
					return
				}
				t.Errorf("decoded properties mismatch.\nGot: %+v\nWant: %+v", decoded, expected)
			}
		})
	}
}

func isEmpty(p *Properties) bool {
	if p == nil {
		return true
	}
	return p.Presence == 0 && len(p.UserProperties) == 0 && len(p.CorrelationData) == 0 && len(p.SubscriptionIdentifier) == 0 && len(p.AuthenticationData) == 0
}

// compareProperties compares two Properties structs.
func compareProperties(a, b *Properties) bool {
	if isEmpty(a) && isEmpty(b) {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}

func TestDecodePropertiesErrors(t *testing.T) {
	tests := []struct {
		name string
		buf  []byte
	}{
		{
			name: "Buffer too short for length",
			buf:  []byte{},
		},
		{
			name: "Buffer too short for data",
			buf:  []byte{0x05, 0x01, 0x01}, // Length 5, but only 2 bytes of data
		},
		{
			name: "Unsupported property ID",
			buf:  []byte{0x02, 0xFF, 0x00}, // Length 2, ID 0xFF (unsupported)
		},
		{
			name: "Duplicate property ID",
			buf:  []byte{0x04, 0x01, 0x01, 0x01, 0x01}, // Length 4, ID 0x01 (PayloadFormatIndicator) twice
		},
		{
			name: "Malformed property (byte)",
			buf:  []byte{0x01, 0x01}, // Length 1, ID 0x01, missing value
		},
		{
			name: "Malformed property (string)",
			buf:  []byte{0x02, 0x03, 0x00}, // Length 2, ID 0x03 (ContentType), length prefix 0x0001 but missing byte
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := decodeProperties(tt.buf)
			if err == nil {
				t.Error("expected error, got nil")
			}
		})
	}
}

func TestWillDelayIntervalEncoding(t *testing.T) {
	props := &Properties{
		WillDelayInterval: 2,
		Presence:          PresWillDelayInterval,
	}

	encoded := encodeProperties(props)

	// Expected: [Length] [ID] [Value]
	// Length: 5 (1 for ID + 4 for value)
	// ID: 0x18
	// Value: 0x00 0x00 0x00 0x02
	expected := []byte{0x05, 0x18, 0x00, 0x00, 0x00, 0x02}

	if !reflect.DeepEqual(encoded, expected) {
		t.Errorf("encoded bytes mismatch.\nGot:  %02x\nWant: %02x", encoded, expected)
	}

	// Verify decoding
	decoded, _, err := decodeProperties(encoded)
	if err != nil {
		t.Fatalf("failed to decode: %v", err)
	}
	if decoded.WillDelayInterval != 2 {
		t.Errorf("decoded WillDelayInterval = %d, want 2", decoded.WillDelayInterval)
	}
	if decoded.Presence&PresWillDelayInterval == 0 {
		t.Error("PresWillDelayInterval not set in decoded properties")
	}
}

func TestDecodeUnsupportedPropertyIDs(t *testing.T) {
	unsupportedIDs := []byte{0x00, 0x14, 0x1B, 0x1D, 0x1E, 0x20, 0x04, 0x2B, 0xFF}
	for _, id := range unsupportedIDs {
		t.Run(fmt.Sprintf("ID_0x%02x", id), func(t *testing.T) {
			// Length = 2, ID = id, dummy byte = 0x01
			buf := []byte{0x02, id, 0x01}
			_, _, err := decodeProperties(buf)
			if err == nil {
				t.Fatalf("expected error for unsupported property ID 0x%02x, got nil", id)
			}
		})
	}
}

func TestPacketEncodedSize(t *testing.T) {
	largeProps := &Properties{
		ContentType: "application/octet-stream",
		UserProperties: []UserProperty{
			{Key: "long-key", Value: strings.Repeat("x", 200)},
		},
		SubscriptionIdentifier: []uint32{16384},
		Presence:               PresContentType,
	}
	if got, want := largeProps.encodedSize(), len(encodeProperties(largeProps)); got != want {
		t.Fatalf("largeProps.encodedSize() = %d, want %d", got, want)
	}

	pkts := []struct {
		name string
		pkt  Packet
	}{
		{
			name: "PUBLISH v3 QoS 0",
			pkt:  &PublishPacket{Topic: "sensors/temp", Payload: []byte("21.5"), QoS: 0, Version: 4},
		},
		{
			name: "PUBLISH v5 QoS 1 with large properties",
			pkt:  &PublishPacket{Topic: "sensors/temp", Payload: make([]byte, 200), QoS: 1, PacketID: 7, Version: 5, Properties: largeProps},
		},
		{
			name: "SUBSCRIBE v3",
			pkt:  &SubscribePacket{PacketID: 1, Topics: []string{"a/b", "c/#"}, QoS: []uint8{0, 1}, Version: 4},
		},
		{
			name: "SUBSCRIBE v5 with properties",
			pkt:  &SubscribePacket{PacketID: 2, Topics: []string{"a/b"}, QoS: []uint8{2}, Version: 5, Properties: largeProps},
		},
		{
			name: "UNSUBSCRIBE v3",
			pkt:  &UnsubscribePacket{PacketID: 3, Topics: []string{"a/b", "c/d"}, Version: 4},
		},
		{
			name: "UNSUBSCRIBE v5 with properties",
			pkt:  &UnsubscribePacket{PacketID: 4, Topics: []string{"a/b"}, Version: 5, Properties: largeProps},
		},
	}

	for _, tc := range pkts {
		t.Run(tc.name, func(t *testing.T) {
			written, err := tc.pkt.WriteTo(io.Discard)
			if err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			var got int
			switch p := tc.pkt.(type) {
			case *PublishPacket:
				got = p.EncodedSize()
			case *SubscribePacket:
				got = p.EncodedSize()
			case *UnsubscribePacket:
				got = p.EncodedSize()
			}
			if int64(got) != written {
				t.Errorf("EncodedSize() = %d, WriteTo = %d", got, written)
			}
		})
	}
}
