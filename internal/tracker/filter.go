package tracker

import (
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

type FilterConfig struct {
	MinSeparationBlocks float64       `json:"min_separation_blocks"`
	DwellIncrease       time.Duration `json:"dwell_increase"`
	DwellDecrease       time.Duration `json:"dwell_decrease"`
	StaleTimeout        time.Duration `json:"stale_timeout"`
}

func DefaultFilterConfig() FilterConfig {
	return FilterConfig{
		MinSeparationBlocks: 2.5,
		DwellIncrease:       6 * time.Second,
		DwellDecrease:       4 * time.Second,
		StaleTimeout:        10 * time.Second,
	}
}

type Cluster struct {
	Col       float64  `json:"col"`
	Row       float64  `json:"row"`
	MemberIDs []int    `json:"member_ids"`
	Zones     []string `json:"zones,omitempty"`
}

type RoomSnapshot struct {
	DID            string         `json:"did"`
	Available      bool           `json:"available"`
	Streaming      bool           `json:"streaming"`
	CloudStatus    string         `json:"cloud_status"`
	PeopleCount    int            `json:"people_count"`
	RawTargetCount int            `json:"raw_target_count"`
	ClusteredCount int            `json:"clustered_count"`
	MultiplePeople bool           `json:"multiple_people"`
	ZoneCounts     map[string]int `json:"zone_counts"`
	Clusters       []Cluster      `json:"clusters,omitempty"`
	LastFrameAt    *time.Time     `json:"last_frame_at,omitempty"`
}

type PersonFilter struct {
	mu             sync.Mutex
	cfg            FilterConfig
	zoneMap        *aqara.ZoneMap
	ignoredZones   map[string]struct{}
	stableCount    int
	pendingDir     int
	pendingSince   time.Time
	lastFrameAt    time.Time
	lastRawCount   int
	lastClustered  int
	lastClusters   []Cluster
	lastZoneCounts map[string]int
	lastActiveRIDs []int
}

func NewPersonFilter(cfg FilterConfig) *PersonFilter {
	d := DefaultFilterConfig()
	if cfg.MinSeparationBlocks <= 0 {
		cfg.MinSeparationBlocks = d.MinSeparationBlocks
	}
	if cfg.DwellIncrease <= 0 {
		cfg.DwellIncrease = d.DwellIncrease
	}
	if cfg.DwellDecrease <= 0 {
		cfg.DwellDecrease = d.DwellDecrease
	}
	if cfg.StaleTimeout <= 0 {
		cfg.StaleTimeout = d.StaleTimeout
	}
	return &PersonFilter{cfg: cfg, lastZoneCounts: map[string]int{}}
}

func (f *PersonFilter) UpdateConfig(cfg FilterConfig) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cfg.MinSeparationBlocks > 0 {
		f.cfg.MinSeparationBlocks = cfg.MinSeparationBlocks
	}
	if cfg.DwellIncrease > 0 {
		f.cfg.DwellIncrease = cfg.DwellIncrease
	}
	if cfg.DwellDecrease > 0 {
		f.cfg.DwellDecrease = cfg.DwellDecrease
	}
	if cfg.StaleTimeout > 0 {
		f.cfg.StaleTimeout = cfg.StaleTimeout
	}
}

func (f *PersonFilter) SetZones(zones []aqara.Zone) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.zoneMap = aqara.BuildZoneMap(zones)
}

// SetIgnoredZones excludes radar targets inside named detection zones (e.g. "Cat Desk")
// from people counting while keeping those zones visible for HomeKit correlation.
func (f *PersonFilter) SetIgnoredZones(names []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := make(map[string]struct{}, len(names))
	for _, n := range names {
		if t := strings.ToLower(strings.TrimSpace(n)); t != "" {
			m[t] = struct{}{}
		}
	}
	f.ignoredZones = m
}

// ActiveRangeIDs returns Aqara rangeIds currently containing active person targets (including ignored zones)
// so HomeKit occupancy transitions can empirically correlate with Aqara zones.
func (f *PersonFilter) ActiveRangeIDs(now time.Time) []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastFrameAt.IsZero() || now.Sub(f.lastFrameAt) > f.cfg.StaleTimeout {
		return nil
	}
	return append([]int(nil), f.lastActiveRIDs...)
}

