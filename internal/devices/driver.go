package devices

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

// EntitySpec declaratively describes one Home Assistant entity exposed by a device driver.
// The thin Python Marketplace integration reads these specs from GET /api/v1/drivers so
// contributors adding a new Aqara product in Go don't need to write custom Python platforms.
type EntitySpec struct {
	Key            string   `json:"key"`
	Platform       string   `json:"platform"` // sensor, binary_sensor, select, switch, button
	Name           string   `json:"name"`
	DeviceClass    string   `json:"device_class,omitempty"`
	StateClass     string   `json:"state_class,omitempty"`
	EntityCategory string   `json:"entity_category,omitempty"` // config, diagnostic
	Icon           string   `json:"icon,omitempty"`
	Options        []string `json:"options,omitempty"` // for select entities
	Command        string   `json:"command,omitempty"` // command name sent on write/press
	RequiresCloud  bool     `json:"requires_cloud"`
}

// DriverInfo is the JSON-serializable metadata returned by GET /api/v1/drivers.
type DriverInfo struct {
	Name              string       `json:"name"`
	DisplayName       string       `json:"display_name"`
	SupportedModels   []string     `json:"supported_models"`
	SupportsLiveTrack bool         `json:"supports_live_track"`
	Entities          []EntitySpec `json:"entities"`
}

// RefreshResult holds the settings, optional zone map, and key/value entity states returned by Driver.Refresh.
type RefreshResult struct {
	Values     map[string]any            `json:"values"`
	Attributes map[string]map[string]any `json:"attributes,omitempty"`
	Zones      []aqara.Zone              `json:"zones,omitempty"`
}

// LearningSuggestion represents one actionable insight learned by a device over time
// (for example, a discovered FP2 doorway, an FP1E interference hotspot, or a lock schedule).
type LearningSuggestion struct {
	ID             string         `json:"id"`
	Label          string         `json:"label"`
	Confidence     float64        `json:"confidence"`
	Summary        string         `json:"summary"`
	ConnectedRooms []string       `json:"connected_rooms,omitempty"`
	Data           map[string]any `json:"data,omitempty"`
}

// LearningReport is the generic JSON-serializable learning state returned by any Driver
// implementing the optional Learner interface.
type LearningReport struct {
	Kind        string               `json:"kind"`
	DisplayName string               `json:"display_name"`
	TotalEvents int                  `json:"total_events"`
	Suggestions []LearningSuggestion `json:"suggestions,omitempty"`
	Details     any                  `json:"details,omitempty"`
}

// Learner is an optional interface that any Aqara Driver can implement when the sensor
// supports behavioral or environmental learning over time (e.g. doorway discovery, noise-floor
// calibration, entry patterns). LumiCore automatically exposes /api/v1/devices/{did}/learning
// endpoints and persists state for any Driver that implements Learner.
type Learner interface {
	LearningKind() string
	Observe(did string, now time.Time, event any) (any, bool)
	Report(did string) LearningReport
	ApplyLearned(ctx context.Context, cloud *aqara.Client, did string, payload map[string]any) error
	ResetLearned(did string) error
}

// Driver is the extension interface implemented by each Aqara product plugin (e.g. FP2, FP1E, U200, G4).
type Driver interface {
	Info() DriverInfo
	Refresh(ctx context.Context, cloud *aqara.Client, did string) (RefreshResult, error)
	HandleCommand(ctx context.Context, cloud *aqara.Client, did, command string, payload map[string]any) error
}

// Registry maps Aqara hardware model IDs (e.g. "PS-S02D") and driver names to Drivers.
type Registry struct {
	mu       sync.RWMutex
	byName   map[string]Driver
	byModel  map[string]Driver
}

// NewRegistry creates an empty device driver registry.
func NewRegistry() *Registry {
	return &Registry{
		byName:  make(map[string]Driver),
		byModel: make(map[string]Driver),
	}
}

// Register adds a Driver and indexes all of its supported hardware model codes.
func (r *Registry) Register(d Driver) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	info := d.Info()
	name := strings.ToLower(strings.TrimSpace(info.Name))
	if name == "" {
		return fmt.Errorf("driver name is empty")
	}
	if _, exists := r.byName[name]; exists {
		return fmt.Errorf("driver %q already registered", name)
	}
	r.byName[name] = d
	for _, m := range info.SupportedModels {
		key := strings.ToUpper(strings.TrimSpace(m))
		if key != "" {
			r.byModel[key] = d
		}
	}
	return nil
}

// Resolve finds a driver by hardware model first, then explicit driver name, falling back to defaultName.
func (r *Registry) Resolve(model, driverName, defaultName string) (Driver, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if m := strings.ToUpper(strings.TrimSpace(model)); m != "" {
		if d, ok := r.byModel[m]; ok {
			return d, true
		}
	}
	if n := strings.ToLower(strings.TrimSpace(driverName)); n != "" {
		if d, ok := r.byName[n]; ok {
			return d, true
		}
	}
	if def := strings.ToLower(strings.TrimSpace(defaultName)); def != "" {
		if d, ok := r.byName[def]; ok {
			return d, true
		}
	}
	return nil, false
}

// AllInfo returns sorted DriverInfo entries for all registered Aqara drivers.
func (r *Registry) AllInfo() []DriverInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]DriverInfo, 0, len(r.byName))
	for _, d := range r.byName {
		out = append(out, d.Info())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// AllSupportedModels returns the deduplicated sorted list of all Aqara hardware models supported.
func (r *Registry) AllSupportedModels() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.byModel))
	for m := range r.byModel {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}
