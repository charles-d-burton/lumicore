package tracker_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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
		{ID: 3, TargetType: aqara.TargetPerson, Col: 5.5, Row: 5.5},         // masked by Fan interference zone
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

	ctx := t.Context()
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
	defer zc.Close()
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
	defer zc2.Close()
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
	defer dl.Close()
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
	for i := range 2 {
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
	// Exit from (6.5,6.5) -> (1.5,2.5) projects cleanly onto the grid-border doorway at (row 1, col 0) = block 17.
	doorBlock := aqara.BlockID(1, 0)
	if bedRep.Heatmap[doorBlock] < 24 || bedRep.SuggestedDoors[0].Confidence < 0.75 {
		t.Fatalf("expected high-confidence doorway score at block %d, got report=%+v", doorBlock, bedRep)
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
	defer dl2.Close()
	if rep2 := dl2.Snapshot(bedDID); rep2.TotalEvents != 2 || len(rep2.SuggestedDoors) == 0 {
		t.Fatalf("expected persisted doors after reload, got %+v", rep2)
	}

	// 4. Sitting at a desk (6,6) for 30s then walking to door (1,2) rejects the desk and keeps only the door
	deskBlock := aqara.BlockID(6, 6)
	dlDesk := tracker.NewDoorLearner("")
	defer dlDesk.Close()
	for i := range 5 {
		walkBase := t0.Add(time.Duration(i*60) * time.Second)
		dlDesk.MarkStreamStarted(bedDID, walkBase) // track born at +1s is within 4s warmup!
		for sec := 1; sec <= 30; sec++ {
			dlDesk.ObserveFrame(bedDID, walkBase.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{{ID: 5 + i, TargetType: 0, Col: 6.5, Row: 6.5}}, nil)
		}
		// Stand up at +31s and walk to door (1.5, 2.5) by +34s, then vanish
		dlDesk.ObserveFrame(bedDID, walkBase.Add(32*time.Second), []aqara.RawTarget{{ID: 5 + i, TargetType: 0, Col: 4.0, Row: 4.5}}, nil)
		dlDesk.ObserveFrame(bedDID, walkBase.Add(34*time.Second), []aqara.RawTarget{{ID: 5 + i, TargetType: 0, Col: 1.5, Row: 2.5}}, nil)
		dlDesk.ObserveFrame(bedDID, walkBase.Add(37*time.Second), nil, nil)
	}
	deskRep := dlDesk.Snapshot(bedDID)
	if deskRep.Heatmap[deskBlock] != 0 {
		t.Fatalf("desk block %d should have 0 door score due to warmup+dwell rejection, got %d", deskBlock, deskRep.Heatmap[deskBlock])
	}
	deskDoorBlock := aqara.BlockID(2, 0)
	if deskRep.Heatmap[deskDoorBlock] == 0 || len(deskRep.SuggestedDoors) == 0 {
		t.Fatalf("expected high-confidence door block %d to appear in heatmap, got %+v", deskDoorBlock, deskRep)
	}

	// 4b. Sitting in a cell that previously picked up tentative door hits actively decays those hits to 0,
	// preventing stale hits from accumulating into a false doorway later.
	dlDecay := tracker.NewDoorLearner("")
	defer dlDecay.Close()
	// 1 walk logs tentative ExitHits at the projected exit cell (row 2, col 2) — below high confidence.
	dlDecay.ObserveFrame(bedDID, t0, []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 6.5, Row: 6.5}}, nil)
	dlDecay.ObserveFrame(bedDID, t0.Add(2*time.Second), []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 3.5, Row: 3.5}}, nil)
	dlDecay.ObserveFrame(bedDID, t0.Add(5*time.Second), nil, nil)
	if before := dlDecay.Snapshot(bedDID); len(before.Heatmap) != 0 || len(before.SuggestedDoors) != 0 {
		t.Fatalf("single low-confidence walk should not display suspected door blocks, got %+v", before)
	}
	// Walk to and sit on (2.5, 2.5) and (3.5, 3.5) for 100s -> sustained sitting dwell erodes tentative hits back to 0.
	for idx, pt := range [][2]float64{{2.5, 2.5}, {3.5, 3.5}} {
		baseSit := t0.Add(time.Duration(10+idx*120) * time.Second)
		dlDecay.ObserveFrame(bedDID, baseSit.Add(-2*time.Second), []aqara.RawTarget{{ID: 90 + idx, TargetType: 0, Col: 6.5, Row: 6.5}}, nil)
		for sec := 0; sec <= 100; sec++ {
			dlDecay.ObserveFrame(bedDID, baseSit.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{{ID: 90 + idx, TargetType: 0, Col: pt[0], Row: pt[1]}}, nil)
		}
		dlDecay.ObserveFrame(bedDID, baseSit.Add(105*time.Second), nil, nil)
	}
	if afterDecay := dlDecay.Snapshot(bedDID); len(afterDecay.Heatmap) != 0 || len(afterDecay.SuggestedDoors) != 0 {
		t.Fatalf("expected active sitting dwell to keep heatmap empty, got %+v", afterDecay)
	}
	if layoutDecay := dlDecay.LayoutSnapshot(bedDID); len(layoutDecay.Seating) == 0 {
		t.Fatalf("expected sustained sitting cell to be classified as seating after dwell decay")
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
	defer dl.Close()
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

	// Walk to desk/chair cell (row 4, col 4) and sit stationary for 80 seconds
	sitBase := t0.Add(time.Duration(sec+5) * time.Second)
	dl.ObserveFrame(did, sitBase.Add(-2*time.Second), []aqara.RawTarget{
		{ID: 2, TargetType: 0, Col: 7.5, Row: 4.5},
	}, nil)
	for i := 0; i <= 80; i++ {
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
	defer dl.Close()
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

func TestDoorLearnerRejectsZoneInteriorAndNeverOverlapsFurniture(t *testing.T) {
	bedDID := "lumi1.54ef449884d4"
	livDID := "lumi1.54ef44988c11"

	// Exact Charles Bedroom geometry: 4x4 Bed Zone (rows 0..3, cols 0..3), 2x4 Desk Zone
	// (rows 4..5, cols 0..3), Boundary edge wall along cols 4..13 and rows 6..13.
	var bedBlocks, deskBlocks, edgeBlocks []int
	for r := 0; r <= 3; r++ {
		for c := 0; c <= 3; c++ {
			bedBlocks = append(bedBlocks, aqara.BlockID(r, c))
		}
	}
	for r := 4; r <= 5; r++ {
		for c := 0; c <= 3; c++ {
			deskBlocks = append(deskBlocks, aqara.BlockID(r, c))
		}
	}
	for r := 0; r <= 13; r++ {
		for c := 0; c <= 13; c++ {
			if r >= 6 || c >= 4 {
				edgeBlocks = append(edgeBlocks, aqara.BlockID(r, c))
			}
		}
	}
	zones := []aqara.Zone{
		{DeviceID: bedDID, RangeID: 2, Name: "Bed Zone", RegionType: aqara.RegionDetection, BlockList: bedBlocks},
		{DeviceID: bedDID, RangeID: 1, Name: "Desk Zone", RegionType: aqara.RegionDetection, BlockList: deskBlocks},
		{DeviceID: bedDID, RangeID: 103, Name: "Boundary", RegionType: aqara.RegionEdge, BlockList: edgeBlocks},
	}

	// 1. Persisted handoff hit right in the middle of Bed Zone (block 34 = row 2, col 1) must be rejected
	// once zones are loaded, while wall-perimeter block 52 (row 3, col 3) remains a valid doorway.
	doorPath := filepath.Join(t.TempDir(), "doors.json")
	seedJSON := `{
		"lumi1.54ef449884d4": {
			"entry_hits": {"51": 4, "52": 3},
			"exit_hits": {"52": 8, "35": 8, "68": 2},
			"handoff_hits": {"34": 8},
			"dwell_seconds": {"19": 15, "35": 12, "67": 44, "68": 23, "82": 300, "83": 300, "84": 253},
			"visited_blocks": {"19": 10, "34": 5, "35": 12, "51": 10, "52": 8, "67": 50, "68": 30, "82": 300, "83": 300, "84": 250},
			"connected_rooms": {"34": {"Living Room": 8}},
			"total_events": 10
		}
	}`
	if err := os.WriteFile(doorPath, []byte(seedJSON), 0o600); err != nil {
		t.Fatalf("seed write failed: %v", err)
	}

	dl := tracker.NewDoorLearner(doorPath)
	defer dl.Close()
	dl.SetRoomName(bedDID, "Charles Bedroom")
	dl.SetRoomName(livDID, "Living Room")
	dl.SetZones(bedDID, zones)

	rep := dl.Snapshot(bedDID)
	if rep.Heatmap[34] != 0 || rep.Heatmap[35] != 0 || rep.Heatmap[51] != 0 {
		t.Fatalf("expected interior blocks 34, 35, and 51 to have 0 door score, got heatmap=%v", rep.Heatmap)
	}
	if len(rep.SuggestedDoors) != 1 || len(rep.SuggestedDoors[0].Blocks) != 1 || rep.SuggestedDoors[0].Blocks[0] != 52 {
		t.Fatalf("expected only perimeter doorway block 52 to be suggested, got %+v", rep.SuggestedDoors)
	}

	// Verify ZERO overlap between doors (Heatmap + SuggestedDoors) and layout (Seating + Obstacles + DwellHeatmap)
	layout := dl.LayoutSnapshot(bedDID)
	assertNoDoorFurnitureOverlap(t, rep, layout, nil)

	// 2. Late-join cross-room handoff during stream warmup must NOT credit HandoffHits to mid-room spawn
	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	dlLive := tracker.NewDoorLearner("")
	defer dlLive.Close()
	dlLive.SetRoomName(bedDID, "Charles Bedroom")
	dlLive.SetRoomName(livDID, "Living Room")
	dlLive.SetZones(bedDID, zones)

	// Exit Living Room cleanly
	dlLive.ObserveFrame(livDID, t0, []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 8.5, Row: 8.5}}, nil)
	dlLive.ObserveFrame(livDID, t0.Add(2*time.Second), []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 4.5, Row: 1.5}}, nil)
	dlLive.ObserveFrame(livDID, t0.Add(5*time.Second), nil, nil)

	// Bedroom stream opens via occupancy gating; 1s later (within warmup) first frame spawns on bed (1.5, 2.5) = block 34
	// AND even on a perimeter block (0.5, 0.5) = block 1 during warmup, handoff must not pollute entry hits.
	dlLive.MarkStreamStarted(bedDID, t0.Add(5*time.Second))
	dlLive.ObserveFrame(bedDID, t0.Add(6*time.Second), []aqara.RawTarget{{ID: 2, TargetType: 0, Col: 0.5, Row: 0.5}}, nil)
	if snap := dlLive.Snapshot(bedDID); snap.Heatmap[1] != 0 || len(snap.SuggestedDoors) != 0 {
		t.Fatalf("warmup handoff should not create door hits in entering room, got %+v", snap)
	}

	// 3. Standing/sitting on a seating cell (dwell >= 25s) adjacent to a door must NOT trigger InDoorZone
	// and HandoffHits must NEVER override >= 25s seating dwell.
	dlLive.ObserveFrame(bedDID, t0.Add(20*time.Second), []aqara.RawTarget{{ID: 3, TargetType: 0, Col: 2.5, Row: 5.5}}, nil)
	// Walk to perimeter door (3.5, 3.5) = block 52 twice to establish strong doorway score >= 5
	for i := range 3 {
		base := t0.Add(time.Duration(30+i*15) * time.Second)
		dlLive.ObserveFrame(bedDID, base, []aqara.RawTarget{{ID: 10 + i, TargetType: 0, Col: 0.5, Row: 4.5}}, nil)
		dlLive.ObserveFrame(bedDID, base.Add(2*time.Second), []aqara.RawTarget{{ID: 10 + i, TargetType: 0, Col: 3.5, Row: 3.5}}, nil)
		dlLive.ObserveFrame(bedDID, base.Add(5*time.Second), nil, nil)
	}
	// Walk to adjacent cell (3.5, 4.5) = block 68 and sit stationary for 80 seconds -> becomes seating
	sitStart := t0.Add(90 * time.Second)
	dlLive.ObserveFrame(bedDID, sitStart.Add(-2*time.Second), []aqara.RawTarget{
		{ID: 50, TargetType: 0, Col: 1.5, Row: 4.5},
	}, nil)
	for sec := 0; sec <= 80; sec++ {
		dlLive.ObserveFrame(bedDID, sitStart.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{
			{ID: 50, TargetType: 0, Col: 3.5, Row: 4.5},
		}, nil)
	}
	if dp := dlLive.DoorPresence(bedDID, sitStart.Add(80*time.Second)); dp.InDoorZone {
		t.Fatalf("seating cell adjacent to doorway should not trigger InDoorZone, got %+v", dp)
	}
	assertNoDoorFurnitureOverlap(t, dlLive.Snapshot(bedDID), dlLive.LayoutSnapshot(bedDID), nil)

	// 4. Explicit Entrance/Exit zone + enclosed interior obstacle: zero overlap in both directions
	roomDID := "local2d.openroom"
	dlRoom := tracker.NewDoorLearner("")
	defer dlRoom.Close()
	explicitDoor := aqara.BlockID(4, 4)
	dlRoom.SetZones(roomDID, []aqara.Zone{
		{DeviceID: roomDID, RangeID: 1, Name: "Main Door", RegionType: aqara.RegionEntrance, BlockList: []int{explicitDoor}},
	})
	// Walk 6x6 ring around an enclosed 2x2 table (rows 6..7, cols 6..7)
	sec := 0
	for r := 4; r <= 9; r++ {
		for c := 4; c <= 9; c++ {
			if (r == 6 || r == 7) && (c == 6 || c == 7) {
				continue
			}
			dlRoom.ObserveFrame(roomDID, t0.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{
				{ID: 1, TargetType: 0, Col: float64(c) + 0.5, Row: float64(r) + 0.5},
			}, map[int]struct{}{explicitDoor: {}})
			sec++
		}
	}
	// Even if someone lingers 35s on the explicit Entrance/Exit door block, it must NOT be classified as furniture
	lingerBase := t0.Add(time.Duration(sec+5) * time.Second)
	for i := 0; i <= 35; i++ {
		dlRoom.ObserveFrame(roomDID, lingerBase.Add(time.Duration(i)*time.Second), []aqara.RawTarget{
			{ID: 2, TargetType: 0, Col: 4.5, Row: 4.5},
		}, map[int]struct{}{explicitDoor: {}})
	}
	// Walk toward the enclosed table (6,6) and vanish so exit projection might touch the table
	walkBase := lingerBase.Add(45 * time.Second)
	for i := range 3 {
		b := walkBase.Add(time.Duration(i*15) * time.Second)
		dlRoom.ObserveFrame(roomDID, b, []aqara.RawTarget{{ID: 20 + i, TargetType: 0, Col: 4.5, Row: 6.5}}, map[int]struct{}{explicitDoor: {}})
		dlRoom.ObserveFrame(roomDID, b.Add(2*time.Second), []aqara.RawTarget{{ID: 20 + i, TargetType: 0, Col: 5.8, Row: 6.5}}, map[int]struct{}{explicitDoor: {}})
		dlRoom.ObserveFrame(roomDID, b.Add(5*time.Second), nil, map[int]struct{}{explicitDoor: {}})
	}
	roomDoors := dlRoom.Snapshot(roomDID)
	roomLayout := dlRoom.LayoutSnapshot(roomDID)
	if !roomLayout.Ready || len(roomLayout.Obstacles) == 0 {
		t.Fatalf("expected enclosed table obstacle to be detected, got %+v", roomLayout)
	}
	assertNoDoorFurnitureOverlap(t, roomDoors, roomLayout, map[int]struct{}{explicitDoor: {}})

	// 5. Brief doorway pauses (10-15s) must NOT erase a learned doorway or turn it into seating.
	kitDID := "lumi1.54ef449885a6"
	dlKit := tracker.NewDoorLearner("")
	defer dlKit.Close()
	kitEdge := make([]int, 0, 16)
	for c := range aqara.GridColumns {
		kitEdge = append(kitEdge, aqara.BlockID(15, c))
	}
	dlKit.SetZones(kitDID, []aqara.Zone{
		{DeviceID: kitDID, RangeID: 103, Name: "Boundary", RegionType: aqara.RegionEdge, BlockList: kitEdge},
	})
	kitDoor := aqara.BlockID(14, 5) // block 230
	// Five walks exiting at block 230 to reach high confidence (>= 0.75)
	for i := range 5 {
		b := t0.Add(time.Duration(i*15) * time.Second)
		dlKit.ObserveFrame(kitDID, b, []aqara.RawTarget{{ID: 1 + i, TargetType: 0, Col: 5.5, Row: 10.5}}, nil)
		dlKit.ObserveFrame(kitDID, b.Add(2*time.Second), []aqara.RawTarget{{ID: 1 + i, TargetType: 0, Col: 5.5, Row: 14.5}}, nil)
		dlKit.ObserveFrame(kitDID, b.Add(5*time.Second), nil, nil)
	}
	// Pause at the doorway 3 times for 10s each (opening door / brief chat / exit linger)
	for p := range 3 {
		pBase := t0.Add(time.Duration(90+p*20) * time.Second)
		for s := 0; s <= 10; s++ {
			dlKit.ObserveFrame(kitDID, pBase.Add(time.Duration(s)*time.Second), []aqara.RawTarget{{ID: 50 + p, TargetType: 0, Col: 5.5, Row: 14.5}}, nil)
		}
		dlKit.ObserveFrame(kitDID, pBase.Add(14*time.Second), nil, nil)
	}
	kitDoors := dlKit.Snapshot(kitDID)
	kitLayout := dlKit.LayoutSnapshot(kitDID)
	if kitDoors.Heatmap[kitDoor] < 24 || len(kitDoors.SuggestedDoors) == 0 {
		t.Fatalf("brief doorway pauses should not erase kitchen doorway block %d, got %+v", kitDoor, kitDoors)
	}
	if len(kitLayout.Seating) != 0 {
		t.Fatalf("brief doorway pauses should not create seating furniture, got %+v", kitLayout.Seating)
	}
	assertNoDoorFurnitureOverlap(t, kitDoors, kitLayout, nil)

	// 6. Perimeter doorway with stale 51s dwell (Bedroom block 52) self-heals on walking exits
	// and beats furniture instead of staying permanently banned.
	stalePath := filepath.Join(t.TempDir(), "stale_doors.json")
	staleJSON := `{
		"lumi1.54ef449884d4": {
			"dwell_seconds": {"52": 51, "82": 300, "83": 300, "84": 300},
			"visited_blocks": {"52": 20, "82": 300, "83": 300, "84": 300},
			"total_events": 3
		}
	}`
	if err := os.WriteFile(stalePath, []byte(staleJSON), 0o600); err != nil {
		t.Fatalf("stale seed write failed: %v", err)
	}
	dlHeal := tracker.NewDoorLearner(stalePath)
	defer dlHeal.Close()
	dlHeal.SetZones(bedDID, zones)
	for i := range 5 {
		b := t0.Add(time.Duration(i*15) * time.Second)
		dlHeal.ObserveFrame(bedDID, b, []aqara.RawTarget{{ID: 1 + i, TargetType: 0, Col: 0.5, Row: 3.5}}, nil)
		dlHeal.ObserveFrame(bedDID, b.Add(2*time.Second), []aqara.RawTarget{{ID: 1 + i, TargetType: 0, Col: 3.5, Row: 3.5}}, nil)
		dlHeal.ObserveFrame(bedDID, b.Add(5*time.Second), nil, nil)
	}
	healedDoors := dlHeal.Snapshot(bedDID)
	healedLayout := dlHeal.LayoutSnapshot(bedDID)
	found52 := false
	for _, sd := range healedDoors.SuggestedDoors {
		for _, blk := range sd.Blocks {
			if blk == 52 {
				found52 = true
			}
		}
	}
	if !found52 {
		t.Fatalf("expected perimeter doorway block 52 to recover from stale 51s dwell, got %+v", healedDoors)
	}
	assertNoDoorFurnitureOverlap(t, healedDoors, healedLayout, nil)

	// 7. Boundary between two adjacent detection zones (e.g., LivingArea block 22 next to Cat Desk block 23)
	// must NOT be disqualified as zone-interior.
	dlAdj := tracker.NewDoorLearner("")
	defer dlAdj.Close()
	dlAdj.SetZones(livDID, []aqara.Zone{
		{DeviceID: livDID, RangeID: 1, Name: "LivingArea", RegionType: aqara.RegionDetection, BlockList: []int{5, 6, 21, 22, 37, 38}},
		{DeviceID: livDID, RangeID: 2, Name: "Cat Desk", RegionType: aqara.RegionDetection, BlockList: []int{23, 24, 39, 40}},
	})
	for i := range 5 {
		b := t0.Add(time.Duration(i*15) * time.Second)
		dlAdj.ObserveFrame(livDID, b, []aqara.RawTarget{{ID: 1 + i, TargetType: 0, Col: 5.5, Row: 5.5}}, nil)
		dlAdj.ObserveFrame(livDID, b.Add(2*time.Second), []aqara.RawTarget{{ID: 1 + i, TargetType: 0, Col: 5.5, Row: 1.5}}, nil)
		dlAdj.ObserveFrame(livDID, b.Add(5*time.Second), nil, nil)
	}
	adjSnap := dlAdj.Snapshot(livDID)
	if adjSnap.Heatmap[22] == 0 {
		t.Fatalf("expected inter-zone boundary doorway block 22 to score > 0, got %+v", adjSnap)
	}

	// 8. Established perimeter doorway strictly supersedes furniture even after 240s of standing dwell.
	longStandBase := t0.Add(180 * time.Second)
	for s := 0; s <= 240; s++ {
		dlKit.ObserveFrame(kitDID, longStandBase.Add(time.Duration(s)*time.Second), []aqara.RawTarget{
			{ID: 88, TargetType: 0, Col: 5.5, Row: 14.5},
		}, nil)
	}
	dlKit.ObserveFrame(kitDID, longStandBase.Add(245*time.Second), nil, nil)
	kitAfterStand := dlKit.Snapshot(kitDID)
	kitLayoutAfterStand := dlKit.LayoutSnapshot(kitDID)
	foundKitDoor := false
	for _, sd := range kitAfterStand.SuggestedDoors {
		for _, blk := range sd.Blocks {
			if blk == kitDoor {
				foundKitDoor = true
			}
		}
	}
	if !foundKitDoor {
		t.Fatalf("expected established perimeter doorway block %d to supersede 240s dwell, got %+v", kitDoor, kitAfterStand)
	}
	assertNoDoorFurnitureOverlap(t, kitAfterStand, kitLayoutAfterStand, nil)

	// 9. Motionless static FP2 ghost (0 travel for 150s) must NOT create seating furniture or dwell_heatmap.
	ghostDID := "lumi1.ghosttest0000"
	dlGhost := tracker.NewDoorLearner("")
	defer dlGhost.Close()
	for s := 0; s <= 150; s++ {
		dlGhost.ObserveFrame(ghostDID, t0.Add(time.Duration(s)*time.Second), []aqara.RawTarget{
			{ID: 77, TargetType: 0, Col: 10.9, Row: 2.2},
		}, nil)
	}
	dlGhost.ObserveFrame(ghostDID, t0.Add(155*time.Second), nil, nil)
	ghostLayout := dlGhost.LayoutSnapshot(ghostDID)
	if len(ghostLayout.Seating) != 0 || len(ghostLayout.DwellHeatmap) != 0 {
		t.Fatalf("motionless static FP2 ghost should produce 0 furniture/dwell, got %+v", ghostLayout)
	}

	// 10. Open-archway transit (Living Room -> occupancy-gated Kitchen within 1s, BEFORE Living Room's
	// 2.5s doorTrackTimeout expires) must emit a cross-room handoff immediately and learn high-confidence portals.
	dlArch := tracker.NewDoorLearner("")
	defer dlArch.Close()
	dlArch.SetRoomName(livDID, "Living Room")
	dlArch.SetRoomName(kitDID, "Kitchen")
	dlArch.SetZones(kitDID, []aqara.Zone{
		{DeviceID: kitDID, RangeID: 103, Name: "Boundary", RegionType: aqara.RegionEdge, BlockList: kitEdge},
	})
	var archEvents []tracker.TransitionEvent
	dlArch.SetTransitionCallback(func(ev tracker.TransitionEvent) {
		archEvents = append(archEvents, ev)
	})
	for i := range 3 {
		base := t0.Add(time.Duration(i*30) * time.Second)
		// Walk across Living Room toward Kitchen archway (10.5, 8.5 -> 5.5, 1.5), last seen at base+2s
		dlArch.ObserveFrame(livDID, base, []aqara.RawTarget{{ID: 1 + i*2, TargetType: 0, Col: 10.5, Row: 8.5}}, nil)
		dlArch.ObserveFrame(livDID, base.Add(2*time.Second), []aqara.RawTarget{{ID: 1 + i*2, TargetType: 0, Col: 5.5, Row: 1.5}}, nil)
		// Occupancy-gated Kitchen stream wakes at base+2.5s and sees person enter at base+3s (BEFORE Living Room's 2.5s timeout!)
		dlArch.MarkStreamStarted(kitDID, base.Add(2500*time.Millisecond))
		dlArch.ObserveFrame(kitDID, base.Add(3*time.Second), []aqara.RawTarget{{ID: 2 + i*2, TargetType: 0, Col: 5.5, Row: 14.5}}, nil)
		// Living Room stops seeing target and times out at base+5s -> must match already-entered Kitchen track!
		dlArch.ObserveFrame(livDID, base.Add(5*time.Second), nil, nil)
		// Person continues walking inward in Kitchen (earlyTravel >= 1.4 blocks) -> flushes deferred warmup handoff credit
		dlArch.ObserveFrame(kitDID, base.Add(5500*time.Millisecond), []aqara.RawTarget{{ID: 2 + i*2, TargetType: 0, Col: 5.5, Row: 11.5}}, nil)
		dlArch.ObserveFrame(kitDID, base.Add(9*time.Second), nil, nil)
		if i == 0 {
			// Single transit should emit transition immediately, but stay below high-confidence display floor.
			if early := dlArch.Snapshot(kitDID); len(early.SuggestedDoors) != 0 || len(early.Heatmap) != 0 {
				t.Fatalf("single transit should stay below high-confidence door display threshold, got %+v", early)
			}
		}
	}

	foundLivToKit := false
	for _, ev := range archEvents {
		if ev.Type == tracker.TransitionRoomHandoff && ev.FromRoom == "Living Room" && ev.ToRoom == "Kitchen" {
			foundLivToKit = true
		}
	}
	if !foundLivToKit {
		t.Fatalf("expected Living Room -> Kitchen room_transition even when Kitchen entered before 2.5s timeout, got %+v", archEvents)
	}
	kitArchDoors := dlArch.Snapshot(kitDID)
	if len(kitArchDoors.SuggestedDoors) == 0 || kitArchDoors.SuggestedDoors[0].Confidence < 0.75 {
		t.Fatalf("expected occupancy-gated Kitchen to learn high-confidence doorway portal from Living Room transit, got %+v", kitArchDoors)
	}

	// 11. ResetFurniture clears seating dwell while preserving learned doors.
	dlHeal.ResetFurniture(bedDID)
	if len(dlHeal.LayoutSnapshot(bedDID).Seating) != 0 {
		t.Fatalf("expected ResetFurniture to clear seating, got %+v", dlHeal.LayoutSnapshot(bedDID))
	}
	if len(dlHeal.Snapshot(bedDID).SuggestedDoors) == 0 {
		t.Fatalf("expected ResetFurniture to preserve learned doors, got %+v", dlHeal.Snapshot(bedDID))
	}
}

