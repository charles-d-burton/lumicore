package local2d

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices"
	"github.com/charles-d-burton/lumicore/internal/persist"
)

// Driver implements devices.Driver and devices.Learner for local 2D mmWave sensors.
type Driver struct {
	devices.DoorwayLearner
	stateDir atomic.Pointer[string]
}

var (
	_ devices.Driver  = (*Driver)(nil)
	_ devices.Learner = (*Driver)(nil)
)

// New returns a local 2D mmWave sensor driver.
func New() *Driver {
	return &Driver{}
}

// AttachStateDir sets the persistent state directory for local 16x20 zone storage.
func (d *Driver) AttachStateDir(dir string) {
	d.stateDir.Store(&dir)
}

// Info describes the supported local 2D mmWave models and Home Assistant entities.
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
	ptr := d.stateDir.Load()
	if ptr == nil || *ptr == "" {
		return ""
	}
	safe := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "..", "_").Replace(did)
	return filepath.Join(*ptr, "local_zones", safe+".json")
}

// LoadZones loads locally stored 16x20 virtual zones for did.
func (d *Driver) LoadZones(did string) ([]aqara.Zone, error) {
	var zones []aqara.Zone
	_, err := persist.ReadJSON(d.zonesPath(did), &zones)
	return zones, err
}

// SaveZone persists a created or updated 16x20 virtual zone locally.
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
			maxID = max(maxID, cur.RangeID)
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
	if err := persist.WriteJSONAtomic(d.zonesPath(did), zones); err != nil {
		return nil, err
	}
	return zones, nil
}

// DeleteZone removes a local 16x20 virtual zone by rangeID.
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
	if err := persist.WriteJSONAtomic(d.zonesPath(did), kept); err != nil {
		return nil, err
	}
	return kept, nil
}

// Refresh loads locally persisted virtual zones without contacting Aqara Cloud.
func (d *Driver) Refresh(_ context.Context, _ *aqara.Client, did string) (devices.RefreshResult, error) {
	zones, err := d.LoadZones(did)
	if err != nil {
		return devices.RefreshResult{}, err
	}
	return devices.RefreshResult{Values: map[string]any{}, Zones: zones}, nil
}

// HandleCommand handles driver-specific commands for local 2D sensors.
func (d *Driver) HandleCommand(_ context.Context, _ *aqara.Client, _, command string, _ map[string]any) error {
	return fmt.Errorf("unsupported local2d command %q", command)
}

// Observe is a no-op because local 2D frames stream directly through LiveTracker.
func (d *Driver) Observe(_ string, _ time.Time, _ any) (any, bool) { return nil, false }

// ApplyLearned saves discovered doorway blocks into the device's local Entrance/Exit zone.
func (d *Driver) ApplyLearned(_ context.Context, _ *aqara.Client, did string, payload map[string]any) error {
	blocks, err := d.ResolveDoorBlocks(did, payload)
	if err != nil {
		return err
	}
	curZones, err := d.LoadZones(did)
	if err != nil {
		return err
	}
	target, isNew := devices.MergeEntranceZone(did, curZones, blocks, payload)
	_, err = d.SaveZone(did, target, isNew)
	return err
}
