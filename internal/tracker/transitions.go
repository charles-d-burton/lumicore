package tracker

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

const (
	TransitionDoorZoneEntered = "door_zone_entered"
	TransitionDoorZoneExited  = "door_zone_exited"
	TransitionRoomEntered     = "entered"
	TransitionRoomExited      = "exited"
	TransitionRoomHandoff     = "room_transition"
	TransitionOverlapStarted  = "overlap_started"
	TransitionOverlapEnded    = "overlap_ended"

	overlapFreshWindow     = 3500 * time.Millisecond
	overlapNewTrackMaxAge  = 4500 * time.Millisecond
	transitionHistoryLimit = 30
)

// TransitionEvent describes a live doorway, room entry/exit, handoff, or overlap event.
type TransitionEvent struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	DID       string    `json:"did,omitempty"`
	Room      string    `json:"room,omitempty"`
	DoorName  string    `json:"door_name,omitempty"`
	Direction string    `json:"direction,omitempty"`
	Block     int       `json:"block,omitempty"`
	FromDID   string    `json:"from_did,omitempty"`
	FromRoom  string    `json:"from_room,omitempty"`
	FromDoor  string    `json:"from_door,omitempty"`
	ToDID     string    `json:"to_did,omitempty"`
	ToRoom    string    `json:"to_room,omitempty"`
	ToDoor    string    `json:"to_door,omitempty"`
	HandoffMS int64     `json:"handoff_ms,omitempty"`
	Overlap   bool      `json:"overlap,omitempty"`
	TrackID   int       `json:"track_id,omitempty"`
}

