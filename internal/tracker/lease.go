package tracker

import (
	"math/rand/v2"
	"sort"
	"sync"
	"time"
)

type LeaseConfig struct {
	OccupancyGated       bool          `json:"occupancy_gated"`
	OccupancyCooldown    time.Duration `json:"occupancy_cooldown"`
	ViewerLeaseTTL       time.Duration `json:"viewer_lease_ttl"`
	MaxConsecutiveErrors int           `json:"max_consecutive_errors"`
	BreakerBaseCooldown  time.Duration `json:"breaker_base_cooldown"`
	BreakerMaxCooldown   time.Duration `json:"breaker_max_cooldown"`
}

func DefaultLeaseConfig() LeaseConfig {
	return LeaseConfig{
		OccupancyGated:       true,
		OccupancyCooldown:    45 * time.Second,
		ViewerLeaseTTL:       75 * time.Second,
		MaxConsecutiveErrors: 4,
		BreakerBaseCooldown:  30 * time.Second,
		BreakerMaxCooldown:   15 * time.Minute,
	}
}

type occupancyState struct {
	occupied    bool
	cooldownEnd time.Time
}

type LeaseManager struct {
	mu           sync.Mutex
	cfg          LeaseConfig
	clock        func() time.Time
	devices      map[string]struct{}
	occupancy    map[string]*occupancyState
	viewers      map[string]map[string]time.Time
	disabled     map[string]bool
	consecErrors int
	breakerUntil time.Time
	breakerTrips int
}

func NewLeaseManager(cfg LeaseConfig, clock func() time.Time) *LeaseManager {
	d := DefaultLeaseConfig()
	if cfg.OccupancyCooldown <= 0 {
		cfg.OccupancyCooldown = d.OccupancyCooldown
	}
	if cfg.ViewerLeaseTTL <= 0 {
		cfg.ViewerLeaseTTL = d.ViewerLeaseTTL
	}
	if cfg.MaxConsecutiveErrors <= 0 {
		cfg.MaxConsecutiveErrors = d.MaxConsecutiveErrors
	}
	if cfg.BreakerBaseCooldown <= 0 {
		cfg.BreakerBaseCooldown = d.BreakerBaseCooldown
	}
	if cfg.BreakerMaxCooldown <= 0 {
		cfg.BreakerMaxCooldown = d.BreakerMaxCooldown
	}
	if clock == nil {
		clock = time.Now
	}
	return &LeaseManager{
		cfg:       cfg,
		clock:     clock,
		devices:   make(map[string]struct{}),
		occupancy: make(map[string]*occupancyState),
		viewers:   make(map[string]map[string]time.Time),
		disabled:  make(map[string]bool),
	}
}

func (m *LeaseManager) RegisterDevice(did string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.devices[did] = struct{}{}
}

func (m *LeaseManager) SetOccupancyGated(gated bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.OccupancyGated = gated
}

func (m *LeaseManager) IsOccupancyGated() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.OccupancyGated
}

func (m *LeaseManager) SetOccupied(did string, occupied bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.devices[did] = struct{}{}
	st, ok := m.occupancy[did]
	if !ok {
		st = &occupancyState{}
		m.occupancy[did] = st
	}
	if occupied {
		st.occupied = true
		st.cooldownEnd = time.Time{}
	} else if st.occupied {
		st.occupied = false
		st.cooldownEnd = m.clock().Add(m.cfg.OccupancyCooldown)
	}
}

func (m *LeaseManager) LeaseViewer(did, viewerID string, ttl time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ttl <= 0 {
		ttl = m.cfg.ViewerLeaseTTL
	}
	m.devices[did] = struct{}{}
	if m.viewers[did] == nil {
		m.viewers[did] = make(map[string]time.Time)
	}
	m.viewers[did][viewerID] = m.clock().Add(ttl)
}

func (m *LeaseManager) ReleaseViewer(did, viewerID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.viewers[did]; ok {
		delete(v, viewerID)
		if len(v) == 0 {
			delete(m.viewers, did)
		}
	}
}

// HasViewerLease reports whether an interactive viewer (e.g. LumiCore Studio Web UI) holds an active lease.
func (m *LeaseManager) HasViewerLease(did string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	vMap, ok := m.viewers[did]
	if !ok {
		return false
	}
	now := m.clock()
	for _, until := range vMap {
		if until.After(now) {
			return true
		}
	}
	return false
}

func (m *LeaseManager) RefuseDevice(did string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disabled[did] = true
}

func (m *LeaseManager) ClearAllRefusals() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.disabled)
	m.consecErrors = 0
	m.breakerTrips = 0
	m.breakerUntil = time.Time{}
}

func (m *LeaseManager) RecordSuccess() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.consecErrors = 0
	m.breakerTrips = 0
	m.breakerUntil = time.Time{}
}

func (m *LeaseManager) RecordFailure() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.consecErrors++
	if m.consecErrors < m.cfg.MaxConsecutiveErrors {
		return false
	}
	m.breakerTrips++
	shift := m.breakerTrips - 1
	if shift > 6 {
		shift = 6
	}
	backoff := m.cfg.BreakerBaseCooldown * time.Duration(1<<shift)
	if backoff > m.cfg.BreakerMaxCooldown {
		backoff = m.cfg.BreakerMaxCooldown
	}
	jitter := 0.8 + rand.Float64()*0.4
	m.breakerUntil = m.clock().Add(time.Duration(float64(backoff) * jitter))
	m.consecErrors = 0
	return true
}

func (m *LeaseManager) BreakerOpen() (bool, time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()
	if !m.breakerUntil.IsZero() && now.Before(m.breakerUntil) {
		return true, m.breakerUntil.Sub(now)
	}
	return false, 0
}

func (m *LeaseManager) Watched() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()
	if !m.breakerUntil.IsZero() && now.Before(m.breakerUntil) {
		return nil
	}
	var out []string
	for did := range m.devices {
		if m.disabled[did] {
			continue
		}
		if m.hasActiveLeaseLocked(did, now) {
			out = append(out, did)
		}
	}
	sort.Strings(out)
	return out
}

func (m *LeaseManager) hasActiveLeaseLocked(did string, now time.Time) bool {
	if vMap, ok := m.viewers[did]; ok {
		for vid, until := range vMap {
			if !until.After(now) {
				delete(vMap, vid)
			}
		}
		if len(vMap) == 0 {
			delete(m.viewers, did)
		} else {
			return true
		}
	}
	if !m.cfg.OccupancyGated {
		return true
	}
	st, ok := m.occupancy[did]
	if !ok {
		return false
	}
	if st.occupied {
		return true
	}
	if !st.cooldownEnd.IsZero() && now.Before(st.cooldownEnd) {
		return true
	}
	st.cooldownEnd = time.Time{}
	return false
}
