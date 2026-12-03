package tracker_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/tracker"
	"github.com/charles-d-burton/lumicore/internal/ws"
)

func TestPersonFilterMaskingClusteringDwellAndStale(t *testing.T) {
	f := tracker.NewPersonFilter(tracker.FilterConfig{
		MinSeparationBlocks: 2.5,
		DwellIncrease:       6 * time.Second,
		DwellDecrease:       4 * time.Second,
		StaleTimeout:        10 * time.Second,
	})
	f.SetZones([]aqara.Zone{
		{Name: "Desk", RegionType: aqara.RegionDetection, BlockList: []int{aqara.BlockID(2, 2), aqara.BlockID(2, 3)}},
		{Name: "Bed", RegionType: aqara.RegionDetection, BlockList: []int{aqara.BlockID(10, 10)}},
		{Name: "Fan", RegionType: aqara.RegionInterference, BlockList: []int{aqara.BlockID(5, 5)}},
	})

	t0 := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	// Split-dot ghost of 1 person (2.2, 2.2) + (3.1, 2.2) (<2.5 blocks apart) + 1 fan interference target -> 1 cluster!
	frame1 := []aqara.RawTarget{
		{ID: 1, TargetType: aqara.TargetPerson, Col: 2.2, Row: 2.2},
		{ID: 2, TargetType: aqara.TargetPerson, Col: 3.1, Row: 2.2},
		{ID: 3, TargetType: aqara.TargetPerson, Col: 5.5, Row: 5.5},       // masked by Fan interference zone
		{ID: 4, TargetType: aqara.TargetInterference, Col: 10.5, Row: 10.5}, // targetType=1 ignored
	}
	f.Ingest(t0, frame1)
	// Fast 0->1 ramp uses DwellIncrease/3 = 2s
	f.Ingest(t0.Add(2*time.Second), frame1)
	snap := f.Snapshot("did", tracker.StatusLive, true, true)
	if snap.PeopleCount != 1 || snap.ClusteredCount != 1 || snap.MultiplePeople {
		t.Fatalf("expected 1 filtered person after split-dot merge, got %+v", snap)
	}
	if snap.ZoneCounts["Desk"] != 1 {
		t.Fatalf("expected Desk count 1, got %+v", snap.ZoneCounts)
	}

	// Second real person far away at Bed (10.5, 10.5): requires full DwellIncrease (6s)
	frame2 := []aqara.RawTarget{
		{ID: 1, TargetType: aqara.TargetPerson, Col: 2.2, Row: 2.2},
		{ID: 5, TargetType: aqara.TargetPerson, Col: 10.5, Row: 10.5},
	}
	f.Ingest(t0.Add(3*time.Second), frame2)
	if s := f.Snapshot("did", tracker.StatusLive, true, true); s.PeopleCount != 1 {
		t.Fatalf("should still be 1 before dwell increase completes, got %d", s.PeopleCount)
	}
	f.Ingest(t0.Add(9*time.Second), frame2)
	snap = f.Snapshot("did", tracker.StatusLive, true, true)
	if snap.PeopleCount != 2 || !snap.MultiplePeople || snap.ZoneCounts["Bed"] != 1 {
		t.Fatalf("expected 2 people after 6s dwell, got %+v", snap)
	}

	// Drop to 1 person requires DwellDecrease (4s)
	f.Ingest(t0.Add(10*time.Second), frame1)
	if s := f.Snapshot("did", tracker.StatusLive, true, true); s.PeopleCount != 2 {
		t.Fatalf("should hold 2 during decrease dwell, got %d", s.PeopleCount)
	}
	f.Ingest(t0.Add(14*time.Second), frame1)
	if s := f.Snapshot("did", tracker.StatusLive, true, true); s.PeopleCount != 1 {
		t.Fatalf("expected drop to 1 after 4s decrease dwell, got %d", s.PeopleCount)
	}

	// Stale timeout after 10s silence decays count to 0
	if !f.Tick(t0.Add(25 * time.Second)) {
		t.Fatalf("expected Tick to clear stale targets")
	}
	if s := f.Snapshot("did", tracker.StatusLive, true, true); s.PeopleCount != 0 {
		t.Fatalf("expected 0 after stale timeout, got %d", s.PeopleCount)
	}
}

