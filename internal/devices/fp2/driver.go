package fp2

import (
	"context"
	"fmt"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices"
)

var (
	sensitivityToCode = map[string]string{"Low": "1", "Medium": "2", "High": "3"}
	codeToSensitivity = map[string]string{"1": "Low", "2": "Medium", "3": "High"}

	approachToCode = map[string]string{"Far": "0", "Middle": "1", "Close": "2"}
	codeToApproach = map[string]string{"0": "Far", "1": "Middle", "2": "Close"}
)

// DoorObservation is the event payload accepted by Driver.Observe.
type DoorObservation struct {
	Targets        []aqara.RawTarget
	EntranceBlocks map[int]struct{}
	Flush          bool
}

// Driver implements devices.Driver and devices.Learner for Aqara FP2 sensors.
type Driver struct {
	devices.DoorwayLearner
}

var (
	_ devices.Driver  = (*Driver)(nil)
	_ devices.Learner = (*Driver)(nil)
)

// New returns an FP2 device driver.
func New() *Driver {
	return &Driver{}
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

// Refresh fetches FP2 settings and 16x20 zones from Aqara Cloud.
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
	return devices.RefreshResult{Values: vals, Zones: zones}, nil
}

// HandleCommand executes an FP2 write command against Aqara Cloud.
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

// Observe feeds a DoorObservation into the doorway learner.
func (d *Driver) Observe(did string, now time.Time, event any) (any, bool) {
	dl := d.Learner()
	obs, ok := event.(DoorObservation)
	if dl == nil || !ok {
		return nil, false
	}
	if obs.Flush {
		dl.FlushDevice(did, now, obs.EntranceBlocks)
		return false, true
	}
	return dl.ObserveFrame(did, now, obs.Targets, obs.EntranceBlocks), true
}

// ApplyLearned writes discovered doorway blocks to the FP2 Entrance/Exit zone.
func (d *Driver) ApplyLearned(ctx context.Context, cloud *aqara.Client, did string, payload map[string]any) error {
	blocks, err := d.ResolveDoorBlocks(did, payload)
	if err != nil {
		return err
	}
	curZones, err := cloud.ListZones(ctx, did)
	if err != nil {
		return err
	}
	target, isNew := devices.MergeEntranceZone(did, curZones, blocks, payload)
	return cloud.SetZone(ctx, did, target, isNew)
}
