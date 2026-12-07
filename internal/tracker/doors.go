package tracker

import (
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/persist"
	"github.com/charles-d-burton/lumicore/internal/stream"
)

const (
	doorMinLifetime       = 1500 * time.Millisecond
	doorMinTravelBlocks   = 1.8
	doorTrackTimeout      = 2500 * time.Millisecond
	doorHandoffWindow     = 10 * time.Second
	doorSaveInterval      = 15 * time.Second
	doorStreamWarmup      = 4 * time.Second
	doorMotionWindow      = 5 * time.Second
	doorMinEndpointTravel = 1.4
	doorStationaryRadius      = 0.9
	doorStationaryMinDuration = 12 * time.Second
	doorFurnitureMinTravel    = 1.0
	doorWalkThroughDwellDecay = 3.0
	doorMaxDwellSec           = 60.0
	doorRecordMaxDwellSec     = 180.0
	doorDwellCapSec           = 300.0
	doorHitCap                = 100
	doorVisitedCap            = 1000
	doorDwellDecayStepSec      = 20.0
	doorWalkDwellHealSec       = 10.0
	doorDwellHeatmapMinSec     = 60.0
	doorMinHotBlockScore       = 6
	doorMinPeakBlockScore      = 10
	doorMinActiveBlockScore    = 10
	doorMinSuggestedConfidence = 0.75
)

// SuggestedDoor is a clustered doorway learned from walking entries, exits, and handoffs.
type SuggestedDoor struct {
	Blocks         []int    `json:"blocks"`
	CenterCol      float64  `json:"center_col"`
	CenterRow      float64  `json:"center_row"`
	EntryHits      int      `json:"entry_hits"`
	ExitHits       int      `json:"exit_hits"`
	HandoffHits    int      `json:"handoff_hits"`
	ConnectedRooms []string `json:"connected_rooms,omitempty"`
	Confidence     float64  `json:"confidence"`
}

// DoorReport is the auto-door discovery summary included in DeviceState.
type DoorReport struct {
	TotalEvents    int             `json:"total_events"`
	Heatmap        map[int]int     `json:"heatmap,omitempty"`
	SuggestedDoors []SuggestedDoor `json:"suggested_doors,omitempty"`
}

type trackSample struct {
	col float64
	row float64
	at  time.Time
}

type activeTrack struct {
	firstCol       float64
	firstRow       float64
	firstBlock     int
	firstAt        time.Time
	bornAfterWarm  bool
	lastCol        float64
	lastRow        float64
	lastBlock      int
	lastAt         time.Time
	maxTravel      float64
	earlyTravel    float64
	anchorCol      float64
	anchorRow      float64
	anchorAt       time.Time
	trail          []trackSample
	inDoorZone     bool
	doorName       string
	doorDir        string
	enteredViaDoor     bool
	emittedEntry       bool
	inDoorSince        time.Time
	matchedHandoff     bool
	pendingHandoffFrom string
	pendingDwell       map[int]float64
	walkedThrough      map[int]bool
}

type recentExit struct {
	did      string
	name     string
	doorName string
	block    int
	at       time.Time
}

type persistedDeviceDoors struct {
	EntryHits      map[int]int            `json:"entry_hits,omitempty"`
	ExitHits       map[int]int            `json:"exit_hits,omitempty"`
	HandoffHits    map[int]int            `json:"handoff_hits,omitempty"`
	DwellSeconds   map[int]float64        `json:"dwell_seconds,omitempty"`
	VisitedBlocks  map[int]int            `json:"visited_blocks,omitempty"`
	ConnectedRooms map[int]map[string]int `json:"connected_rooms,omitempty"`
	TotalEvents    int                    `json:"total_events"`
}

type activeDoorTrackSnap struct {
	doorName string
	doorDir  string
	lastAt   time.Time
}

type deviceMatrixSnap struct {
	doors          DoorReport
	layout         LayoutReport
	lastTransition *TransitionEvent
	activeDoor     *activeDoorTrackSnap
}

