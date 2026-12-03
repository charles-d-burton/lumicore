package local2d

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices"
	"github.com/charles-d-burton/lumicore/internal/tracker"
)

// Driver implements devices.Driver and devices.Learner for any local 2D multi-target
// mmWave radar sensor (Everything Presence Lite, Apollo MTR-1, HLK-LD2450 / ESPHome,
// Screek 2A, or custom HTTP/WebSocket coordinate feeds). Requires zero cloud account.
type Driver struct {
	mu       sync.RWMutex
	doors    *tracker.DoorLearner
	stateDir string
}

var (
	_ devices.Driver  = (*Driver)(nil)
	_ devices.Learner = (*Driver)(nil)
)

// New returns a universal local 2D mmWave sensor driver.
func New() *Driver {
	return &Driver{doors: tracker.NewDoorLearner("")}
}

// AttachDoorLearner binds the server's persistent DoorLearner.
func (d *Driver) AttachDoorLearner(dl *tracker.DoorLearner) {
	if dl == nil {
		return
	}
	d.mu.Lock()
	d.doors = dl
	d.mu.Unlock()
}

// AttachStateDir binds the server's persistent state directory for local 16x20 zone storage.
func (d *Driver) AttachStateDir(dir string) {
	d.mu.Lock()
	d.stateDir = dir
	d.mu.Unlock()
}

func (d *Driver) doorLearner() *tracker.DoorLearner {
	d.mu.RLock()
	dl := d.doors
	d.mu.RUnlock()
	return dl
}

// Info describes the universal local 2D mmWave models and Home Assistant entities.
// All entities have RequiresCloud: false so local sensors work 100% offline.
func (d *Driver) Info() devices.DriverInfo {
	return devices.DriverInfo{
		Name:        "local2d",
		DisplayName: "2D mmWave Presence Sensor (Local)",
		SupportedModels: []string{
			"LOCAL-2D",
			"LD2450",
			"HLK-LD2450",
			"EVERYTHING-PRESENCE-LITE",
			"MTR-1",
			"SCREEK-2A",
		},
		SupportsLiveTrack: true,
		Entities: []devices.EntitySpec{
			{
				Key:           "people_count",
				Platform:      "sensor",
				Name:          "People Count",
				StateClass:    "measurement",
				Icon:          "mdi:account-multiple",
				RequiresCloud: false,
			},
			{
				Key:            "raw_target_count",
				Platform:       "sensor",
				Name:           "Raw Target Count",
				StateClass:     "measurement",
				EntityCategory: "diagnostic",
				Icon:           "mdi:radar",
				RequiresCloud:  false,
			},
			{
				Key:            "cloud_status",
				Platform:       "sensor",
				Name:           "Stream Status",
				EntityCategory: "diagnostic",
				Icon:           "mdi:lan-connect",
				RequiresCloud:  false,
			},
			{
				Key:           "multiple_people",
				Platform:      "binary_sensor",
				Name:          "Multiple People",
				DeviceClass:   "occupancy",
				Icon:          "mdi:account-multiple-check",
				RequiresCloud: false,
			},
			{
				Key:           "in_door_zone",
				Platform:      "binary_sensor",
				Name:          "In Door Transition",
				DeviceClass:   "motion",
				Icon:          "mdi:door-open",
				RequiresCloud: false,
			},
			{
				Key:            "backup_zones",
				Platform:       "button",
				Name:           "Backup Zones",
				EntityCategory: "config",
				Icon:           "mdi:content-save",
				Command:        "backup_zones",
				RequiresCloud:  false,
			},
		},
	}
}

func (d *Driver) zonesPath(did string) string {
	d.mu.RLock()
	dir := d.stateDir
	d.mu.RUnlock()
	if dir == "" {
		return ""
	}
	safe := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "..", "_").Replace(did)
	return filepath.Join(dir, "local_zones", safe+".json")
}

// LoadZones loads locally stored 16x20 virtual zones for a local 2D mmWave device.
func (d *Driver) LoadZones(did string) ([]aqara.Zone, error) {
	path := d.zonesPath(did)
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var zones []aqara.Zone
	if err := json.Unmarshal(raw, &zones); err != nil {
		return nil, err
	}
	return zones, nil
}

// SaveZone persists a created or updated 16x20 virtual zone locally for a non-cloud 2D radar sensor.
func (d *Driver) SaveZone(did string, z aqara.Zone, isNew bool) ([]aqara.Zone, error) {
	z.DeviceID = did
	if err := aqara.ValidateZone(z, did, isNew); err != nil {
		return nil, err
	}
	zones, err := d.LoadZones(did)
	if err != nil {
		return nil, err
	}
	if isNew {
		maxID := 0
		for _, cur := range zones {
			if cur.RangeID > maxID {
				maxID = cur.RangeID
			}
		}
		z.RangeID = maxID + 1
		zones = append(zones, z)
	} else {
		replaced := false
		for i := range zones {
			if zones[i].RangeID == z.RangeID {
				zones[i] = z
				replaced = true
				break
			}
		}
		if !replaced {
			zones = append(zones, z)
		}
	}
	if err := d.writeZones(did, zones); err != nil {
		return nil, err
	}
	return zones, nil
}

// DeleteZone removes a local 16x20 virtual zone by rangeId.
func (d *Driver) DeleteZone(did string, rangeID int) ([]aqara.Zone, error) {
	zones, err := d.LoadZones(did)
	if err != nil {
		return nil, err
	}
	kept := make([]aqara.Zone, 0, len(zones))
	for _, z := range zones {
		if z.RangeID != rangeID {
			kept = append(kept, z)
		}
	}
	if err := d.writeZones(did, kept); err != nil {
		return nil, err
	}
	return kept, nil
}

