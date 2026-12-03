package tracker

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

const (
	doorMinLifetime       = 1500 * time.Millisecond
	doorMinTravelBlocks   = 1.8
	doorTrackTimeout      = 2500 * time.Millisecond
	doorHandoffWindow     = 10 * time.Second
	doorSaveInterval      = 15 * time.Second
	doorStreamWarmup      = 4 * time.Second // Ignore firstBlock births right after occupancy-gated stream opens
	doorMotionWindow      = 5 * time.Second // Must be actively moving within 5s of birth/death
	doorMinEndpointTravel = 1.4             // Minimum blocks walked near entry or exit to distinguish walking from sitting
	doorStationaryRadius  = 0.9  // Stay within 0.9 blocks to count as stationary dwell
	doorMaxDwellSec       = 25.0 // Blocks with >= 25s stationary dwell are desks/beds/couches, not doors
	doorDwellCapSec       = 300.0
	doorHitCap            = 100
	doorVisitedCap        = 1000
	doorDwellDecayStepSec = 5.0 // Every 5s of sitting in a cell actively erodes false door hits there
)

// SuggestedDoor is a clustered doorway patch learned from verified walking entries, exits, and cross-room handoffs.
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

// DoorReport is the JSON-serializable auto-door discovery summary included in DeviceState.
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
	bornAfterWarm  bool // true if cloud stream was already live >= doorStreamWarmup when born
	lastCol        float64
	lastRow        float64
	lastBlock      int
	lastAt         time.Time
	maxTravel      float64
	earlyTravel    float64 // max distance moved from first pos within doorMotionWindow of birth
	anchorCol      float64
	anchorRow      float64
	anchorAt       time.Time
	trail          []trackSample
	inDoorZone     bool
	doorName       string
	doorDir        string
	enteredViaDoor bool
	emittedEntry   bool
	inDoorSince    time.Time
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

// DoorLearner observes FP2 radar tracks to discover real doorways while rejecting desks, beds,
// couches, stationary reflections, and late-join occupancy-gated mid-room spawns.
type DoorLearner struct {
	mu                 sync.RWMutex
	filePath           string
	roomNames          map[string]string                // did -> display name
	streamStartAt      map[string]time.Time             // did -> when live stream became active
	edgeBlocks         map[string]map[int]struct{}      // did -> Aqara Edge/Wall blocks
	doorZoneNames      map[string]map[int]string        // did -> block -> Entrance/Exit zone name
	tracks             map[string]map[int]*activeTrack  // did -> targetID -> track
	recentExits        []recentExit
	activeOverlaps     map[string]*ActiveOverlap        // pairKey -> active overlap
	recentTransitions  []TransitionEvent
	lastRoomTransition map[string]*TransitionEvent      // did -> most recent transition
	onTransition       TransitionCallback
	overlapDedup       bool
	eventSeq           uint64
	data               map[string]*persistedDeviceDoors // did -> persisted stats
	dirty              bool
	lastSaveAt         time.Time
}

// NewDoorLearner creates a DoorLearner backed by filePath (empty disables disk persistence).
func NewDoorLearner(filePath string) *DoorLearner {
	dl := &DoorLearner{
		filePath:           filePath,
		roomNames:          make(map[string]string),
		streamStartAt:      make(map[string]time.Time),
		edgeBlocks:         make(map[string]map[int]struct{}),
		doorZoneNames:      make(map[string]map[int]string),
		tracks:             make(map[string]map[int]*activeTrack),
		activeOverlaps:     make(map[string]*ActiveOverlap),
		lastRoomTransition: make(map[string]*TransitionEvent),
		overlapDedup:       true,
		data:               make(map[string]*persistedDeviceDoors),
	}
	dl.load()
	return dl
}

// SetRoomName registers a human-friendly room name for cross-room portal labels.
func (dl *DoorLearner) SetRoomName(did, name string) {
	if name == "" {
		return
	}
	dl.mu.Lock()
	dl.roomNames[did] = name
	dl.mu.Unlock()
}

// MarkStreamStarted records when a room's live radar stream opened so late-join captures
// (when occupancy gating took 2-4s to subscribe) aren't mistakenly credited as doorway entries.
func (dl *DoorLearner) MarkStreamStarted(did string, at time.Time) {
	dl.mu.Lock()
	dl.streamStartAt[did] = at
	dl.mu.Unlock()
}