type doorSnapshot struct {
	overlapDedup      bool
	devices           map[string]deviceMatrixSnap
	activeOverlaps    []ActiveOverlap
	recentTransitions []TransitionEvent
}

type doorState struct {
	filePath           string
	roomNames          map[string]string
	streamStartAt      map[string]time.Time
	edgeBlocks         map[string]map[int]struct{}
	interfBlocks       map[string]map[int]struct{}
	detectionZones     map[string][]map[int]struct{}
	zoneInteriorBlocks map[string]map[int]struct{}
	doorZoneNames      map[string]map[int]string
	tracks             map[string]map[int]*activeTrack
	recentExits        []recentExit
	activeOverlaps     map[string]*ActiveOverlap
	recentTransitions  []TransitionEvent
	lastRoomTransition map[string]*TransitionEvent
	overlapDedup       bool
	eventSeq           uint64
	data               map[string]*persistedDeviceDoors
	dirty              bool
	lastSaveAt         time.Time
	cachedDevices      map[string]deviceMatrixSnap
	dirtyDevices       map[string]struct{}
	dirtyPresence      map[string]struct{}
}

// DoorLearner discovers doorways, room furniture, and cross-room transitions from 2D radar tracks.
type DoorLearner struct {
	store        *stream.Store[doorState, doorSnapshot]
	onTransition atomic.Pointer[TransitionCallback]
}

// NewDoorLearner creates a channel-driven DoorLearner persisted at filePath.
func NewDoorLearner(filePath string) *DoorLearner {
	st := doorState{
		filePath:           filePath,
		roomNames:          make(map[string]string),
		streamStartAt:      make(map[string]time.Time),
		edgeBlocks:         make(map[string]map[int]struct{}),
		interfBlocks:       make(map[string]map[int]struct{}),
		detectionZones:     make(map[string][]map[int]struct{}),
		zoneInteriorBlocks: make(map[string]map[int]struct{}),
		doorZoneNames:      make(map[string]map[int]string),
		tracks:             make(map[string]map[int]*activeTrack),
		activeOverlaps:     make(map[string]*ActiveOverlap),
		lastRoomTransition: make(map[string]*TransitionEvent),
		overlapDedup:       true,
		data:               make(map[string]*persistedDeviceDoors),
		cachedDevices:      make(map[string]deviceMatrixSnap),
		dirtyDevices:       make(map[string]struct{}),
		dirtyPresence:      make(map[string]struct{}),
	}
	st.load()
	return &DoorLearner{
		store: stream.NewStore(
			st,
			buildDoorSnapshot,
			stream.WithBuffer[doorState, doorSnapshot](256),
			stream.WithOnClose[doorState, doorSnapshot](func(s *doorState) {
				s.maybeSave(time.Now(), true)
			}),
		),
	}
}

// Close flushes pending updates and stops the learner goroutine.
func (dl *DoorLearner) Close() error {
	if dl == nil || dl.store == nil {
		return nil
	}
	return dl.store.Close()
}

// Sync blocks until all queued updates have been applied and published.
func (dl *DoorLearner) Sync() {
	if dl == nil || dl.store == nil {
		return
	}
	dl.store.Sync()
}

// SetRoomName registers a human-friendly room name for portal labels.
func (dl *DoorLearner) SetRoomName(did, name string) {
	if name == "" {
		return
	}
	dl.store.Send(func(st *doorState) bool {
		st.roomNames[did] = name
		return false
	})
}

// MarkStreamStarted records when a room's live stream opened so late-join captures are ignored as entries.
func (dl *DoorLearner) MarkStreamStarted(did string, at time.Time) {
	dl.store.Send(func(st *doorState) bool {
		st.streamStartAt[did] = at
		return false
	})
}