func (d *Driver) writeZones(did string, zones []aqara.Zone) error {
	path := d.zonesPath(did)
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(zones, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Refresh loads locally persisted virtual zones (never contacts Aqara Cloud).
func (d *Driver) Refresh(_ context.Context, _ *aqara.Client, did string) (devices.RefreshResult, error) {
	zones, err := d.LoadZones(did)
	if err != nil {
		return devices.RefreshResult{}, err
	}
	return devices.RefreshResult{
		Values: map[string]any{},
		Zones:  zones,
	}, nil
}

// HandleCommand handles local2d driver commands (currently handled at server level for backup/refresh).
func (d *Driver) HandleCommand(_ context.Context, _ *aqara.Client, _, command string, _ map[string]any) error {
	return fmt.Errorf("unsupported local2d command %q", command)
}

// --- devices.Learner implementation (shared doorway + furniture discovery) ---

func (d *Driver) LearningKind() string { return "doorways" }

func (d *Driver) Observe(_ string, _ time.Time, _ any) (any, bool) { return nil, false }

func (d *Driver) Report(did string) devices.LearningReport {
	dl := d.doorLearner()
	if dl == nil {
		return devices.LearningReport{Kind: d.LearningKind(), DisplayName: "Doorway & Furniture Discovery"}
	}
	rep := dl.Snapshot(did)
	layout := dl.LayoutSnapshot(did)
	suggestions := make([]devices.LearningSuggestion, 0, len(rep.SuggestedDoors)+len(layout.Seating)+len(layout.Obstacles))
	for i, sd := range rep.SuggestedDoors {
		suggestions = append(suggestions, devices.LearningSuggestion{
			ID:             fmt.Sprintf("doorway_%d", i+1),
			Label:          fmt.Sprintf("Doorway #%d", i+1),
			Confidence:     sd.Confidence,
			Summary:        fmt.Sprintf("In: %d, Out: %d, Handoffs: %d (%d cells)", sd.EntryHits, sd.ExitHits, sd.HandoffHits, len(sd.Blocks)),
			ConnectedRooms: sd.ConnectedRooms,
			Data:           map[string]any{"kind": "doorway", "blocks": sd.Blocks},
		})
	}
	for i, s := range layout.Seating {
		suggestions = append(suggestions, devices.LearningSuggestion{
			ID:         fmt.Sprintf("seating_%d", i+1),
			Label:      s.Label,
			Confidence: s.Confidence,
			Summary:    fmt.Sprintf("Stationary dwell: %ds (%d cells)", s.DwellSec, len(s.Blocks)),
			Data:       map[string]any{"kind": "seating", "blocks": s.Blocks},
		})
	}
	for i, o := range layout.Obstacles {
		suggestions = append(suggestions, devices.LearningSuggestion{
			ID:         fmt.Sprintf("obstacle_%d", i+1),
			Label:      o.Label,
			Confidence: o.Confidence,
			Summary:    fmt.Sprintf("Enclosed unvisited area (%d cells)", len(o.Blocks)),
			Data:       map[string]any{"kind": "obstacle", "blocks": o.Blocks},
		})
	}
	return devices.LearningReport{
		Kind:        d.LearningKind(),
		DisplayName: "Doorway & Furniture Discovery",
		TotalEvents: rep.TotalEvents,
		Suggestions: suggestions,
		Details:     map[string]any{"doors": rep, "layout": layout},
	}
}

// ApplyLearned saves discovered doorway cells directly into the device's local Entrance/Exit zone.
func (d *Driver) ApplyLearned(_ context.Context, _ *aqara.Client, did string, payload map[string]any) error {
	dl := d.doorLearner()
	var blocks []int
	if raw, ok := payload["blocks"]; ok {
		switch v := raw.(type) {
		case []int:
			blocks = append(blocks, v...)
		case []any:
			for _, item := range v {
				switch n := item.(type) {
				case float64:
					blocks = append(blocks, int(n))
				case int:
					blocks = append(blocks, n)
				}
			}
		}
	}
	if len(blocks) == 0 && dl != nil {
		for _, sd := range dl.Snapshot(did).SuggestedDoors {
			blocks = append(blocks, sd.Blocks...)
		}
	}
	if len(blocks) == 0 {
		return fmt.Errorf("no doorway blocks discovered yet")
	}
	curZones, err := d.LoadZones(did)
	if err != nil {
		return err
	}
	var target aqara.Zone
	isNew := true
	seen := make(map[int]struct{})
	for _, z := range curZones {
		if z.RegionType == aqara.RegionEntrance {
			target = z
			isNew = false
			for _, b := range z.BlockList {
				seen[b] = struct{}{}
			}
			break
		}
	}
	if isNew {
		name, _ := payload["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			name = "Entrance / Exit"
		}
		target = aqara.Zone{
			DeviceID:   did,
			Name:       name,
			RegionType: aqara.RegionEntrance,
			ColorID:    4,
		}
	}
	for _, b := range blocks {
		if b >= 1 && b <= aqara.GridBlockCount {
			seen[b] = struct{}{}
		}
	}
	merged := make([]int, 0, len(seen))
	for b := range seen {
		merged = append(merged, b)
	}
	sort.Ints(merged)
	target.DeviceID = did
	target.BlockList = merged
	_, err = d.SaveZone(did, target, isNew)
	return err
}

func (d *Driver) ResetLearned(did string) error {
	if dl := d.doorLearner(); dl != nil {
		dl.Reset(did)
	}
	return nil
}
