package tracker

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/persist"
	"github.com/charles-d-burton/lumicore/internal/stream"
)

const (
	corrHitCap       = 500
	corrSaveInterval = 30 * time.Second
)

// LocalEntity represents a local binary_sensor belonging to a tracked device.
type LocalEntity struct {
	EntityID string `json:"entity_id"`
	Name     string `json:"name"`
	State    string `json:"state,omitempty"`
}

// ZoneLink maps an Aqara detection zone to a local Home Assistant entity.
type ZoneLink struct {
	RangeID    int     `json:"range_id"`
	ZoneName   string  `json:"zone_name"`
	EntityID   string  `json:"entity_id"`
	EntityName string  `json:"entity_name,omitempty"`
	Confidence float64 `json:"confidence"`
	Hits       int     `json:"hits"`
	Source     string  `json:"source"`
}

type persistedDeviceCorr struct {
	Hits         map[string]map[int]int `json:"hits,omitempty"`
	ManualLinks  map[int]string         `json:"manual_links,omitempty"`
	IgnoredZones []string               `json:"ignored_zones,omitempty"`
}

type corrState struct {
	filePath   string
	local      map[string][]LocalEntity
	data       map[string]*persistedDeviceCorr
	dirty      bool
	lastSaveAt time.Time
}

type corrSnap struct {
	local map[string][]LocalEntity
	data  map[string]*persistedDeviceCorr
}

// ZoneCorrelator correlates local occupancy entities with Aqara zones via co-occurrence.
type ZoneCorrelator struct {
	store *stream.Store[corrState, corrSnap]
}

// NewZoneCorrelator creates a channel-driven ZoneCorrelator persisted at filePath.
func NewZoneCorrelator(filePath string) *ZoneCorrelator {
	st := corrState{
		filePath: filePath,
		local:    make(map[string][]LocalEntity),
		data:     make(map[string]*persistedDeviceCorr),
	}
	st.load()
	return &ZoneCorrelator{
		store: stream.NewStore(
			st,
			buildCorrSnap,
			stream.WithOnClose[corrState, corrSnap](func(s *corrState) { s.maybeSave(time.Now(), true) }),
		),
	}
}

// Close flushes pending correlation data and stops the correlator goroutine.
func (zc *ZoneCorrelator) Close() error {
	if zc == nil || zc.store == nil {
		return nil
	}
	return zc.store.Close()
}

func buildCorrSnap(st *corrState) corrSnap {
	loc := make(map[string][]LocalEntity, len(st.local))
	for k, v := range st.local {
		loc[k] = slices.Clone(v)
	}
	data := make(map[string]*persistedDeviceCorr, len(st.data))
	for k, v := range st.data {
		if v == nil {
			continue
		}
		cp := &persistedDeviceCorr{
			ManualLinks:  maps.Clone(v.ManualLinks),
			IgnoredZones: slices.Clone(v.IgnoredZones),
		}
		if len(v.Hits) > 0 {
			cp.Hits = make(map[string]map[int]int, len(v.Hits))
			for eid, rm := range v.Hits {
				cp.Hits[eid] = maps.Clone(rm)
			}
		}
		data[k] = cp
	}
	return corrSnap{local: loc, data: data}
}

func (st *corrState) ensure(did string) *persistedDeviceCorr {
	d, ok := st.data[did]
	if !ok {
		d = &persistedDeviceCorr{
			Hits:        make(map[string]map[int]int),
			ManualLinks: make(map[int]string),
		}
		st.data[did] = d
	}
	if d.Hits == nil {
		d.Hits = make(map[string]map[int]int)
	}
	if d.ManualLinks == nil {
		d.ManualLinks = make(map[int]string)
	}
	return d
}

// SetLocalEntities updates the known local binary_sensor entities for did.
func (zc *ZoneCorrelator) SetLocalEntities(did string, entities []LocalEntity) {
	cp := slices.Clone(entities)
	zc.store.Do(func(st *corrState) bool {
		st.local[did] = cp
		return true
	})
}

// LocalEntities returns the known local binary_sensor entities for did.
func (zc *ZoneCorrelator) LocalEntities(did string) []LocalEntity {
	return slices.Clone(zc.store.Snapshot().local[did])
}

