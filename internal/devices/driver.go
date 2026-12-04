package devices

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

// EntitySpec describes one Home Assistant entity exposed by a driver.
type EntitySpec struct {
	Key            string   `json:"key"`
	Platform       string   `json:"platform"`
	Name           string   `json:"name"`
	DeviceClass    string   `json:"device_class,omitempty"`
	StateClass     string   `json:"state_class,omitempty"`
	EntityCategory string   `json:"entity_category,omitempty"`
	Icon           string   `json:"icon,omitempty"`
	Options        []string `json:"options,omitempty"`
	Command        string   `json:"command,omitempty"`
	RequiresCloud  bool     `json:"requires_cloud"`
}

// DriverInfo holds JSON-serializable metadata returned by GET /api/v1/drivers.
type DriverInfo struct {
	Name              string       `json:"name"`
	DisplayName       string       `json:"display_name"`
	SupportedModels   []string     `json:"supported_models"`
	SupportsLiveTrack bool         `json:"supports_live_track"`
	Entities          []EntitySpec `json:"entities"`
}

// RefreshResult holds settings, zones, and entity values returned by Driver.Refresh.
type RefreshResult struct {
	Values     map[string]any            `json:"values"`
	Attributes map[string]map[string]any `json:"attributes,omitempty"`
	Zones      []aqara.Zone              `json:"zones,omitempty"`
}

// LearningSuggestion is one actionable insight learned by a device over time.
type LearningSuggestion struct {
	ID             string         `json:"id"`
	Label          string         `json:"label"`
	Confidence     float64        `json:"confidence"`
	Summary        string         `json:"summary"`
	ConnectedRooms []string       `json:"connected_rooms,omitempty"`
	Data           map[string]any `json:"data,omitempty"`
}

// LearningReport is the generic learning state returned by a Driver implementing Learner.
type LearningReport struct {
	Kind        string               `json:"kind"`
	DisplayName string               `json:"display_name"`
	TotalEvents int                  `json:"total_events"`
	Suggestions []LearningSuggestion `json:"suggestions,omitempty"`
	Details     any                  `json:"details,omitempty"`
}

// Learner is an optional interface for drivers that learn room or device behavior over time.
type Learner interface {
	LearningKind() string
	Observe(did string, now time.Time, event any) (any, bool)
	Report(did string) LearningReport
	ApplyLearned(ctx context.Context, cloud *aqara.Client, did string, payload map[string]any) error
	ResetLearned(did string) error
}

// Driver is implemented by each device plugin (e.g. FP2, local2d, FP1E).
type Driver interface {
	Info() DriverInfo
	Refresh(ctx context.Context, cloud *aqara.Client, did string) (RefreshResult, error)
	HandleCommand(ctx context.Context, cloud *aqara.Client, did, command string, payload map[string]any) error
}

// Registry maps hardware model codes and driver names to registered Drivers.
type Registry struct {
	mu      sync.RWMutex
	byName  map[string]Driver
	byModel map[string]Driver
}

// NewRegistry creates an empty device driver registry.
func NewRegistry() *Registry {
	return &Registry{
		byName:  make(map[string]Driver),
		byModel: make(map[string]Driver),
	}
}

// NewDefaultRegistry creates a Registry pre-populated with the provided drivers.
func NewDefaultRegistry(drivers ...Driver) (*Registry, error) {
	reg := NewRegistry()
	for _, d := range drivers {
		if err := reg.Register(d); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// Register adds a Driver and indexes its supported hardware model codes.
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
		if key := strings.ToUpper(strings.TrimSpace(m)); key != "" {
			r.byModel[key] = d
		}
	}
	return nil
}

// Resolve finds a driver by hardware model, explicit driver name, or defaultName.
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

// AllInfo returns sorted DriverInfo entries for all registered drivers.
func (r *Registry) AllInfo() []DriverInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]DriverInfo, 0, len(r.byName))
	for _, d := range r.byName {
		out = append(out, d.Info())
	}
	slices.SortFunc(out, func(a, b DriverInfo) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// AllSupportedModels returns the deduplicated sorted list of supported hardware models.
func (r *Registry) AllSupportedModels() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.byModel))
	for m := range r.byModel {
		out = append(out, m)
	}
	slices.Sort(out)
	return out
}

// Close closes every registered driver implementing io.Closer.
func (r *Registry) Close() error {
	r.mu.RLock()
	drvs := make([]Driver, 0, len(r.byName))
	for _, d := range r.byName {
		drvs = append(drvs, d)
	}
	r.mu.RUnlock()
	var firstErr error
	for _, d := range drvs {
		if c, ok := d.(io.Closer); ok {
			if err := c.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}
