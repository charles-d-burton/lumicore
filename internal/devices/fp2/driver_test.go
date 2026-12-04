package fp2_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices/fp2"
	"github.com/charles-d-burton/lumicore/internal/tracker"
)

func makeFP2TestJWT() string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"}`))
	pay, _ := json.Marshal(map[string]any{"exp": time.Now().Add(24 * time.Hour).Unix()})
	return hdr + "." + base64.RawURLEncoding.EncodeToString(pay) + ".sig"
}

func TestFP2DriverCommandsObserveAndApplyLearned(t *testing.T) {
	did := "lumi1.54ef44a1b2c3"
	var setZoneCalls int
	var writtenRIDs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/res/query/by/resourceId":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": []map[string]any{
					{"subjectId": did, "resourceId": aqara.RIDSensitivity, "value": "2"},
					{"subjectId": did, "resourceId": aqara.RIDApproachDistance, "value": "1"},
					{"subjectId": did, "resourceId": aqara.RIDAIMode, "value": "0"},
				},
			})
		case "/devex/radar/range/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": []aqara.Zone{
					{DeviceID: did, RangeID: 1, Name: "Door", RegionType: aqara.RegionEntrance, BlockList: []int{5}},
				},
			})
		case "/devex/radar/range/set":
			setZoneCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{}})
		case "/res/write":
			var body struct {
				Data map[string]string `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for k := range body.Data {
				writtenRIDs = append(writtenRIDs, k)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := aqara.NewSessionStore(filepath.Join(t.TempDir(), "session.json"))
	_ = store.Save(&aqara.Session{
		UserID: "u1", Token: makeFP2TestJWT(), PhoneID: "P1", Area: "US", Country: "US", AppID: "a", AppKey: "k",
	})
	cloud := aqara.NewClient(store, aqara.WithBaseURL(srv.URL+"/"))

	drv := fp2.New()
	defer drv.Close()

	if info := drv.Info(); info.Name != "fp2" || !info.SupportsLiveTrack {
		t.Fatalf("unexpected fp2 info: %+v", info)
	}

	ctx := context.Background()
	res, err := drv.Refresh(ctx, cloud, did)
	if err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}
	if res.Values["sensitivity"] != "Medium" || res.Values["approach_distance"] != "Middle" || res.Values["ai_detection"] != false {
		t.Fatalf("unexpected refresh values: %+v", res.Values)
	}

	// Raw code options and error cases
	if err := drv.HandleCommand(ctx, cloud, did, "set_sensitivity", map[string]any{"option": "3"}); err != nil {
		t.Fatalf("raw sensitivity code failed: %v", err)
	}
	if err := drv.HandleCommand(ctx, cloud, did, "set_approach_distance", map[string]any{"option": "2"}); err != nil {
		t.Fatalf("raw approach code failed: %v", err)
	}
	if err := drv.HandleCommand(ctx, cloud, did, "set_ai_detection", map[string]any{"value": true}); err != nil {
		t.Fatalf("set_ai_detection true failed: %v", err)
	}
	if err := drv.HandleCommand(ctx, cloud, did, "set_approach_distance", map[string]any{"option": "Invalid"}); err == nil {
		t.Fatalf("expected invalid approach_distance error")
	}
	if err := drv.HandleCommand(ctx, cloud, did, "unknown_cmd", nil); err == nil {
		t.Fatalf("expected unsupported command error")
	}
	if len(writtenRIDs) != 3 {
		t.Fatalf("expected 3 writes, got %v", writtenRIDs)
	}

	// Observe ignores wrong payload types and delegates DoorObservation to attached learner
	dl := tracker.NewDoorLearner("")
	defer dl.Close()
	drv.AttachDoorLearner(dl)

	if _, ok := drv.Observe(did, time.Now(), "not-an-observation"); ok {
		t.Fatalf("expected non-DoorObservation event to be ignored")
	}
	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	if _, ok := drv.Observe(did, t0, fp2.DoorObservation{
		Targets: []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 6.5, Row: 6.5}},
	}); !ok {
		t.Fatalf("expected DoorObservation frame to be accepted")
	}
	if _, ok := drv.Observe(did, t0.Add(3*time.Second), fp2.DoorObservation{
		Targets: []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 1.5, Row: 1.5}},
	}); !ok {
		t.Fatalf("expected second DoorObservation frame to be accepted")
	}
	if _, ok := drv.Observe(did, t0.Add(6*time.Second), fp2.DoorObservation{Flush: true}); !ok {
		t.Fatalf("expected Flush DoorObservation to be accepted")
	}

	// ApplyLearned merges with existing Entrance zone via cloud SetZone
	if err := drv.ApplyLearned(ctx, cloud, did, map[string]any{"blocks": []int{6, 7}, "name": "Door"}); err != nil {
		t.Fatalf("ApplyLearned failed: %v", err)
	}
	if setZoneCalls != 1 {
		t.Fatalf("expected 1 SetZone call, got %d", setZoneCalls)
	}
	if err := drv.ApplyLearned(ctx, cloud, "lumi1.000000000000", map[string]any{"blocks": []int{}}); err == nil {
		t.Fatalf("expected empty blocks ApplyLearned without learned doors to fail")
	}
}