func TestTrackerHelperCoverage(t *testing.T) {
	did := "lumi1.54ef44a1b2c3"
	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	// PersonFilter: UpdateConfig, EntranceBlocks, FilterValidTargets, Reset
	f := tracker.NewPersonFilter(tracker.DefaultFilterConfig())
	f.UpdateConfig(tracker.FilterConfig{
		MinSeparationBlocks: 2.0,
		DwellIncrease:       1 * time.Second,
		DwellDecrease:       1 * time.Second,
		StaleTimeout:        5 * time.Second,
	})
	f.SetZones([]aqara.Zone{
		{DeviceID: did, RangeID: 1, Name: "Door", RegionType: aqara.RegionEntrance, BlockList: []int{5}},
		{DeviceID: did, RangeID: 2, Name: "Wall", RegionType: aqara.RegionEdge, BlockList: []int{6}},
		{DeviceID: did, RangeID: 3, Name: "Pet", RegionType: aqara.RegionDetection, BlockList: []int{7}},
	})
	f.SetIgnoredZones([]string{"Pet"})
	if eb := f.EntranceBlocks(); len(eb) != 1 {
		t.Fatalf("expected 1 entrance block, got %v", eb)
	}
	valid := f.FilterValidTargets([]aqara.RawTarget{
		{ID: 1, TargetType: aqara.TargetPerson, Col: 4.5, Row: 0.5},       // block 5 (valid)
		{ID: 2, TargetType: aqara.TargetPerson, Col: 5.5, Row: 0.5},       // block 6 (edge masked)
		{ID: 3, TargetType: aqara.TargetPerson, Col: 6.5, Row: 0.5},       // block 7 (ignored zone)
		{ID: 4, TargetType: aqara.TargetInterference, Col: 1.5, Row: 1.5}, // non-person
	})
	if len(valid) != 1 || valid[0].ID != 1 {
		t.Fatalf("unexpected FilterValidTargets result: %+v", valid)
	}
	f.Ingest(t0, valid)
	f.Reset()
	if snap := f.Snapshot(did, tracker.StatusLive, true, true); snap.PeopleCount != 0 || snap.RawTargetCount != 0 {
		t.Fatalf("expected empty snapshot after Reset, got %+v", snap)
	}

	// LeaseManager: SetOccupancyGated, IsOccupancyGated, RefuseDevice, ClearAllRefusals
	lm := tracker.NewLeaseManager(tracker.DefaultLeaseConfig(), func() time.Time { return t0 })
	lm.RegisterDevice(did)
	lm.SetOccupancyGated(false)
	if lm.IsOccupancyGated() {
		t.Fatalf("expected IsOccupancyGated=false")
	}
	lm.RefuseDevice(did)
	if w := lm.Watched(); len(w) != 0 {
		t.Fatalf("refused device should not be watched, got %v", w)
	}
	lm.ClearAllRefusals()
	if w := lm.Watched(); len(w) != 1 || w[0] != did {
		t.Fatalf("expected device watched after ClearAllRefusals, got %v", w)
	}

	// ZoneCorrelator: UpdateLocalState, SetManualLink
	zc := tracker.NewZoneCorrelator("")
	defer zc.Close()
	zc.SetLocalEntities(did, []tracker.LocalEntity{{EntityID: "binary_sensor.desk", Name: "Desk", State: "off"}})
	zc.UpdateLocalState(did, "binary_sensor.desk", true)
	if ents := zc.LocalEntities(did); len(ents) != 1 || ents[0].State != "on" {
		t.Fatalf("expected updated local state=on, got %+v", ents)
	}
	zc.SetManualLink(did, 1, "binary_sensor.desk")
	if got := zc.LinkedEntityFor(did, []aqara.Zone{{RangeID: 1, Name: "Desk", RegionType: aqara.RegionDetection}}, 1); got != "binary_sensor.desk" {
		t.Fatalf("expected manual link binary_sensor.desk, got %q", got)
	}

	// DoorLearner: Sync, SetEdgeBlocks, Tick, OverlapDedupEnabled, RecentTransitions, Reset
	dl := tracker.NewDoorLearner("")
	defer dl.Close()
	dl.SetRoomName(did, "Office")
	dl.Sync()
	if !dl.OverlapDedupEnabled() {
		t.Fatalf("expected OverlapDedupEnabled=true by default")
	}
	dl.SetEdgeBlocks(did, map[int]struct{}{6: {}})
	dl.ObserveFrame(did, t0, []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 1.5, Row: 1.5}}, nil)
	dl.ObserveFrame(did, t0.Add(2*time.Second), []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 4.5, Row: 0.5}}, nil)
	dl.Tick(t0.Add(5 * time.Second))
	if snap := dl.Snapshot(did); snap.TotalEvents != 1 {
		t.Fatalf("expected Tick to finalize timed-out track, got %+v", snap)
	}
	_ = dl.RecentTransitions(5)
	dl.Reset(did)
	if snap := dl.Snapshot(did); snap.TotalEvents != 0 {
		t.Fatalf("expected 0 events after Reset, got %+v", snap)
	}

	// LiveTracker: WithDoorLearner, IngestLocalFrame, SetZones, SetIgnoredZones, ActiveRangeIDs,
	// UpdateFilterConfig, LeaseViewer, ReleaseViewer, NotifyAuthRestored, idle supervisor loop
	store := aqara.NewSessionStore(filepath.Join(t.TempDir(), "session.json"))
	cloud := aqara.NewClient(store)
	lt := tracker.NewLiveTracker(
		cloud,
		tracker.NewLeaseManager(tracker.DefaultLeaseConfig(), nil),
		tracker.FilterConfig{MinSeparationBlocks: 2.0, DwellIncrease: 10 * time.Millisecond, DwellDecrease: 10 * time.Millisecond, StaleTimeout: 10 * time.Second},
		nil,
		nil,
		tracker.WithDoorLearner(dl),
		tracker.WithPeriods(time.Minute, time.Minute, 15*time.Millisecond),
	)
	localDID := "local2d.study"
	lt.EnsureLocalDevice(localDID)
	lt.SetZones(localDID, []aqara.Zone{{DeviceID: localDID, RangeID: 3, Name: "Desk", RegionType: aqara.RegionDetection, BlockList: []int{aqara.BlockID(2, 2)}}})
	lt.SetIgnoredZones(localDID, []string{"Cat"})
	lt.UpdateFilterConfig(tracker.FilterConfig{MinSeparationBlocks: 2.0, DwellIncrease: 10 * time.Millisecond, DwellDecrease: 10 * time.Millisecond, StaleTimeout: 10 * time.Second})
	lt.IngestLocalFrame(localDID, []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 2.5, Row: 2.5}})
	if rids := lt.ActiveRangeIDs(localDID); len(rids) != 1 || rids[0] != 3 {
		t.Fatalf("expected ActiveRangeIDs=[3], got %v", rids)
	}
	lt.SetOccupied(localDID, false)
	lt.EnsureDevice(did)
	lt.LeaseViewer(did, "v1", time.Minute)
	lt.ReleaseViewer(did, "v1")
	lt.NotifyAuthRestored()

	ctx, cancel := context.WithCancel(context.Background())
	lt.Start(ctx)
	time.Sleep(40 * time.Millisecond)
	cancel()
	lt.Stop()
}

