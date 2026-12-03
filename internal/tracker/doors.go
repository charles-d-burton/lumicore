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
	doorMinLifetime     = 2 * time.Second
	doorMinTravelBlocks = 1.8
	doorTrackTimeout    = 2500 * time.Millisecond
	doorHandoffWindow   = 8 * time.Second
	doorSaveInterval    = 15 * time.Second
)

// SuggestedDoor is a clustered doorway patch learned from track births, deaths, and cross-room handoffs.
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

type activeTrack struct {
	firstCol   float64
	firstRow   float64
	firstBlock int
	firstAt    time.Time
	lastCol    float64
	lastRow    float64
	lastBlock  int
	lastAt     time.Time
	maxTravel  float64
}

type recentExit struct {
	did   string
	name  string
	block int
	at    time.Time
}

type persistedDeviceDoors struct {
	EntryHits      map[int]int            `json:"entry_hits,omitempty"`
	ExitHits       map[int]int            `json:"exit_hits,omitempty"`
	HandoffHits    map[int]int            `json:"handoff_hits,omitempty"`
	ConnectedRooms map[int]map[string]int `json:"connected_rooms,omitempty"` // block -> other room name -> count
	TotalEvents    int                    `json:"total_events"`
}

// DoorLearner observes FP2 radar track births, deaths, and cross-room handoffs over time
// to automatically discover doorway locations on the 16x20 grid.
type DoorLearner struct {
	mu          sync.RWMutex
	filePath    string
	roomNames   map[string]string                // did -> display name
	tracks      map[string]map[int]*activeTrack  // did -> targetID -> track
	recentExits []recentExit
	data        map[string]*persistedDeviceDoors // did -> persisted stats
	dirty       bool
	lastSaveAt  time.Time
}