// UpdateLocalState updates the cached on/off state of one local entity.
func (zc *ZoneCorrelator) UpdateLocalState(did, entityID string, occupied bool) {
	state := "off"
	if occupied {
		state = "on"
	}
	zc.store.Do(func(st *corrState) bool {
		for i := range st.local[did] {
			if st.local[did][i].EntityID == entityID {
				st.local[did][i].State = state
				return true
			}
		}
		return false
	})
}

// ObserveLocalOn scores co-occurrence when entityID turns ON alongside activeRangeIDs.
func (zc *ZoneCorrelator) ObserveLocalOn(did, entityID string, activeRangeIDs []int) bool {
	if entityID == "" || len(activeRangeIDs) == 0 {
		return false
	}
	weight := 1
	if len(activeRangeIDs) == 1 {
		weight = 3
	}
	rids := slices.Clone(activeRangeIDs)
	zc.store.Do(func(st *corrState) bool {
		d := st.ensure(did)
		if d.Hits[entityID] == nil {
			d.Hits[entityID] = make(map[int]int)
		}
		changed := false
		for _, rid := range rids {
			if rid > 0 && d.Hits[entityID][rid] < corrHitCap {
				d.Hits[entityID][rid] = min(d.Hits[entityID][rid]+weight, corrHitCap)
				changed = true
			}
		}
		if changed {
			st.dirty = true
			st.maybeSave(time.Now(), false)
		}
		return changed
	})
	return true
}

// SetManualLink pins rangeID to entityID, or clears the pin when entityID is empty.
func (zc *ZoneCorrelator) SetManualLink(did string, rangeID int, entityID string) {
	clean := strings.TrimSpace(entityID)
	zc.store.Do(func(st *corrState) bool {
		d := st.ensure(did)
		if clean == "" {
			delete(d.ManualLinks, rangeID)
		} else {
			for rid, eid := range d.ManualLinks {
				if eid == clean && rid != rangeID {
					delete(d.ManualLinks, rid)
				}
			}
			d.ManualLinks[rangeID] = clean
		}
		st.dirty = true
		st.maybeSave(time.Now(), true)
		return true
	})
}

// SetIgnoredZones sets the zone names excluded from people counting for did.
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
	slices.Sort(clean)
	saved := slices.Clone(clean)
	zc.store.Do(func(st *corrState) bool {
		d := st.ensure(did)
		d.IgnoredZones = saved
		st.dirty = true
		st.maybeSave(time.Now(), true)
		return true
	})
	return clean
}

// IgnoredZones returns the persisted ignored zone names for did.
func (zc *ZoneCorrelator) IgnoredZones(did string) []string {
	d := zc.store.Snapshot().data[did]
	if d == nil {
		return nil
	}
	return slices.Clone(d.IgnoredZones)
}

// Resolve computes 1-to-1 ZoneLinks between detection zones and local entities.
func (zc *ZoneCorrelator) Resolve(did string, zones []aqara.Zone) []ZoneLink {
	snap := zc.store.Snapshot()
	d := snap.data[did]
	localList := snap.local[did]
	entityNames := make(map[string]string, len(localList))
	for _, le := range localList {
		entityNames[le.EntityID] = le.Name
	}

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

	type candidate struct {
		rid  int
		eid  string
		hits int
		conf float64
		src  string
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
	slices.SortFunc(cands, func(a, b candidate) int {
		if a.conf != b.conf {
			return cmp.Compare(b.conf, a.conf)
		}
		return cmp.Compare(b.hits, a.hits)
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

	slices.SortFunc(links, func(a, b ZoneLink) int { return cmp.Compare(a.RangeID, b.RangeID) })
	return links
}

// LinkedEntityFor returns the correlated HA entity_id for rangeID, if any.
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

func (st *corrState) maybeSave(now time.Time, force bool) {
	if !st.dirty || st.filePath == "" {
		return
	}
	if !force && !st.lastSaveAt.IsZero() && now.Sub(st.lastSaveAt) < corrSaveInterval {
		return
	}
	if err := persist.WriteJSONAtomic(st.filePath, st.data); err == nil {
		st.dirty = false
		st.lastSaveAt = now
	}
}

func (st *corrState) load() {
	var loaded map[string]*persistedDeviceCorr
	ok, err := persist.ReadJSON(st.filePath, &loaded)
	if err != nil || !ok {
		return
	}
	for k, v := range loaded {
		if v != nil {
			st.data[k] = v
		}
	}
}
