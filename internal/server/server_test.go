package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices"
	"github.com/charles-d-burton/lumicore/internal/devices/fp2"
	"github.com/charles-d-burton/lumicore/internal/devices/local2d"
	"github.com/charles-d-burton/lumicore/internal/server"
	"github.com/charles-d-burton/lumicore/internal/tracker"
	"github.com/charles-d-burton/lumicore/internal/ws"
)

func testToken() string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"}`))
	pay, _ := json.Marshal(map[string]any{"exp": time.Now().Add(7 * 24 * time.Hour).Unix()})
	return hdr + "." + base64.RawURLEncoding.EncodeToString(pay) + ".sig"
}

func TestServerDriversAuthCommandsAndWebSocket(t *testing.T) {
	did := "lumi1.54ef44a1b2c3"
	currentSens := "2"

	aqaraMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/res/query/by/resourceId":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": []map[string]any{
					{"subjectId": did, "resourceId": aqara.RIDSensitivity, "value": currentSens},
					{"subjectId": did, "resourceId": aqara.RIDApproachDistance, "value": "1"},
					{"subjectId": did, "resourceId": aqara.RIDAIMode, "value": "1"},
				},
			})
		case "/devex/radar/range/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": []aqara.Zone{
					{DeviceID: did, RangeID: 1, Name: "Desk", RegionType: aqara.RegionDetection, BlockList: []int{9}, Sensitivity: 2},
				},
			})
		case "/devex/radar/range/set":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{}})
		case "/devex/radar/range/del":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{}})
		case "/res/write":
			var body struct {
				Data map[string]string `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if v, ok := body.Data[aqara.RIDSensitivity]; ok {
				currentSens = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer aqaraMock.Close()

	stateDir := t.TempDir()
	store := aqara.NewSessionStore(filepath.Join(stateDir, "session.json"))
	_ = store.Save(&aqara.Session{
		UserID: "u1", Token: testToken(), PhoneID: "P1", Area: "US", Country: "US", AppID: "a", AppKey: "k",
	})
	cloud := aqara.NewClient(store, aqara.WithBaseURL(aqaraMock.URL+"/"))
	reg, err := devices.NewDefaultRegistry(fp2.New())
	if err != nil {
		t.Fatalf("registry error: %v", err)
	}
	leases := tracker.NewLeaseManager(tracker.DefaultLeaseConfig(), nil)

	srv := server.New(cloud, reg, leases, tracker.DefaultFilterConfig(), nil, stateDir, "secret-token", nil)
	defer srv.Stop()
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()

	// 1. Embedded Web UI and Health endpoint are open without Bearer token
	resp, err := http.Get(httpSrv.URL + "/")
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("web ui failed: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()

	resp, err = http.Get(httpSrv.URL + "/api/v1/health")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("health failed: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()

	// 2. Protected /api/v1/drivers rejects missing token and succeeds with Bearer token
	resp, _ = http.Get(httpSrv.URL + "/api/v1/drivers")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	authedReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, httpSrv.URL+path, &buf)
		req.Header.Set("Authorization", "Bearer secret-token")
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %s %s failed: %v", method, path, err)
		}
		return r
	}

	resp = authedReq(http.MethodGet, "/api/v1/drivers", nil)
	var drvResp struct {
		Drivers         []devices.DriverInfo `json:"drivers"`
		SupportedModels []string             `json:"supported_models"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&drvResp)
	resp.Body.Close()
	if len(drvResp.Drivers) != 1 || drvResp.Drivers[0].Name != "fp2" || len(drvResp.SupportedModels) != 3 {
		t.Fatalf("unexpected drivers response: %+v", drvResp)
	}

	// 3. Register an FP2 by model PS-S02E
	resp = authedReq(http.MethodPost, "/api/v1/devices", map[string]any{
		"devices": []map[string]any{
			{"serial": "54EF44A1B2C3", "model": "PS-S02E", "name": "Bedroom FP2", "area": "Bedroom"},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register devices failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 4. Execute dynamic driver command set_sensitivity -> High
	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/command", map[string]any{
		"command": "set_sensitivity",
		"payload": map[string]any{"option": "High"},
	})
	var ds server.DeviceState
	_ = json.NewDecoder(resp.Body).Decode(&ds)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || ds.Values["sensitivity"] != "High" {
		t.Fatalf("command set_sensitivity failed: status=%d state=%+v", resp.StatusCode, ds)
	}

	// 5. Execute backup_zones, save zone, and delete zone endpoints
	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/command", map[string]any{
		"command": "backup_zones",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("backup_zones failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/zones", map[string]any{
		"is_new": true,
		"zone": map[string]any{
			"name":        "Couch",
			"regionType":  0,
			"colorId":     2,
			"sensitivity": 2,
			"blockList":   []int{20, 21},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save zone failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = authedReq(http.MethodDelete, "/api/v1/devices/"+did+"/zones/1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete zone failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 5b. Pin zone link and set ignored zones
	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/zone-links", map[string]any{
		"range_id":  1,
		"entity_id": "binary_sensor.fp2_desk",
	})
	var dsLink server.DeviceState
	_ = json.NewDecoder(resp.Body).Decode(&dsLink)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(dsLink.ZoneLinks) != 1 || dsLink.ZoneLinks[0].EntityID != "binary_sensor.fp2_desk" {
		t.Fatalf("zone-links failed: status=%d links=%+v", resp.StatusCode, dsLink.ZoneLinks)
	}

	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/ignored-zones", map[string]any{
		"ignored_zones": []string{"Cat Desk"},
	})
	var dsIgn server.DeviceState
	_ = json.NewDecoder(resp.Body).Decode(&dsIgn)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(dsIgn.IgnoredZones) != 1 || dsIgn.IgnoredZones[0] != "Cat Desk" {
		t.Fatalf("ignored-zones failed: status=%d ignored=%+v", resp.StatusCode, dsIgn.IgnoredZones)
	}

	// 5c. Apply discovered door blocks as Entrance/Exit zone and reset door heatmap
	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/doors/apply", map[string]any{
		"blocks": []int{17, 18, 33, 34},
		"name":   "Bedroom Door",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("doors/apply failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/doors/reset", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("doors/reset failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 5d. Generic pluggable Learner endpoints
	resp = authedReq(http.MethodGet, "/api/v1/devices/"+did+"/learning", nil)
	var learnRep devices.LearningReport
	_ = json.NewDecoder(resp.Body).Decode(&learnRep)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || learnRep.Kind != "doorways" {
		t.Fatalf("GET /learning failed: status=%d rep=%+v", resp.StatusCode, learnRep)
	}
	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/learning/apply", map[string]any{
		"blocks": []int{17, 18},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /learning/apply failed: %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/learning/reset", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /learning/reset failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 6. Update config via /api/v1/config
	gated := false
	resp = authedReq(http.MethodPost, "/api/v1/config", map[string]any{"occupancy_gated": gated})
	var hub server.HubSnapshot
	_ = json.NewDecoder(resp.Body).Decode(&hub)
	resp.Body.Close()
	if hub.OccupancyGated != false {
		t.Fatalf("expected occupancy_gated=false after config update")
	}

	// 7. WebSocket snapshot + occupancy command
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/api/v1/ws"
	hdr := http.Header{"Authorization": []string{"Bearer secret-token"}}
	conn, err := ws.Dial(context.Background(), wsURL, hdr, nil)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer conn.Close()

	msg, err := conn.ReadText(2 * time.Second)
	if err != nil {
		t.Fatalf("ws read initial snapshot failed: %v", err)
	}
	if !strings.Contains(msg, `"type":"snapshot"`) || !strings.Contains(msg, `"fp2"`) {
		t.Fatalf("unexpected initial WS snapshot: %s", msg)
	}
	if err := conn.WriteText(`{"type":"occupancy","did":"` + did + `","occupied":true}`); err != nil {
		t.Fatalf("ws write occupancy failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if !srv.Snapshot().Devices[did].Meta.Occupied {
		t.Fatalf("expected WS occupancy update to mark device occupied")
	}
}

func TestServerLocal2DOfflinePipeline(t *testing.T) {
	// Zero Aqara session, unreachable Aqara URL -> proves 100% offline local 2D operation.
	stateDir := t.TempDir()
	store := aqara.NewSessionStore(filepath.Join(stateDir, "session.json"))
	cloud := aqara.NewClient(store, aqara.WithBaseURL("http://127.0.0.1:1/"))

	reg, err := devices.NewDefaultRegistry(fp2.New(), local2d.New())
	if err != nil {
		t.Fatalf("registry error: %v", err)
	}
	leases := tracker.NewLeaseManager(tracker.DefaultLeaseConfig(), nil)

	fastCfg := tracker.FilterConfig{
		MinSeparationBlocks: 2.5,
		DwellIncrease:       10 * time.Millisecond,
		DwellDecrease:       10 * time.Millisecond,
		StaleTimeout:        10 * time.Second,
	}
	srv := server.New(cloud, reg, leases, fastCfg, nil, stateDir, "local-secret", nil)
	defer srv.Stop()
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()

	authedReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, httpSrv.URL+path, &buf)
		req.Header.Set("Authorization", "Bearer local-secret")
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %s %s failed: %v", method, path, err)
		}
		return r
	}

	// 1. Register an Everything Presence Lite (LD2450) sensor with no Aqara login
	resp := authedReq(http.MethodPost, "/api/v1/devices", map[string]any{
		"devices": []map[string]any{
			{
				"did":    "local2d.office_ep_lite",
				"driver": "local2d",
				"model":  "EVERYTHING-PRESENCE-LITE",
				"name":   "Office EP Lite",
				"area":   "Office",
			},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register local2d device failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	did := "local2d.office_ep_lite"

	// 2. Push 2 well-separated targets in millimeters over HTTP POST /api/v1/devices/{did}/targets
	// Target 1: x=-1500mm (col=11), y=2000mm (row=4)
	// Target 2: x=+1500mm (col=5), y=3500mm (row=7)
	// Separation = sqrt(6^2 + 3^2) = 6.7 blocks = 3.35m -> 2 distinct people!
	postTargets := map[string]any{
		"unit": "mm",
		"targets": []map[string]any{
			{"id": 1, "x": -1500, "y": 2000},
			{"id": 2, "x": 1500, "y": 3500},
		},
	}
	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/targets", postTargets)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST targets #1 failed: %d", resp.StatusCode)
	}
	time.Sleep(25 * time.Millisecond)
	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/targets", postTargets)
	var trState tracker.RoomSnapshot
	_ = json.NewDecoder(resp.Body).Decode(&trState)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST targets #2 failed: %d", resp.StatusCode)
	}
	if trState.CloudStatus != tracker.StatusLocal || !trState.Available {
		t.Fatalf("expected local available state, got %+v", trState)
	}
	if trState.PeopleCount != 2 || !trState.MultiplePeople {
		t.Fatalf("expected 2 people & MultiplePeople=true, got %+v", trState)
	}

	// Verify hub snapshot aggregates local2d sensor offline
	snap := srv.Snapshot()
	if snap.TotalPeopleCount != 2 || !snap.MultiplePeople || snap.Session.SignedIn {
		t.Fatalf("unexpected offline hub snapshot: total=%d multi=%v signed_in=%v", snap.TotalPeopleCount, snap.MultiplePeople, snap.Session.SignedIn)
	}

	// 3. Push targets over WebSocket {"type":"targets", ...} with 1 target (should drop to 1 person)
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/api/v1/ws"
	hdr := http.Header{"Authorization": []string{"Bearer local-secret"}}
	conn, err := ws.Dial(context.Background(), wsURL, hdr, nil)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ReadText(2 * time.Second); err != nil {
		t.Fatalf("ws read initial snapshot failed: %v", err)
	}
	wsOne := `{"type":"targets","did":"` + did + `","unit":"m","targets":[{"id":1,"x":-1.0,"y":2.0}]}`
	if err := conn.WriteText(wsOne); err != nil {
		t.Fatalf("ws write targets #1 failed: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	if err := conn.WriteText(wsOne); err != nil {
		t.Fatalf("ws write targets #2 failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	cur := srv.Snapshot().Devices[did].Tracking
	if cur.PeopleCount != 1 || cur.MultiplePeople || cur.CloudStatus != tracker.StatusLocal {
		t.Fatalf("expected 1 person after WS targets update, got %+v", cur)
	}

	// 4. Local 16x20 zone CRUD + backup + Learner endpoints work 100% offline
	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/zones", map[string]any{
		"is_new": true,
		"zone": map[string]any{
			"name":        "Desk",
			"regionType":  0,
			"colorId":     1,
			"sensitivity": 2,
			"blockList":   []int{45, 46, 61, 62},
		},
	})
	var dsZone server.DeviceState
	_ = json.NewDecoder(resp.Body).Decode(&dsZone)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(dsZone.Zones) != 1 || dsZone.Zones[0].Name != "Desk" {
		t.Fatalf("local save zone failed: status=%d zones=%+v", resp.StatusCode, dsZone.Zones)
	}

	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/command", map[string]any{
		"command": "backup_zones",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("local backup_zones failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/learning/apply", map[string]any{
		"name":   "Office Door",
		"blocks": []int{17, 18},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("local learning/apply failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = authedReq(http.MethodGet, "/api/v1/devices/"+did+"/learning", nil)
	var rep devices.LearningReport
	_ = json.NewDecoder(resp.Body).Decode(&rep)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || rep.Kind != "doorways" {
		t.Fatalf("local GET /learning failed: status=%d rep=%+v", resp.StatusCode, rep)
	}

	resp = authedReq(http.MethodDelete, "/api/v1/devices/"+did+"/zones/1", nil)
	var dsDel server.DeviceState
	_ = json.NewDecoder(resp.Body).Decode(&dsDel)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(dsDel.Zones) != 1 || dsDel.Zones[0].RegionType != aqara.RegionEntrance {
		t.Fatalf("local delete zone failed: status=%d zones=%+v", resp.StatusCode, dsDel.Zones)
	}
}

func TestServerOverlapDoubleCountSuppressionAndTransitions(t *testing.T) {
	stateDir := t.TempDir()
	store := aqara.NewSessionStore(filepath.Join(stateDir, "session.json"))
	cloud := aqara.NewClient(store, aqara.WithBaseURL("http://127.0.0.1:1/"))
	reg, err := devices.NewDefaultRegistry(fp2.New(), local2d.New())
	if err != nil {
		t.Fatalf("registry error: %v", err)
	}
	leases := tracker.NewLeaseManager(tracker.DefaultLeaseConfig(), nil)
	fastCfg := tracker.FilterConfig{
		MinSeparationBlocks: 2.5,
		DwellIncrease:       5 * time.Millisecond,
		DwellDecrease:       5 * time.Millisecond,
		StaleTimeout:        10 * time.Second,
	}
	srv := server.New(cloud, reg, leases, fastCfg, nil, stateDir, "ov-secret", nil)
	defer srv.Stop()
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()

	authedReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, httpSrv.URL+path, &buf)
		req.Header.Set("Authorization", "Bearer ov-secret")
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %s %s failed: %v", method, path, err)
		}
		return r
	}

	officeDID := "local2d.office"
	hallDID := "local2d.hallway"
	resp := authedReq(http.MethodPost, "/api/v1/devices", map[string]any{
		"devices": []map[string]any{
			{"did": officeDID, "driver": "local2d", "model": "LD2450", "name": "Office"},
			{"did": hallDID, "driver": "local2d", "model": "LD2450", "name": "Hallway"},
		},
	})
	resp.Body.Close()

	// Create matching Entrance/Exit doorway zones named "Hallway Door" on both sensors
	officeBlock := aqara.BlockID(2, 2) // col=2.5, row=2.5
	hallBlock := aqara.BlockID(2, 12)  // col=12.5, row=2.5
	for did, blk := range map[string]int{officeDID: officeBlock, hallDID: hallBlock} {
		r := authedReq(http.MethodPost, "/api/v1/devices/"+did+"/zones", map[string]any{
			"is_new": true,
			"zone": map[string]any{
				"name":       "Hallway Door",
				"regionType": aqara.RegionEntrance,
				"colorId":    4,
				"blockList":  []int{blk},
			},
		})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("save entrance zone for %s failed: %d", did, r.StatusCode)
		}
		r.Body.Close()
	}

	// Connect WebSocket client to confirm live transition broadcast
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/api/v1/ws"
	conn, err := ws.Dial(context.Background(), wsURL, http.Header{"Authorization": []string{"Bearer ov-secret"}}, nil)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer conn.Close()
	_, _ = conn.ReadText(2 * time.Second) // initial snapshot

	// Push 1 target standing inside the shared doorway on BOTH sensors simultaneously
	for pass := range 2 {
		if pass == 1 {
			time.Sleep(15 * time.Millisecond)
		}
		r1 := authedReq(http.MethodPost, "/api/v1/devices/"+officeDID+"/targets", map[string]any{
			"unit": "grid", "targets": []map[string]any{{"id": 1, "x": 2.5, "y": 2.5}},
		})
		r1.Body.Close()
		r2 := authedReq(http.MethodPost, "/api/v1/devices/"+hallDID+"/targets", map[string]any{
			"unit": "grid", "targets": []map[string]any{{"id": 2, "x": 12.5, "y": 2.5}},
		})
		r2.Body.Close()
	}

	// Both rooms see 1 person, but overlap double-count suppression keeps TotalPeopleCount == 1!
	snap := srv.Snapshot()
	if snap.Devices[officeDID].Tracking.PeopleCount != 1 || snap.Devices[hallDID].Tracking.PeopleCount != 1 {
		t.Fatalf("expected 1 person per room, got office=%d hall=%d",
			snap.Devices[officeDID].Tracking.PeopleCount, snap.Devices[hallDID].Tracking.PeopleCount)
	}
	if snap.TotalPeopleCount != 1 || snap.MultiplePeople || snap.OverlapDedupCount != 1 || len(snap.ActiveOverlaps) != 1 {
		t.Fatalf("expected overlap dedup to keep TotalPeopleCount=1, MultiplePeople=false, dedup=1; got total=%d multi=%v dedup=%d overlaps=%+v",
			snap.TotalPeopleCount, snap.MultiplePeople, snap.OverlapDedupCount, snap.ActiveOverlaps)
	}
	if !snap.Devices[officeDID].DoorPresence.InDoorZone || snap.Devices[officeDID].DoorPresence.ActiveDoor != "Hallway Door" {
		t.Fatalf("expected office DoorPresence in Hallway Door, got %+v", snap.Devices[officeDID].DoorPresence)
	}

	// Verify GET /api/v1/transitions reports transitions & active overlap
	resp = authedReq(http.MethodGet, "/api/v1/transitions", nil)
	var trResp struct {
		OverlapDedup      bool                      `json:"overlap_dedup"`
		OverlapDedupCount int                       `json:"overlap_dedup_count"`
		ActiveOverlaps    []tracker.ActiveOverlap   `json:"active_overlaps"`
		RecentTransitions []tracker.TransitionEvent `json:"recent_transitions"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&trResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !trResp.OverlapDedup || trResp.OverlapDedupCount != 1 || len(trResp.RecentTransitions) == 0 {
		t.Fatalf("unexpected /api/v1/transitions response: %+v", trResp)
	}

	// Verify WS streamed at least one "transition" message
	sawTransitionWS := false
	for range 8 {
		msg, err := conn.ReadText(300 * time.Millisecond)
		if err != nil {
			break
		}
		if strings.Contains(msg, `"type":"transition"`) {
			sawTransitionWS = true
			break
		}
	}
	if !sawTransitionWS {
		t.Fatalf("expected live WS transition message")
	}

	// Disabling overlap_dedup via /api/v1/config restores raw sum (2)
	resp = authedReq(http.MethodPost, "/api/v1/config", map[string]any{"overlap_dedup": false})
	var hubOff server.HubSnapshot
	_ = json.NewDecoder(resp.Body).Decode(&hubOff)
	resp.Body.Close()
	if hubOff.OverlapDedup || hubOff.TotalPeopleCount != 2 || hubOff.OverlapDedupCount != 0 {
		t.Fatalf("expected TotalPeopleCount=2 when overlap_dedup=false, got %+v", hubOff)
	}
}

func TestServerAuthEndpointsOccupancyLeaseFurnitureResetAndLifecycle(t *testing.T) {
	did := "lumi1.54ef44a1b2c3"
	aqaraMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":   0,
				"result": map[string]any{"userId": "u1", "token": testToken()},
			})
		case "/res/query/by/resourceId":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": []map[string]any{
					{"subjectId": did, "resourceId": aqara.RIDSensitivity, "value": "2"},
					{"subjectId": did, "resourceId": aqara.RIDApproachDistance, "value": "1"},
					{"subjectId": did, "resourceId": aqara.RIDAIMode, "value": "1"},
				},
			})
		case "/devex/radar/range/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": []aqara.Zone{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer aqaraMock.Close()

	stateDir := t.TempDir()
	store := aqara.NewSessionStore(filepath.Join(stateDir, "session.json"))
	cloud := aqara.NewClient(store, aqara.WithBaseURL(aqaraMock.URL+"/"))
	reg, err := devices.NewDefaultRegistry(fp2.New(), local2d.New())
	if err != nil {
		t.Fatalf("registry error: %v", err)
	}
	srv := server.New(cloud, reg, tracker.NewLeaseManager(tracker.DefaultLeaseConfig(), nil), tracker.DefaultFilterConfig(), nil, stateDir, "tok", nil)
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()

	authedReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, httpSrv.URL+path, &buf)
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %s %s failed: %v", method, path, err)
		}
		return r
	}

	// Auth status -> login -> status -> logout
	resp := authedReq(http.MethodGet, "/api/v1/auth/status", nil)
	var st aqara.SessionStatus
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || st.SignedIn {
		t.Fatalf("expected signed_in=false initially, got status=%d %+v", resp.StatusCode, st)
	}

	resp = authedReq(http.MethodPost, "/api/v1/auth/login", map[string]any{
		"account":  "user@example.com",
		"password": "secret",
		"country":  "US",
	})
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !st.SignedIn {
		t.Fatalf("login failed: status=%d %+v", resp.StatusCode, st)
	}

	// Register device, list devices, set occupancy, viewer lease, refresh, reset furniture
	resp = authedReq(http.MethodPost, "/api/v1/devices", map[string]any{
		"devices": []map[string]any{
			{"serial": "54EF44A1B2C3", "model": "PS-S02E", "name": "Bedroom"},
		},
	})
	resp.Body.Close()

	resp = authedReq(http.MethodGet, "/api/v1/devices", nil)
	var hub server.HubSnapshot
	_ = json.NewDecoder(resp.Body).Decode(&hub)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(hub.Devices) != 1 {
		t.Fatalf("GET /api/v1/devices failed: status=%d devs=%d", resp.StatusCode, len(hub.Devices))
	}

	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/occupancy", map[string]any{"occupied": true})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !srv.Snapshot().Devices[did].Meta.Occupied {
		t.Fatalf("POST occupancy failed: status=%d", resp.StatusCode)
	}

	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/lease", map[string]any{"viewer_id": "ui", "seconds": 30})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST lease failed: %d", resp.StatusCode)
	}

	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/refresh", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST refresh failed: %d", resp.StatusCode)
	}

	resp = authedReq(http.MethodPost, "/api/v1/devices/"+did+"/furniture/reset", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST furniture/reset failed: %d", resp.StatusCode)
	}

	resp = authedReq(http.MethodPost, "/api/v1/auth/logout", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || cloud.Status().SignedIn {
		t.Fatalf("POST logout failed: status=%d signed_in=%v", resp.StatusCode, cloud.Status().SignedIn)
	}
	srv.Stop()

	// New server instance started against the same stateDir loads persisted devices & runs ListenAndServe cleanly
	reg2, _ := devices.NewDefaultRegistry(fp2.New(), local2d.New())
	srv2 := server.New(cloud, reg2, tracker.NewLeaseManager(tracker.DefaultLeaseConfig(), nil), tracker.DefaultFilterConfig(), nil, stateDir, "tok", nil)
	ctx, cancel := context.WithCancel(context.Background())
	srv2.Start(ctx)
	if _, ok := srv2.Snapshot().Devices[did]; !ok {
		t.Fatalf("expected persisted device %s after Start", did)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv2.ListenAndServe(ctx, "127.0.0.1:0") }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("ListenAndServe returned error on cancel: %v", err)
	}
	srv2.Stop()
}