// ActiveOverlap describes simultaneous doorway occupancy across two linked sensors.
type ActiveOverlap struct {
	Key       string    `json:"key"`
	FromDID   string    `json:"from_did"`
	FromRoom  string    `json:"from_room"`
	FromDoor  string    `json:"from_door,omitempty"`
	ToDID     string    `json:"to_did"`
	ToRoom    string    `json:"to_room"`
	ToDoor    string    `json:"to_door,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// DoorZonePresence summarizes active doorway presence and the last transition for a room.
type DoorZonePresence struct {
	InDoorZone     bool             `json:"in_door_zone"`
	ActiveDoor     string           `json:"active_door,omitempty"`
	Direction      string           `json:"direction,omitempty"`
	LastTransition *TransitionEvent `json:"last_transition,omitempty"`
}

// TransitionCallback receives live TransitionEvents emitted by DoorLearner.
type TransitionCallback func(ev TransitionEvent)

// SetTransitionCallback registers a listener for door and cross-room transitions.
func (dl *DoorLearner) SetTransitionCallback(cb TransitionCallback) {
	if cb == nil {
		dl.onTransition.Store(nil)
		return
	}
	dl.onTransition.Store(&cb)
}

// SetOverlapDedup enables or disables overlap double-count suppression.
func (dl *DoorLearner) SetOverlapDedup(enabled bool) {
	dl.store.Do(func(st *doorState) bool {
		if st.overlapDedup == enabled {
			return false
		}
		st.overlapDedup = enabled
		return true
	})
}

// OverlapDedupEnabled reports whether overlap double-count suppression is active.
func (dl *DoorLearner) OverlapDedupEnabled() bool {
	return dl.store.Snapshot().overlapDedup
}

// SetEntranceZones stores named Entrance/Exit zones for did.
func (dl *DoorLearner) SetEntranceZones(did string, zones []aqara.Zone) {
	zonesCopy := slices.Clone(zones)
	dl.store.Do(func(st *doorState) bool {
		st.setEntranceZones(did, zonesCopy)
		st.recomputeZoneInterior(did)
		st.markDirtyDevice(did)
		return true
	})
}

func (st *doorState) setEntranceZones(did string, zones []aqara.Zone) {
	m := make(map[int]string)
	for _, z := range zones {
		if z.RegionType != aqara.RegionEntrance {
			continue
		}
		name := strings.TrimSpace(z.Name)
		if name == "" {
			name = "Entrance / Exit"
		}
		for _, b := range z.BlockList {
			m[b] = name
		}
	}
	st.doorZoneNames[did] = m
}

func (st *doorState) doorNameForBlock(did string, block int, entranceBlocks map[int]struct{}) (string, bool) {
	if names := st.doorZoneNames[did]; len(names) > 0 {
		if name, ok := names[block]; ok {
			return name, true
		}
	}
	if _, ok := entranceBlocks[block]; ok {
		return "Entrance / Exit", true
	}
	if st.isDoorBlock(did, block, nil) {
		return "Learned Doorway", true
	}
	return "", false
}

func (st *doorState) roomLabel(did string) string {
	if name := strings.TrimSpace(st.roomNames[did]); name != "" {
		return name
	}
	return did
}

func (st *doorState) recordTransition(ev TransitionEvent) TransitionEvent {
	st.eventSeq++
	ev.ID = fmt.Sprintf("tr-%d-%d", ev.Timestamp.UnixMilli(), st.eventSeq)
	st.recentTransitions = append(st.recentTransitions, ev)
	if len(st.recentTransitions) > transitionHistoryLimit {
		st.recentTransitions = slices.Clone(st.recentTransitions[len(st.recentTransitions)-transitionHistoryLimit:])
	}
	if ev.DID != "" {
		cp := ev
		st.lastRoomTransition[ev.DID] = &cp
		st.markDirtyPresence(ev.DID)
	}
	if ev.FromDID != "" {
		cp := ev
		st.lastRoomTransition[ev.FromDID] = &cp
		st.markDirtyPresence(ev.FromDID)
	}
	if ev.ToDID != "" {
		cp := ev
		st.lastRoomTransition[ev.ToDID] = &cp
		st.markDirtyPresence(ev.ToDID)
	}
	return ev
}

func (dl *DoorLearner) dispatchTransitions(events []TransitionEvent) {
	if len(events) == 0 {
		return
	}
	ptr := dl.onTransition.Load()
	if ptr == nil || *ptr == nil {
		return
	}
	cb := *ptr
	for _, ev := range events {
		cb(ev)
	}
}

// RecentTransitions returns the latest doorway and cross-room transition events.
func (dl *DoorLearner) RecentTransitions(limit int) []TransitionEvent {
	recent := dl.store.Snapshot().recentTransitions
	if len(recent) == 0 {
		return nil
	}
	start := 0
	if limit > 0 && len(recent) > limit {
		start = len(recent) - limit
	}
	return slices.Clone(recent[start:])
}

// DoorPresence returns active transition-zone presence and the last transition for did.
func (dl *DoorLearner) DoorPresence(did string, now time.Time) DoorZonePresence {
	snap := dl.store.Snapshot()
	ds, ok := snap.devices[did]
	if !ok {
		return DoorZonePresence{}
	}
	var res DoorZonePresence
	if ds.lastTransition != nil {
		cp := *ds.lastTransition
		res.LastTransition = &cp
	}
	if ds.activeDoor != nil && now.Sub(ds.activeDoor.lastAt) <= overlapFreshWindow {
		res.InDoorZone = true
		res.ActiveDoor = ds.activeDoor.doorName
		res.Direction = ds.activeDoor.doorDir
	}
	return res
}

// ActiveOverlaps returns currently active overlapping doorway pairs across sensors.
func (dl *DoorLearner) ActiveOverlaps(now time.Time) []ActiveOverlap {
	return activeOverlapsFromSnap(dl.store.Snapshot(), now)
}

func activeOverlapsFromSnap(snap doorSnapshot, now time.Time) []ActiveOverlap {
	if len(snap.activeOverlaps) == 0 {
		return nil
	}
	var out []ActiveOverlap
	for _, ov := range snap.activeOverlaps {
		from := snap.devices[ov.FromDID].activeDoor
		to := snap.devices[ov.ToDID].activeDoor
		if from != nil && now.Sub(from.lastAt) <= overlapFreshWindow &&
			to != nil && now.Sub(to.lastAt) <= overlapFreshWindow {
			out = append(out, ov)
		}
	}
	return out
}

// OverlapDedupCount computes duplicate person counts to subtract across overlapping doorways.
func (dl *DoorLearner) OverlapDedupCount(now time.Time, roomPeople map[string]int) int {
	snap := dl.store.Snapshot()
	if !snap.overlapDedup {
		return 0
	}
	overlaps := activeOverlapsFromSnap(snap, now)
	if len(overlaps) == 0 {
		return 0
	}
	used := make(map[string]int)
	dedup := 0
	for _, ov := range overlaps {
		cA := roomPeople[ov.FromDID] - used[ov.FromDID]
		cB := roomPeople[ov.ToDID] - used[ov.ToDID]
		if cA >= 1 && cB >= 1 {
			dedup++
			used[ov.FromDID]++
			used[ov.ToDID]++
		}
	}
	return dedup
}

func (st *doorState) roomsLinked(didA, doorA, didB, doorB string) bool {
	nA := strings.ToLower(strings.TrimSpace(doorA))
	nB := strings.ToLower(strings.TrimSpace(doorB))
	if nA != "" && nB != "" && nA == nB && nA != "entrance / exit" && nA != "learned doorway" {
		return true
	}
	nameA := st.roomLabel(didA)
	nameB := st.roomLabel(didB)
	if dA := st.data[didA]; dA != nil {
		for _, rooms := range dA.ConnectedRooms {
			if rooms[nameB] > 0 {
				return true
			}
		}
	}
	if dB := st.data[didB]; dB != nil {
		for _, rooms := range dB.ConnectedRooms {
			if rooms[nameA] > 0 {
				return true
			}
		}
	}
	return false
}

func overlapPairKey(a, b string) string {
	if a < b {
		return a + "|" + b
	}
	return b + "|" + a
}

func (st *doorState) evaluateOverlaps(now time.Time) []TransitionEvent {
	type doorCand struct {
		did   string
		room  string
		track *activeTrack
	}
	var cands []doorCand
	for did, tmap := range st.tracks {
		for _, tr := range tmap {
			if tr.inDoorZone && now.Sub(tr.lastAt) <= overlapFreshWindow {
				cands = append(cands, doorCand{did: did, room: st.roomLabel(did), track: tr})
				break
			}
		}
	}
	slices.SortFunc(cands, func(a, b doorCand) int { return cmp.Compare(a.did, b.did) })

	var emitted []TransitionEvent
	stillActive := make(map[string]bool)

	for i := range cands {
		for j := i + 1; j < len(cands); j++ {
			a, b := cands[i], cands[j]
			key := overlapPairKey(a.did, b.did)

			linked := st.roomsLinked(a.did, a.track.doorName, b.did, b.track.doorName)
			aLeavingBEntering := a.track.doorDir == "leaving" && now.Sub(b.track.firstAt) <= overlapNewTrackMaxAge && b.track.maxTravel < 1.5
			bLeavingAEntering := b.track.doorDir == "leaving" && now.Sub(a.track.firstAt) <= overlapNewTrackMaxAge && a.track.maxTravel < 1.5

			if !linked && !aLeavingBEntering && !bLeavingAEntering {
				continue
			}
			stillActive[key] = true

			if _, exists := st.activeOverlaps[key]; !exists {
				from, to := a, b
				if bLeavingAEntering || (b.track.firstAt.Before(a.track.firstAt) && !aLeavingBEntering) {
					from, to = b, a
				}
				ov := &ActiveOverlap{
					Key:       key,
					FromDID:   from.did,
					FromRoom:  from.room,
					FromDoor:  from.track.doorName,
					ToDID:     to.did,
					ToRoom:    to.room,
					ToDoor:    to.track.doorName,
					StartedAt: now,
				}
				st.activeOverlaps[key] = ov
				st.linkBlocks(from.did, from.track.lastBlock, to.did, to.track.lastBlock)

				emitted = append(emitted, st.recordTransition(TransitionEvent{
					Type:      TransitionOverlapStarted,
					Timestamp: now,
					Direction: "between",
					FromDID:   ov.FromDID,
					FromRoom:  ov.FromRoom,
					FromDoor:  ov.FromDoor,
					ToDID:     ov.ToDID,
					ToRoom:    ov.ToRoom,
					ToDoor:    ov.ToDoor,
					Overlap:   true,
				}))
			}
		}
	}

	for key, ov := range st.activeOverlaps {
		if stillActive[key] {
			continue
		}
		delete(st.activeOverlaps, key)
		fromHasTrack := st.hasFreshRoomTrack(ov.FromDID, now)
		toHasTrack := st.hasFreshRoomTrack(ov.ToDID, now)
		durMS := max(now.Sub(ov.StartedAt).Milliseconds(), 0)

		fromDID, fromRoom, fromDoor := ov.FromDID, ov.FromRoom, ov.FromDoor
		toDID, toRoom, toDoor := ov.ToDID, ov.ToRoom, ov.ToDoor
		if fromHasTrack && !toHasTrack {
			fromDID, toDID = toDID, fromDID
			fromRoom, toRoom = toRoom, fromRoom
			fromDoor, toDoor = toDoor, fromDoor
		}

		emitted = append(emitted, st.recordTransition(TransitionEvent{
			Type:      TransitionOverlapEnded,
			Timestamp: now,
			Direction: "between",
			FromDID:   fromDID,
			FromRoom:  fromRoom,
			FromDoor:  fromDoor,
			ToDID:     toDID,
			ToRoom:    toRoom,
			ToDoor:    toDoor,
			HandoffMS: durMS,
			Overlap:   true,
		}))

		if toHasTrack != fromHasTrack {
			emitted = append(emitted, st.recordTransition(TransitionEvent{
				Type:      TransitionRoomHandoff,
				Timestamp: now,
				Direction: "between",
				FromDID:   fromDID,
				FromRoom:  fromRoom,
				FromDoor:  fromDoor,
				ToDID:     toDID,
				ToRoom:    toRoom,
				ToDoor:    toDoor,
				HandoffMS: durMS,
				Overlap:   true,
			}))
		}
	}

	return emitted
}

func (st *doorState) hasFreshRoomTrack(did string, now time.Time) bool {
	for _, tr := range st.tracks[did] {
		if now.Sub(tr.lastAt) <= overlapFreshWindow {
			return true
		}
	}
	return false
}

func (st *doorState) linkBlocks(didA string, blockA int, didB string, blockB int) {
	if blockA <= 0 || blockB <= 0 {
		return
	}
	nameA := st.roomLabel(didA)
	nameB := st.roomLabel(didB)

	dA := st.ensure(didA)
	if !st.isDoorCandidateDisqualified(didA, dA, blockA, nil) {
		addHitCapped(dA.HandoffHits, blockA, 1)
		if dA.ConnectedRooms[blockA] == nil {
			dA.ConnectedRooms[blockA] = make(map[string]int)
		}
		dA.ConnectedRooms[blockA][nameB]++
		st.dirty = true
		st.markDirtyDevice(didA)
	}

	dB := st.ensure(didB)
	if !st.isDoorCandidateDisqualified(didB, dB, blockB, nil) {
		addHitCapped(dB.HandoffHits, blockB, 1)
		if dB.ConnectedRooms[blockB] == nil {
			dB.ConnectedRooms[blockB] = make(map[string]int)
		}
		dB.ConnectedRooms[blockB][nameA]++
		st.dirty = true
		st.markDirtyDevice(didB)
	}
}

func (st *doorState) updateTrackDoorState(
	did string,
	targetID int,
	tr *activeTrack,
	block int,
	now time.Time,
	isNewTrack bool,
	entranceBlocks map[int]struct{},
) []TransitionEvent {
	var emitted []TransitionEvent
	doorName, inDoor := st.doorNameForBlock(did, block, entranceBlocks)
	room := st.roomLabel(did)

	if isNewTrack {
		if inDoor {
			tr.inDoorZone = true
			tr.doorName = doorName
			tr.doorDir = "entering"
			tr.enteredViaDoor = true
			tr.inDoorSince = now
			emitted = append(emitted, st.recordTransition(TransitionEvent{
				Type:      TransitionDoorZoneEntered,
				Timestamp: now,
				DID:       did,
				Room:      room,
				DoorName:  doorName,
				Direction: "entering",
				Block:     block,
				TrackID:   targetID,
			}))
		}
		return emitted
	}

	if inDoor && !tr.inDoorZone {
		dir := "leaving"
		if tr.maxTravel < 1.0 && now.Sub(tr.firstAt) < 1500*time.Millisecond {
			dir = "entering"
			tr.enteredViaDoor = true
		}
		tr.inDoorZone = true
		tr.doorName = doorName
		tr.doorDir = dir
		tr.inDoorSince = now
		emitted = append(emitted, st.recordTransition(TransitionEvent{
			Type:      TransitionDoorZoneEntered,
			Timestamp: now,
			DID:       did,
			Room:      room,
			DoorName:  doorName,
			Direction: dir,
			Block:     block,
			TrackID:   targetID,
		}))
	} else if inDoor && tr.inDoorZone {
		if doorName != "" {
			tr.doorName = doorName
		}
	} else if !inDoor && tr.inDoorZone {
		prevDoor := tr.doorName
		prevDir := tr.doorDir
		tr.inDoorZone = false
		tr.doorName = ""
		tr.doorDir = ""

		exitDir := "entering"
		if prevDir == "leaving" {
			exitDir = "canceled"
		}
		emitted = append(emitted, st.recordTransition(TransitionEvent{
			Type:      TransitionDoorZoneExited,
			Timestamp: now,
			DID:       did,
			Room:      room,
			DoorName:  prevDoor,
			Direction: exitDir,
			Block:     block,
			TrackID:   targetID,
		}))

		if tr.enteredViaDoor && !tr.emittedEntry {
			tr.emittedEntry = true
			emitted = append(emitted, st.recordTransition(TransitionEvent{
				Type:      TransitionRoomEntered,
				Timestamp: now,
				DID:       did,
				Room:      room,
				DoorName:  prevDoor,
				Direction: "entering",
				Block:     tr.firstBlock,
				TrackID:   targetID,
			}))
		}
	}

	// Emit entered once if a doorway-born track walks >= 1.2 blocks inward while still grazing the doorway.
	if tr.enteredViaDoor && !tr.emittedEntry && math.Hypot(tr.lastCol-tr.firstCol, tr.lastRow-tr.firstRow) >= 1.2 {
		tr.emittedEntry = true
		dn := tr.doorName
		if dn == "" {
			dn, _ = st.doorNameForBlock(did, tr.firstBlock, entranceBlocks)
		}
		emitted = append(emitted, st.recordTransition(TransitionEvent{
			Type:      TransitionRoomEntered,
			Timestamp: now,
			DID:       did,
			Room:      room,
			DoorName:  dn,
			Direction: "entering",
			Block:     tr.firstBlock,
			TrackID:   targetID,
		}))
	}

	return emitted
}
