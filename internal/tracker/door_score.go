package tracker

import (
	"cmp"
	"maps"
	"math"
	"slices"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

type roomGeometry struct {
	outside           map[int]bool
	interiorObstacles map[int]bool
	roomCells         map[int]bool
}

func isGridBorderBlock(b int) bool {
	r := (b - 1) / aqara.GridColumns
	c := (b - 1) % aqara.GridColumns
	return r == 0 || r == aqara.GridRows-1 || c == 0 || c == aqara.GridColumns-1
}

func (st *doorState) roomGeometryFor(did string, d *persistedDeviceDoors) roomGeometry {
	outside, interiorObstacles := st.layoutGeometry(did, d)
	edges := st.edgeBlocks[did]
	interf := st.interfBlocks[did]
	roomCells := make(map[int]bool, len(d.VisitedBlocks)+len(interiorObstacles))
	for b, v := range d.VisitedBlocks {
		if v <= 0 {
			continue
		}
		if _, ok := edges[b]; ok {
			continue
		}
		if _, ok := interf[b]; ok {
			continue
		}
		roomCells[b] = true
	}
	for b := range interiorObstacles {
		roomCells[b] = true
	}
	for _, det := range st.detectionZones[did] {
		for b := range det {
			if isGridBorderBlock(b) {
				continue
			}
			if _, ok := edges[b]; ok {
				continue
			}
			if _, ok := interf[b]; ok {
				continue
			}
			roomCells[b] = true
		}
	}
	return roomGeometry{
		outside:           outside,
		interiorObstacles: interiorObstacles,
		roomCells:         roomCells,
	}
}

// isEnclosedInRoom reports whether (row, col) has known room floor in all four cardinal directions,
// catching mid-room cells even when an unwalked sofa/table gap connects to the outer grid border.
func isEnclosedInRoom(row, col int, roomCells map[int]bool) bool {
	if len(roomCells) == 0 {
		return false
	}
	hasN, hasNL, hasNR := false, false, false
	hasS, hasSL, hasSR := false, false, false
	for rr := 0; rr < aqara.GridRows; rr++ {
		if rr < row {
			if roomCells[aqara.BlockID(rr, col)] {
				hasN = true
			}
			if col > 0 && roomCells[aqara.BlockID(rr, col-1)] {
				hasNL = true
			}
			if col+1 < aqara.GridColumns && roomCells[aqara.BlockID(rr, col+1)] {
				hasNR = true
			}
		} else if rr > row {
			if roomCells[aqara.BlockID(rr, col)] {
				hasS = true
			}
			if col > 0 && roomCells[aqara.BlockID(rr, col-1)] {
				hasSL = true
			}
			if col+1 < aqara.GridColumns && roomCells[aqara.BlockID(rr, col+1)] {
				hasSR = true
			}
		}
	}
	if !(hasN || (hasNL && hasNR)) || !(hasS || (hasSL && hasSR)) {
		return false
	}

	hasW, hasWU, hasWD := false, false, false
	hasE, hasEU, hasED := false, false, false
	for cc := 0; cc < aqara.GridColumns; cc++ {
		if cc < col {
			if roomCells[aqara.BlockID(row, cc)] {
				hasW = true
			}
			if row > 0 && roomCells[aqara.BlockID(row-1, cc)] {
				hasWU = true
			}
			if row+1 < aqara.GridRows && roomCells[aqara.BlockID(row+1, cc)] {
				hasWD = true
			}
		} else if cc > col {
			if roomCells[aqara.BlockID(row, cc)] {
				hasE = true
			}
			if row > 0 && roomCells[aqara.BlockID(row-1, cc)] {
				hasEU = true
			}
			if row+1 < aqara.GridRows && roomCells[aqara.BlockID(row+1, cc)] {
				hasED = true
			}
		}
	}
	return (hasW || (hasWU && hasWD)) && (hasE || (hasEU && hasED))
}

func (st *doorState) blockScore(did string, d *persistedDeviceDoors, b int, geom *roomGeometry) int {
	var interiorObstacles map[int]bool
	if geom != nil {
		interiorObstacles = geom.interiorObstacles
	}
	if st.isDoorCandidateDisqualified(did, d, b, interiorObstacles) {
		return 0
	}
	raw := float64(d.EntryHits[b] + d.ExitHits[b]*2 + d.HandoffHits[b]*3)
	if raw <= 0 {
		return 0
	}
	perim := st.isPerimeterBlock(did, d, b, geom)
	if !perim && !st.isExplicitEntrance(did, b) {
		return 0
	}
	dwell := d.DwellSeconds[b]
	establishedDoor := d.HandoffHits[b] > 0 || d.EntryHits[b]+d.ExitHits[b] >= 3
	if dwell >= doorMaxDwellSec && !st.isExplicitEntrance(did, b) {
		if !establishedDoor {
			return 0
		}
	}
	if dwell > 10.0 && !establishedDoor {
		raw *= math.Max(0.50, 1.0-(dwell/doorRecordMaxDwellSec)*0.50)
	}
	if perim {
		raw *= 1.4
	}
	return int(math.Round(raw))
}

func (st *doorState) healDoorwayDwell(did string, d *persistedDeviceDoors, b int) {
	if d == nil || d.DwellSeconds[b] <= 0 {
		return
	}
	if !st.isPerimeterBlock(did, d, b, nil) {
		return
	}
	next := d.DwellSeconds[b] - doorWalkDwellHealSec
	if next <= 0 {
		delete(d.DwellSeconds, b)
	} else {
		d.DwellSeconds[b] = next
	}
}

func (st *doorState) isPerimeterBlock(did string, d *persistedDeviceDoors, b int, geom *roomGeometry) bool {
	if st.isExplicitEntrance(did, b) {
		return true
	}
	if st.isZoneInterior(did, b) {
		return false
	}
	row := (b - 1) / aqara.GridColumns
	col := (b - 1) % aqara.GridColumns
	if row == 0 || row == aqara.GridRows-1 || col == 0 || col == aqara.GridColumns-1 {
		return true
	}
	edges := st.edgeBlocks[did]
	touchesOutside := false
	for _, off := range [][2]int{{-1, 0}, {1, 0}, {0, -1}, {0, 1}} {
		nb := aqara.BlockID(row+off[0], col+off[1])
		if nb == 0 {
			return true
		}
		if _, ok := edges[nb]; ok {
			return true
		}
		if geom != nil && geom.outside != nil {
			if geom.outside[nb] {
				touchesOutside = true
			}
		} else if d.VisitedBlocks[nb] == 0 {
			touchesOutside = true
		}
	}
	if !touchesOutside {
		return false
	}
	if geom != nil && isEnclosedInRoom(row, col, geom.roomCells) {
		return false
	}
	return true
}

func (st *doorState) isDoorBlock(did string, block int, entranceBlocks map[int]struct{}) bool {
	if _, ok := entranceBlocks[block]; ok {
		return true
	}
	if st.isExplicitEntrance(did, block) {
		return true
	}
	d := st.data[did]
	if d == nil {
		return false
	}
	geom := st.roomGeometryFor(did, d)
	// Prevent a nearby doorway's 3x3 halo from classifying zone-interior, mid-room, or furniture cells as doors.
	if st.isDoorCandidateDisqualified(did, d, block, geom.interiorObstacles) {
		return false
	}
	if !st.isPerimeterBlock(did, d, block, &geom) {
		return false
	}
	if d.DwellSeconds[block] >= doorMaxDwellSec && st.blockScore(did, d, block, &geom) < doorMinActiveBlockScore {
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
			if st.blockScore(did, d, nb, &geom) >= doorMinActiveBlockScore {
				return true
			}
		}
	}
	return false
}

