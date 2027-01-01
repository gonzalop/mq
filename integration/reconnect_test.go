package mq_test

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gonzalop/mq"
)

// TestAutoReconnect verifies that the client automatically reconnects
// and resubscribes when the connection is lost.
func TestAutoReconnect(t *testing.T) {
	t.Parallel()
	// Use dedicated server because we stop/start it
	server, cleanup := startMosquitto(t, "# Dedicated for reconnect test")
	defer cleanup()

	// Extract port to reuse on restart
	parts := strings.Split(server, ":")
	port := parts[len(parts)-1]

	client, err := mq.Dial(server,
		mq.WithClientID("test-reconnect"),
		mq.WithAutoReconnect(true),
		mq.WithReconnectBackoff(50*time.Millisecond, 1*time.Second, false))
	if err != nil {
		t.Fatalf("Failed to connect: %v", err)
	}
	defer client.Disconnect(context.Background())

	received := make(chan mq.Message, 10)
	var mu sync.Mutex
	var msgCount int

	token := client.Subscribe(context.Background(), "test/reconnect", mq.AtLeastOnce, func(_ context.Context, _ *mq.Client, msg mq.Message) {
		mu.Lock()
		msgCount++
		mu.Unlock()
		received <- msg
	})
	if err := token.Wait(context.Background()); err != nil {
		t.Fatalf("Failed to subscribe: %v", err)
	}

	pubToken := client.Publish(context.Background(), "test/reconnect", []byte("before disconnect"), mq.WithQoS(mq.AtLeastOnce))
	if err := pubToken.Wait(context.Background()); err != nil {
		t.Fatalf("Failed to publish: %v", err)
	}

	select {
	case msg := <-received:
		if string(msg.Payload) != "before disconnect" {
			t.Errorf("Expected 'before disconnect', got %s", string(msg.Payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout waiting for first message")
	}

	// Force disconnect by stopping and restarting Mosquitto
	t.Log("Stopping Mosquitto to simulate connection loss...")
	cleanup()

	time.Sleep(2 * time.Second)

	// Restart Mosquitto on SAME PORT
	t.Log("Restarting Mosquitto...")
	server, cleanup = startMosquitto(t, "# Dedicated for reconnect test restart", port)
	defer cleanup()

	t.Log("Waiting for auto-reconnect...")
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if client.IsConnected() {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !client.IsConnected() {
		t.Fatal("Timeout waiting for auto-reconnect")
	}

	// Publish from a different client to test if the subscription was
	// restored. Resubscription completes in the background with no public
	// signal, so retry until a message gets through.
	publisher, err := mq.Dial(server, mq.WithClientID("test-publisher"))
	if err != nil {
		t.Fatalf("Failed to connect publisher: %v", err)
	}
	defer publisher.Disconnect(context.Background())

	delivered := false
	for deadline := time.Now().Add(10 * time.Second); !delivered && time.Now().Before(deadline); {
		pubToken2 := publisher.Publish(context.Background(), "test/reconnect", []byte("after reconnect"), mq.WithQoS(mq.AtLeastOnce))
		if err := pubToken2.Wait(context.Background()); err != nil {
			t.Fatalf("Failed to publish after reconnect: %v", err)
		}
		select {
		case msg := <-received:
			if string(msg.Payload) != "after reconnect" {
				t.Errorf("Expected 'after reconnect', got %s", string(msg.Payload))
			}
			delivered = true
		case <-time.After(500 * time.Millisecond):
		}
	}
	if !delivered {
		t.Fatal("Timeout waiting for message after reconnect - auto-reconnect or resubscribe failed")
	}
	t.Log("✅ Auto-reconnect and resubscribe successful!")

	// An earlier attempt delivered after its 500ms window would add an extra
	// message, so only a lower bound is meaningful here.
	mu.Lock()
	if msgCount < 2 {
		t.Errorf("Expected at least 2 messages, got %d", msgCount)
	}
	mu.Unlock()
}

// TestAutoReconnect_PreservesAssignedClientIDAndSessionExpiry verifies that
// after an MQTT v5.0 client receives a broker-assigned ClientID, reconnecting
// to the same broker preserves AssignedClientID and SessionExpiryInterval even
// when the reconnect CONNACK omits them.
func TestAutoReconnect_PreservesAssignedClientIDAndSessionExpiry(t *testing.T) {
	t.Parallel()
	server, cleanup := startMosquitto(t, "")
	defer cleanup()

	hostPort := strings.TrimPrefix(server, "tcp://")

	var mu sync.Mutex
	var firstConn net.Conn
	dialCount := 0
	dialer := mq.DialFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", hostPort)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		dialCount++
		if dialCount == 1 {
			firstConn = conn
		}
		mu.Unlock()
		return conn, nil
	})

	connected := make(chan struct{}, 4)
	const wantExpiry = uint32(300)

	client, err := mq.Dial(server,
		mq.WithProtocolVersion(mq.ProtocolV50),
		mq.WithClientID(""),
		mq.WithCleanSession(false),
		mq.WithSessionExpiryInterval(wantExpiry),
		mq.WithAutoReconnect(true),
		mq.WithReconnectBackoff(50*time.Millisecond, 200*time.Millisecond, false),
		mq.WithDialer(dialer),
		mq.WithOnConnect(func(*mq.Client) {
			select {
			case connected <- struct{}{}:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatalf("Failed to connect: %v", err)
	}
	defer client.Disconnect(context.Background())

	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout waiting for initial OnConnect")
	}

	assignedID := client.AssignedClientID()
	if assignedID == "" {
		t.Fatal("Expected broker to assign a non-empty ClientID")
	}
	if got := client.SessionExpiryInterval(); got != wantExpiry {
		t.Fatalf("Initial SessionExpiryInterval = %d, want %d", got, wantExpiry)
	}

	// Drop the TCP connection to force an automatic reconnect to the same broker.
	mu.Lock()
	c1 := firstConn
	mu.Unlock()
	if err := c1.Close(); err != nil {
		t.Fatalf("Failed to close initial conn: %v", err)
	}

	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout waiting for reconnect OnConnect")
	}

	if got := client.AssignedClientID(); got != assignedID {
		t.Errorf("AssignedClientID after reconnect = %q, want %q", got, assignedID)
	}
	if got := client.SessionExpiryInterval(); got != wantExpiry {
		t.Errorf("SessionExpiryInterval after reconnect = %d, want %d", got, wantExpiry)
	}
}
