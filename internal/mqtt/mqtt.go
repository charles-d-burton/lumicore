package mqtt

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charles-d-burton/lumicore/internal/tracker"
)

type Config struct {
	Host            string
	Port            int
	Username        string
	Password        string
	ClientID        string
	DiscoveryPrefix string
	BaseTopic       string
}

type Client struct {
	cfg        Config
	log        *slog.Logger
	mu         sync.Mutex
	conn       net.Conn
	br         *bufio.Reader
	stopCh     chan struct{}
	doneCh     chan struct{}
	online     bool
	discovered map[string]bool
}

var nonSlugRe = regexp.MustCompile(`[^a-z0-9_]+`)

func NewClient(cfg Config, log *slog.Logger) *Client {
	if cfg.Port == 0 {
		cfg.Port = 1883
	}
	if cfg.ClientID == "" {
		cfg.ClientID = "lumicore"
	}
	if cfg.DiscoveryPrefix == "" {
		cfg.DiscoveryPrefix = "homeassistant"
	}
	if cfg.BaseTopic == "" {
		cfg.BaseTopic = "lumicore"
	}
	if log == nil {
		log = slog.Default()
	}
	return &Client{cfg: cfg, log: log, discovered: make(map[string]bool)}
}

func (c *Client) Enabled() bool { return strings.TrimSpace(c.cfg.Host) != "" }

func (c *Client) Start(ctx context.Context) {
	if !c.Enabled() {
		return
	}
	c.stopCh = make(chan struct{})
	c.doneCh = make(chan struct{})
	go c.loop(ctx)
}

func (c *Client) Stop() {
	if !c.Enabled() || c.stopCh == nil {
		return
	}
	close(c.stopCh)
	<-c.doneCh
}

func (c *Client) availTopic() string { return c.cfg.BaseTopic + "/status" }

func (c *Client) loop(ctx context.Context) {
	defer close(c.doneCh)
	backoff := 2 * time.Second
	for {
		select {
		case <-ctx.Done():
			c.disconnect()
			return
		case <-c.stopCh:
			c.disconnect()
			return
		default:
		}
		if err := c.connect(); err != nil {
			c.log.Warn("mqtt connect failed", "host", c.cfg.Host, "err", err, "retry_in", backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			case <-c.stopCh:
				return
			}
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			continue
		}
		backoff = 2 * time.Second
		c.log.Info("mqtt connected", "host", c.cfg.Host, "port", c.cfg.Port)
		_ = c.Publish(c.availTopic(), []byte("online"), true)
		c.keepaliveLoop(ctx)
	}
}

func (c *Client) keepaliveLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.disconnect()
			return
		case <-c.stopCh:
			c.disconnect()
			return
		case <-ticker.C:
			if err := c.ping(); err != nil {
				c.log.Warn("mqtt ping failed; reconnecting", "err", err)
				c.closeConn()
				return
			}
		}
	}
}

func (c *Client) connect() error {
	addr := net.JoinHostPort(c.cfg.Host, strconv.Itoa(c.cfg.Port))
	nc, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return err
	}
	_ = nc.SetDeadline(time.Now().Add(10 * time.Second))
	pkt := encodeConnect(c.cfg.ClientID, c.cfg.Username, c.cfg.Password, c.availTopic(), "offline", 60)
	if _, err := nc.Write(pkt); err != nil {
		_ = nc.Close()
		return err
	}
	br := bufio.NewReader(nc)
	var ack [4]byte
	if _, err := io.ReadFull(br, ack[:]); err != nil {
		_ = nc.Close()
		return err
	}
	if ack[0] != 0x20 || ack[1] != 0x02 || ack[3] != 0x00 {
		_ = nc.Close()
		return fmt.Errorf("mqtt CONNACK error: %x", ack)
	}
	_ = nc.SetDeadline(time.Time{})

	c.mu.Lock()
	c.conn = nc
	c.br = br
	c.online = true
	clear(c.discovered)
	c.mu.Unlock()
	return nil
}

func (c *Client) disconnect() {
	_ = c.Publish(c.availTopic(), []byte("offline"), true)
	c.mu.Lock()
	if c.conn != nil {
		_, _ = c.conn.Write([]byte{0xE0, 0x00})
	}
	c.mu.Unlock()
	c.closeConn()
}

func (c *Client) closeConn() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.online = false
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
		c.br = nil
	}
}

func (c *Client) ping() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return errors.New("not connected")
	}
	_ = c.conn.SetDeadline(time.Now().Add(10 * time.Second))
	defer func() { _ = c.conn.SetDeadline(time.Time{}) }()
	if _, err := c.conn.Write([]byte{0xC0, 0x00}); err != nil {
		return err
	}
	var resp [2]byte
	if _, err := io.ReadFull(c.br, resp[:]); err != nil {
		return err
	}
	if resp[0] != 0xD0 || resp[1] != 0x00 {
		return fmt.Errorf("unexpected PINGRESP: %x", resp)
	}
	return nil
}

func (c *Client) Publish(topic string, payload []byte, retain bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.online || c.conn == nil {
		return errors.New("mqtt not connected")
	}
	pkt := encodePublish(topic, payload, retain)
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := c.conn.Write(pkt)
	if err != nil {
		c.online = false
		_ = c.conn.Close()
		c.conn = nil
	}
	return err
}