// SetEdgeBlocks stores the room's Aqara Edge/Wall blocks (regionType == 3) to boost perimeter doorways.
func (dl *DoorLearner) SetEdgeBlocks(did string, blocks map[int]struct{}) {
	dl.mu.Lock()
	cp := make(map[int]struct{}, len(blocks))
	for b := range blocks {
		cp[b] = struct{}{}
	}
	dl.edgeBlocks[did] = cp
	dl.mu.Unlock()
}

func (dl *DoorLearner) ensureLocked(did string) *persistedDeviceDoors {
	d, ok := dl.data[did]
	if !ok {
		d = &persistedDeviceDoors{}
		dl.data[did] = d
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

// ObserveFrame ingests valid (non-interference, non-ignored) person targets for one device.
// Returns exitedAtDoor=true if a walking track just exited at a confirmed/learned doorway.
func (dl *DoorLearner) ObserveFrame(did string, now time.Time, targets []aqara.RawTarget, entranceBlocks map[int]struct{}) (exitedAtDoor bool) {
	var emitted []TransitionEvent
	dl.mu.Lock()

	tmap := dl.tracks[did]
	if tmap == nil {
		tmap = make(map[int]*activeTrack)
		dl.tracks[did] = tmap
	}
	d := dl.ensureLocked(did)

	streamStart := dl.streamStartAt[did]
	streamWarmed := streamStart.IsZero() || now.Sub(streamStart) >= doorStreamWarmup

	seen := make(map[int]bool, len(targets))
	for _, tgt := range targets {
		b := aqara.BlockAt(tgt.Col, tgt.Row)
		if b == 0 {
			continue
		}
		seen[tgt.ID] = true
		if d.VisitedBlocks[b] < doorVisitedCap {
			d.VisitedBlocks[b]++
		}

		if tr, exists := tmap[tgt.ID]; exists {
			dt := now.Sub(tr.lastAt).Seconds()
			if dt > 0 && dt < 5.0 {
				if math.Hypot(tgt.Col-tr.anchorCol, tgt.Row-tr.anchorRow) <= doorStationaryRadius {
					if now.Sub(tr.anchorAt) >= 3*time.Second {
						prevBucket := int(d.DwellSeconds[b] / doorDwellDecayStepSec)
						d.DwellSeconds[b] = math.Min(doorDwellCapSec, d.DwellSeconds[b]+dt)
						newBucket := int(d.DwellSeconds[b] / doorDwellDecayStepSec)
						// Actively erode any door heatmap hits on this cell whenever you sit here too long
						if newBucket > prevBucket {
							steps := newBucket - prevBucket
							decayHitMap(d.EntryHits, b, steps)
							decayHitMap(d.ExitHits, b, steps)
							decayHitMap(d.HandoffHits, b, steps)
						}
						dl.dirty = true
					}
				} else {
					tr.anchorCol = tgt.Col
					tr.anchorRow = tgt.Row
					tr.anchorAt = now
				}
			}

			tr.lastCol = tgt.Col
			tr.lastRow = tgt.Row
			tr.lastBlock = b
			tr.lastAt = now

			distFromStart := math.Hypot(tgt.Col-tr.firstCol, tgt.Row-tr.firstRow)
			if distFromStart > tr.maxTravel {
				tr.maxTravel = distFromStart
			}
			if now.Sub(tr.firstAt) <= doorMotionWindow && distFromStart > tr.earlyTravel {
				tr.earlyTravel = distFromStart
			}

			tr.trail = append(tr.trail, trackSample{col: tgt.Col, row: tgt.Row, at: now})
			// Prune trail older than doorMotionWindow + 2s
			cut := 0
			for cut < len(tr.trail)-1 && now.Sub(tr.trail[cut].at) > doorMotionWindow+2*time.Second {
				cut++
			}
			if cut > 0 {
				tr.trail = append([]trackSample(nil), tr.trail[cut:]...)
			}
			emitted = append(emitted, dl.updateTrackDoorStateLocked(did, tgt.ID, tr, b, now, false, entranceBlocks)...)
		} else {
			tr := &activeTrack{
				firstCol:      tgt.Col,
				firstRow:      tgt.Row,
				firstBlock:    b,
				firstAt:       now,
				bornAfterWarm: streamWarmed,
				lastCol:       tgt.Col,
				lastRow:       tgt.Row,
				lastBlock:     b,
				lastAt:        now,
				anchorCol:     tgt.Col,
				anchorRow:     tgt.Row,
				anchorAt:      now,
				trail:         []trackSample{{col: tgt.Col, row: tgt.Row, at: now}},
			}
			tmap[tgt.ID] = tr
			emitted = append(emitted, dl.updateTrackDoorStateLocked(did, tgt.ID, tr, b, now, true, entranceBlocks)...)
			if ev := dl.matchCrossRoomEntryLocked(did, b, tr.doorName, now); ev != nil {
				emitted = append(emitted, *ev)
			}
		}
	}

	// Finalize tracks that haven't appeared for doorTrackTimeout
	for id, tr := range tmap {
		if seen[id] {
			continue
		}
		if now.Sub(tr.lastAt) >= doorTrackTimeout {
			atDoor, ev := dl.finalizeTrackLocked(did, id, tr, entranceBlocks)
			if atDoor {
				exitedAtDoor = true
			}
			if ev != nil {
				emitted = append(emitted, *ev)
			}
			delete(tmap, id)
		}
	}

	emitted = append(emitted, dl.evaluateOverlapsLocked(now)...)
	dl.pruneRecentExitsLocked(now)
	dl.maybeSaveLocked(now, false)
	dl.mu.Unlock()

	dl.dispatchTransitions(emitted)
	return exitedAtDoor
}

// FlushDevice finalizes all active tracks for did (e.g. when local room occupancy clears).
func (dl *DoorLearner) FlushDevice(did string, now time.Time, entranceBlocks map[int]struct{}) {
	var emitted []TransitionEvent
	dl.mu.Lock()
	tmap := dl.tracks[did]
	for id, tr := range tmap {
		if _, ev := dl.finalizeTrackLocked(did, id, tr, entranceBlocks); ev != nil {
			emitted = append(emitted, *ev)
		}
		delete(tmap, id)
	}
	delete(dl.streamStartAt, did)
	emitted = append(emitted, dl.evaluateOverlapsLocked(now)...)
	dl.pruneRecentExitsLocked(now)
	dl.maybeSaveLocked(now, true)
	dl.mu.Unlock()

	dl.dispatchTransitions(emitted)
}

// Tick expires stale tracks and resolves any ended overlapping transitions even when frames pause.
func (dl *DoorLearner) Tick(now time.Time) {
	var emitted []TransitionEvent
	dl.mu.Lock()
	for did, tmap := range dl.tracks {
		for id, tr := range tmap {
			if now.Sub(tr.lastAt) >= doorTrackTimeout {
				if _, ev := dl.finalizeTrackLocked(did, id, tr, nil); ev != nil {
					emitted = append(emitted, *ev)
				}
				delete(tmap, id)
			}
		}
	}
	emitted = append(emitted, dl.evaluateOverlapsLocked(now)...)
	dl.pruneRecentExitsLocked(now)
	dl.maybeSaveLocked(now, false)
	dl.mu.Unlock()

	dl.dispatchTransitions(emitted)
}

func (tr *activeTrack) recentExitTravel() float64 {
	var best float64
	for _, s := range tr.trail {
		if tr.lastAt.Sub(s.at) <= doorMotionWindow {
			dist := math.Hypot(tr.lastCol-s.col, tr.lastRow-s.row)
			if dist > best {
				best = dist
			}
		}
	}
	return best
}

func (dl *DoorLearner) finalizeTrackLocked(did string, targetID int, tr *activeTrack, entranceBlocks map[int]struct{}) (bool, *TransitionEvent) {
	lifetime := tr.lastAt.Sub(tr.firstAt)
	if lifetime < doorMinLifetime || tr.maxTravel < doorMinTravelBlocks {
		// Still emit an exit transition if the target disappeared right inside a named/explicit Entrance/Exit zone
		if tr.inDoorZone && tr.doorDir == "leaving" {
			name := dl.roomLabelLocked(did)
			dn := tr.doorName
			if dn == "" {
				dn, _ = dl.doorNameForBlockLocked(did, tr.lastBlock, entranceBlocks)
			}
			dl.recentExits = append(dl.recentExits, recentExit{
				did:      did,
				name:     name,
				doorName: dn,
				block:    tr.lastBlock,
				at:       tr.lastAt,
			})
			ev := dl.recordTransitionLocked(TransitionEvent{
				Type:      TransitionRoomExited,
				Timestamp: tr.lastAt,
				DID:       did,
				Room:      name,
				DoorName:  dn,
				Direction: "leaving",
				Block:     tr.lastBlock,
				TrackID:   targetID,
			})
			return true, &ev
		}
		return false, nil
	}
	d := dl.ensureLocked(did)
	recorded := false

	// 1. Entry credit ONLY if stream was already warmed up AND person walked away quickly
	if tr.bornAfterWarm && tr.earlyTravel >= doorMinEndpointTravel {
		entryBlock := dl.projectEntryBlockLocked(did, tr)
		addHitCapped(d.EntryHits, entryBlock, 1)
		if entryBlock != tr.firstBlock {
			addHitCapped(d.EntryHits, tr.firstBlock, 1)
		}
		recorded = true
	}

	// 2. Exit credit ONLY if person was actively walking toward lastBlock in the final 5s.
	// Project forward ~0.6s along exit velocity to compensate for 0.5-1.0s FP2 radar/cloud lag.
	exitTravel := tr.recentExitTravel()
	validExit := exitTravel >= doorMinEndpointTravel
	if validExit {
		exitBlock := dl.projectExitBlockLocked(did, tr)
		addHitCapped(d.ExitHits, exitBlock, 2)
		if exitBlock != tr.lastBlock {
			addHitCapped(d.ExitHits, tr.lastBlock, 1)
		}
		recorded = true

		name := dl.roomLabelLocked(did)
		dn := tr.doorName
		if dn == "" {
			if n, ok := dl.doorNameForBlockLocked(did, exitBlock, entranceBlocks); ok {
				dn = n
			} else if n, ok := dl.doorNameForBlockLocked(did, tr.lastBlock, entranceBlocks); ok {
				dn = n
			}
		}
		// Use tr.lastAt (exact moment radar dot vanished), NOT FlushDevice's delayed timestamp!
		dl.recentExits = append(dl.recentExits, recentExit{
			did:      did,
			name:     name,
			doorName: dn,
			block:    exitBlock,
			at:       tr.lastAt,
		})
		if recorded {
			d.TotalEvents++
			dl.dirty = true
		}
		atDoor := tr.inDoorZone || dl.isDoorBlockLocked(did, exitBlock, entranceBlocks) || dl.isDoorBlockLocked(did, tr.lastBlock, entranceBlocks)
		if atDoor {
			ev := dl.recordTransitionLocked(TransitionEvent{
				Type:      TransitionRoomExited,
				Timestamp: tr.lastAt,
				DID:       did,
				Room:      name,
				DoorName:  dn,
				Direction: "leaving",
				Block:     exitBlock,
				TrackID:   targetID,
			})
			return true, &ev
		}
		return false, nil
	}

	if recorded {
		d.TotalEvents++
		dl.dirty = true
	}
	return false, nil
}

// projectExitBlockLocked extrapolates the final walking velocity vector forward by ~0.6s
// (clamped to 1.6 blocks, stopping before Aqara Edge/Wall blocks) to land on the actual doorway
// threshold even when FP2 frame lag drops the dot 1-2 blocks before the wall.
func (dl *DoorLearner) projectExitBlockLocked(did string, tr *activeTrack) int {
	if len(tr.trail) < 2 {
		return tr.lastBlock
	}
	// Pick a trail sample ~0.8-2.5s before tr.lastAt for a clean velocity estimate
	ref := tr.trail[0]
	for i := len(tr.trail) - 2; i >= 0; i-- {
		dt := tr.lastAt.Sub(tr.trail[i].at)
		if dt >= 700*time.Millisecond && dt <= 3*time.Second {
			ref = tr.trail[i]
			break
		}
	}
	dtSec := tr.lastAt.Sub(ref.at).Seconds()
	if dtSec <= 0.2 {
		return tr.lastBlock
	}
	dx := tr.lastCol - ref.col
	dy := tr.lastRow - ref.row
	dist := math.Hypot(dx, dy)
	if dist < 0.8 {
		return tr.lastBlock
	}
	// Extrapolate 0.6s forward along unit direction, clamped to [0.5, 1.6] blocks
	step := (dist / dtSec) * 0.6
	if step < 0.5 {
		step = 0.5
	}
	if step > 1.6 {
		step = 1.6
	}
	ux, uy := dx/dist, dy/dist
	return dl.stepTowardBoundaryLocked(did, tr.lastCol, tr.lastRow, ux, uy, step)
}

// projectEntryBlockLocked projects backward ~0.5s along the initial walking vector to compensate
// for first-detection lag when stepping through a doorway.
func (dl *DoorLearner) projectEntryBlockLocked(did string, tr *activeTrack) int {
	if len(tr.trail) < 2 {
		return tr.firstBlock
	}
	ref := tr.trail[len(tr.trail)-1]
	for i := 1; i < len(tr.trail); i++ {
		dt := tr.trail[i].at.Sub(tr.firstAt)
		if dt >= 700*time.Millisecond && dt <= 3*time.Second {
			ref = tr.trail[i]
			break
		}
	}
	dtSec := ref.at.Sub(tr.firstAt).Seconds()
	if dtSec <= 0.2 {
		return tr.firstBlock
	}
	dx := ref.col - tr.firstCol
	dy := ref.row - tr.firstRow
	dist := math.Hypot(dx, dy)
	if dist < 0.8 {
		return tr.firstBlock
	}
	step := (dist / dtSec) * 0.5
	if step < 0.5 {
		step = 0.5
	}
	if step > 1.4 {
		step = 1.4
	}
	// Step backward opposite initial movement direction
	ux, uy := -dx/dist, -dy/dist
	return dl.stepTowardBoundaryLocked(did, tr.firstCol, tr.firstRow, ux, uy, step)
}

func (dl *DoorLearner) stepTowardBoundaryLocked(did string, startCol, startRow, ux, uy, maxStep float64) int {
	edges := dl.edgeBlocks[did]
	best := aqara.BlockAt(startCol, startRow)
	for s := 0.4; s <= maxStep+0.01; s += 0.4 {
		c := startCol + ux*s
		r := startRow + uy*s
		b := aqara.BlockAt(c, r)
		if b == 0 {
			break
		}
		if _, isEdge := edges[b]; isEdge {
			break
		}
		best = b
	}
	return best
}

func (dl *DoorLearner) matchCrossRoomEntryLocked(entryDID string, entryBlock int, entryDoor string, entryAt time.Time) *TransitionEvent {
	entryName := dl.roomLabelLocked(entryDID)
	for i := len(dl.recentExits) - 1; i >= 0; i-- {
		ex := dl.recentExits[i]
		if ex.did == entryDID {
			continue
		}
		delta := entryAt.Sub(ex.at)
		if delta < -2*time.Second || delta > doorHandoffWindow {
			continue
		}
		dIn := dl.ensureLocked(entryDID)
		addHitCapped(dIn.HandoffHits, entryBlock, 2)
		if dIn.ConnectedRooms[entryBlock] == nil {
			dIn.ConnectedRooms[entryBlock] = make(map[string]int)
		}
		dIn.ConnectedRooms[entryBlock][ex.name]++

		dOut := dl.ensureLocked(ex.did)
		addHitCapped(dOut.HandoffHits, ex.block, 2)
		if dOut.ConnectedRooms[ex.block] == nil {
			dOut.ConnectedRooms[ex.block] = make(map[string]int)
		}
		dOut.ConnectedRooms[ex.block][entryName]++

		dl.dirty = true
		dl.recentExits = append(dl.recentExits[:i], dl.recentExits[i+1:]...)

		handoffMS := delta.Milliseconds()
		if handoffMS < 0 {
			handoffMS = 0
		}
		ev := dl.recordTransitionLocked(TransitionEvent{
			Type:      TransitionRoomHandoff,
			Timestamp: entryAt,
			Direction: "between",
			FromDID:   ex.did,
			FromRoom:  ex.name,
			FromDoor:  ex.doorName,
			ToDID:     entryDID,
			ToRoom:    entryName,
			ToDoor:    entryDoor,
			HandoffMS: handoffMS,
			Overlap:   false,
		})
		return &ev
	}
	return nil
}

func (dl *DoorLearner) pruneRecentExitsLocked(now time.Time) {
	kept := dl.recentExits[:0]
	for _, ex := range dl.recentExits {
		if now.Sub(ex.at) <= 2*time.Minute {
			kept = append(kept, ex)
		}
	}
	dl.recentExits = kept
}

func (dl *DoorLearner) blockScoreLocked(did string, d *persistedDeviceDoors, b int) int {
	raw := float64(d.EntryHits[b] + d.ExitHits[b]*2 + d.HandoffHits[b]*3)
	if raw <= 0 {
		return 0
	}
	// Reject living/seating spots (desks, beds, couches) where people spend >= 25s stationary
	dwell := d.DwellSeconds[b]
	if dwell >= doorMaxDwellSec && d.HandoffHits[b] == 0 {
		return 0
	}
	if dwell > 5.0 {
		raw *= math.Max(0.15, 1.0-(dwell/doorMaxDwellSec)*0.85)
	}
	// Boost cells sitting on the perimeter of visited space or adjacent to Aqara Edge/Wall blocks
	if dl.isPerimeterBlockLocked(did, d, b) {
		raw *= 1.4
	}
	return int(math.Round(raw))
}

func (dl *DoorLearner) isPerimeterBlockLocked(did string, d *persistedDeviceDoors, b int) bool {
	row := (b - 1) / aqara.GridColumns
	col := (b - 1) % aqara.GridColumns
	if row == 0 || row == aqara.GridRows-1 || col == 0 || col == aqara.GridColumns-1 {
		return true
	}
	edges := dl.edgeBlocks[did]
	unvisitedNeighbors := 0
	for _, off := range [][2]int{{-1, 0}, {1, 0}, {0, -1}, {0, 1}} {
		nb := aqara.BlockID(row+off[0], col+off[1])
		if nb == 0 {
			return true
		}
		if _, isEdge := edges[nb]; isEdge {
			return true
		}
		if d.VisitedBlocks[nb] == 0 {
			unvisitedNeighbors++
		}
	}
	return unvisitedNeighbors >= 1
}

func (dl *DoorLearner) isDoorBlockLocked(did string, block int, entranceBlocks map[int]struct{}) bool {
	if _, ok := entranceBlocks[block]; ok {
		return true
	}
	d := dl.data[did]
	if d == nil {
		return false
	}
	row := (block - 1) / aqara.GridColumns
	col := (block - 1) % aqara.GridColumns
	for dr := -1; dr <= 1; dr++ {
		for dc := -1; dc <= 1; dc++ {
			nb := aqara.BlockID(row+dr, col+dc)
			if nb == 0 {
				continue
			}
			if dl.blockScoreLocked(did, d, nb) >= 5 {
				return true
			}
		}
	}
	return false
}

// Reset clears learned doorway data for did.
func (dl *DoorLearner) Reset(did string) {
	dl.mu.Lock()
	delete(dl.data, did)
	delete(dl.tracks, did)
	dl.dirty = true
	dl.maybeSaveLocked(time.Now(), true)
	dl.mu.Unlock()
}

// Snapshot returns the current 16x20 door heatmap and clustered suggested doorways for did.
func (dl *DoorLearner) Snapshot(did string) DoorReport {
	dl.mu.RLock()
	defer dl.mu.RUnlock()

	d := dl.data[did]
	if d == nil {
		return DoorReport{}
	}

	heatmap := make(map[int]int)
	maxScore := 0
	allBlocks := make(map[int]struct{})
	for b := range d.EntryHits {
		allBlocks[b] = struct{}{}
	}
	for b := range d.ExitHits {
		allBlocks[b] = struct{}{}
	}
	for b := range d.HandoffHits {
		allBlocks[b] = struct{}{}
	}
	for b := range allBlocks {
		score := dl.blockScoreLocked(did, d, b)
		if score > 0 {
			heatmap[b] = score
			if score > maxScore {
				maxScore = score
			}
		}
	}

	if maxScore < 3 {
		return DoorReport{TotalEvents: d.TotalEvents, Heatmap: heatmap}
	}

	thresh := int(math.Ceil(float64(maxScore) * 0.40))
	if thresh < 3 {
		thresh = 3
	}
	hot := make(map[int]bool)
	for b, s := range heatmap {
		if s >= thresh {
			hot[b] = true
		}
	}

	visited := make(map[int]bool)
	var doors []SuggestedDoor
	for b := range hot {
		if visited[b] {
			continue
		}
		queue := []int{b}
		visited[b] = true
		var comp []int
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			comp = append(comp, cur)
			r := (cur - 1) / aqara.GridColumns
			c := (cur - 1) % aqara.GridColumns
			for dr := -1; dr <= 1; dr++ {
				for dc := -1; dc <= 1; dc++ {
					if dr == 0 && dc == 0 {
						continue
					}
					nb := aqara.BlockID(r+dr, c+dc)
					if nb > 0 && hot[nb] && !visited[nb] {
						visited[nb] = true
						queue = append(queue, nb)
					}
				}
			}
		}
		sort.Slice(comp, func(i, j int) bool {
			if heatmap[comp[i]] != heatmap[comp[j]] {
				return heatmap[comp[i]] > heatmap[comp[j]]
			}
			return comp[i] < comp[j]
		})
		if len(comp) > 6 {
			comp = comp[:6]
		}
		sort.Ints(comp)

		var sumC, sumR float64
		var entries, exits, handoffs, totalScore int
		rooms := make(map[string]struct{})
		for _, cb := range comp {
			sumC += float64((cb-1)%aqara.GridColumns) + 0.5
			sumR += float64((cb-1)/aqara.GridColumns) + 0.5
			entries += d.EntryHits[cb]
			exits += d.ExitHits[cb]
			handoffs += d.HandoffHits[cb]
			totalScore += heatmap[cb]
			for rName := range d.ConnectedRooms[cb] {
				rooms[rName] = struct{}{}
			}
		}
		connRooms := make([]string, 0, len(rooms))
		for rName := range rooms {
			connRooms = append(connRooms, rName)
		}
		sort.Strings(connRooms)

		// Require ~8+ real walks for high confidence so 1-2 walks don't look overly certain
		conf := math.Min(0.99, float64(totalScore)/32.0)
		doors = append(doors, SuggestedDoor{
			Blocks:         comp,
			CenterCol:      round2(sumC / float64(len(comp))),
			CenterRow:      round2(sumR / float64(len(comp))),
			EntryHits:      entries,
			ExitHits:       exits,
			HandoffHits:    handoffs,
			ConnectedRooms: connRooms,
			Confidence:     round2(conf),
		})
	}

	sort.Slice(doors, func(i, j int) bool {
		si := doors[i].EntryHits + doors[i].ExitHits*2 + doors[i].HandoffHits*3
		sj := doors[j].EntryHits + doors[j].ExitHits*2 + doors[j].HandoffHits*3
		if si != sj {
			return si > sj
		}
		return doors[i].Blocks[0] < doors[j].Blocks[0]
	})

	return DoorReport{
		TotalEvents:    d.TotalEvents,
		Heatmap:        heatmap,
		SuggestedDoors: doors,
	}
}

func addHitCapped(m map[int]int, block, delta int) {
	v := m[block] + delta
	if v > doorHitCap {
		v = doorHitCap
	}
	m[block] = v
}

func decayHitMap(m map[int]int, block, steps int) {
	cur, ok := m[block]
	if !ok || cur <= 0 {
		return
	}
	cur -= steps
	if cur <= 0 {
		delete(m, block)
	} else {
		m[block] = cur
	}
}

func (dl *DoorLearner) maybeSaveLocked(now time.Time, force bool) {
	if !dl.dirty || dl.filePath == "" {
		return
	}
	if !force && !dl.lastSaveAt.IsZero() && now.Sub(dl.lastSaveAt) < doorSaveInterval {
		return
	}
	raw, err := json.MarshalIndent(dl.data, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(dl.filePath), 0o700); err != nil {
		return
	}
	tmp := dl.filePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, dl.filePath); err == nil {
		dl.dirty = false
		dl.lastSaveAt = now
	}
}

func (dl *DoorLearner) load() {
	if dl.filePath == "" {
		return
	}
	raw, err := os.ReadFile(dl.filePath)
	if err != nil {
		return
	}
	var loaded map[string]*persistedDeviceDoors
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return
	}
	for k, v := range loaded {
		if v != nil {
			dl.data[k] = v
		}
	}
}