func (f *PersonFilter) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stableCount = 0
	f.pendingDir = 0
	f.pendingSince = time.Time{}
	f.lastRawCount = 0
	f.lastClustered = 0
	f.lastClusters = nil
	f.lastZoneCounts = map[string]int{}
	f.lastActiveRIDs = nil
}

func (f *PersonFilter) isInIgnoredZoneLocked(col, row float64) bool {
	if len(f.ignoredZones) == 0 || f.zoneMap == nil {
		return false
	}
	dz := f.zoneMap.DetectionZonesAt(col, row)
	if len(dz) == 0 {
		return false
	}
	for _, z := range dz {
		if _, ignored := f.ignoredZones[strings.ToLower(strings.TrimSpace(z.Name))]; !ignored {
			return false
		}
	}
	return true
}

func (f *PersonFilter) Ingest(now time.Time, raw []aqara.RawTarget) bool {
	return f.IngestWithDoor(now, raw, false)
}

// IngestWithDoor processes one radar frame; if fastExit is true (a track exited through a known
// or learned doorway), decrease dwell is shortened by 75% for faster room clear response.
func (f *PersonFilter) IngestWithDoor(now time.Time, raw []aqara.RawTarget, fastExit bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	prevStable := f.stableCount
	prevZones := cloneCounts(f.lastZoneCounts)
	f.lastFrameAt = now
	f.lastRawCount = len(raw)

	activeRIDSet := make(map[int]struct{})
	valid := make([]aqara.RawTarget, 0, len(raw))
	for _, t := range raw {
		if t.TargetType != aqara.TargetPerson {
			continue
		}
		if f.zoneMap != nil && f.zoneMap.IsMasked(t.Col, t.Row) {
			continue
		}
		if aqara.BlockAt(t.Col, t.Row) == 0 {
			continue
		}
		if f.zoneMap != nil {
			for _, z := range f.zoneMap.DetectionZonesAt(t.Col, t.Row) {
				if z.RangeID > 0 {
					activeRIDSet[z.RangeID] = struct{}{}
				}
			}
		}
		if f.isInIgnoredZoneLocked(t.Col, t.Row) {
			continue
		}
		valid = append(valid, t)
	}
	activeRIDs := make([]int, 0, len(activeRIDSet))
	for rid := range activeRIDSet {
		activeRIDs = append(activeRIDs, rid)
	}
	sort.Ints(activeRIDs)
	f.lastActiveRIDs = activeRIDs

	clusters := clusterTargets(valid, f.cfg.MinSeparationBlocks, f.zoneMap)
	f.lastClusters = clusters
	f.lastClustered = len(clusters)

	zCounts := make(map[string]int)
	if f.zoneMap != nil {
		for _, z := range f.zoneMap.Zones {
			if z.RegionType == aqara.RegionDetection && z.Name != "" {
				zCounts[z.Name] = 0
			}
		}
	}
	for _, cl := range clusters {
		for _, zName := range cl.Zones {
			zCounts[zName]++
		}
	}
	f.lastZoneCounts = zCounts
	f.applyDwellLocked(now, len(clusters), fastExit)

	return f.stableCount != prevStable || !countsEqual(prevZones, f.lastZoneCounts)
}

// EntranceBlocks returns the current Aqara RegionEntrance block set for door-aware tracking.
func (f *PersonFilter) EntranceBlocks() map[int]struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.zoneMap == nil || len(f.zoneMap.EntrBlocks) == 0 {
		return nil
	}
	out := make(map[int]struct{}, len(f.zoneMap.EntrBlocks))
	for b := range f.zoneMap.EntrBlocks {
		out[b] = struct{}{}
	}
	return out
}

// FilterValidTargets filters raw radar slots down to valid person targets outside interference/edge/ignored zones.
func (f *PersonFilter) FilterValidTargets(raw []aqara.RawTarget) []aqara.RawTarget {
	f.mu.Lock()
	defer f.mu.Unlock()
	valid := make([]aqara.RawTarget, 0, len(raw))
	for _, t := range raw {
		if t.TargetType != aqara.TargetPerson {
			continue
		}
		if f.zoneMap != nil && f.zoneMap.IsMasked(t.Col, t.Row) {
			continue
		}
		if aqara.BlockAt(t.Col, t.Row) == 0 {
			continue
		}
		if f.isInIgnoredZoneLocked(t.Col, t.Row) {
			continue
		}
		valid = append(valid, t)
	}
	return valid
}

