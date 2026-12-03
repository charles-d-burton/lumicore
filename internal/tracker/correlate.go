package tracker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

// LocalEntity represents a local HomeKit/Matter/Zigbee binary_sensor belonging to an Aqara device.
type LocalEntity struct {
	EntityID string `json:"entity_id"`
	Name     string `json:"name"`
	State    string `json:"state,omitempty"`
}

// ZoneLink represents an auto-correlated or manually pinned link between an Aqara zone and a local HA entity.
type ZoneLink struct {
	RangeID    int     `json:"range_id"`
	ZoneName   string  `json:"zone_name"`
	EntityID   string  `json:"entity_id"`
	EntityName string  `json:"entity_name,omitempty"`
	Confidence float64 `json:"confidence"`
	Hits       int     `json:"hits"`
	Source     string  `json:"source"` // "manual", "cooccurrence", "name_match"
}

type persistedDeviceCorr struct {
	Hits         map[string]map[int]int `json:"hits,omitempty"`         // entity_id -> range_id -> score
	ManualLinks  map[int]string         `json:"manual_links,omitempty"` // range_id -> entity_id
	IgnoredZones []string               `json:"ignored_zones,omitempty"`
}

// ZoneCorrelator empirically correlates local HomeKit occupancy entities with Aqara Cloud zones
// by scoring co-occurrence whenever a local entity turns ON while radar targets occupy an Aqara zone.
type ZoneCorrelator struct {
	mu       sync.RWMutex
	filePath string
	local    map[string][]LocalEntity          // did -> local entities
	data     map[string]*persistedDeviceCorr   // did -> persisted state
}

// NewZoneCorrelator creates a correlator backed by filePath (empty disables disk persistence).
func NewZoneCorrelator(filePath string) *ZoneCorrelator {
	zc := &ZoneCorrelator{
		filePath: filePath,
		local:    make(map[string][]LocalEntity),
		data:     make(map[string]*persistedDeviceCorr),
	}
	zc.load()
	return zc
}

func (zc *ZoneCorrelator) ensureLocked(did string) *persistedDeviceCorr {
	d, ok := zc.data[did]
	if !ok {
		d = &persistedDeviceCorr{
			Hits:        make(map[string]map[int]int),
			ManualLinks: make(map[int]string),
		}
		zc.data[did] = d
	}
	if d.Hits == nil {
		d.Hits = make(map[string]map[int]int)
	}
	if d.ManualLinks == nil {
		d.ManualLinks = make(map[int]string)
	}
	return d
}

// SetLocalEntities updates the known HomeKit/Matter binary_sensor entities for a device.
func (zc *ZoneCorrelator) SetLocalEntities(did string, entities []LocalEntity) {
	zc.mu.Lock()
	cp := make([]LocalEntity, len(entities))
	copy(cp, entities)
	zc.local[did] = cp
	zc.mu.Unlock()
}

// LocalEntities returns the known local binary_sensor entities for a device.
func (zc *ZoneCorrelator) LocalEntities(did string) []LocalEntity {
	zc.mu.RLock()
	defer zc.mu.RUnlock()
	src := zc.local[did]
	out := make([]LocalEntity, len(src))
	copy(out, src)
	return out
}

// UpdateLocalState updates the cached on/off state of one local entity.
func (zc *ZoneCorrelator) UpdateLocalState(did, entityID string, occupied bool) {
	zc.mu.Lock()
	defer zc.mu.Unlock()
	st := "off"
	if occupied {
		st = "on"
	}
	for i := range zc.local[did] {
		if zc.local[did][i].EntityID == entityID {
			zc.local[did][i].State = st
			return
		}
	}
}