func TestDoorLearnerRejectsMidRoomAndRequiresHighConfidence(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	// 1. Open room without detection zones: mid-room dropouts surrounded by walked floor NEVER become doors,
	// even after 10 repeated exits at the exact same mid-room cell.
	openDID := "lumi1.openroom0001"
	dlOpen := tracker.NewDoorLearner("")
	defer dlOpen.Close()
	sec := 0
	for r := 2; r <= 11; r++ {
		for c := 2; c <= 11; c++ {
			dlOpen.ObserveFrame(openDID, t0.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{
				{ID: 1, TargetType: 0, Col: float64(c) + 0.5, Row: float64(r) + 0.5},
			}, nil)
			sec++
		}
	}
	dlOpen.ObserveFrame(openDID, t0.Add(time.Duration(sec+5)*time.Second), nil, nil)
	base := t0.Add(time.Duration(sec+20) * time.Second)
	for i := range 10 {
		b := base.Add(time.Duration(i*15) * time.Second)
		dlOpen.ObserveFrame(openDID, b, []aqara.RawTarget{{ID: 10 + i, TargetType: 0, Col: 3.5, Row: 6.5}}, nil)
		dlOpen.ObserveFrame(openDID, b.Add(2*time.Second), []aqara.RawTarget{{ID: 10 + i, TargetType: 0, Col: 6.5, Row: 6.5}}, nil)
		dlOpen.ObserveFrame(openDID, b.Add(5*time.Second), nil, nil)
	}
	if rep := dlOpen.Snapshot(openDID); len(rep.SuggestedDoors) != 0 || len(rep.Heatmap) != 0 {
		t.Fatalf("mid-room open-floor exits must never produce doors or heatmap blocks, got %+v", rep)
	}

	// 2. Mid-room cell next to an unwalked coffee-table / couch gap that connects out to the grid border
	// is still caught by 4-ray room enclosure and must NEVER become a door.
	gapDID := "lumi1.gaproom00002"
	dlGap := tracker.NewDoorLearner("")
	defer dlGap.Close()
	sec = 0
	for r := 2; r <= 11; r++ {
		for c := 2; c <= 11; c++ {
			// Leave a 2-column unwalked channel (cols 6..7, rows 6..11) touching the bottom exterior!
			if r >= 6 && (c == 6 || c == 7) {
				continue
			}
			dlGap.ObserveFrame(gapDID, t0.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{
				{ID: 1, TargetType: 0, Col: float64(c) + 0.5, Row: float64(r) + 0.5},
			}, nil)
			sec++
		}
	}
	dlGap.ObserveFrame(gapDID, t0.Add(time.Duration(sec+5)*time.Second), nil, nil)
	gapBase := t0.Add(time.Duration(sec+20) * time.Second)
	for i := range 10 {
		b := gapBase.Add(time.Duration(i*15) * time.Second)
		// Walk east toward the unwalked mid-room gap at (row 7, col 5) -> projected (row 7, col 6)
		dlGap.ObserveFrame(gapDID, b, []aqara.RawTarget{{ID: 20 + i, TargetType: 0, Col: 3.5, Row: 7.5}}, nil)
		dlGap.ObserveFrame(gapDID, b.Add(2*time.Second), []aqara.RawTarget{{ID: 20 + i, TargetType: 0, Col: 5.5, Row: 7.5}}, nil)
		dlGap.ObserveFrame(gapDID, b.Add(5*time.Second), nil, nil)
	}
	if rep := dlGap.Snapshot(gapDID); len(rep.SuggestedDoors) != 0 || len(rep.Heatmap) != 0 {
		t.Fatalf("mid-room cell beside an unwalked gap must not become a door, got %+v", rep)
	}

	// 3. Detection zone edge facing open walked floor AND cells next to an interior Interference zone (ceiling fan)
	// must NEVER become doors.
	fanDID := "lumi1.fanroom00003"
	dlFan := tracker.NewDoorLearner("")
	defer dlFan.Close()
	var livBlocks []int
	for r := 1; r <= 8; r++ {
		for c := 1; c <= 8; c++ {
			if r == 4 && c == 4 {
				continue
			}
			livBlocks = append(livBlocks, aqara.BlockID(r, c))
		}
	}
	dlFan.SetZones(fanDID, []aqara.Zone{
		{DeviceID: fanDID, RangeID: 1, Name: "LivingArea", RegionType: aqara.RegionDetection, BlockList: livBlocks},
		{DeviceID: fanDID, RangeID: 2, Name: "Ceiling Fan", RegionType: aqara.RegionInterference, BlockList: []int{aqara.BlockID(4, 4)}},
	})
	// Walk open floor south of LivingArea too (rows 9..11, cols 1..8) so row 8 is mid-room!
	sec = 0
	for r := 9; r <= 11; r++ {
		for c := 1; c <= 8; c++ {
			dlFan.ObserveFrame(fanDID, t0.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{
				{ID: 1, TargetType: 0, Col: float64(c) + 0.5, Row: float64(r) + 0.5},
			}, nil)
			sec++
		}
	}
	dlFan.ObserveFrame(fanDID, t0.Add(time.Duration(sec+5)*time.Second), nil, nil)
	fanBase := t0.Add(time.Duration(sec+20) * time.Second)
	for i := range 8 {
		b := fanBase.Add(time.Duration(i*20) * time.Second)
		// Drop right next to ceiling fan (row 4, col 3)
		dlFan.ObserveFrame(fanDID, b, []aqara.RawTarget{{ID: 30 + i, TargetType: 0, Col: 1.5, Row: 4.5}}, nil)
		dlFan.ObserveFrame(fanDID, b.Add(2*time.Second), []aqara.RawTarget{{ID: 30 + i, TargetType: 0, Col: 3.5, Row: 4.5}}, nil)
		dlFan.ObserveFrame(fanDID, b.Add(5*time.Second), nil, nil)
		// Drop right on LivingArea's south edge facing open walked floor (row 8, col 4)
		dlFan.ObserveFrame(fanDID, b.Add(7*time.Second), []aqara.RawTarget{{ID: 60 + i, TargetType: 0, Col: 4.5, Row: 6.5}}, nil)
		dlFan.ObserveFrame(fanDID, b.Add(9*time.Second), []aqara.RawTarget{{ID: 60 + i, TargetType: 0, Col: 4.5, Row: 8.5}}, nil)
		dlFan.ObserveFrame(fanDID, b.Add(12*time.Second), nil, nil)
	}
	if rep := dlFan.Snapshot(fanDID); len(rep.SuggestedDoors) != 0 || len(rep.Heatmap) != 0 {
		t.Fatalf("cells next to ceiling fan or detection-zone interior edge must not become doors, got %+v", rep)
	}

	// 4. High-confidence gating: 1..4 standalone perimeter exits stay completely hidden (no heatmap blocks, no suggested doors);
	// 5th exit crosses 75% confidence and displays ONLY the high-confidence doorway blocks.
	confDID := "lumi1.confroom0004"
	dlConf := tracker.NewDoorLearner("")
	defer dlConf.Close()
	var wallEdge []int
	for c := range aqara.GridColumns {
		wallEdge = append(wallEdge, aqara.BlockID(12, c))
	}
	dlConf.SetZones(confDID, []aqara.Zone{
		{DeviceID: confDID, RangeID: 103, Name: "Wall", RegionType: aqara.RegionEdge, BlockList: wallEdge},
	})
	doorBlk := aqara.BlockID(11, 6)
	for i := range 5 {
		b := t0.Add(time.Duration(i*15) * time.Second)
		dlConf.ObserveFrame(confDID, b, []aqara.RawTarget{{ID: 1 + i, TargetType: 0, Col: 6.5, Row: 7.5}}, nil)
		dlConf.ObserveFrame(confDID, b.Add(2*time.Second), []aqara.RawTarget{{ID: 1 + i, TargetType: 0, Col: 6.5, Row: 11.5}}, nil)
		dlConf.ObserveFrame(confDID, b.Add(5*time.Second), nil, nil)
		rep := dlConf.Snapshot(confDID)
		if i < 4 {
			if len(rep.SuggestedDoors) != 0 || len(rep.Heatmap) != 0 {
				t.Fatalf("walk %d should be below high-confidence threshold, got %+v", i+1, rep)
			}
		} else {
			if len(rep.SuggestedDoors) != 1 || rep.SuggestedDoors[0].Confidence < 0.75 || rep.Heatmap[doorBlk] == 0 {
				t.Fatalf("walk 5 should display high-confidence doorway at block %d, got %+v", doorBlk, rep)
			}
			// Every displayed heatmap block must belong to a high-confidence suggested door.
			allowed := make(map[int]bool)
			for _, sd := range rep.SuggestedDoors {
				for _, blk := range sd.Blocks {
					allowed[blk] = true
				}
			}
			for blk := range rep.Heatmap {
				if !allowed[blk] {
					t.Fatalf("heatmap contains non-suggested low-confidence block %d: %+v", blk, rep)
				}
			}
		}
	}

	// 5. Persisted mid-room hits & multi-door room:
	// - Mid-room hits (even with huge scores) are immediately dropped on load.
	// - A smear of 4 weak 1-exit perimeter cells (peakScore=6 < 10) is NOT displayed.
	// - A secondary high-confidence doorway (score=28) is NOT drowned out by a busy primary door (score=280+).
	multiPath := filepath.Join(t.TempDir(), "multi_doors.json")
	multiDID := "lumi1.multiroom005"
	primaryDoor := aqara.BlockID(11, 2)
	secondaryDoor := aqara.BlockID(11, 13)
	midRoomBad := aqara.BlockID(6, 6)
	smear1, smear2, smear3, smear4 := aqara.BlockID(11, 6), aqara.BlockID(11, 7), aqara.BlockID(11, 8), aqara.BlockID(11, 9)
	visitedMap := make(map[int]int)
	for r := 2; r <= 11; r++ {
		for c := 2; c <= 13; c++ {
			visitedMap[aqara.BlockID(r, c)] = 20
		}
	}
	seedData := map[string]any{
		multiDID: map[string]any{
			"exit_hits": map[int]int{
				primaryDoor:   100, // very busy primary doorway
				secondaryDoor: 10,  // solid secondary doorway (score 28, conf 0.88)
				midRoomBad:    80,  // stale mid-room hits must be rejected!
				smear1:        2,   // 4 adjacent single-exit noise cells (peakScore=6 < 10)
				smear2:        2,
				smear3:        2,
				smear4:        2,
			},
			"visited_blocks": visitedMap,
			"total_events":   120,
		},
	}
	rawSeed, _ := json.Marshal(seedData)
	if err := os.WriteFile(multiPath, rawSeed, 0o600); err != nil {
		t.Fatalf("write multi seed failed: %v", err)
	}
	dlMulti := tracker.NewDoorLearner(multiPath)
	defer dlMulti.Close()
	dlMulti.SetZones(multiDID, []aqara.Zone{
		{DeviceID: multiDID, RangeID: 103, Name: "Wall", RegionType: aqara.RegionEdge, BlockList: wallEdge},
	})
	multiRep := dlMulti.Snapshot(multiDID)
	if multiRep.Heatmap[midRoomBad] != 0 {
		t.Fatalf("persisted mid-room block %d must have 0 score, got %+v", midRoomBad, multiRep)
	}
	for _, sb := range []int{smear1, smear2, smear3, smear4} {
		if multiRep.Heatmap[sb] != 0 {
			t.Fatalf("weak single-exit smear block %d must not display as a doorway, got %+v", sb, multiRep)
		}
	}
	if len(multiRep.SuggestedDoors) != 2 {
		t.Fatalf("expected both primary and secondary high-confidence doors, got %+v", multiRep.SuggestedDoors)
	}
	if multiRep.Heatmap[primaryDoor] == 0 || multiRep.Heatmap[secondaryDoor] == 0 {
		t.Fatalf("expected both primary (%d) and secondary (%d) doors in heatmap, got %+v", primaryDoor, secondaryDoor, multiRep)
	}

	// 6. L-shaped room without Edge zones: inner-wall doorway reaches high confidence while middle of both wings is rejected.
	lDID := "lumi1.lshaped00006"
	dlL := tracker.NewDoorLearner("")
	defer dlL.Close()
	sec = 0
	for r := 2; r <= 9; r++ {
		for c := 2; c <= 10; c++ {
			if r <= 5 && c >= 6 {
				continue // cutout of the L-shape
			}
			dlL.ObserveFrame(lDID, t0.Add(time.Duration(sec)*time.Second), []aqara.RawTarget{
				{ID: 1, TargetType: 0, Col: float64(c) + 0.5, Row: float64(r) + 0.5},
			}, nil)
			sec++
		}
	}
	dlL.ObserveFrame(lDID, t0.Add(time.Duration(sec+5)*time.Second), nil, nil)
	lBase := t0.Add(time.Duration(sec+20) * time.Second)
	for i := range 5 {
		b := lBase.Add(time.Duration(i*15) * time.Second)
		// Walk east toward inner vertical wall of L at (row 4, col 5) -> projects to (row 4, col 6)
		dlL.ObserveFrame(lDID, b, []aqara.RawTarget{{ID: 10 + i, TargetType: 0, Col: 2.5, Row: 4.5}}, nil)
		dlL.ObserveFrame(lDID, b.Add(2*time.Second), []aqara.RawTarget{{ID: 10 + i, TargetType: 0, Col: 5.5, Row: 4.5}}, nil)
		dlL.ObserveFrame(lDID, b.Add(5*time.Second), nil, nil)
	}
	lRep := dlL.Snapshot(lDID)
	if len(lRep.SuggestedDoors) != 1 || lRep.SuggestedDoors[0].Confidence < 0.75 {
		t.Fatalf("expected L-shaped room inner-wall doorway to reach high confidence, got %+v", lRep)
	}
}