// SetEdgeBlocks stores Edge/Wall blocks for did.
func (dl *DoorLearner) SetEdgeBlocks(did string, blocks map[int]struct{}) {
	cp := maps.Clone(blocks)
	dl.store.Do(func(st *doorState) bool {
		st.edgeBlocks[did] = cp
		st.recomputeZoneInterior(did)
		st.markDirtyDevice(did)
		return true
	})
}

// SetZones stores all zones for did so doorway discovery respects walls and excludes zone interiors.
func (dl *DoorLearner) SetZones(did string, zones []aqara.Zone) {
	zm := aqara.BuildZoneMap(zones)
	edges := maps.Clone(zm.EdgeBlocks)
	interf := maps.Clone(zm.InterfBlocks)
	var detZones []map[int]struct{}
	for _, z := range zones {
		if z.RegionType != aqara.RegionDetection || len(z.BlockList) == 0 {
			continue
		}
		zb := make(map[int]struct{}, len(z.BlockList))
		for _, b := range z.BlockList {
			if b >= 1 && b <= aqara.GridBlockCount {
				zb[b] = struct{}{}
			}
		}
		if len(zb) > 0 {
			detZones = append(detZones, zb)
		}
	}
	zonesCopy := slices.Clone(zones)
	dl.store.Do(func(st *doorState) bool {
		st.edgeBlocks[did] = edges
		st.interfBlocks[did] = interf
		st.setEntranceZones(did, zonesCopy)
		st.detectionZones[did] = detZones
		st.recomputeZoneInterior(did)
		st.markDirtyDevice(did)
		return true
	})
}

// Reset clears learned doorway and layout data for did.
func (dl *DoorLearner) Reset(did string) {
	dl.store.Do(func(st *doorState) bool {
		delete(st.data, did)
		delete(st.tracks, did)
		st.dirty = true
		st.markDirtyDevice(did)
		st.maybeSave(time.Now(), true)
		return true
	})
}

// ResetFurniture clears learned stationary dwell for did while preserving doorway hits.
func (dl *DoorLearner) ResetFurniture(did string) {
	dl.store.Do(func(st *doorState) bool {
		if d := st.data[did]; d != nil {
			clear(d.DwellSeconds)
		}
		for _, tr := range st.tracks[did] {
			clear(tr.pendingDwell)
		}
		st.dirty = true
		st.markDirtyDevice(did)
		st.maybeSave(time.Now(), true)
		return true
	})
}

// Snapshot returns the current 16x20 door heatmap and suggested doorways for did.
func (dl *DoorLearner) Snapshot(did string) DoorReport {
	snap := dl.store.Snapshot()
	ds, ok := snap.devices[did]
	if !ok {
		return DoorReport{}
	}
	return cloneDoorReport(ds.doors)
}

func (st *doorState) markDirtyDevice(did string) {
	if did != "" {
		st.dirtyDevices[did] = struct{}{}
	}
}

func (st *doorState) markDirtyPresence(did string) {
	if did != "" {
		st.dirtyPresence[did] = struct{}{}
	}
}

