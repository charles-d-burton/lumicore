package fp2

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices"
	"github.com/charles-d-burton/lumicore/internal/tracker"
)

var (
	sensitivityToCode = map[string]string{"Low": "1", "Medium": "2", "High": "3"}
	codeToSensitivity = map[string]string{"1": "Low", "2": "Medium", "3": "High"}

	approachToCode = map[string]string{"Far": "0", "Middle": "1", "Close": "2"}
	codeToApproach = map[string]string{"0": "Far", "1": "Middle", "2": "Close"}
)

// DoorObservation is the event payload accepted by Driver.Observe for doorway learning.
type DoorObservation struct {
	Targets        []aqara.RawTarget
	EntranceBlocks map[int]struct{}
	Flush          bool
}

// Driver implements devices.Driver and the optional devices.Learner interface for
// Aqara Presence Sensor FP2 (PS-S02D, PS-S02E, PS-T02E).
type Driver struct {
	mu    sync.RWMutex
	doors *tracker.DoorLearner
}

// Compile-time check that FP2 Driver implements both devices.Driver and devices.Learner.
var (
	_ devices.Driver  = (*Driver)(nil)
	_ devices.Learner = (*Driver)(nil)
)

// New returns an FP2 device driver with an in-memory DoorLearner (attach a persistent
// DoorLearner via AttachDoorLearner when wired into Server).
func New() *Driver {
	return &Driver{doors: tracker.NewDoorLearner("")}
}

// AttachDoorLearner binds a persistent tracker.DoorLearner to this FP2 driver.
func (d *Driver) AttachDoorLearner(dl *tracker.DoorLearner) {
	if dl == nil {
		return
	}
	d.mu.Lock()
	d.doors = dl
	d.mu.Unlock()
}

func (d *Driver) doorLearner() *tracker.DoorLearner {
	d.mu.RLock()
	dl := d.doors
	d.mu.RUnlock()
	return dl
}

// Info describes the FP2 models and Home Assistant entities exposed by this driver.
func (d *Driver) Info() devices.DriverInfo {
	return devices.DriverInfo{
		Name:              "fp2",
		DisplayName:       "Aqara Presence Sensor FP2",
		SupportedModels:   []string{"PS-S02D", "PS-S02E", "PS-T02E"},
		SupportsLiveTrack: true,
		Entities: []devices.EntitySpec{
			{
				Key:           "people_count",
				Platform:      "sensor",
				Name:          "People Count",
				StateClass:    "measurement",
				Icon:          "mdi:account-multiple",
				RequiresCloud: true,
			},
			{
				Key:            "raw_target_count",
				Platform:       "sensor",
				Name:           "Raw Target Count",
				StateClass:     "measurement",
				EntityCategory: "diagnostic",
				Icon:           "mdi:radar",
				RequiresCloud:  true,
			},
			{
				Key:            "cloud_status",
				Platform:       "sensor",
				Name:           "Cloud Status",
				EntityCategory: "diagnostic",
				Icon:           "mdi:cloud-check",
				RequiresCloud:  false,
			},
			{
				Key:           "multiple_people",
				Platform:      "binary_sensor",
				Name:          "Multiple People",
				DeviceClass:   "occupancy",
				Icon:          "mdi:account-multiple-check",
				RequiresCloud: true,
			},
			{
				Key:           "in_door_zone",
				Platform:      "binary_sensor",
				Name:          "In Door Transition",
				DeviceClass:   "motion",
				Icon:          "mdi:door-open",
				RequiresCloud: true,
			},
			{
				Key:            "sensitivity",
				Platform:       "select",
				Name:           "Sensitivity",
				Options:        []string{"Low", "Medium", "High"},
				EntityCategory: "config",
				Command:        "set_sensitivity",
				RequiresCloud:  true,
			},
			{
				Key:            "approach_distance",
				Platform:       "select",
				Name:           "Approach Distance",
				Options:        []string{"Far", "Middle", "Close"},
				EntityCategory: "config",
				Command:        "set_approach_distance",
				RequiresCloud:  true,
			},
			{
				Key:            "ai_detection",
				Platform:       "switch",
				Name:           "AI Person Detection",
				EntityCategory: "config",
				Icon:           "mdi:account-eye",
				Command:        "set_ai_detection",
				RequiresCloud:  true,
			},
			{
				Key:            "refresh",
				Platform:       "button",
				Name:           "Refresh",
				EntityCategory: "diagnostic",
				Icon:           "mdi:refresh",
				Command:        "refresh",
				RequiresCloud:  false,
			},
			{
				Key:            "ai_learning",
				Platform:       "button",
				Name:           "Start AI Learning",
				EntityCategory: "config",
				Icon:           "mdi:brain",
				Command:        "start_ai_learning",
				RequiresCloud:  true,
			},
			{
				Key:            "backup_zones",
				Platform:       "button",
				Name:           "Backup Zones",
				EntityCategory: "config",
				Icon:           "mdi:content-save",
				Command:        "backup_zones",
				RequiresCloud:  true,
			},
		},
	}
}

