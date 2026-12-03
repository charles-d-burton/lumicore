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
