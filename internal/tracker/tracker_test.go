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

func TestZoneCorrelatorAndIgnoredZones(t *testing.T) {
	did := "lumi1.54ef44a1b2c3"
	zones := []aqara.Zone{
		{DeviceID: did, RangeID: 1, Name: "LivingArea", RegionType: aqara.RegionDetection, BlockList: []int{aqara.BlockID(2, 2)}, Sensitivity: 2},
		{DeviceID: did, RangeID: 2, Name: "Cat Desk", RegionType: aqara.RegionDetection, BlockList: []int{aqara.BlockID(6, 6)}, Sensitivity: 2},
	}

	// 1. IgnoredZones excludes Cat Desk from PeopleCount while keeping ActiveRangeIDs for correlation
	f := tracker.NewPersonFilter(tracker.FilterConfig{
		MinSeparationBlocks: 2.0,
		DwellIncrease:       1 * time.Second,
		DwellDecrease:       1 * time.Second,
		StaleTimeout:        10 * time.Second,
	})
	f.SetZones(zones)
	f.SetIgnoredZones([]string{"Cat Desk"})

	t0 := time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)
	catFrame := []aqara.RawTarget{
		{ID: 1, TargetType: aqara.TargetPerson, Col: 6.5, Row: 6.5},
	}
	f.Ingest(t0, catFrame)
	f.Ingest(t0.Add(2*time.Second), catFrame)
	if snap := f.Snapshot(did, tracker.StatusLive, true, true); snap.PeopleCount != 0 {
		t.Fatalf("expected Cat Desk target to be ignored (PeopleCount=0), got %d", snap.PeopleCount)
	}
	if rids := f.ActiveRangeIDs(t0.Add(2 * time.Second)); len(rids) != 1 || rids[0] != 2 {
		t.Fatalf("expected ActiveRangeIDs=[2] even for ignored zone, got %v", rids)
	}

	// 2. Correlator learns Sitting Area <-> LivingArea via co-occurrence, Cat Desk via name match, and persists
	corrPath := filepath.Join(t.TempDir(), "correlations.json")
	zc := tracker.NewZoneCorrelator(corrPath)
	zc.SetLocalEntities(did, []tracker.LocalEntity{
		{EntityID: "binary_sensor.fp2_living_room", Name: "Living Room Presence"},
		{EntityID: "binary_sensor.fp2_sitting_area", Name: "Sitting Area"},
		{EntityID: "binary_sensor.fp2_cat_desk", Name: "Cat Desk"},
	})
	// Observe Sitting Area turning ON while radar target is in RangeID 1 (LivingArea)
	zc.ObserveLocalOn(did, "binary_sensor.fp2_sitting_area", []int{1})
	zc.SetIgnoredZones(did, []string{"Cat Desk"})

	links := zc.Resolve(did, zones)
	if len(links) != 2 {
		t.Fatalf("expected 2 resolved zone links, got %+v", links)
	}
	if links[0].RangeID != 1 || links[0].EntityID != "binary_sensor.fp2_sitting_area" || links[0].Source != "cooccurrence" {
		t.Fatalf("expected cooccurrence link for LivingArea, got %+v", links[0])
	}
	if links[1].RangeID != 2 || links[1].EntityID != "binary_sensor.fp2_cat_desk" || links[1].Source != "name_match" {
		t.Fatalf("expected name_match link for Cat Desk, got %+v", links[1])
	}

	// Reload from disk and confirm persistence
	zc2 := tracker.NewZoneCorrelator(corrPath)
	zc2.SetLocalEntities(did, zc.LocalEntities(did))
	if got := zc2.IgnoredZones(did); len(got) != 1 || got[0] != "Cat Desk" {
		t.Fatalf("expected persisted ignored zones [Cat Desk], got %v", got)
	}
	if eid := zc2.LinkedEntityFor(did, zones, 1); eid != "binary_sensor.fp2_sitting_area" {
		t.Fatalf("expected persisted link to binary_sensor.fp2_sitting_area, got %q", eid)
	}
}