// ObserveLocalOn records that local entityID turned ON while radar targets occupied activeRangeIDs.
// Single-zone frames carry higher weight (+3) than multi-zone frames (+1) because they are unambiguous.
func (zc *ZoneCorrelator) ObserveLocalOn(did, entityID string, activeRangeIDs []int) bool {
	if entityID == "" || len(activeRangeIDs) == 0 {
		return false
	}
	weight := 1
	if len(activeRangeIDs) == 1 {
		weight = 3
	}
	zc.mu.Lock()
	d := zc.ensureLocked(did)
	if d.Hits[entityID] == nil {
		d.Hits[entityID] = make(map[int]int)
	}
	for _, rid := range activeRangeIDs {
		if rid > 0 {
			d.Hits[entityID][rid] += weight
		}
	}
	zc.mu.Unlock()
	zc.save()
	return true
}

// SetManualLink pins rangeID to entityID (or clears the pin if entityID is empty).
func (zc *ZoneCorrelator) SetManualLink(did string, rangeID int, entityID string) {
	zc.mu.Lock()
	d := zc.ensureLocked(did)
	clean := strings.TrimSpace(entityID)
	if clean == "" {
		delete(d.ManualLinks, rangeID)
	} else {
		// Ensure 1-to-1 manual links per device
		for rid, eid := range d.ManualLinks {
			if eid == clean && rid != rangeID {
				delete(d.ManualLinks, rid)
			}
		}
		d.ManualLinks[rangeID] = clean
	}
	zc.mu.Unlock()
	zc.save()
}

// SetIgnoredZones sets the list of zone names excluded from people counting for did.
func (zc *ZoneCorrelator) SetIgnoredZones(did string, names []string) []string {
	seen := make(map[string]struct{}, len(names))
	clean := make([]string, 0, len(names))
	for _, n := range names {
		t := strings.TrimSpace(n)
		if t == "" {
			continue
		}
		key := strings.ToLower(t)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		clean = append(clean, t)
	}
	sort.Strings(clean)
	zc.mu.Lock()
	d := zc.ensureLocked(did)
	d.IgnoredZones = clean
	zc.mu.Unlock()
	zc.save()
	return clean
}

// IgnoredZones returns the persisted ignored zone names for did.
func (zc *ZoneCorrelator) IgnoredZones(did string) []string {
	zc.mu.RLock()
	defer zc.mu.RUnlock()
	d := zc.data[did]
	if d == nil {
		return nil
	}
	return append([]string(nil), d.IgnoredZones...)
}