func assertNoDoorFurnitureOverlap(t *testing.T, doors tracker.DoorReport, layout tracker.LayoutReport, explicitDoors map[int]struct{}) {
	t.Helper()
	doorCells := make(map[int]string)
	for b := range explicitDoors {
		doorCells[b] = "explicit_entrance"
	}
	for _, sd := range doors.SuggestedDoors {
		for _, b := range sd.Blocks {
			doorCells[b] = "suggested_door"
		}
	}
	for b, score := range doors.Heatmap {
		if score > 0 {
			if _, ok := doorCells[b]; !ok {
				doorCells[b] = "door_heatmap"
			}
		}
	}

	for _, s := range layout.Seating {
		for _, b := range s.Blocks {
			if kind, bad := doorCells[b]; bad {
				t.Fatalf("furniture seating block %d overlaps %s", b, kind)
			}
		}
	}
	for _, o := range layout.Obstacles {
		for _, b := range o.Blocks {
			if kind, bad := doorCells[b]; bad {
				t.Fatalf("furniture obstacle block %d overlaps %s", b, kind)
			}
		}
	}
	for b := range layout.DwellHeatmap {
		if kind, bad := doorCells[b]; bad {
			t.Fatalf("furniture dwell_heatmap block %d overlaps %s", b, kind)
		}
	}
}