func TestDoorLearnerHeatmapPortalsAndFastExit(t *testing.T) {
	bedDID := "lumi1.aaaaaaaaaaaa"
	kitDID := "lumi1.bbbbbbbbbbbb"
	doorPath := filepath.Join(t.TempDir(), "doors.json")
	dl := tracker.NewDoorLearner(doorPath)
	dl.SetRoomName(bedDID, "Bedroom")
	dl.SetRoomName(kitDID, "Kitchen")

	t0 := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)

	// 1. Static ghost (0 travel) must NOT pollute the door heatmap
	dl.ObserveFrame(bedDID, t0, []aqara.RawTarget{{ID: 9, TargetType: 0, Col: 8.5, Row: 8.5}}, nil)
	dl.ObserveFrame(bedDID, t0.Add(3*time.Second), []aqara.RawTarget{{ID: 9, TargetType: 0, Col: 8.6, Row: 8.5}}, nil)
	dl.ObserveFrame(bedDID, t0.Add(6*time.Second), nil, nil)
	if rep := dl.Snapshot(bedDID); rep.TotalEvents != 0 {
		t.Fatalf("static ghost should be ignored, got %+v", rep)
	}

	// 2. Two real walks exiting Bedroom at doorway (col=1, row=2) -> entering Kitchen at doorway (col=14, row=3)
	for i := 0; i < 2; i++ {
		base := t0.Add(time.Duration(10+i*20) * time.Second)
		// Walk from inside Bedroom (6.5, 6.5) to Bedroom door (1.5, 2.5), then exit
		dl.ObserveFrame(bedDID, base, []aqara.RawTarget{{ID: 1 + i, TargetType: 0, Col: 6.5, Row: 6.5}}, nil)
		dl.ObserveFrame(bedDID, base.Add(3*time.Second), []aqara.RawTarget{{ID: 1 + i, TargetType: 0, Col: 1.5, Row: 2.5}}, nil)
		dl.ObserveFrame(bedDID, base.Add(6*time.Second), nil, nil) // finalizes exit at Bedroom door (1,2)
		// 2s later, enter Kitchen at Kitchen door (14.5, 3.5) and walk inward (8.5, 8.5)
		dl.ObserveFrame(kitDID, base.Add(8*time.Second), []aqara.RawTarget{{ID: 10 + i, TargetType: 0, Col: 14.5, Row: 3.5}}, nil)
		dl.ObserveFrame(kitDID, base.Add(11*time.Second), []aqara.RawTarget{{ID: 10 + i, TargetType: 0, Col: 8.5, Row: 8.5}}, nil)
		dl.FlushDevice(kitDID, base.Add(12*time.Second), nil)
	}

	bedRep := dl.Snapshot(bedDID)
	if bedRep.TotalEvents != 2 || len(bedRep.SuggestedDoors) == 0 {
		t.Fatalf("expected Bedroom doorway to be suggested, got %+v", bedRep)
	}
	doorBlock := aqara.BlockID(2, 1)
	if bedRep.Heatmap[doorBlock] < 4 {
		t.Fatalf("expected high doorway score at block %d, got heatmap=%v", doorBlock, bedRep.Heatmap)
	}
	foundKitchenPortal := false
	for _, sd := range bedRep.SuggestedDoors {
		for _, r := range sd.ConnectedRooms {
			if r == "Kitchen" {
				foundKitchenPortal = true
			}
		}
	}
	if !foundKitchenPortal {
		t.Fatalf("expected Bedroom door to detect Kitchen portal, got %+v", bedRep.SuggestedDoors)
	}

	// 3. Reload from disk and verify persistence
	dl2 := tracker.NewDoorLearner(doorPath)
	if rep2 := dl2.Snapshot(bedDID); rep2.TotalEvents != 2 || len(rep2.SuggestedDoors) == 0 {
		t.Fatalf("expected persisted doors after reload, got %+v", rep2)
	}

	// 4. Sitting at a desk (6,6) for 30s then walking to door (1,2) rejects the desk and keeps only the door
	deskBlock := aqara.BlockID(6, 6)
	dlDesk := tracker.NewDoorLearner("")
	dlDesk.MarkStreamStarted(bedDID, t0) // track born at t0+1s is within 4s warmup!
	for sec := 1; sec <= 30; sec++ {
		dlDesk.ObserveFrame(bedDID, t0.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{{ID: 5, TargetType: 0, Col: 6.5, Row: 6.5}}, nil)
	}
	// Stand up at t0+31s and walk to door (1.5, 2.5) by t0+34s, then vanish
	dlDesk.ObserveFrame(bedDID, t0.Add(32*time.Second), []aqara.RawTarget{{ID: 5, TargetType: 0, Col: 4.0, Row: 4.5}}, nil)
	dlDesk.ObserveFrame(bedDID, t0.Add(34*time.Second), []aqara.RawTarget{{ID: 5, TargetType: 0, Col: 1.5, Row: 2.5}}, nil)
	dlDesk.ObserveFrame(bedDID, t0.Add(37*time.Second), nil, nil)
	deskRep := dlDesk.Snapshot(bedDID)
	if deskRep.Heatmap[deskBlock] != 0 {
		t.Fatalf("desk block %d should have 0 door score due to warmup+dwell rejection, got %d", deskBlock, deskRep.Heatmap[deskBlock])
	}
	if deskRep.Heatmap[doorBlock] == 0 {
		t.Fatalf("expected door block %d to receive exit score, got heatmap=%v", doorBlock, deskRep.Heatmap)
	}

	// 4b. Sitting in a cell that previously picked up door hits actively decays those hits to 0,
	// while absence of data does NOT decay a real doorway.
	dlDecay := tracker.NewDoorLearner("")
	dlDecay.ObserveFrame(bedDID, t0, []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 6.5, Row: 6.5}}, nil)
	dlDecay.ObserveFrame(bedDID, t0.Add(2*time.Second), []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 3.5, Row: 3.5}}, nil)
	dlDecay.ObserveFrame(bedDID, t0.Add(5*time.Second), nil, nil)
	beforeDecay := dlDecay.Snapshot(bedDID)
	if len(beforeDecay.Heatmap) == 0 {
		t.Fatalf("expected initial door heatmap hits before sitting")
	}
	// Sit on every heated cell for 30s -> active dwell erodes hits down to 0
	for b := range beforeDecay.Heatmap {
		c := float64((b-1)%aqara.GridColumns) + 0.5
		r := float64((b-1)/aqara.GridColumns) + 0.5
		baseSit := t0.Add(10 * time.Second)
		for sec := 0; sec <= 30; sec++ {
			dlDecay.ObserveFrame(bedDID, baseSit.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{{ID: 99, TargetType: 0, Col: c, Row: r}}, nil)
		}
	}
	if afterDecay := dlDecay.Snapshot(bedDID); len(afterDecay.Heatmap) != 0 {
		t.Fatalf("expected active sitting dwell to erode heatmap hits to empty, got %v", afterDecay.Heatmap)
	}

	// 5. Door-aware fastExit drops count in DwellDecrease/4 (2s instead of 8s)
	f := tracker.NewPersonFilter(tracker.FilterConfig{
		MinSeparationBlocks: 2.0,
		DwellIncrease:       3 * time.Second,
		DwellDecrease:       8 * time.Second,
		StaleTimeout:        20 * time.Second,
	})
	f.Ingest(t0, []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 5.5, Row: 5.5}})
	f.Ingest(t0.Add(2*time.Second), []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 5.5, Row: 5.5}})
	f.IngestWithDoor(t0.Add(3*time.Second), nil, true)
	f.IngestWithDoor(t0.Add(5*time.Second), nil, true) // 2s elapsed == DwellDecrease/4
	if snap := f.Snapshot(bedDID, tracker.StatusLive, true, true); snap.PeopleCount != 0 {
		t.Fatalf("expected fastExit to clear PeopleCount in 2s, got %d", snap.PeopleCount)
	}
}