func (st *doorState) recomputeZoneInterior(did string) {
	detZones := st.detectionZones[did]
	if len(detZones) == 0 {
		delete(st.zoneInteriorBlocks, did)
		return
	}
	edges := st.edgeBlocks[did]
	interf := st.interfBlocks[did]
	entr := st.doorZoneNames[did]
	allDet := make(map[int]struct{})
	for _, det := range detZones {
		for b := range det {
			allDet[b] = struct{}{}
		}
	}
	isGridBorder := func(b int) bool {
		r := (b - 1) / aqara.GridColumns
		c := (b - 1) % aqara.GridColumns
		return r == 0 || r == aqara.GridRows-1 || c == 0 || c == aqara.GridColumns-1
	}
	interior := make(map[int]struct{})
	for _, det := range detZones {
		for b := range det {
			if _, ok := edges[b]; ok {
				continue
			}
			if _, ok := interf[b]; ok {
				continue
			}
			if _, ok := entr[b]; ok {
				continue
			}
			if isGridBorder(b) {
				continue
			}
			r := (b - 1) / aqara.GridColumns
			c := (b - 1) % aqara.GridColumns
			allSameZone := true
			allDeepInterior := true
			for _, off := range [][2]int{{-1, 0}, {1, 0}, {0, -1}, {0, 1}} {
				nb := aqara.BlockID(r+off[0], c+off[1])
				if nb == 0 {
					allSameZone = false
					allDeepInterior = false
					break
				}
				if _, ok := edges[nb]; ok {
					allSameZone = false
					allDeepInterior = false
					break
				}
				if _, ok := entr[nb]; ok {
					allSameZone = false
					allDeepInterior = false
					break
				}
				if _, ok := interf[nb]; ok {
					// Interior interference zones (e.g. ceiling fans) are not outer room walls.
					continue
				}
				if _, ok := det[nb]; !ok {
					allSameZone = false
				}
				if _, ok := allDet[nb]; !ok || isGridBorder(nb) {
					allDeepInterior = false
				}
			}
			if allSameZone || allDeepInterior {
				interior[b] = struct{}{}
			}
		}
	}
	st.zoneInteriorBlocks[did] = interior
}

func (st *doorState) isExplicitEntrance(did string, b int) bool {
	_, ok := st.doorZoneNames[did][b]
	return ok
}

func (st *doorState) explicitDoorBlocks(did string) map[int]struct{} {
	names := st.doorZoneNames[did]
	if len(names) == 0 {
		return nil
	}
	out := make(map[int]struct{}, len(names))
	for b := range names {
		out[b] = struct{}{}
	}
	return out
}

func (st *doorState) isZoneInterior(did string, b int) bool {
	if st.isExplicitEntrance(did, b) {
		return false
	}
	_, ok := st.zoneInteriorBlocks[did][b]
	return ok
}

func (st *doorState) isDoorCandidateDisqualified(did string, d *persistedDeviceDoors, b int, interiorObstacles map[int]bool) bool {
	if b < 1 || b > aqara.GridBlockCount {
		return true
	}
	if _, ok := st.edgeBlocks[did][b]; ok {
		return true
	}
	if _, ok := st.interfBlocks[did][b]; ok {
		return true
	}
	if st.isExplicitEntrance(did, b) {
		return false
	}
	if st.isZoneInterior(did, b) {
		return true
	}
	if interiorObstacles != nil && interiorObstacles[b] {
		return true
	}
	return false
}

func (st *doorState) ensure(did string) *persistedDeviceDoors {
	d, ok := st.data[did]
	if !ok {
		d = &persistedDeviceDoors{}
		st.data[did] = d
	}
	if d.EntryHits == nil {
		d.EntryHits = make(map[int]int)
	}
	if d.ExitHits == nil {
		d.ExitHits = make(map[int]int)
	}
	if d.HandoffHits == nil {
		d.HandoffHits = make(map[int]int)
	}
	if d.DwellSeconds == nil {
		d.DwellSeconds = make(map[int]float64)
	}
	if d.VisitedBlocks == nil {
		d.VisitedBlocks = make(map[int]int)
	}
	if d.ConnectedRooms == nil {
		d.ConnectedRooms = make(map[int]map[string]int)
	}
	return d
}

func (st *doorState) maybeSave(now time.Time, force bool) {
	if !st.dirty || st.filePath == "" {
		return
	}
	if !force && !st.lastSaveAt.IsZero() && now.Sub(st.lastSaveAt) < doorSaveInterval {
		return
	}
	if err := persist.WriteJSONAtomic(st.filePath, st.data); err == nil {
		st.dirty = false
		st.lastSaveAt = now
	}
}

func (st *doorState) load() {
	var loaded map[string]*persistedDeviceDoors
	ok, err := persist.ReadJSON(st.filePath, &loaded)
	if err != nil || !ok {
		return
	}
	for k, v := range loaded {
		if v != nil {
			st.data[k] = v
			st.markDirtyDevice(k)
		}
	}
}
