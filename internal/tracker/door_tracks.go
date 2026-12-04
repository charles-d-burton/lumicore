package tracker

import (
	"maps"
	"math"
	"slices"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

// ObserveFrame ingests valid person targets and reports whether a track exited at a doorway.
func (dl *DoorLearner) ObserveFrame(did string, now time.Time, targets []aqara.RawTarget, entranceBlocks map[int]struct{}) (exitedAtDoor bool) {
	targetsCopy := slices.Clone(targets)
	entCopy := maps.Clone(entranceBlocks)
	var emitted []TransitionEvent
	dl.store.Do(func(st *doorState) bool {
		exitedAtDoor, emitted = st.observeFrame(did, now, targetsCopy, entCopy)
		return true
	})
	dl.dispatchTransitions(emitted)
	return exitedAtDoor
}

// FlushDevice finalizes all active tracks for did when room occupancy clears.
func (dl *DoorLearner) FlushDevice(did string, now time.Time, entranceBlocks map[int]struct{}) {
	entCopy := maps.Clone(entranceBlocks)
	var emitted []TransitionEvent
	dl.store.Do(func(st *doorState) bool {
		tmap := st.tracks[did]
		for id, tr := range tmap {
			if _, ev := st.finalizeTrack(did, id, tr, entCopy); ev != nil {
				emitted = append(emitted, *ev)
			}
			delete(tmap, id)
		}
		delete(st.streamStartAt, did)
		st.markDirtyDevice(did)
		emitted = append(emitted, st.evaluateOverlaps(now)...)
		st.pruneRecentExits(now)
		st.maybeSave(now, true)
		return true
	})
	dl.dispatchTransitions(emitted)
}

// Tick expires stale tracks and resolves ended overlapping transitions.
func (dl *DoorLearner) Tick(now time.Time) {
	var emitted []TransitionEvent
	dl.store.Do(func(st *doorState) bool {
		changed := false
		for did, tmap := range st.tracks {
			for id, tr := range tmap {
				if now.Sub(tr.lastAt) >= doorTrackTimeout {
					if _, ev := st.finalizeTrack(did, id, tr, nil); ev != nil {
						emitted = append(emitted, *ev)
					}
					delete(tmap, id)
					st.markDirtyDevice(did)
					changed = true
				}
			}
		}
		if ov := st.evaluateOverlaps(now); len(ov) > 0 {
			emitted = append(emitted, ov...)
			changed = true
		}
		st.pruneRecentExits(now)
		st.maybeSave(now, false)
		return changed
	})
	dl.dispatchTransitions(emitted)
}

func (st *doorState) observeFrame(did string, now time.Time, targets []aqara.RawTarget, entranceBlocks map[int]struct{}) (bool, []TransitionEvent) {
	var emitted []TransitionEvent
	exitedAtDoor := false

	tmap := st.tracks[did]
	if tmap == nil {
		tmap = make(map[int]*activeTrack)
		st.tracks[did] = tmap
	}
	d := st.ensure(did)
	st.markDirtyDevice(did)

	streamStart := st.streamStartAt[did]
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
					if now.Sub(tr.anchorAt) >= doorStationaryMinDuration {
						prev := d.DwellSeconds[b]
						cur := math.Min(doorDwellCapSec, prev+dt)
						d.DwellSeconds[b] = cur
						if cur >= doorMaxDwellSec {
							prevBucket := int(math.Max(0, prev-doorMaxDwellSec) / doorDwellDecayStepSec)
							newBucket := int((cur - doorMaxDwellSec) / doorDwellDecayStepSec)
							if prev < doorMaxDwellSec {
								newBucket++
							}
							if newBucket > prevBucket {
								steps := newBucket - prevBucket
								decayHitMap(d.EntryHits, b, steps)
								decayHitMap(d.ExitHits, b, steps)
								decayHitMap(d.HandoffHits, b, steps)
							}
						}
						st.dirty = true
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
			cut := 0
			for cut < len(tr.trail)-1 && now.Sub(tr.trail[cut].at) > doorMotionWindow+2*time.Second {
				cut++
			}
			if cut > 0 {
				tr.trail = slices.Clone(tr.trail[cut:])
			}
			emitted = append(emitted, st.updateTrackDoorState(did, tgt.ID, tr, b, now, false, entranceBlocks)...)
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
			emitted = append(emitted, st.updateTrackDoorState(did, tgt.ID, tr, b, now, true, entranceBlocks)...)
			if ev := st.matchCrossRoomEntry(did, b, tr.doorName, tr.bornAfterWarm, now); ev != nil {
				emitted = append(emitted, *ev)
			}
		}
	}

	for id, tr := range tmap {
		if seen[id] {
			continue
		}
		if now.Sub(tr.lastAt) >= doorTrackTimeout {
			atDoor, ev := st.finalizeTrack(did, id, tr, entranceBlocks)
			if atDoor {
				exitedAtDoor = true
			}
			if ev != nil {
				emitted = append(emitted, *ev)
			}
			delete(tmap, id)
		}
	}

	emitted = append(emitted, st.evaluateOverlaps(now)...)
	st.pruneRecentExits(now)
	st.maybeSave(now, false)
	return exitedAtDoor, emitted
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

func (st *doorState) finalizeTrack(did string, targetID int, tr *activeTrack, entranceBlocks map[int]struct{}) (bool, *TransitionEvent) {
	lifetime := tr.lastAt.Sub(tr.firstAt)
	if lifetime < doorMinLifetime || tr.maxTravel < doorMinTravelBlocks {
		if tr.inDoorZone && tr.doorDir == "leaving" {
			name := st.roomLabel(did)
			dn := tr.doorName
			if dn == "" {
				dn, _ = st.doorNameForBlock(did, tr.lastBlock, entranceBlocks)
			}
			st.recentExits = append(st.recentExits, recentExit{
				did:      did,
				name:     name,
				doorName: dn,
				block:    tr.lastBlock,
				at:       tr.lastAt,
			})
			ev := st.recordTransition(TransitionEvent{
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
	d := st.ensure(did)
	recorded := false

	if tr.bornAfterWarm && tr.earlyTravel >= doorMinEndpointTravel {
		entryBlock := st.projectEntryBlock(did, tr)
		if !st.isDoorCandidateDisqualified(did, d, entryBlock, nil) && d.DwellSeconds[entryBlock] < doorRecordMaxDwellSec {
			addHitCapped(d.EntryHits, entryBlock, 1)
			recorded = true
		}
		if entryBlock != tr.firstBlock && !st.isDoorCandidateDisqualified(did, d, tr.firstBlock, nil) && d.DwellSeconds[tr.firstBlock] < doorRecordMaxDwellSec {
			addHitCapped(d.EntryHits, tr.firstBlock, 1)
			recorded = true
		}
	}

	exitTravel := tr.recentExitTravel()
	if exitTravel >= doorMinEndpointTravel {
		exitBlock := st.projectExitBlock(did, tr)
		if !st.isDoorCandidateDisqualified(did, d, exitBlock, nil) && d.DwellSeconds[exitBlock] < doorRecordMaxDwellSec {
			addHitCapped(d.ExitHits, exitBlock, 2)
			st.healDoorwayDwell(did, d, exitBlock)
			recorded = true
		}
		if exitBlock != tr.lastBlock && !st.isDoorCandidateDisqualified(did, d, tr.lastBlock, nil) && d.DwellSeconds[tr.lastBlock] < doorRecordMaxDwellSec {
			addHitCapped(d.ExitHits, tr.lastBlock, 1)
			recorded = true
		}

		name := st.roomLabel(did)
		dn := tr.doorName
		if dn == "" {
			if n, ok := st.doorNameForBlock(did, exitBlock, entranceBlocks); ok {
				dn = n
			} else if n, ok := st.doorNameForBlock(did, tr.lastBlock, entranceBlocks); ok {
				dn = n
			}
		}
		// Record tr.lastAt (actual radar disappearance), not FlushDevice's delayed timestamp.
		st.recentExits = append(st.recentExits, recentExit{
			did:      did,
			name:     name,
			doorName: dn,
			block:    exitBlock,
			at:       tr.lastAt,
		})
		if recorded {
			d.TotalEvents++
			st.dirty = true
			st.markDirtyDevice(did)
		}
		atDoor := tr.inDoorZone || st.isDoorBlock(did, exitBlock, entranceBlocks) || st.isDoorBlock(did, tr.lastBlock, entranceBlocks)
		if atDoor {
			ev := st.recordTransition(TransitionEvent{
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
		st.dirty = true
		st.markDirtyDevice(did)
	}
	return false, nil
}

// projectExitBlock extrapolates exit velocity ~0.6s forward to compensate for radar lag.
func (st *doorState) projectExitBlock(did string, tr *activeTrack) int {
	if len(tr.trail) < 2 {
		return tr.lastBlock
	}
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
	step := min(max((dist/dtSec)*0.6, 0.5), 1.6)
	return st.stepTowardBoundary(did, tr.lastCol, tr.lastRow, dx/dist, dy/dist, step)
}

// projectEntryBlock extrapolates ~0.5s backward from initial movement to recover doorway lag.
func (st *doorState) projectEntryBlock(did string, tr *activeTrack) int {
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
	step := min(max((dist/dtSec)*0.5, 0.5), 1.4)
	return st.stepTowardBoundary(did, tr.firstCol, tr.firstRow, -dx/dist, -dy/dist, step)
}

func (st *doorState) stepTowardBoundary(did string, startCol, startRow, ux, uy, maxStep float64) int {
	edges := st.edgeBlocks[did]
	interf := st.interfBlocks[did]
	best := aqara.BlockAt(startCol, startRow)
	for s := 0.4; s <= maxStep+0.01; s += 0.4 {
		b := aqara.BlockAt(startCol+ux*s, startRow+uy*s)
		if b == 0 {
			break
		}
		if _, ok := edges[b]; ok {
			break
		}
		if _, ok := interf[b]; ok {
			break
		}
		best = b
	}
	return best
}

func (st *doorState) matchCrossRoomEntry(entryDID string, entryBlock int, entryDoor string, bornAfterWarm bool, entryAt time.Time) *TransitionEvent {
	entryName := st.roomLabel(entryDID)
	for i, ex := range slices.Backward(st.recentExits) {

		if ex.did == entryDID {
			continue
		}
		delta := entryAt.Sub(ex.at)
		if delta < -2*time.Second || delta > doorHandoffWindow {
			continue
		}
		// Skip entry-block credit during warmup so late-join captures don't mark mid-room spawns as doors.
		dIn := st.ensure(entryDID)
		if bornAfterWarm && !st.isDoorCandidateDisqualified(entryDID, dIn, entryBlock, nil) && dIn.DwellSeconds[entryBlock] < doorRecordMaxDwellSec {
			addHitCapped(dIn.HandoffHits, entryBlock, 2)
			st.healDoorwayDwell(entryDID, dIn, entryBlock)
			if dIn.ConnectedRooms[entryBlock] == nil {
				dIn.ConnectedRooms[entryBlock] = make(map[string]int)
			}
			dIn.ConnectedRooms[entryBlock][ex.name]++
			st.dirty = true
			st.markDirtyDevice(entryDID)
		}

		dOut := st.ensure(ex.did)
		if !st.isDoorCandidateDisqualified(ex.did, dOut, ex.block, nil) && dOut.DwellSeconds[ex.block] < doorRecordMaxDwellSec {
			addHitCapped(dOut.HandoffHits, ex.block, 2)
			st.healDoorwayDwell(ex.did, dOut, ex.block)
			if dOut.ConnectedRooms[ex.block] == nil {
				dOut.ConnectedRooms[ex.block] = make(map[string]int)
			}
			dOut.ConnectedRooms[ex.block][entryName]++
			st.dirty = true
			st.markDirtyDevice(ex.did)
		}

		st.recentExits = append(st.recentExits[:i], st.recentExits[i+1:]...)

		ev := st.recordTransition(TransitionEvent{
			Type:      TransitionRoomHandoff,
			Timestamp: entryAt,
			Direction: "between",
			FromDID:   ex.did,
			FromRoom:  ex.name,
			FromDoor:  ex.doorName,
			ToDID:     entryDID,
			ToRoom:    entryName,
			ToDoor:    entryDoor,
			HandoffMS: max(delta.Milliseconds(), 0),
			Overlap:   false,
		})
		return &ev
	}
	return nil
}

func (st *doorState) pruneRecentExits(now time.Time) {
	kept := st.recentExits[:0]
	for _, ex := range st.recentExits {
		if now.Sub(ex.at) <= 2*time.Minute {
			kept = append(kept, ex)
		}
	}
	st.recentExits = kept
}
