package mq

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gonzalop/mq/internal/packets"
)

func TestWriteLoop_StopFlushSkipsStaleAck(t *testing.T) {
	opts := defaultOptions("tcp://mock")
	opts.Logger = testLogger()
	c := newTestClient(opts)

	cli, srv := net.Pipe()
	defer srv.Close()

	// Advance session epoch so epoch 0 is stale.
	c.sessionEpoch.Store(2)
	c.outgoing <- &inboundAck{Packet: &packets.PubackPacket{PacketID: 7}, epoch: 1}
	c.outgoing <- &packets.DisconnectPacket{Version: 4}

	var received []packets.Packet
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			pkt, err := packets.ReadPacket(srv, 4, 0)
			if err != nil {
				return
			}
			received = append(received, pkt)
			if _, ok := pkt.(*packets.DisconnectPacket); ok {
				return
			}
		}
	}()

	close(c.stop)
	c.wg.Add(1)
	go c.runWriteLoop(cli, make(chan struct{}), 0)

	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DISCONNECT")
	}
	cli.Close()
	c.wg.Wait()

	if len(received) != 1 {
		t.Fatalf("wrote %d packets, want 1 (DISCONNECT only): %#v", len(received), received)
	}
	if _, ok := received[0].(*packets.DisconnectPacket); !ok {
		t.Fatalf("wrote %T, want *packets.DisconnectPacket", received[0])
	}
}

func TestConnect_ClearsConnOnHandshakeError(t *testing.T) {
	dialer := DialFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
		cli, srv := net.Pipe()
		go func() {
			defer srv.Close()
			_, _ = packets.ReadPacket(srv, 5, 0)
			_, _ = (&packets.ConnackPacket{
				ReturnCode: uint8(ReasonCodeNotAuthorized),
				Properties: &packets.Properties{},
			}).WriteTo(srv)
		}()
		return cli, nil
	})

	opts := defaultOptions("tcp://mock")
	opts.ProtocolVersion = ProtocolV50
	opts.AutoProtocolVersion = false
	opts.Dialer = dialer
	c := newTestClient(opts)

	if err := c.connect(context.Background()); err == nil {
		t.Fatal("expected connect error on NotAuthorized CONNACK")
	}

	c.connLock.RLock()
	conn := c.conn
	c.connLock.RUnlock()
	if conn != nil {
		t.Error("c.conn must be cleared after failed connect")
	}
}

func TestProcessConnackProperties_EmptyV50PreservesState(t *testing.T) {
	opts := defaultOptions("tcp://mock")
	opts.ProtocolVersion = ProtocolV50
	opts.SessionExpirySet = true
	opts.SessionExpiryInterval = 300
	c := newTestClient(opts)
	c.requestedSessionExpiry = 300

	// First CONNACK assigns a client ID.
	c.processConnackProperties(&packets.ConnackPacket{
		Properties: &packets.Properties{
			Presence:                 packets.PresAssignedClientIdentifier,
			AssignedClientIdentifier: "srv-id-42",
		},
	})
	// Reconnect CONNACK has empty properties (decoded as nil by decodeProperties).
	c.processConnackProperties(&packets.ConnackPacket{Properties: nil})

	if got := c.AssignedClientID(); got != "srv-id-42" {
		t.Errorf("AssignedClientID = %q, want %q", got, "srv-id-42")
	}
	if got := c.SessionExpiryInterval(); got != 300 {
		t.Errorf("SessionExpiryInterval = %d, want 300", got)
	}
}

func TestWithWill_PreservesWillDelayIntervalAcrossOptionOrder(t *testing.T) {
	opts := defaultOptions("tcp://mock")
	props := NewProperties()
	props.ContentType = "text/plain"
	WithWill("status/dev", []byte("offline"), AtLeastOnce, true,
		WithWillDelayInterval(45),
		WithWillProperties(props),
	)(opts)

	if opts.will == nil || opts.will.Properties == nil || opts.will.Properties.WillDelayInterval == nil {
		t.Fatal("expected WillDelayInterval to be preserved")
	}
	if got := *opts.will.Properties.WillDelayInterval; got != 45 {
		t.Errorf("WillDelayInterval = %d, want 45", got)
	}
	if got := opts.will.Properties.ContentType; got != "text/plain" {
		t.Errorf("ContentType = %q, want %q", got, "text/plain")
	}
}

func TestWithProperties_ClonesCallerProperties(t *testing.T) {
	shared := NewProperties()
	shared.ContentType = "text/plain"
	shared.SetUserProperty("k", "v1")

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			opts := &publishOptions{}
			WithProperties(shared)(opts)
			WithUserProperty("extra", "v2")(opts)
		})
	}
	wg.Wait()

	if _, exists := shared.UserProperties["extra"]; exists {
		t.Error("WithProperties aliased caller Properties.UserProperties map")
	}
	if len(shared.UserPropertyList) != 1 {
		t.Errorf("caller UserPropertyList mutated: len=%d, want 1", len(shared.UserPropertyList))
	}

	discOpts := &disconnectOptions{}
	WithDisconnectProperties(shared)(discOpts)
	WithDisconnectSessionExpiry(0)(discOpts)
	if shared.SessionExpiryInterval != nil {
		t.Error("WithDisconnectProperties aliased caller Properties")
	}
}

func TestDial_AssignedClientIDPersistsAcrossReconnect(t *testing.T) {
	const assignedID = "broker-assigned-99"
	var dials atomic.Int32
	secondConnectID := make(chan string, 1)

	dialer := DialFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
		attempt := dials.Add(1)
		cli, srv := net.Pipe()
		go func() {
			defer srv.Close()
			pkt, err := packets.ReadPacket(srv, 5, 1024*1024)
			if err != nil {
				return
			}
			connPkt, ok := pkt.(*packets.ConnectPacket)
			if !ok {
				return
			}
			if attempt == 1 {
				_, _ = (&packets.ConnackPacket{
					ReturnCode: packets.ConnAccepted,
					Properties: &packets.Properties{
						Presence:                 packets.PresAssignedClientIdentifier,
						AssignedClientIdentifier: assignedID,
					},
				}).WriteTo(srv)
				// Drop first connection to force reconnect.
				return
			}
			secondConnectID <- connPkt.ClientID
			_, _ = (&packets.ConnackPacket{
				ReturnCode: packets.ConnAccepted,
				Properties: &packets.Properties{},
			}).WriteTo(srv)
			_, _ = io.Copy(io.Discard, srv)
		}()
		return cli, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	c, err := DialContext(ctx, "tcp://mock:1883",
		WithProtocolVersion(ProtocolV50),
		WithClientID(""),
		WithDialer(dialer),
		WithReconnectBackoff(10*time.Millisecond, 20*time.Millisecond, false),
	)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer func() { _ = c.Disconnect(context.Background()) }()

	select {
	case got := <-secondConnectID:
		if got != assignedID {
			t.Errorf("reconnect CONNECT ClientID = %q, want %q", got, assignedID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect CONNECT")
	}
}