func TestAutomaticFurnitureAndObstacleDetection(t *testing.T) {
	did := "lumi1.cccccccccccc"
	dl := tracker.NewDoorLearner("")
	t0 := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)

	// Walk a 6x6 perimeter ring (rows 4..9, cols 4..9) around an unvisited 2x2 table (rows 6..7, cols 6..7)
	// plus fill inner ring rows 5..8, cols 5..8 EXCEPT (6,6),(6,7),(7,6),(7,7)
	sec := 0
	for r := 4; r <= 9; r++ {
		for c := 4; c <= 9; c++ {
			if (r == 6 || r == 7) && (c == 6 || c == 7) {
				continue // solid coffee table — never walked through!
			}
			dl.ObserveFrame(did, t0.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{
				{ID: 1, TargetType: 0, Col: float64(c) + 0.5, Row: float64(r) + 0.5},
			}, nil)
			sec++
		}
	}

	// Sit stationary at a desk/chair cell (row 4, col 4) for 40 seconds
	sitBase := t0.Add(time.Duration(sec+5) * time.Second)
	for i := 0; i <= 40; i++ {
		dl.ObserveFrame(did, sitBase.Add(time.Duration(i)*time.Second), []aqara.RawTarget{
			{ID: 2, TargetType: 0, Col: 4.5, Row: 4.5},
		}, nil)
	}

	layout := dl.LayoutSnapshot(did)
	if !layout.Ready {
		t.Fatalf("expected layout.Ready=true with %d walked cells", layout.WalkableCells)
	}
	if len(layout.Seating) != 1 || layout.Seating[0].Kind != "seating" || layout.Seating[0].Blocks[0] != aqara.BlockID(4, 4) {
		t.Fatalf("expected 1 seating cluster at (4,4), got %+v", layout.Seating)
	}
	if len(layout.Obstacles) != 1 || len(layout.Obstacles[0].Blocks) != 4 {
		t.Fatalf("expected exactly 1 enclosed 4-cell table obstacle (ignoring outside room), got %+v", layout.Obstacles)
	}
	wantTable := map[int]bool{
		aqara.BlockID(6, 6): true,
		aqara.BlockID(6, 7): true,
		aqara.BlockID(7, 6): true,
		aqara.BlockID(7, 7): true,
	}
	for _, b := range layout.Obstacles[0].Blocks {
		if !wantTable[b] {
			t.Fatalf("unexpected obstacle block %d; got %v", b, layout.Obstacles[0].Blocks)
		}
	}
}

