package tracker

import (
	"fmt"
	"math"
	"sort"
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

// TransitionEvent is a live doorway, room entry/exit, cross-room handoff, or overlap event.
type TransitionEvent struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	DID       string    `json:"did,omitempty"`
	Room      string    `json:"room,omitempty"`
	DoorName  string    `json:"door_name,omitempty"`
	Direction string    `json:"direction,omitempty"` // "entering", "leaving", "between", "canceled"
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

// ActiveOverlap describes a person currently detected simultaneously inside linked
// doorway/transition zones of two adjacent sensors.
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

// DoorZonePresence summarizes whether any target in a room is currently inside a transition zone.
type DoorZonePresence struct {
	InDoorZone     bool             `json:"in_door_zone"`
	ActiveDoor     string           `json:"active_door,omitempty"`
	Direction      string           `json:"direction,omitempty"`
	LastTransition *TransitionEvent `json:"last_transition,omitempty"`
}

// TransitionCallback receives live TransitionEvents emitted by DoorLearner.
type TransitionCallback func(ev TransitionEvent)

// SetTransitionCallback registers a listener invoked whenever a door or cross-room transition occurs.
func (dl *DoorLearner) SetTransitionCallback(cb TransitionCallback) {
	dl.mu.Lock()
	dl.onTransition = cb
	dl.mu.Unlock()
}

// SetOverlapDedup enables or disables overlap double-count suppression.
func (dl *DoorLearner) SetOverlapDedup(enabled bool) {
	dl.mu.Lock()
	dl.overlapDedup = enabled
	dl.mu.Unlock()
}

// OverlapDedupEnabled reports whether overlap double-count suppression is active.
func (dl *DoorLearner) OverlapDedupEnabled() bool {
	dl.mu.RLock()
	defer dl.mu.RUnlock()
	return dl.overlapDedup
}

// SetEntranceZones stores named Entrance/Exit zones (regionType == 2) for a room so
// transitions report human-friendly door names and can match shared doorways across sensors.
func (dl *DoorLearner) SetEntranceZones(did string, zones []aqara.Zone) {
	dl.mu.Lock()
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
	dl.doorZoneNames[did] = m
	dl.mu.Unlock()
}

func (dl *DoorLearner) doorNameForBlockLocked(did string, block int, entranceBlocks map[int]struct{}) (string, bool) {
	if names := dl.doorZoneNames[did]; len(names) > 0 {
		if name, ok := names[block]; ok {
			return name, true
		}
	}
	if _, ok := entranceBlocks[block]; ok {
		return "Entrance / Exit", true
	}
	if dl.isDoorBlockLocked(did, block, nil) {
		return "Learned Doorway", true
	}
	return "", false
}

func (dl *DoorLearner) roomLabelLocked(did string) string {
	if name := strings.TrimSpace(dl.roomNames[did]); name != "" {
		return name
	}
	return did
}

func (dl *DoorLearner) recordTransitionLocked(ev TransitionEvent) TransitionEvent {
	dl.eventSeq++
	ev.ID = fmt.Sprintf("tr-%d-%d", ev.Timestamp.UnixMilli(), dl.eventSeq)
	dl.recentTransitions = append(dl.recentTransitions, ev)
	if len(dl.recentTransitions) > transitionHistoryLimit {
		dl.recentTransitions = append([]TransitionEvent(nil), dl.recentTransitions[len(dl.recentTransitions)-transitionHistoryLimit:]...)
	}
	if ev.DID != "" {
		cp := ev
		dl.lastRoomTransition[ev.DID] = &cp
	}
	if ev.FromDID != "" {
		cp := ev
		dl.lastRoomTransition[ev.FromDID] = &cp
	}
	if ev.ToDID != "" {
		cp := ev
		dl.lastRoomTransition[ev.ToDID] = &cp
	}
	return ev
}

func (dl *DoorLearner) dispatchTransitions(events []TransitionEvent) {
	if len(events) == 0 {
		return
	}
	dl.mu.RLock()
	cb := dl.onTransition
	dl.mu.RUnlock()
	if cb == nil {
		return
	}
	for _, ev := range events {
		cb(ev)
	}
}

// RecentTransitions returns the latest doorway & cross-room transition events (newest last).
func (dl *DoorLearner) RecentTransitions(limit int) []TransitionEvent {
	dl.mu.RLock()
	defer dl.mu.RUnlock()
	if len(dl.recentTransitions) == 0 {
		return nil
	}
	start := 0
	if limit > 0 && len(dl.recentTransitions) > limit {
		start = len(dl.recentTransitions) - limit
	}
	out := make([]TransitionEvent, len(dl.recentTransitions)-start)
	copy(out, dl.recentTransitions[start:])
	return out
}

// DoorPresence returns whether a room currently has someone standing inside a transition zone
// along with the room's most recent transition event.
func (dl *DoorLearner) DoorPresence(did string, now time.Time) DoorZonePresence {
	dl.mu.RLock()
	defer dl.mu.RUnlock()
	var res DoorZonePresence
	if lt := dl.lastRoomTransition[did]; lt != nil {
		cp := *lt
		res.LastTransition = &cp
	}
	for _, tr := range dl.tracks[did] {
		if tr.inDoorZone && now.Sub(tr.lastAt) <= overlapFreshWindow {
			res.InDoorZone = true
			res.ActiveDoor = tr.doorName
			res.Direction = tr.doorDir
			break
		}
	}
	return res
}

// ActiveOverlaps returns all currently active overlapping transition zone pairs across sensors.
func (dl *DoorLearner) ActiveOverlaps(now time.Time) []ActiveOverlap {
	dl.mu.RLock()
	defer dl.mu.RUnlock()
	if len(dl.activeOverlaps) == 0 {
		return nil
	}
	out := make([]ActiveOverlap, 0, len(dl.activeOverlaps))
	for _, ov := range dl.activeOverlaps {
		// Verify both sides still have a fresh active door-zone track
		if dl.hasFreshDoorTrackLocked(ov.FromDID, now) && dl.hasFreshDoorTrackLocked(ov.ToDID, now) {
			out = append(out, *ov)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// OverlapDedupCount computes how many duplicate person counts to subtract from the hub's
// TotalPeopleCount when linked sensors simultaneously see the same person in an overlapping
// doorway/transition zone. Each device can participate in at most min(roomCount, 1) dedup per overlap.
func (dl *DoorLearner) OverlapDedupCount(now time.Time, roomPeople map[string]int) int {
	dl.mu.RLock()
	enabled := dl.overlapDedup
	dl.mu.RUnlock()
	if !enabled {
		return 0
	}
	overlaps := dl.ActiveOverlaps(now)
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

func (dl *DoorLearner) hasFreshDoorTrackLocked(did string, now time.Time) bool {
	for _, tr := range dl.tracks[did] {
		if tr.inDoorZone && now.Sub(tr.lastAt) <= overlapFreshWindow {
			return true
		}
	}
	return false
}

func (dl *DoorLearner) roomsLinkedLocked(didA, doorA, didB, doorB string) bool {
	// 1. Explicitly matching Entrance/Exit zone names (e.g. "Kitchen Door" on both sensors)
	nA := strings.ToLower(strings.TrimSpace(doorA))
	nB := strings.ToLower(strings.TrimSpace(doorB))
	if nA != "" && nB != "" && nA == nB && nA != "entrance / exit" && nA != "learned doorway" {
		return true
	}
	// 2. Previously learned portal connection in either direction
	nameA := dl.roomLabelLocked(didA)
	nameB := dl.roomLabelLocked(didB)
	if dA := dl.data[didA]; dA != nil {
		for _, rooms := range dA.ConnectedRooms {
			if rooms[nameB] > 0 {
				return true
			}
		}
	}
	if dB := dl.data[didB]; dB != nil {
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

// evaluateOverlapsLocked detects simultaneous doorway occupancy across linked/overlapping rooms
// and resolves ended overlaps into cross-room transitions.
func (dl *DoorLearner) evaluateOverlapsLocked(now time.Time) []TransitionEvent {
	type doorCand struct {
		did   string
		room  string
		track *activeTrack
	}
	var cands []doorCand
	for did, tmap := range dl.tracks {
		for _, tr := range tmap {
			if tr.inDoorZone && now.Sub(tr.lastAt) <= overlapFreshWindow {
				cands = append(cands, doorCand{did: did, room: dl.roomLabelLocked(did), track: tr})
				break
			}
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].did < cands[j].did })

	var emitted []TransitionEvent
	stillActive := make(map[string]bool)

	for i := 0; i < len(cands); i++ {
		for j := i + 1; j < len(cands); j++ {
			a, b := cands[i], cands[j]
			key := overlapPairKey(a.did, b.did)

			linked := dl.roomsLinkedLocked(a.did, a.track.doorName, b.did, b.track.doorName)
			// Also link automatically if one track was walking out of its room while the other
			// just spawned in the adjacent room's doorway within overlapNewTrackMaxAge.
			aLeavingBEntering := a.track.doorDir == "leaving" && now.Sub(b.track.firstAt) <= overlapNewTrackMaxAge && b.track.maxTravel < 1.5
			bLeavingAEntering := b.track.doorDir == "leaving" && now.Sub(a.track.firstAt) <= overlapNewTrackMaxAge && a.track.maxTravel < 1.5

			if !linked && !aLeavingBEntering && !bLeavingAEntering {
				continue
			}
			stillActive[key] = true

			if _, exists := dl.activeOverlaps[key]; !exists {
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
				dl.activeOverlaps[key] = ov

				// Reinforce portal connection between both doorway blocks
				dl.linkBlocksLocked(from.did, from.track.lastBlock, to.did, to.track.lastBlock)

				emitted = append(emitted, dl.recordTransitionLocked(TransitionEvent{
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

	// Resolve any active overlaps where one or both sides cleared
	for key, ov := range dl.activeOverlaps {
		if stillActive[key] {
			continue
		}
		delete(dl.activeOverlaps, key)
		fromHasTrack := dl.hasFreshRoomTrackLocked(ov.FromDID, now)
		toHasTrack := dl.hasFreshRoomTrackLocked(ov.ToDID, now)
		durMS := now.Sub(ov.StartedAt).Milliseconds()
		if durMS < 0 {
			durMS = 0
		}

		// Determine actual winner room if person committed to one side
		fromDID, fromRoom, fromDoor := ov.FromDID, ov.FromRoom, ov.FromDoor
		toDID, toRoom, toDoor := ov.ToDID, ov.ToRoom, ov.ToDoor
		if fromHasTrack && !toHasTrack {
			// Reversed direction: person walked back into FromRoom
			fromDID, toDID = toDID, fromDID
			fromRoom, toRoom = toRoom, fromRoom
			fromDoor, toDoor = toDoor, fromDoor
		}

		emitted = append(emitted, dl.recordTransitionLocked(TransitionEvent{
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

		// Emit a definitive room_transition if person committed to one side
		if toHasTrack != fromHasTrack {
			emitted = append(emitted, dl.recordTransitionLocked(TransitionEvent{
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

func (dl *DoorLearner) hasFreshRoomTrackLocked(did string, now time.Time) bool {
	for _, tr := range dl.tracks[did] {
		if now.Sub(tr.lastAt) <= overlapFreshWindow {
			return true
		}
	}
	return false
}

func (dl *DoorLearner) linkBlocksLocked(didA string, blockA int, didB string, blockB int) {
	if blockA <= 0 || blockB <= 0 {
		return
	}
	nameA := dl.roomLabelLocked(didA)
	nameB := dl.roomLabelLocked(didB)

	dA := dl.ensureLocked(didA)
	addHitCapped(dA.HandoffHits, blockA, 1)
	if dA.ConnectedRooms[blockA] == nil {
		dA.ConnectedRooms[blockA] = make(map[string]int)
	}
	dA.ConnectedRooms[blockA][nameB]++

	dB := dl.ensureLocked(didB)
	addHitCapped(dB.HandoffHits, blockB, 1)
	if dB.ConnectedRooms[blockB] == nil {
		dB.ConnectedRooms[blockB] = make(map[string]int)
	}
	dB.ConnectedRooms[blockB][nameA]++
	dl.dirty = true
}

func (dl *DoorLearner) updateTrackDoorStateLocked(
	did string,
	targetID int,
	tr *activeTrack,
	block int,
	now time.Time,
	isNewTrack bool,
	entranceBlocks map[int]struct{},
) []TransitionEvent {
	var emitted []TransitionEvent
	doorName, inDoor := dl.doorNameForBlockLocked(did, block, entranceBlocks)
	room := dl.roomLabelLocked(did)

	if isNewTrack {
		if inDoor {
			tr.inDoorZone = true
			tr.doorName = doorName
			tr.doorDir = "entering"
			tr.enteredViaDoor = true
			tr.inDoorSince = now
			emitted = append(emitted, dl.recordTransitionLocked(TransitionEvent{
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
		// Stepped into a doorway transition zone
		dir := "leaving"
		if tr.maxTravel < 1.0 && now.Sub(tr.firstAt) < 1500*time.Millisecond {
			dir = "entering"
			tr.enteredViaDoor = true
		}
		tr.inDoorZone = true
		tr.doorName = doorName
		tr.doorDir = dir
		tr.inDoorSince = now
		emitted = append(emitted, dl.recordTransitionLocked(TransitionEvent{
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
		// Stepped out of the doorway transition zone back into the room
		prevDoor := tr.doorName
		prevDir := tr.doorDir
		tr.inDoorZone = false
		tr.doorName = ""
		tr.doorDir = ""

		exitDir := "entering"
		if prevDir == "leaving" {
			exitDir = "canceled"
		}
		emitted = append(emitted, dl.recordTransitionLocked(TransitionEvent{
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
			emitted = append(emitted, dl.recordTransitionLocked(TransitionEvent{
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

	// If a track born in/near a doorway walked >= 1.2 blocks inward while still grazing the doorway, emit entered once.
	if tr.enteredViaDoor && !tr.emittedEntry && math.Hypot(tr.lastCol-tr.firstCol, tr.lastRow-tr.firstRow) >= 1.2 {
		tr.emittedEntry = true
		dn := tr.doorName
		if dn == "" {
			dn, _ = dl.doorNameForBlockLocked(did, tr.firstBlock, entranceBlocks)
		}
		emitted = append(emitted, dl.recordTransitionLocked(TransitionEvent{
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