func TestLeaseManagerOccupancyGatingCooldownAndCircuitBreaker(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	lm := tracker.NewLeaseManager(tracker.LeaseConfig{
		OccupancyGated:       true,
		OccupancyCooldown:    45 * time.Second,
		ViewerLeaseTTL:       60 * time.Second,
		MaxConsecutiveErrors: 3,
		BreakerBaseCooldown:  30 * time.Second,
		BreakerMaxCooldown:   5 * time.Minute,
	}, clock)

	did := "lumi1.54ef44a1b2c3"
	lm.RegisterDevice(did)
	if got := lm.Watched(); len(got) != 0 {
		t.Fatalf("idle unoccupied room should not be watched, got %v", got)
	}

	// Occupied -> watched; clears -> stays watched during 45s cooldown -> stops after 46s
	lm.SetOccupied(did, true)
	if got := lm.Watched(); len(got) != 1 || got[0] != did {
		t.Fatalf("occupied room must be watched, got %v", got)
	}
	lm.SetOccupied(did, false)
	now = now.Add(30 * time.Second)
	if got := lm.Watched(); len(got) != 1 {
		t.Fatalf("room should stay watched during 45s cooldown, got %v", got)
	}
	now = now.Add(20 * time.Second)
	if got := lm.Watched(); len(got) != 0 {
		t.Fatalf("room should stop streaming after cooldown expires, got %v", got)
	}

	// Viewer lease overrides unoccupied state
	lm.LeaseViewer(did, "ui", 10*time.Second)
	if got := lm.Watched(); len(got) != 1 {
		t.Fatalf("viewer lease should watch device")
	}
	lm.ReleaseViewer(did, "ui")
	if got := lm.Watched(); len(got) != 0 {
		t.Fatalf("releasing viewer lease should stop watching")
	}

	// Circuit breaker trips on 3rd consecutive failure and blocks Watched()
	lm.SetOccupied(did, true)
	if lm.RecordFailure() || lm.RecordFailure() {
		t.Fatalf("breaker tripped too early")
	}
	if !lm.RecordFailure() {
		t.Fatalf("expected breaker to trip on 3rd failure")
	}
	if open, _ := lm.BreakerOpen(); !open || len(lm.Watched()) != 0 {
		t.Fatalf("open breaker must pause all cloud watching")
	}
	lm.RecordSuccess()
	if open, _ := lm.BreakerOpen(); open || len(lm.Watched()) != 1 {
		t.Fatalf("RecordSuccess should close breaker")
	}
}

func TestLiveTrackerEndToEndPushSocket(t *testing.T) {
	did := "lumi1.54ef44a1b2c3"
	var sawSubscribe atomic.Bool
	var sawHeartbeatInt atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/push/ws/aqarahome":
			c, err := ws.Upgrade(w, r)
			if err != nil {
				return
			}
			defer c.Close()
			_ = c.WriteText(`{"uniqueKey":"client-xyz"}`)
			// Wait briefly for subscribe, then push two well-separated people
			time.Sleep(80 * time.Millisecond)
			payload := map[string]any{
				"result": map[string]any{
					"attr":      aqara.RIDPositions,
					"subjectId": did,
					"value": `[
						{"id":1,"state":"1","targetType":0,"x":200,"y":100},
						{"id":2,"state":"1","targetType":0,"x":-200,"y":400}
					]`,
				},
			}
			b, _ := json.Marshal(payload)
			_ = c.WriteText(string(b))
			time.Sleep(150 * time.Millisecond)
			_ = c.WriteText(string(b))
			time.Sleep(300 * time.Millisecond)
		case "/app/view/subscribe":
			if r.Header.Get("Clientid") == "client-xyz" {
				sawSubscribe.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{}})
		case "/app/view/unsubscribe":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{}})
		case "/res/write":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if data, ok := body["data"].(map[string]any); ok {
				if hb, ok := data[aqara.RIDViewHeartbeat].(float64); ok && hb == 1 {
					sawHeartbeatInt.Store(true)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"}`))
	pay, _ := json.Marshal(map[string]any{"exp": time.Now().Add(7 * 24 * time.Hour).Unix()})
	tok := hdr + "." + base64.RawURLEncoding.EncodeToString(pay) + ".sig"

	store := aqara.NewSessionStore(filepath.Join(t.TempDir(), "session.json"))
	_ = store.Save(&aqara.Session{
		UserID: "u1", Token: tok, PhoneID: "P1", Area: "US", Country: "US", AppID: "a", AppKey: "k",
	})
	cloud := aqara.NewClient(store, aqara.WithBaseURL(srv.URL+"/"))
	leases := tracker.NewLeaseManager(tracker.DefaultLeaseConfig(), nil)

	var mu sync.Mutex
	var latest tracker.RoomSnapshot
	gotTwo := make(chan struct{}, 1)

	lt := tracker.NewLiveTracker(
		cloud,
		leases,
		tracker.FilterConfig{
			MinSeparationBlocks: 2.0,
			DwellIncrease:       50 * time.Millisecond,
			DwellDecrease:       50 * time.Millisecond,
			StaleTimeout:        5 * time.Second,
		},
		func(snap tracker.RoomSnapshot) {
			mu.Lock()
			latest = snap
			mu.Unlock()
			if snap.PeopleCount == 2 {
				select {
				case gotTwo <- struct{}{}:
				default:
				}
			}
		},
		nil,
		tracker.WithPeriods(5*time.Minute, 5*time.Minute, 30*time.Millisecond),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lt.Start(ctx)
	defer lt.Stop()

	lt.SetOccupied(did, true)

	select {
	case <-gotTwo:
	case <-time.After(3 * time.Second):
		mu.Lock()
		s := latest
		mu.Unlock()
		t.Fatalf("timed out waiting for 2 people; latest=%+v sub=%v hb=%v", s, sawSubscribe.Load(), sawHeartbeatInt.Load())
	}
	if !sawSubscribe.Load() || !sawHeartbeatInt.Load() {
		t.Fatalf("expected subscribe=%v and integer heartbeat=%v", sawSubscribe.Load(), sawHeartbeatInt.Load())
	}
}
