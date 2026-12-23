package packets

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

type plainWriter struct{ bytes.Buffer }

func (w *plainWriter) Write(p []byte) (int, error) { return w.Buffer.Write(p) }

func TestFixedHeader_WriteToRejectsInvalidRemainingLength(t *testing.T) {
	for _, rl := range []int{-1, MaxRemainingLength + 1} {
		h := &FixedHeader{PacketType: PUBLISH, RemainingLength: rl}
		if _, err := h.WriteTo(&bytes.Buffer{}); err == nil {
			t.Errorf("WriteTo(ByteWriter) with RemainingLength=%d succeeded, want error", rl)
		}
		if _, err := h.WriteTo(&plainWriter{}); err == nil {
			t.Errorf("WriteTo(non-ByteWriter) with RemainingLength=%d succeeded, want error", rl)
		}
	}
}

func TestDecodeProperties_RejectsInvalidDomainAndZeroValues(t *testing.T) {
	tests := []struct {
		name string
		raw  []byte
	}{
		{"payload_format_2", []byte{2, PropPayloadFormatIndicator, 2}},
		{"max_qos_2", []byte{2, PropMaximumQoS, 2}},
		{"retain_available_2", []byte{2, PropRetainAvailable, 2}},
		{"receive_maximum_0", []byte{3, PropReceiveMaximum, 0x00, 0x00}},
		{"max_packet_size_0", []byte{5, PropMaximumPacketSize, 0x00, 0x00, 0x00, 0x00}},
		{"subscription_id_0", []byte{2, PropSubscriptionIdentifier, 0x00}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := decodeProperties(tt.raw)
			if _, ok := errors.AsType[*ProtocolError](err); !ok {
				t.Fatalf("decodeProperties(%s) err = %v, want *ProtocolError", tt.name, err)
			}
		})
	}
}

func TestDecodeUnsuback_RejectsV311TrailingBytes(t *testing.T) {
	if _, err := DecodeUnsuback([]byte{0x00, 0x01, 0x80}, 4); err == nil {
		t.Fatal("DecodeUnsuback v3.1.1 accepted trailing byte, want error")
	}
}

type failOnReadAfterHeader struct {
	hdr []byte
	pos int
}

func (r *failOnReadAfterHeader) Read(p []byte) (int, error) {
	if r.pos < len(r.hdr) {
		n := copy(p, r.hdr[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, errors.New("should not read body for unknown packet type")
}

func TestReadPacket_ChecksTypeBeforeReadingBody(t *testing.T) {
	// Reserved packet type 0 with RemainingLength = 100.
	r := &failOnReadAfterHeader{hdr: []byte{0x00, 100}}
	_, err := ReadPacket(r, 5, 1024)
	if _, ok := errors.AsType[*ProtocolError](err); !ok {
		t.Fatalf("ReadPacket error = %v, want *ProtocolError before reading body", err)
	}
	var _ io.Reader = r
}