// Refresh fetches FP2 sensitivity, approach distance, AI detection state, and 16x20 zones.
func (d *Driver) Refresh(ctx context.Context, cloud *aqara.Client, did string) (devices.RefreshResult, error) {
	rids, err := cloud.QueryRIDs(ctx, did, []string{
		aqara.RIDSensitivity,
		aqara.RIDApproachDistance,
		aqara.RIDAIMode,
	})
	if err != nil {
		return devices.RefreshResult{}, err
	}
	zones, err := cloud.ListZones(ctx, did)
	if err != nil {
		return devices.RefreshResult{}, err
	}
	vals := map[string]any{
		"sensitivity":       codeToSensitivity[rids[aqara.RIDSensitivity]],
		"approach_distance": codeToApproach[rids[aqara.RIDApproachDistance]],
		"ai_detection":      rids[aqara.RIDAIMode] == "1",
	}
	return devices.RefreshResult{
		Values: vals,
		Zones:  zones,
	}, nil
}

// HandleCommand executes one FP2 write/action command against Aqara Cloud.
func (d *Driver) HandleCommand(ctx context.Context, cloud *aqara.Client, did, command string, payload map[string]any) error {
	switch command {
	case "set_sensitivity":
		opt, _ := payload["option"].(string)
		code, ok := sensitivityToCode[opt]
		if !ok {
			if _, okRaw := codeToSensitivity[opt]; okRaw {
				code = opt
			} else {
				return fmt.Errorf("invalid sensitivity %q", opt)
			}
		}
		return cloud.WriteRID(ctx, did, aqara.RIDSensitivity, code)
	case "set_approach_distance":
		opt, _ := payload["option"].(string)
		code, ok := approachToCode[opt]
		if !ok {
			if _, okRaw := codeToApproach[opt]; okRaw {
				code = opt
			} else {
				return fmt.Errorf("invalid approach_distance %q", opt)
			}
		}
		return cloud.WriteRID(ctx, did, aqara.RIDApproachDistance, code)
	case "set_ai_detection":
		on, _ := payload["value"].(bool)
		val := "0"
		if on {
			val = "1"
		}
		return cloud.WriteRID(ctx, did, aqara.RIDAIMode, val)
	case "start_ai_learning":
		return cloud.WriteRID(ctx, did, aqara.RIDAILearning, "1")
	default:
		return fmt.Errorf("unsupported fp2 command %q", command)
	}
}

// --- Optional devices.Learner implementation (FP2 Doorway & Cross-Room Portal Discovery) ---

// LearningKind identifies the FP2's doorway discovery learner.
func (d *Driver) LearningKind() string { return "doorways" }

// Observe feeds a DoorObservation into the FP2 doorway learner and returns whether a track exited at a door.
func (d *Driver) Observe(did string, now time.Time, event any) (any, bool) {
	dl := d.doorLearner()
	obs, ok := event.(DoorObservation)
	if dl == nil || !ok {
		return nil, false
	}
	if obs.Flush {
		dl.FlushDevice(did, now, obs.EntranceBlocks)
		return false, true
	}
	exitedAtDoor := dl.ObserveFrame(did, now, obs.Targets, obs.EntranceBlocks)
	return exitedAtDoor, true
}

// Report returns the generic devices.LearningReport backed by the FP2 doorway and room-layout learner.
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
			Data: map[string]any{
				"kind":       "doorway",
				"blocks":     sd.Blocks,
				"center_col": sd.CenterCol,
				"center_row": sd.CenterRow,
			},
		})
	}
	for i, s := range layout.Seating {
		suggestions = append(suggestions, devices.LearningSuggestion{
			ID:         fmt.Sprintf("seating_%d", i+1),
			Label:      s.Label,
			Confidence: s.Confidence,
			Summary:    fmt.Sprintf("Stationary dwell: %ds (%d cells)", s.DwellSec, len(s.Blocks)),
			Data: map[string]any{
				"kind":       "seating",
				"blocks":     s.Blocks,
				"center_col": s.CenterCol,
				"center_row": s.CenterRow,
			},
		})
	}
	for i, o := range layout.Obstacles {
		suggestions = append(suggestions, devices.LearningSuggestion{
			ID:         fmt.Sprintf("obstacle_%d", i+1),
			Label:      o.Label,
			Confidence: o.Confidence,
			Summary:    fmt.Sprintf("Enclosed unvisited area (%d cells)", len(o.Blocks)),
			Data: map[string]any{
				"kind":       "obstacle",
				"blocks":     o.Blocks,
				"center_col": o.CenterCol,
				"center_row": o.CenterRow,
			},
		})
	}
	return devices.LearningReport{
		Kind:        d.LearningKind(),
		DisplayName: "Doorway & Furniture Discovery",
		TotalEvents: rep.TotalEvents,
		Suggestions: suggestions,
		Details: map[string]any{
			"doors":  rep,
			"layout": layout,
		},
	}
}

// ApplyLearned writes suggested (or caller-specified) doorway blocks to the FP2's Entrance/Exit zone.
func (d *Driver) ApplyLearned(ctx context.Context, cloud *aqara.Client, did string, payload map[string]any) error {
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

	curZones, err := cloud.ListZones(ctx, did)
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

	return cloud.SetZone(ctx, did, target, isNew)
}

// ResetLearned clears learned doorway data for did.
func (d *Driver) ResetLearned(did string) error {
	if dl := d.doorLearner(); dl != nil {
		dl.Reset(did)
	}
	return nil
}
