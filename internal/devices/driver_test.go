package devices_test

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
	"github.com/charles-d-burton/lumicore/internal/devices"
	"github.com/charles-d-burton/lumicore/internal/devices/fp2"
	"github.com/charles-d-burton/lumicore/internal/devices/local2d"
)

type stubDriver struct {
	info devices.DriverInfo
}

func (s *stubDriver) Info() devices.DriverInfo { return s.info }
func (s *stubDriver) Refresh(context.Context, *aqara.Client, string) (devices.RefreshResult, error) {
	return devices.RefreshResult{Values: map[string]any{"ok": true}}, nil
}
func (s *stubDriver) HandleCommand(context.Context, *aqara.Client, string, string, map[string]any) error {
	return nil
}

func testJWT() string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"}`))
	pay, _ := json.Marshal(map[string]any{"exp": time.Now().Add(24 * time.Hour).Unix()})
	return hdr + "." + base64.RawURLEncoding.EncodeToString(pay) + ".sig"
}

func TestRegistryResolveAndMetadata(t *testing.T) {
	reg, err := devices.NewDefaultRegistry(
		fp2.New(),
		&stubDriver{info: devices.DriverInfo{
			Name:            "fp1e",
			DisplayName:     "Aqara Presence Sensor FP1E",
			SupportedModels: []string{"PS-S03D"},
		}},
	)
	if err != nil {
		t.Fatalf("NewDefaultRegistry failed: %v", err)
	}

	// Duplicate registration fails
	if err := reg.Register(fp2.New()); err == nil {
		t.Fatalf("expected duplicate driver registration error")
	}

	// Resolve by hardware model (case-insensitive)
	drv, ok := reg.Resolve("ps-s02e", "", "")
	if !ok || drv.Info().Name != "fp2" {
		t.Fatalf("expected fp2 for ps-s02e, got %v ok=%v", drv, ok)
	}
	drv, ok = reg.Resolve("PS-S03D", "", "")
	if !ok || drv.Info().Name != "fp1e" {
		t.Fatalf("expected fp1e for PS-S03D, got %v ok=%v", drv, ok)
	}

	// Fallback to explicit driver name, then default
	drv, ok = reg.Resolve("UNKNOWN-MODEL", "fp1e", "fp2")
	if !ok || drv.Info().Name != "fp1e" {
		t.Fatalf("expected explicit driver fallback fp1e")
	}
	drv, ok = reg.Resolve("", "", "fp2")
	if !ok || drv.Info().Name != "fp2" {
		t.Fatalf("expected default driver fallback fp2")
	}

	models := reg.AllSupportedModels()
	if len(models) != 4 {
		t.Fatalf("expected 4 sorted models, got %v", models)
	}
	infos := reg.AllInfo()
	if len(infos) != 2 || infos[0].Name != "fp1e" || infos[1].Name != "fp2" {
		t.Fatalf("expected sorted driver infos [fp1e fp2], got %+v", infos)
	}
	if err := reg.Close(); err != nil {
		t.Fatalf("Registry.Close failed: %v", err)
	}
}

func TestFP2DriverRefreshAndCommands(t *testing.T) {
	var writes []map[string]any
	did := "lumi1.54ef44a1b2c3"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/res/query/by/resourceId":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": []map[string]any{
					{"subjectId": did, "resourceId": aqara.RIDSensitivity, "value": "3"},
					{"subjectId": did, "resourceId": aqara.RIDApproachDistance, "value": "0"},
					{"subjectId": did, "resourceId": aqara.RIDAIMode, "value": "1"},
				},
			})
		case "/devex/radar/range/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": []aqara.Zone{
					{DeviceID: did, Name: "Desk", RegionType: aqara.RegionDetection, BlockList: []int{9, 10}, Sensitivity: 2},
				},
			})
		case "/res/write":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			writes = append(writes, body)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "result": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := aqara.NewSessionStore(filepath.Join(t.TempDir(), "session.json"))
	_ = store.Save(&aqara.Session{
		UserID: "u1", Token: testJWT(), PhoneID: "P1", Area: "US", Country: "US", AppID: "a", AppKey: "k",
	})
	cloud := aqara.NewClient(store, aqara.WithBaseURL(srv.URL+"/"))
	drv := fp2.New()
	defer drv.Close()

	ctx := context.Background()
	res, err := drv.Refresh(ctx, cloud, did)
	if err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}
	if res.Values["sensitivity"] != "High" || res.Values["approach_distance"] != "Far" || res.Values["ai_detection"] != true {
		t.Fatalf("unexpected Refresh values: %+v", res.Values)
	}
	if len(res.Zones) != 1 || res.Zones[0].Name != "Desk" {
		t.Fatalf("unexpected Refresh zones: %+v", res.Zones)
	}

	if err := drv.HandleCommand(ctx, cloud, did, "set_sensitivity", map[string]any{"option": "Low"}); err != nil {
		t.Fatalf("set_sensitivity failed: %v", err)
	}
	if err := drv.HandleCommand(ctx, cloud, did, "set_approach_distance", map[string]any{"option": "Close"}); err != nil {
		t.Fatalf("set_approach_distance failed: %v", err)
	}
	if err := drv.HandleCommand(ctx, cloud, did, "set_ai_detection", map[string]any{"value": false}); err != nil {
		t.Fatalf("set_ai_detection failed: %v", err)
	}
	if err := drv.HandleCommand(ctx, cloud, did, "start_ai_learning", nil); err != nil {
		t.Fatalf("start_ai_learning failed: %v", err)
	}
	if err := drv.HandleCommand(ctx, cloud, did, "set_sensitivity", map[string]any{"option": "Bogus"}); err == nil {
		t.Fatalf("expected invalid sensitivity option to fail")
	}
	if len(writes) != 4 {
		t.Fatalf("expected 4 Aqara res/write calls, got %d", len(writes))
	}

	// Verify FP2 implements the pluggable devices.Learner interface
	var learner devices.Learner = drv
	if learner.LearningKind() != "doorways" {
		t.Fatalf("expected LearningKind=doorways, got %q", learner.LearningKind())
	}
	t0 := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	learner.Observe(did, t0, fp2.DoorObservation{Targets: []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 5.5, Row: 5.5}}})
	learner.Observe(did, t0.Add(3*time.Second), fp2.DoorObservation{Targets: []aqara.RawTarget{{ID: 1, TargetType: 0, Col: 1.5, Row: 1.5}}})
	learner.Observe(did, t0.Add(6*time.Second), fp2.DoorObservation{Flush: true})
	rep := learner.Report(did)
	if rep.Kind != "doorways" || rep.TotalEvents != 1 {
		t.Fatalf("unexpected learner report: %+v", rep)
	}
	if err := learner.ResetLearned(did); err != nil {
		t.Fatalf("ResetLearned failed: %v", err)
	}
	if rep := learner.Report(did); rep.TotalEvents != 0 {
		t.Fatalf("expected 0 events after ResetLearned, got %+v", rep)
	}
}

