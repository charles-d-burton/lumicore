package mqtt_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charles-d-burton/lumicore/internal/mqtt"
	"github.com/charles-d-burton/lumicore/internal/tracker"
)

func TestMQTTConnectDiscoveryAndPublish(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var received bytes.Buffer
	connected := make(chan struct{}, 1)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		n, err := conn.Read(buf)
		if err != nil || n == 0 || buf[0] != 0x10 {
			return
		}
		_, _ = conn.Write([]byte{0x20, 0x02, 0x00, 0x00})
		select {
		case connected <- struct{}{}:
		default:
		}
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				mu.Lock()
				received.Write(buf[:n])
				mu.Unlock()
			}
			if err != nil {
				if err != io.EOF {
					return
				}
				return
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	client := mqtt.NewClient(mqtt.Config{
		Host:            host,
		Port:            port,
		DiscoveryPrefix: "homeassistant",
		BaseTopic:       "lumicore",
	}, nil)
	if !client.Enabled() {
		t.Fatalf("expected client to be enabled")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.Start(ctx)
	defer client.Stop()

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for MQTT CONNECT")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := client.Publish("lumicore/test", []byte("hi"), false); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	client.PublishRoomSnapshot("54EF44A1B2C3", "Bedroom", "Bedroom", "PS-S02E", tracker.RoomSnapshot{
		DID:         "lumi1.54ef44a1b2c3",
		Available:   true,
		CloudStatus: tracker.StatusLive,
		PeopleCount: 1,
	})
	client.PublishRoomSnapshot("", "", "", "", tracker.RoomSnapshot{
		DID:         "local2d.Hall/Sensor:1",
		Available:   false,
		CloudStatus: tracker.StatusIdle,
		PeopleCount: 0,
	})

	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	raw := received.String()
	mu.Unlock()

	for _, want := range []string{
		"lumicore/status",
		"homeassistant/sensor/lumicore/54ef44a1b2c3_people_count/config",
		"lumicore/54ef44a1b2c3/state",
		"lumicore/local2d_hall_sensor_1/availability",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("expected MQTT stream to contain %q", want)
		}
	}
}
