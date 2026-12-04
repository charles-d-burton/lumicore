package local2d_test

import (
	"context"
	"testing"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices/local2d"
	"github.com/charles-d-burton/lumicore/internal/tracker"
)

func TestLocal2DDriverLifecycleCommandsAndEdgeCases(t *testing.T) {
	drv := local2d.New()
	defer drv.Close()

	if info := drv.Info(); info.Name != "local2d" || !info.SupportsLiveTrack {
		t.Fatalf("unexpected local2d info: %+v", info)
	}

	// Empty state dir loads cleanly as empty
	did := "local2d.hall/sensor:1"
	if zones, err := drv.LoadZones(did); err != nil || len(zones) != 0 {
		t.Fatalf("expected empty zones without stateDir, got zones=%v err=%v", zones, err)
	}

	drv.AttachStateDir(t.TempDir())
	dl := tracker.NewDoorLearner("")
	defer dl.Close()
	drv.AttachDoorLearner(dl)

	// HandleCommand and Observe behavior
	if err := drv.HandleCommand(context.Background(), nil, did, "reboot", nil); err == nil {
		t.Fatalf("expected unsupported local2d command error")
	}
	if _, ok := drv.Observe(did, time.Now(), nil); ok {
		t.Fatalf("expected local2d Observe to be a no-op returning false")
	}

	// Validation error on SaveZone
	if _, err := drv.SaveZone(did, aqara.Zone{Name: "", RegionType: aqara.RegionDetection, BlockList: []int{1}}, true); err == nil {
		t.Fatalf("expected invalid zone to fail SaveZone")
	}

	// Create, update existing, update non-existent RangeID (append), refresh, delete
	zones, err := drv.SaveZone(did, aqara.Zone{
		Name:        "Couch",
		RegionType:  aqara.RegionDetection,
		ColorID:     1,
		Sensitivity: 2,
		BlockList:   []int{10, 11},
	}, true)
	if err != nil || len(zones) != 1 || zones[0].RangeID != 1 {
		t.Fatalf("SaveZone create failed: zones=%+v err=%v", zones, err)
	}

	zones, err = drv.SaveZone(did, aqara.Zone{
		RangeID:     5,
		Name:        "Reading Chair",
		RegionType:  aqara.RegionDetection,
		ColorID:     2,
		Sensitivity: 2,
		BlockList:   []int{20},
	}, false)
	if err != nil || len(zones) != 2 {
		t.Fatalf("SaveZone non-existent rangeId append failed: zones=%+v err=%v", zones, err)
	}

	res, err := drv.Refresh(context.Background(), nil, did)
	if err != nil || len(res.Zones) != 2 {
		t.Fatalf("Refresh failed: res=%+v err=%v", res, err)
	}

	if err := drv.ApplyLearned(context.Background(), nil, did, map[string]any{"blocks": []int{1, 2}, "name": "Arch"}); err != nil {
		t.Fatalf("ApplyLearned failed: %v", err)
	}
	if err := drv.ApplyLearned(context.Background(), nil, did, map[string]any{}); err == nil {
		t.Fatalf("expected ApplyLearned without learned doors or blocks to fail")
	}

	zones, err = drv.DeleteZone(did, 5)
	if err != nil || len(zones) != 2 {
		t.Fatalf("DeleteZone failed: zones=%+v err=%v", zones, err)
	}
}