func TestLocal2DDriverZonesAndLearner(t *testing.T) {
	drv := local2d.New()
	defer drv.Close()
	drv.AttachStateDir(t.TempDir())

	info := drv.Info()
	if info.Name != "local2d" || !info.SupportsLiveTrack {
		t.Fatalf("unexpected local2d info: %+v", info)
	}
	for _, ent := range info.Entities {
		if ent.RequiresCloud {
			t.Fatalf("local2d entity %q should not require cloud", ent.Key)
		}
	}

	// Verify registry resolves LD2450 / Everything Presence Lite / Apollo MTR-1 to local2d
	reg, err := devices.NewDefaultRegistry(fp2.New(), drv)
	if err != nil {
		t.Fatalf("NewDefaultRegistry failed: %v", err)
	}
	for _, model := range []string{"LD2450", "hlk-ld2450", "EVERYTHING-PRESENCE-LITE", "MTR-1", "SCREEK-2A", "LOCAL-2D"} {
		resolved, ok := reg.Resolve(model, "", "")
		if !ok || resolved.Info().Name != "local2d" {
			t.Fatalf("expected local2d for model %q, got %v ok=%v", model, resolved, ok)
		}
	}

	did := "local2d.office_ep_lite"
	ctx := context.Background()

	// Save, update, refresh, and delete local 16x20 zones with nil Aqara client
	zones, err := drv.SaveZone(did, aqara.Zone{
		Name:        "Desk",
		RegionType:  aqara.RegionDetection,
		ColorID:     1,
		Sensitivity: 2,
		BlockList:   []int{25, 26, 41, 42},
	}, true)
	if err != nil || len(zones) != 1 || zones[0].RangeID != 1 {
		t.Fatalf("SaveZone new failed: zones=%+v err=%v", zones, err)
	}

	zones[0].Name = "Standing Desk"
	zones, err = drv.SaveZone(did, zones[0], false)
	if err != nil || len(zones) != 1 || zones[0].Name != "Standing Desk" {
		t.Fatalf("SaveZone update failed: zones=%+v err=%v", zones, err)
	}

	res, err := drv.Refresh(ctx, nil, did)
	if err != nil || len(res.Zones) != 1 || res.Zones[0].Name != "Standing Desk" {
		t.Fatalf("Refresh offline failed: res=%+v err=%v", res, err)
	}

	// Learner ApplyLearned creates a local Entrance/Exit zone offline (cloud == nil)
	if err := drv.ApplyLearned(ctx, nil, did, map[string]any{
		"name":   "Office Door",
		"blocks": []int{17, 18},
	}); err != nil {
		t.Fatalf("ApplyLearned failed: %v", err)
	}
	res, err = drv.Refresh(ctx, nil, did)
	if err != nil || len(res.Zones) != 2 || res.Zones[1].RegionType != aqara.RegionEntrance || res.Zones[1].Name != "Office Door" {
		t.Fatalf("expected local Entrance/Exit zone after ApplyLearned, got %+v err=%v", res.Zones, err)
	}

	// Delete zone
	zones, err = drv.DeleteZone(did, 1)
	if err != nil || len(zones) != 1 || zones[0].RangeID != 2 {
		t.Fatalf("DeleteZone failed: zones=%+v err=%v", zones, err)
	}
}