// Resolve computes the best 1-to-1 ZoneLinks between Aqara detection zones and local HomeKit entities.
func (zc *ZoneCorrelator) Resolve(did string, zones []aqara.Zone) []ZoneLink {
	zc.mu.RLock()
	defer zc.mu.RUnlock()

	d := zc.data[did]
	localList := zc.local[did]
	entityNames := make(map[string]string, len(localList))
	for _, le := range localList {
		entityNames[le.EntityID] = le.Name
	}

	// Only correlate Detection Zones (regionType == 0) with valid rangeId
	detZones := make(map[int]aqara.Zone)
	for _, z := range zones {
		if z.RegionType == aqara.RegionDetection && z.RangeID > 0 {
			detZones[z.RangeID] = z
		}
	}
	if len(detZones) == 0 {
		return nil
	}

	usedRange := make(map[int]bool)
	usedEntity := make(map[string]bool)
	var links []ZoneLink

	// 1. Apply manual pins first (highest priority)
	if d != nil {
		for rid, eid := range d.ManualLinks {
			z, ok := detZones[rid]
			if !ok {
				continue
			}
			hits := 0
			if hm, ok := d.Hits[eid]; ok {
				hits = hm[rid]
			}
			links = append(links, ZoneLink{
				RangeID:    rid,
				ZoneName:   z.Name,
				EntityID:   eid,
				EntityName: entityNames[eid],
				Confidence: 1.0,
				Hits:       hits,
				Source:     "manual",
			})
			usedRange[rid] = true
			usedEntity[eid] = true
		}
	}

	// 2. Empirical co-occurrence candidates (requires >= 3 weighted score and >= 60% specificity)
	type candidate struct {
		rid   int
		eid   string
		hits  int
		conf  float64
		src   string
	}
	var cands []candidate
	if d != nil {
		for eid, rmap := range d.Hits {
			if usedEntity[eid] || isWholeRoomEntity(eid, entityNames[eid]) {
				continue
			}
			total := 0
			for _, h := range rmap {
				total += h
			}
			if total < 3 {
				continue
			}
			for rid, h := range rmap {
				if usedRange[rid] {
					continue
				}
				if _, ok := detZones[rid]; !ok {
					continue
				}
				conf := float64(h) / float64(total)
				if h >= 3 && conf >= 0.60 {
					cands = append(cands, candidate{rid: rid, eid: eid, hits: h, conf: conf, src: "cooccurrence"})
				}
			}
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].conf != cands[j].conf {
			return cands[i].conf > cands[j].conf
		}
		return cands[i].hits > cands[j].hits
	})
	for _, c := range cands {
		if usedRange[c.rid] || usedEntity[c.eid] {
			continue
		}
		links = append(links, ZoneLink{
			RangeID:    c.rid,
			ZoneName:   detZones[c.rid].Name,
			EntityID:   c.eid,
			EntityName: entityNames[c.eid],
			Confidence: round2(c.conf),
			Hits:       c.hits,
			Source:     c.src,
		})
		usedRange[c.rid] = true
		usedEntity[c.eid] = true
	}

	// 3. Exact normalized name match fallback (e.g. "Cat Desk" <-> "Cat Desk")
	for rid, z := range detZones {
		if usedRange[rid] {
			continue
		}
		normZ := normalizeLabel(z.Name)
		if normZ == "" {
			continue
		}
		for _, le := range localList {
			if usedEntity[le.EntityID] || isWholeRoomEntity(le.EntityID, le.Name) {
				continue
			}
			if normalizeLabel(le.Name) == normZ || strings.HasSuffix(normalizeLabel(le.EntityID), normZ) {
				links = append(links, ZoneLink{
					RangeID:    rid,
					ZoneName:   z.Name,
					EntityID:   le.EntityID,
					EntityName: le.Name,
					Confidence: 0.90,
					Hits:       0,
					Source:     "name_match",
				})
				usedRange[rid] = true
				usedEntity[le.EntityID] = true
				break
			}
		}
	}

	sort.Slice(links, func(i, j int) bool { return links[i].RangeID < links[j].RangeID })
	return links
}

// LinkedEntityFor returns the correlated HA entity_id for a given Aqara rangeID, if any.
func (zc *ZoneCorrelator) LinkedEntityFor(did string, zones []aqara.Zone, rangeID int) string {
	for _, l := range zc.Resolve(did, zones) {
		if l.RangeID == rangeID {
			return l.EntityID
		}
	}
	return ""
}

func isWholeRoomEntity(entityID, name string) bool {
	lowID := strings.ToLower(entityID)
	lowName := strings.ToLower(name)
	return strings.HasSuffix(lowID, "_presence_sensor_1") ||
		strings.HasSuffix(lowName, "presence") ||
		strings.HasSuffix(lowID, "_living_room") ||
		strings.HasSuffix(lowID, "_kitchen")
}

func normalizeLabel(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func round2(v float64) float64 {
	return float64(int(v*100+0.5)) / 100
}

func (zc *ZoneCorrelator) save() {
	if zc.filePath == "" {
		return
	}
	zc.mu.RLock()
	raw, err := json.MarshalIndent(zc.data, "", "  ")
	zc.mu.RUnlock()
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(zc.filePath), 0o700); err != nil {
		return
	}
	tmp := zc.filePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, zc.filePath)
}

func (zc *ZoneCorrelator) load() {
	if zc.filePath == "" {
		return
	}
	raw, err := os.ReadFile(zc.filePath)
	if err != nil {
		return
	}
	var loaded map[string]*persistedDeviceCorr
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return
	}
	for k, v := range loaded {
		if v != nil {
			zc.data[k] = v
		}
	}
}
