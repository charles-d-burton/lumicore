package ws_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/charles-d-burton/lumicore/internal/ws"
)

func TestDialUpgradeEchoAndPing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Upgrade(w, r)
		if err != nil {
			return
		}
		defer c.Close()

		msg, err := c.ReadText(2 * time.Second)
		if err != nil {
			return
		}
		_ = c.WriteText("echo:" + msg)
		_, _ = c.ReadText(2 * time.Second)
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	c, err := ws.Dial(context.Background(), wsURL, http.Header{"X-Test": []string{"1"}}, nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer c.Close()

	large := strings.Repeat("lumicore-", 200)
	if err := c.WriteText(large); err != nil {
		t.Fatalf("WriteText failed: %v", err)
	}
	got, err := c.ReadText(2 * time.Second)
	if err != nil {
		t.Fatalf("ReadText failed: %v", err)
	}
	if got != "echo:"+large {
		t.Fatalf("unexpected echo length: got %d want %d", len(got), len("echo:"+large))
	}
	if err := c.WriteTextBytes([]byte("raw-bytes")); err != nil {
		t.Fatalf("WriteTextBytes failed: %v", err)
	}
	if err := c.Ping(); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
}
