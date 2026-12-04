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
		var publish bool
		exitedAtDoor, emitted, publish = st.observeFrame(did, now, targetsCopy, entCopy)
		return publish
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
			_, evs := st.finalizeTrack(did, id, tr, entCopy)
			emitted = append(emitted, evs...)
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
					_, evs := st.finalizeTrack(did, id, tr, nil)
					emitted = append(emitted, evs...)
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

func (st *doorState) observeFrame(did string, now time.Time, targets []aqara.RawTarget, entranceBlocks map[int]struct{}) (bool, []TransitionEvent, bool) {
	var emitted []TransitionEvent
	exitedAtDoor := false
	publish := false

	tmap := st.tracks[did]
	if tmap == nil {
		tmap = make(map[int]*activeTrack)
		st.tracks[did] = tmap
	}
	d := st.ensure(did)

	streamStart := st.streamStartAt[did]
	streamWarmed := streamStart.IsZero() || now.Sub(streamStart) >= doorStreamWarmup

	seen := make(map[int]bool, len(targets))
	for _, tgt := range targets {
		b := aqara.BlockAt(tgt.Col, tgt.Row)
		if b == 0 {
			continue
		}
		seen[tgt.ID] = true
		if prev := d.VisitedBlocks[b]; prev < doorVisitedCap {
			d.VisitedBlocks[b] = prev + 1
			if prev == 0 {
				st.markDirtyDevice(did)
				publish = true
			}
		}

		if tr, exists := tmap[tgt.ID]; exists {
			dt := now.Sub(tr.lastAt).Seconds()
			if dt > 0 && dt < 5.0 {
				if math.Hypot(tgt.Col-tr.anchorCol, tgt.Row-tr.anchorRow) <= doorStationaryRadius {
					if now.Sub(tr.anchorAt) >= doorStationaryMinDuration {
						if tr.maxTravel >= doorFurnitureMinTravel {
							st.addDwell(did, d, b, dt)
						} else {
							if tr.pendingDwell == nil {
								tr.pendingDwell = make(map[int]float64)
							}
							tr.pendingDwell[b] = math.Min(doorDwellCapSec, tr.pendingDwell[b]+dt)
						}
					}
				} else {
					tr.anchorCol = tgt.Col
					tr.anchorRow = tgt.Row
					tr.anchorAt = now
					if tr.maxTravel >= 1.5 {
						if tr.walkedThrough == nil {
							tr.walkedThrough = make(map[int]bool)
						}
						if !tr.walkedThrough[b] {
							tr.walkedThrough[b] = true
							if cur := d.DwellSeconds[b]; cur > 0 {
								next := cur - doorWalkThroughDwellDecay
								if next <= 0 {
									delete(d.DwellSeconds, b)
								} else {
									d.DwellSeconds[b] = next
								}
								st.dirty = true
								st.markDirtyDevice(did)
								publish = true
							}
						}
					}
				}
			}

			tr.lastCol = tgt.Col
			tr.lastRow = tgt.Row
			tr.lastBlock = b
			tr.lastAt = now
			if tr.inDoorZone {
				st.markDirtyPresence(did)
				publish = true
			}

			distFromStart := math.Hypot(tgt.Col-tr.firstCol, tgt.Row-tr.firstRow)
			if distFromStart > tr.maxTravel {
				tr.maxTravel = distFromStart
			}
			if tr.maxTravel >= doorFurnitureMinTravel && len(tr.pendingDwell) > 0 {
				for pb, sec := range tr.pendingDwell {
					st.addDwell(did, d, pb, sec)
				}
				clear(tr.pendingDwell)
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
			if tr.pendingHandoffFrom != "" && tr.earlyTravel >= doorMinEndpointTravel {
				entryBlock := st.projectEntryBlock(did, tr)
				if st.isPerimeterBlock(did, d, entryBlock, nil) && !st.isDoorCandidateDisqualified(did, d, entryBlock, nil) {
					addHitCapped(d.HandoffHits, entryBlock, 2)
					st.healDoorwayDwell(did, d, entryBlock)
					if d.ConnectedRooms[entryBlock] == nil {
						d.ConnectedRooms[entryBlock] = make(map[string]int)
					}
					d.ConnectedRooms[entryBlock][tr.pendingHandoffFrom]++
					st.dirty = true
					st.markDirtyDevice(did)
				}
				tr.pendingHandoffFrom = ""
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
			if ev := st.matchCrossRoomEntry(did, tr, now); ev != nil {
				emitted = append(emitted, *ev)
			}
		}
	}

	for id, tr := range tmap {
		if seen[id] {
			continue
		}
		if now.Sub(tr.lastAt) >= doorTrackTimeout {
			atDoor, evs := st.finalizeTrack(did, id, tr, entranceBlocks)
			if atDoor {
				exitedAtDoor = true
			}
			if tr.inDoorZone {
				st.markDirtyPresence(did)
			}
			emitted = append(emitted, evs...)
			delete(tmap, id)
		}
	}

	emitted = append(emitted, st.evaluateOverlaps(now)...)
	st.pruneRecentExits(now)
	st.maybeSave(now, false)
	if len(emitted) > 0 || len(st.dirtyDevices) > 0 || len(st.dirtyPresence) > 0 {
		publish = true
	}
	return exitedAtDoor, emitted, publish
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

func (st *doorState) addDwell(did string, d *persistedDeviceDoors, b int, dt float64) {
	if dt <= 0 || d == nil {
		return
	}
	prev := d.DwellSeconds[b]
	cur := math.Min(doorDwellCapSec, prev+dt)
	d.DwellSeconds[b] = cur
	establishedDoor := d.HandoffHits[b] > 0 || d.EntryHits[b]+d.ExitHits[b] >= 3
	if cur >= doorMaxDwellSec && !establishedDoor && !st.isExplicitEntrance(did, b) {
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
	if int(cur) != int(prev) {
		st.markDirtyDevice(did)
	}
}

func (st *doorState) finalizeTrack(did string, targetID int, tr *activeTrack, entranceBlocks map[int]struct{}) (bool, []TransitionEvent) {
	lifetime := tr.lastAt.Sub(tr.firstAt)
	if lifetime < doorMinLifetime || tr.maxTravel < doorMinTravelBlocks {
		if tr.inDoorZone && tr.doorDir == "leaving" {
			name := st.roomLabel(did)
			dn := tr.doorName
			if dn == "" {
				dn, _ = st.doorNameForBlock(did, tr.lastBlock, entranceBlocks)
			}
			ex := recentExit{
				did:      did,
				name:     name,
				doorName: dn,
				block:    tr.lastBlock,
				at:       tr.lastAt,
			}
			var evs []TransitionEvent
			evs = append(evs, st.recordTransition(TransitionEvent{
				Type:      TransitionRoomExited,
				Timestamp: tr.lastAt,
				DID:       did,
				Room:      name,
				DoorName:  dn,
				Direction: "leaving",
				Block:     tr.lastBlock,
				TrackID:   targetID,
			}))
			if hv := st.matchCrossRoomExit(ex); hv != nil {
				evs = append(evs, *hv)
			} else {
				st.recentExits = append(st.recentExits, ex)
			}
			return true, evs
		}
		return false, nil
	}
	d := st.ensure(did)
	recorded := false

	if tr.earlyTravel >= doorMinEndpointTravel {
		entryBlock := st.projectEntryBlock(did, tr)
		allowEntry := tr.bornAfterWarm || st.isPerimeterBlock(did, d, entryBlock, nil)
		if allowEntry && !st.isDoorCandidateDisqualified(did, d, entryBlock, nil) {
			addHitCapped(d.EntryHits, entryBlock, 1)
			recorded = true
		}
		if tr.bornAfterWarm && entryBlock != tr.firstBlock && !st.isDoorCandidateDisqualified(did, d, tr.firstBlock, nil) {
			addHitCapped(d.EntryHits, tr.firstBlock, 1)
			recorded = true
		}
	}

	exitTravel := tr.recentExitTravel()
	if exitTravel >= doorMinEndpointTravel {
		exitBlock := st.projectExitBlock(did, tr)
		if !st.isDoorCandidateDisqualified(did, d, exitBlock, nil) {
			addHitCapped(d.ExitHits, exitBlock, 2)
			st.healDoorwayDwell(did, d, exitBlock)
			recorded = true
		}
		if exitBlock != tr.lastBlock && !st.isDoorCandidateDisqualified(did, d, tr.lastBlock, nil) {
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
		ex := recentExit{
			did:      did,
			name:     name,
			doorName: dn,
			block:    exitBlock,
			at:       tr.lastAt,
		}
		if recorded {
			d.TotalEvents++
			st.dirty = true
			st.markDirtyDevice(did)
		}
		var evs []TransitionEvent
		atDoor := tr.inDoorZone || st.isDoorBlock(did, exitBlock, entranceBlocks) || st.isDoorBlock(did, tr.lastBlock, entranceBlocks)
		if atDoor {
			evs = append(evs, st.recordTransition(TransitionEvent{
				Type:      TransitionRoomExited,
				Timestamp: tr.lastAt,
				DID:       did,
				Room:      name,
				DoorName:  dn,
				Direction: "leaving",
				Block:     exitBlock,
				TrackID:   targetID,
			}))
		}
		if hv := st.matchCrossRoomExit(ex); hv != nil {
			evs = append(evs, *hv)
		} else {
			st.recentExits = append(st.recentExits, ex)
		}
		return atDoor, evs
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

func (st *doorState) matchCrossRoomEntry(entryDID string, tr *activeTrack, entryAt time.Time) *TransitionEvent {
	entryName := st.roomLabel(entryDID)
	for i, ex := range slices.Backward(st.recentExits) {
		if ex.did == entryDID {
			continue
		}
		delta := entryAt.Sub(ex.at)
		if delta < -2*time.Second || delta > doorHandoffWindow {
			continue
		}
		tr.matchedHandoff = true
		st.applyHandoffCredit(ex, entryDID, tr)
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
			ToDoor:    tr.doorName,
			HandoffMS: max(delta.Milliseconds(), 0),
			Overlap:   false,
		})
		return &ev
	}
	return nil
}

// matchCrossRoomExit pairs a newly finalized exit with a track that already appeared in an adjacent room
// before doorTrackTimeout expired (common across open archways like Living Room <-> Kitchen).
func (st *doorState) matchCrossRoomExit(ex recentExit) *TransitionEvent {
	var bestDID string
	var bestTr *activeTrack
	var bestDelta time.Duration
	bestAbs := time.Duration(math.MaxInt64)

	for otherDID, tmap := range st.tracks {
		if otherDID == ex.did {
			continue
		}
		for _, tr := range tmap {
			if tr.matchedHandoff {
				continue
			}
			delta := tr.firstAt.Sub(ex.at)
			if delta < -2*time.Second || delta > doorHandoffWindow {
				continue
			}
			absDelta := delta
			if absDelta < 0 {
				absDelta = -absDelta
			}
			if bestTr == nil || absDelta < bestAbs {
				bestDID = otherDID
				bestTr = tr
				bestDelta = delta
				bestAbs = absDelta
			}
		}
	}
	if bestTr == nil {
		return nil
	}
	bestTr.matchedHandoff = true
	st.applyHandoffCredit(ex, bestDID, bestTr)
	entryName := st.roomLabel(bestDID)
	ev := st.recordTransition(TransitionEvent{
		Type:      TransitionRoomHandoff,
		Timestamp: bestTr.firstAt,
		Direction: "between",
		FromDID:   ex.did,
		FromRoom:  ex.name,
		FromDoor:  ex.doorName,
		ToDID:     bestDID,
		ToRoom:    entryName,
		ToDoor:    bestTr.doorName,
		HandoffMS: max(bestDelta.Milliseconds(), 0),
		Overlap:   false,
	})
	return &ev
}

func (st *doorState) applyHandoffCredit(ex recentExit, entryDID string, tr *activeTrack) {
	entryName := st.roomLabel(entryDID)
	dIn := st.ensure(entryDID)
	if tr.bornAfterWarm {
		if !st.isDoorCandidateDisqualified(entryDID, dIn, tr.firstBlock, nil) {
			addHitCapped(dIn.HandoffHits, tr.firstBlock, 2)
			st.healDoorwayDwell(entryDID, dIn, tr.firstBlock)
			if dIn.ConnectedRooms[tr.firstBlock] == nil {
				dIn.ConnectedRooms[tr.firstBlock] = make(map[string]int)
			}
			dIn.ConnectedRooms[tr.firstBlock][ex.name]++
			st.dirty = true
			st.markDirtyDevice(entryDID)
		}
	} else if tr.earlyTravel >= doorMinEndpointTravel {
		entryBlock := st.projectEntryBlock(entryDID, tr)
		if st.isPerimeterBlock(entryDID, dIn, entryBlock, nil) && !st.isDoorCandidateDisqualified(entryDID, dIn, entryBlock, nil) {
			addHitCapped(dIn.HandoffHits, entryBlock, 2)
			st.healDoorwayDwell(entryDID, dIn, entryBlock)
			if dIn.ConnectedRooms[entryBlock] == nil {
				dIn.ConnectedRooms[entryBlock] = make(map[string]int)
			}
			dIn.ConnectedRooms[entryBlock][ex.name]++
			st.dirty = true
			st.markDirtyDevice(entryDID)
		}
	} else {
		// Defer warmup entry credit until the entering track actually walks inward.
		tr.pendingHandoffFrom = ex.name
	}

	dOut := st.ensure(ex.did)
	if !st.isDoorCandidateDisqualified(ex.did, dOut, ex.block, nil) {
		addHitCapped(dOut.HandoffHits, ex.block, 2)
		st.healDoorwayDwell(ex.did, dOut, ex.block)
		if dOut.ConnectedRooms[ex.block] == nil {
			dOut.ConnectedRooms[ex.block] = make(map[string]int)
		}
		dOut.ConnectedRooms[ex.block][entryName]++
		st.dirty = true
		st.markDirtyDevice(ex.did)
	}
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