// NewDoorLearner creates a DoorLearner backed by filePath (empty disables disk persistence).
func NewDoorLearner(filePath string) *DoorLearner {
	dl := &DoorLearner{
		filePath:  filePath,
		roomNames: make(map[string]string),
		tracks:    make(map[string]map[int]*activeTrack),
		data:      make(map[string]*persistedDeviceDoors),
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

func (dl *DoorLearner) ensureLocked(did string) *persistedDeviceDoors {
	d, ok := dl.data[did]
	if !ok {
		d = &persistedDeviceDoors{
			EntryHits:      make(map[int]int),
			ExitHits:       make(map[int]int),
			HandoffHits:    make(map[int]int),
			ConnectedRooms: make(map[int]map[string]int),
		}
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
	if d.ConnectedRooms == nil {
		d.ConnectedRooms = make(map[int]map[string]int)
	}
	return d
}

// ObserveFrame ingests valid (non-interference, non-ignored) person targets for one device.
// Returns exitedAtDoor=true if a walking track just exited at a confirmed/learned doorway.
func (dl *DoorLearner) ObserveFrame(did string, now time.Time, targets []aqara.RawTarget, entranceBlocks map[int]struct{}) (exitedAtDoor bool) {
	dl.mu.Lock()
	defer dl.mu.Unlock()

	tmap := dl.tracks[did]
	if tmap == nil {
		tmap = make(map[int]*activeTrack)
		dl.tracks[did] = tmap
	}

	seen := make(map[int]bool, len(targets))
	for _, tgt := range targets {
		b := aqara.BlockAt(tgt.Col, tgt.Row)
		if b == 0 {
			continue
		}
		seen[tgt.ID] = true
		if tr, exists := tmap[tgt.ID]; exists {
			tr.lastCol = tgt.Col
			tr.lastRow = tgt.Row
			tr.lastBlock = b
			tr.lastAt = now
			dist := math.Hypot(tgt.Col-tr.firstCol, tgt.Row-tr.firstRow)
			if dist > tr.maxTravel {
				tr.maxTravel = dist
			}
		} else {
			tmap[tgt.ID] = &activeTrack{
				firstCol:   tgt.Col,
				firstRow:   tgt.Row,
				firstBlock: b,
				firstAt:    now,
				lastCol:    tgt.Col,
				lastRow:    tgt.Row,
				lastBlock:  b,
				lastAt:     now,
			}
			dl.matchCrossRoomEntryLocked(did, b, now)
		}
	}

	// Finalize tracks that haven't appeared for doorTrackTimeout
	for id, tr := range tmap {
		if seen[id] {
			continue
		}
		if now.Sub(tr.lastAt) >= doorTrackTimeout {
			if dl.finalizeTrackLocked(did, tr, now, entranceBlocks) {
				exitedAtDoor = true
			}
			delete(tmap, id)
		}
	}

	dl.pruneRecentExitsLocked(now)
	dl.maybeSaveLocked(now, false)
	return exitedAtDoor
}

// FlushDevice finalizes all active tracks for did (e.g. when local room occupancy clears).
func (dl *DoorLearner) FlushDevice(did string, now time.Time, entranceBlocks map[int]struct{}) {
	dl.mu.Lock()
	defer dl.mu.Unlock()
	tmap := dl.tracks[did]
	for id, tr := range tmap {
		dl.finalizeTrackLocked(did, tr, now, entranceBlocks)
		delete(tmap, id)
	}
	dl.pruneRecentExitsLocked(now)
	dl.maybeSaveLocked(now, true)
}

func (dl *DoorLearner) finalizeTrackLocked(did string, tr *activeTrack, now time.Time, entranceBlocks map[int]struct{}) bool {
	lifetime := tr.lastAt.Sub(tr.firstAt)
	if lifetime < doorMinLifetime || tr.maxTravel < doorMinTravelBlocks {
		return false
	}
	d := dl.ensureLocked(did)
	d.EntryHits[tr.firstBlock]++
	d.ExitHits[tr.lastBlock]++
	d.TotalEvents++
	dl.dirty = true

	name := dl.roomNames[did]
	if name == "" {
		name = did
	}
	dl.recentExits = append(dl.recentExits, recentExit{
		did:   did,
		name:  name,
		block: tr.lastBlock,
		at:    now,
	})

	return dl.isDoorBlockLocked(did, tr.lastBlock, entranceBlocks)
}

func (dl *DoorLearner) matchCrossRoomEntryLocked(entryDID string, entryBlock int, now time.Time) {
	dl.pruneRecentExitsLocked(now)
	entryName := dl.roomNames[entryDID]
	if entryName == "" {
		entryName = entryDID
	}
	for i := len(dl.recentExits) - 1; i >= 0; i-- {
		ex := dl.recentExits[i]
		if ex.did == entryDID {
			continue
		}
		// Cross-room handoff: track exited room ex.did and entered room entryDID within doorHandoffWindow!
		dIn := dl.ensureLocked(entryDID)
		dIn.HandoffHits[entryBlock] += 2
		if dIn.ConnectedRooms[entryBlock] == nil {
			dIn.ConnectedRooms[entryBlock] = make(map[string]int)
		}
		dIn.ConnectedRooms[entryBlock][ex.name]++

		dOut := dl.ensureLocked(ex.did)
		dOut.HandoffHits[ex.block] += 2
		if dOut.ConnectedRooms[ex.block] == nil {
			dOut.ConnectedRooms[ex.block] = make(map[string]int)
		}
		dOut.ConnectedRooms[ex.block][entryName]++

		dl.dirty = true
		// Consume matched exit so it doesn't double-match
		dl.recentExits = append(dl.recentExits[:i], dl.recentExits[i+1:]...)
		return
	}
}

func (dl *DoorLearner) pruneRecentExitsLocked(now time.Time) {
	kept := dl.recentExits[:0]
	for _, ex := range dl.recentExits {
		if now.Sub(ex.at) <= doorHandoffWindow {
			kept = append(kept, ex)
		}
	}
	dl.recentExits = kept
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
			score := d.EntryHits[nb] + d.ExitHits[nb] + d.HandoffHits[nb]*2
			if score >= 4 {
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
		score := d.EntryHits[b] + d.ExitHits[b] + d.HandoffHits[b]*2
		if score > 0 {
			heatmap[b] = score
			if score > maxScore {
				maxScore = score
			}
		}
	}

	if maxScore < 2 {
		return DoorReport{TotalEvents: d.TotalEvents, Heatmap: heatmap}
	}

	// Select hotspot blocks (>= 2 hits and >= 35% of maxScore) and cluster 8-connected neighbors
	thresh := int(math.Ceil(float64(maxScore) * 0.35))
	if thresh < 2 {
		thresh = 2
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
		// Keep top 9 highest-scoring blocks if a cluster grows wide
		sort.Slice(comp, func(i, j int) bool {
			if heatmap[comp[i]] != heatmap[comp[j]] {
				return heatmap[comp[i]] > heatmap[comp[j]]
			}
			return comp[i] < comp[j]
		})
		if len(comp) > 9 {
			comp = comp[:9]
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

		conf := math.Min(0.99, float64(totalScore)/12.0)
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
		si := doors[i].EntryHits + doors[i].ExitHits + doors[i].HandoffHits*2
		sj := doors[j].EntryHits + doors[j].ExitHits + doors[j].HandoffHits*2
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