func buildDoorSnapshot(st *doorState) doorSnapshot {
	refreshPresence := func(did string, recomputeMatrix bool) {
		hasData := st.data[did] != nil
		hasLast := st.lastRoomTransition[did] != nil
		var freshest *activeDoorTrackSnap
		for _, tr := range st.tracks[did] {
			if tr.inDoorZone && (freshest == nil || tr.lastAt.After(freshest.lastAt)) {
				freshest = &activeDoorTrackSnap{
					doorName: tr.doorName,
					doorDir:  tr.doorDir,
					lastAt:   tr.lastAt,
				}
			}
		}
		if !hasData && !hasLast && freshest == nil {
			delete(st.cachedDevices, did)
			return
		}
		prev, hasCached := st.cachedDevices[did]
		doors := prev.doors
		layout := prev.layout
		if recomputeMatrix || !hasCached {
			doors = st.computeDoorReport(did)
			layout = st.computeLayoutReport(did, doors)
		}
		var lastCopy *TransitionEvent
		if lt := st.lastRoomTransition[did]; lt != nil {
			cp := *lt
			lastCopy = &cp
		}
		st.cachedDevices[did] = deviceMatrixSnap{
			doors:          doors,
			layout:         layout,
			lastTransition: lastCopy,
			activeDoor:     freshest,
		}
	}
	for did := range st.dirtyDevices {
		refreshPresence(did, true)
	}
	for did := range st.dirtyPresence {
		if _, already := st.dirtyDevices[did]; !already {
			refreshPresence(did, false)
		}
	}
	clear(st.dirtyDevices)
	clear(st.dirtyPresence)

	var overlaps []ActiveOverlap
	if len(st.activeOverlaps) > 0 {
		overlaps = make([]ActiveOverlap, 0, len(st.activeOverlaps))
		for _, ov := range st.activeOverlaps {
			overlaps = append(overlaps, *ov)
		}
		slices.SortFunc(overlaps, func(a, b ActiveOverlap) int { return cmp.Compare(a.Key, b.Key) })
	}

	return doorSnapshot{
		overlapDedup:      st.overlapDedup,
		devices:           maps.Clone(st.cachedDevices),
		activeOverlaps:    overlaps,
		recentTransitions: slices.Clone(st.recentTransitions),
	}
}