func (c *Client) PublishRoomSnapshot(serial, friendlyName, area, model string, snap tracker.RoomSnapshot) {
	if !c.Enabled() {
		return
	}
	key := strings.ToLower(strings.TrimSpace(serial))
	if key == "" {
		key = slugify(snap.DID)
	}
	c.ensureDiscovery(key, friendlyName, area, model)

	stateTopic := fmt.Sprintf("%s/%s/state", c.cfg.BaseTopic, key)
	availTopic := fmt.Sprintf("%s/%s/availability", c.cfg.BaseTopic, key)
	if snap.Available {
		_ = c.Publish(availTopic, []byte("online"), true)
	} else {
		_ = c.Publish(availTopic, []byte("offline"), true)
	}
	if payload, err := json.Marshal(snap); err == nil {
		_ = c.Publish(stateTopic, payload, true)
	}
}

func (c *Client) ensureDiscovery(key, friendlyName, area, model string) {
	c.mu.Lock()
	if !c.online || c.discovered[key] {
		c.mu.Unlock()
		return
	}
	c.discovered[key] = true
	c.mu.Unlock()

	if friendlyName == "" {
		friendlyName = "Aqara " + strings.ToUpper(key)
	}
	if model == "" {
		model = "Aqara Device"
	}
	stateTopic := fmt.Sprintf("%s/%s/state", c.cfg.BaseTopic, key)
	devAvail := fmt.Sprintf("%s/%s/availability", c.cfg.BaseTopic, key)
	device := map[string]any{
		"identifiers":   []string{"lumicore_" + key},
		"name":          friendlyName + " (LumiCore)",
		"manufacturer":  "Aqara",
		"model":         model,
		"serial_number": strings.ToUpper(key),
	}
	if area != "" {
		device["suggested_area"] = area
	}
	avail := []map[string]string{{"topic": c.availTopic()}, {"topic": devAvail}}

	c.publishDiscovery("sensor", key+"_people_count", map[string]any{
		"name":                  "People Count",
		"unique_id":             "lumicore_" + key + "_people_count",
		"state_topic":           stateTopic,
		"value_template":        "{{ value_json.people_count }}",
		"json_attributes_topic": stateTopic,
		"state_class":           "measurement",
		"icon":                  "mdi:account-multiple",
		"availability":          avail,
		"availability_mode":     "all",
		"device":                device,
	})
	c.publishDiscovery("binary_sensor", key+"_multiple_people", map[string]any{
		"name":              "Multiple People",
		"unique_id":         "lumicore_" + key + "_multiple_people",
		"state_topic":       stateTopic,
		"value_template":    "{{ 'ON' if value_json.multiple_people else 'OFF' }}",
		"device_class":      "occupancy",
		"icon":              "mdi:account-group",
		"availability":      avail,
		"availability_mode": "all",
		"device":            device,
	})
	c.publishDiscovery("sensor", key+"_cloud_status", map[string]any{
		"name":            "Cloud Status",
		"unique_id":       "lumicore_" + key + "_cloud_status",
		"state_topic":     stateTopic,
		"value_template":  "{{ value_json.cloud_status }}",
		"entity_category": "diagnostic",
		"icon":            "mdi:cloud-check",
		"availability":    []map[string]string{{"topic": c.availTopic()}},
		"device":          device,
	})
}

func (c *Client) publishDiscovery(component, objectID string, cfg map[string]any) {
	topic := fmt.Sprintf("%s/%s/lumicore/%s/config", c.cfg.DiscoveryPrefix, component, objectID)
	if raw, err := json.Marshal(cfg); err == nil {
		_ = c.Publish(topic, raw, true)
	}
}

func encodeConnect(clientID, user, pass, willTopic, willMsg string, keepalive uint16) []byte {
	var vh bytes.Buffer
	writeMQTTString(&vh, "MQTT")
	vh.WriteByte(0x04)
	flags := byte(0x02)
	if willTopic != "" {
		flags |= 0x04 | 0x20
	}
	if user != "" {
		flags |= 0x80
	}
	if pass != "" {
		flags |= 0x40
	}
	vh.WriteByte(flags)
	_ = binary.Write(&vh, binary.BigEndian, keepalive)

	var pl bytes.Buffer
	writeMQTTString(&pl, clientID)
	if willTopic != "" {
		writeMQTTString(&pl, willTopic)
		writeMQTTString(&pl, willMsg)
	}
	if user != "" {
		writeMQTTString(&pl, user)
	}
	if pass != "" {
		writeMQTTString(&pl, pass)
	}

	var out bytes.Buffer
	out.WriteByte(0x10)
	writeRemainingLength(&out, vh.Len()+pl.Len())
	out.Write(vh.Bytes())
	out.Write(pl.Bytes())
	return out.Bytes()
}

func encodePublish(topic string, payload []byte, retain bool) []byte {
	var vh bytes.Buffer
	writeMQTTString(&vh, topic)
	hdr := byte(0x30)
	if retain {
		hdr |= 0x01
	}
	var out bytes.Buffer
	out.WriteByte(hdr)
	writeRemainingLength(&out, vh.Len()+len(payload))
	out.Write(vh.Bytes())
	out.Write(payload)
	return out.Bytes()
}

func writeMQTTString(w *bytes.Buffer, s string) {
	_ = binary.Write(w, binary.BigEndian, uint16(len(s)))
	w.WriteString(s)
}

func writeRemainingLength(w *bytes.Buffer, x int) {
	for {
		encoded := byte(x % 128)
		x /= 128
		if x > 0 {
			encoded |= 0x80
		}
		w.WriteByte(encoded)
		if x == 0 {
			break
		}
	}
}

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonSlugRe.ReplaceAllString(s, "_")
	return strings.Trim(s, "_")
}