func (f *PersonFilter) Tick(now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastFrameAt.IsZero() || now.Sub(f.lastFrameAt) < f.cfg.StaleTimeout {
		return false
	}
	if f.stableCount == 0 && f.lastClustered == 0 && f.lastRawCount == 0 {
		return false
	}
	f.stableCount = 0
	f.pendingDir = 0
	f.pendingSince = time.Time{}
	f.lastRawCount = 0
	f.lastClustered = 0
	f.lastClusters = nil
	for k := range f.lastZoneCounts {
		f.lastZoneCounts[k] = 0
	}
	return true
}

func (f *PersonFilter) Snapshot(did, cloudStatus string, available, streaming bool) RoomSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := RoomSnapshot{
		DID:            did,
		Available:      available,
		Streaming:      streaming,
		CloudStatus:    cloudStatus,
		PeopleCount:    f.stableCount,
		RawTargetCount: f.lastRawCount,
		ClusteredCount: f.lastClustered,
		MultiplePeople: f.stableCount >= 2,
		ZoneCounts:     cloneCounts(f.lastZoneCounts),
		Clusters:       append([]Cluster(nil), f.lastClusters...),
	}
	if !f.lastFrameAt.IsZero() {
		ts := f.lastFrameAt
		snap.LastFrameAt = &ts
	}
	return snap
}

func (f *PersonFilter) applyDwellLocked(now time.Time, observed int, fastExit bool) {
	switch {
	case observed > f.stableCount:
		need := f.cfg.DwellIncrease
		if f.stableCount == 0 && observed == 1 {
			need = f.cfg.DwellIncrease / 3
		}
		if f.pendingDir != 1 {
			f.pendingDir = 1
			f.pendingSince = now
		}
		if now.Sub(f.pendingSince) >= need {
			f.stableCount = observed
			f.pendingDir = 0
			f.pendingSince = time.Time{}
		}
	case observed < f.stableCount:
		need := f.cfg.DwellDecrease
		if fastExit {
			need = f.cfg.DwellDecrease / 4
		}
		if f.pendingDir != -1 {
			f.pendingDir = -1
			f.pendingSince = now
		}
		if now.Sub(f.pendingSince) >= need {
			f.stableCount = observed
			f.pendingDir = 0
			f.pendingSince = time.Time{}
		}
	default:
		f.pendingDir = 0
		f.pendingSince = time.Time{}
	}
}

func clusterTargets(targets []aqara.RawTarget, minSep float64, zm *aqara.ZoneMap) []Cluster {
	n := len(targets)
	if n == 0 {
		return nil
	}
	minSepSq := minSep * minSep
	visited := make([]bool, n)
	clusters := make([]Cluster, 0, n)

	for i := 0; i < n; i++ {
		if visited[i] {
			continue
		}
		queue := []int{i}
		visited[i] = true
		var members []aqara.RawTarget
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			members = append(members, targets[cur])
			for j := 0; j < n; j++ {
				if visited[j] {
					continue
				}
				dc := targets[cur].Col - targets[j].Col
				dr := targets[cur].Row - targets[j].Row
				if dc*dc+dr*dr < minSepSq {
					visited[j] = true
					queue = append(queue, j)
				}
			}
		}
		var sumC, sumR float64
		ids := make([]int, 0, len(members))
		for _, m := range members {
			sumC += m.Col
			sumR += m.Row
			ids = append(ids, m.ID)
		}
		sort.Ints(ids)
		col := math.Round((sumC/float64(len(members)))*100) / 100
		row := math.Round((sumR/float64(len(members)))*100) / 100

		var zNames []string
		if zm != nil {
			seen := make(map[string]struct{})
			for _, z := range zm.DetectionZonesAt(col, row) {
				if z.Name != "" {
					if _, ok := seen[z.Name]; !ok {
						seen[z.Name] = struct{}{}
						zNames = append(zNames, z.Name)
					}
				}
			}
			sort.Strings(zNames)
		}
		clusters = append(clusters, Cluster{Col: col, Row: row, MemberIDs: ids, Zones: zNames})
	}
	return clusters
}

func cloneCounts(m map[string]int) map[string]int {
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func countsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