func (st *doorState) computeDoorReport(did string) DoorReport {
	d := st.data[did]
	if d == nil {
		return DoorReport{}
	}

	geom := st.roomGeometryFor(did, d)
	scores := make(map[int]int)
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
		if score := st.blockScore(did, d, b, &geom); score >= doorMinHotBlockScore {
			scores[b] = score
		}
	}
	if len(scores) == 0 {
		return DoorReport{TotalEvents: d.TotalEvents}
	}

	visited := make(map[int]bool, len(scores))
	var doors []SuggestedDoor
	for b := range scores {
		if visited[b] {
			continue
		}
		queue := []int{b}
		visited[b] = true
		var comp []int
		compMax := 0
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			comp = append(comp, cur)
			compMax = max(compMax, scores[cur])
			r := (cur - 1) / aqara.GridColumns
			c := (cur - 1) % aqara.GridColumns
			for dr := -1; dr <= 1; dr++ {
				for dc := -1; dc <= 1; dc++ {
					if dr == 0 && dc == 0 {
						continue
					}
					nb := aqara.BlockID(r+dr, c+dc)
					if nb > 0 && scores[nb] > 0 && !visited[nb] {
						visited[nb] = true
						queue = append(queue, nb)
					}
				}
			}
		}

		// Trim weak fringe blocks relative to this doorway cluster's own peak so secondary doorways stay intact.
		compThresh := max(doorMinHotBlockScore, int(math.Ceil(float64(compMax)*0.40)))
		trimmed := comp[:0]
		for _, cb := range comp {
			if scores[cb] >= compThresh {
				trimmed = append(trimmed, cb)
			}
		}
		comp = trimmed
		slices.SortFunc(comp, func(a, b int) int {
			if scores[a] != scores[b] {
				return cmp.Compare(scores[b], scores[a])
			}
			return cmp.Compare(a, b)
		})
		if len(comp) > 6 {
			comp = comp[:6]
		}
		slices.Sort(comp)

		var sumC, sumR float64
		var entries, exits, handoffs, totalScore, peakScore int
		rooms := make(map[string]struct{})
		for _, cb := range comp {
			sumC += float64((cb-1)%aqara.GridColumns) + 0.5
			sumR += float64((cb-1)/aqara.GridColumns) + 0.5
			entries += d.EntryHits[cb]
			exits += d.ExitHits[cb]
			handoffs += d.HandoffHits[cb]
			sc := scores[cb]
			totalScore += sc
			peakScore = max(peakScore, sc)
			for rName := range d.ConnectedRooms[cb] {
				rooms[rName] = struct{}{}
			}
		}
		confidence := round2(math.Min(0.99, float64(totalScore)/32.0))
		if confidence < doorMinSuggestedConfidence || peakScore < doorMinPeakBlockScore {
			continue
		}

		connRooms := make([]string, 0, len(rooms))
		for rName := range rooms {
			connRooms = append(connRooms, rName)
		}
		slices.Sort(connRooms)

		doors = append(doors, SuggestedDoor{
			Blocks:         comp,
			CenterCol:      round2(sumC / float64(len(comp))),
			CenterRow:      round2(sumR / float64(len(comp))),
			EntryHits:      entries,
			ExitHits:       exits,
			HandoffHits:    handoffs,
			ConnectedRooms: connRooms,
			Confidence:     confidence,
		})
	}

	slices.SortFunc(doors, func(a, b SuggestedDoor) int {
		sa := a.EntryHits + a.ExitHits*2 + a.HandoffHits*3
		sb := b.EntryHits + b.ExitHits*2 + b.HandoffHits*3
		if sa != sb {
			return cmp.Compare(sb, sa)
		}
		return cmp.Compare(a.Blocks[0], b.Blocks[0])
	})

	// Only expose suspected door blocks in Heatmap when they belong to a high-confidence SuggestedDoor.
	var heatmap map[int]int
	if len(doors) > 0 {
		heatmap = make(map[int]int)
		for _, sd := range doors {
			for _, b := range sd.Blocks {
				heatmap[b] = scores[b]
			}
		}
	}

	return DoorReport{
		TotalEvents:    d.TotalEvents,
		Heatmap:        heatmap,
		SuggestedDoors: doors,
	}
}

func cloneDoorReport(src DoorReport) DoorReport {
	out := DoorReport{
		TotalEvents: src.TotalEvents,
		Heatmap:     maps.Clone(src.Heatmap),
	}
	if len(src.SuggestedDoors) > 0 {
		out.SuggestedDoors = make([]SuggestedDoor, len(src.SuggestedDoors))
		for i, sd := range src.SuggestedDoors {
			cp := sd
			cp.Blocks = slices.Clone(sd.Blocks)
			cp.ConnectedRooms = slices.Clone(sd.ConnectedRooms)
			out.SuggestedDoors[i] = cp
		}
	}
	return out
}

func addHitCapped(m map[int]int, block, delta int) {
	m[block] = min(m[block]+delta, doorHitCap)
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