func TestDoorTransitionsAndOverlapDedup(t *testing.T) {
	officeDID := "local2d.office"
	hallDID := "local2d.hallway"

	dl := tracker.NewDoorLearner("")
	dl.SetRoomName(officeDID, "Office")
	dl.SetRoomName(hallDID, "Hallway")

	officeDoorBlock := aqara.BlockID(2, 2) // col 2.5, row 2.5
	hallDoorBlock := aqara.BlockID(2, 12)  // col 12.5, row 2.5
	dl.SetEntranceZones(officeDID, []aqara.Zone{{
		Name:       "Office Arch",
		RegionType: aqara.RegionEntrance,
		BlockList:  []int{officeDoorBlock},
	}})
	dl.SetEntranceZones(hallDID, []aqara.Zone{{
		Name:       "Office Arch",
		RegionType: aqara.RegionEntrance,
		BlockList:  []int{hallDoorBlock},
	}})
	officeEnt := map[int]struct{}{officeDoorBlock: {}}
	hallEnt := map[int]struct{}{hallDoorBlock: {}}

	var events []tracker.TransitionEvent
	dl.SetTransitionCallback(func(ev tracker.TransitionEvent) {
		events = append(events, ev)
	})

	t0 := time.Date(2026, 12, 3, 17, 0, 0, 0, time.UTC)

	// 1. Person enters Office through "Office Arch" and walks into the room
	dl.ObserveFrame(officeDID, t0, []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 2.5, Row: 2.5}}, officeEnt)
	dl.ObserveFrame(officeDID, t0.Add(1*time.Second), []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 5.5, Row: 5.5}}, officeEnt)

	hasType := func(kind, dir string) bool {
		for _, e := range events {
			if e.Type == kind && (dir == "" || e.Direction == dir) {
				return true
			}
		}
		return false
	}
	if !hasType(tracker.TransitionDoorZoneEntered, "entering") || !hasType(tracker.TransitionRoomEntered, "entering") {
		t.Fatalf("expected door_zone_entered & entered events, got %+v", events)
	}

	// 2. Person walks back to "Office Arch" leaving Office and overlaps into Hallway's "Office Arch"
	tOverlap := t0.Add(5 * time.Second)
	dl.ObserveFrame(officeDID, tOverlap, []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 2.5, Row: 2.5}}, officeEnt)
	dl.ObserveFrame(hallDID, tOverlap.Add(300*time.Millisecond), []aqara.RawTarget{{ID: 7, TargetType: 0, Col: 12.5, Row: 2.5}}, hallEnt)

	if !hasType(tracker.TransitionDoorZoneEntered, "leaving") {
		t.Fatalf("expected leaving door_zone_entered event, got %+v", events)
	}
	if !hasType(tracker.TransitionOverlapStarted, "between") {
		t.Fatalf("expected overlap_started event, got %+v", events)
	}

	nowOv := tOverlap.Add(500 * time.Millisecond)
	overlaps := dl.ActiveOverlaps(nowOv)
	if len(overlaps) != 1 {
		t.Fatalf("expected 1 active overlap, got %+v", overlaps)
	}
	if dedup := dl.OverlapDedupCount(nowOv, map[string]int{officeDID: 1, hallDID: 1}); dedup != 1 {
		t.Fatalf("expected OverlapDedupCount=1, got %d", dedup)
	}
	dl.SetOverlapDedup(false)
	if dedup := dl.OverlapDedupCount(nowOv, map[string]int{officeDID: 1, hallDID: 1}); dedup != 0 {
		t.Fatalf("expected OverlapDedupCount=0 when disabled, got %d", dedup)
	}
	dl.SetOverlapDedup(true)

	// 3. Person finishes crossing into Hallway (Office track disappears, Hallway walks inward)
	tDone := tOverlap.Add(4 * time.Second)
	dl.ObserveFrame(hallDID, tDone, []aqara.RawTarget{{ID: 7, TargetType: 0, Col: 8.5, Row: 6.5}}, hallEnt)
	dl.ObserveFrame(officeDID, tDone, nil, officeEnt)

	if len(dl.ActiveOverlaps(tDone)) != 0 {
		t.Fatalf("expected 0 active overlaps after crossing finished")
	}
	foundHandoff := false
	for _, e := range events {
		if e.Type == tracker.TransitionRoomHandoff && e.FromRoom == "Office" && e.ToRoom == "Hallway" && e.Overlap {
			foundHandoff = true
			break
		}
	}
	if !foundHandoff {
		t.Fatalf("expected overlapping room_transition Office -> Hallway, got %+v", events)
	}
}
