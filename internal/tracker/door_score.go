package tracker

import (
	"cmp"
	"maps"
	"math"
	"slices"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

func (st *doorState) blockScore(did string, d *persistedDeviceDoors, b int, outside, interiorObstacles map[int]bool) int {
	if st.isDoorCandidateDisqualified(did, d, b, interiorObstacles) {
		return 0
	}
	raw := float64(d.EntryHits[b] + d.ExitHits[b]*2 + d.HandoffHits[b]*3)
	if raw <= 0 {
		return 0
	}
	perim := st.isPerimeterBlock(did, d, b, outside)
	dwell := d.DwellSeconds[b]
	establishedDoor := d.HandoffHits[b] > 0 || d.EntryHits[b]+d.ExitHits[b] >= 3
	if dwell >= doorMaxDwellSec && !st.isExplicitEntrance(did, b) {
		if !perim {
			return 0
		}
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

func (st *doorState) isPerimeterBlock(did string, d *persistedDeviceDoors, b int, outside map[int]bool) bool {
	if st.isZoneInterior(did, b) {
		return false
	}
	row := (b - 1) / aqara.GridColumns
	col := (b - 1) % aqara.GridColumns
	if row == 0 || row == aqara.GridRows-1 || col == 0 || col == aqara.GridColumns-1 {
		return true
	}
	edges := st.edgeBlocks[did]
	for _, off := range [][2]int{{-1, 0}, {1, 0}, {0, -1}, {0, 1}} {
		nb := aqara.BlockID(row+off[0], col+off[1])
		if nb == 0 {
			return true
		}
		if _, ok := edges[nb]; ok {
			return true
		}
		if outside != nil {
			if outside[nb] {
				return true
			}
		} else if d.VisitedBlocks[nb] == 0 {
			return true
		}
	}
	return false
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
	outside, interiorObstacles := st.layoutGeometry(did, d)
	// Prevent a nearby doorway's 3x3 halo from classifying zone-interior or furniture cells as doors.
	if st.isDoorCandidateDisqualified(did, d, block, interiorObstacles) {
		return false
	}
	if d.DwellSeconds[block] >= doorMaxDwellSec && st.blockScore(did, d, block, outside, interiorObstacles) < 5 {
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
			if st.blockScore(did, d, nb, outside, interiorObstacles) >= 5 {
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

	outside, interiorObstacles := st.layoutGeometry(did, d)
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
		if score := st.blockScore(did, d, b, outside, interiorObstacles); score >= 2 {
			heatmap[b] = score
			maxScore = max(maxScore, score)
		}
	}

	if maxScore < 3 {
		for b := range heatmap {
			if d.DwellSeconds[b] >= doorDwellHeatmapMinSec && !st.isExplicitEntrance(did, b) {
				delete(heatmap, b)
			}
		}
		return DoorReport{TotalEvents: d.TotalEvents, Heatmap: heatmap}
	}

	thresh := max(int(math.Ceil(float64(maxScore)*0.40)), 3)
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
		slices.SortFunc(comp, func(a, b int) int {
			if heatmap[a] != heatmap[b] {
				return cmp.Compare(heatmap[b], heatmap[a])
			}
			return cmp.Compare(a, b)
		})
		if len(comp) > 6 {
			comp = comp[:6]
		}
		slices.Sort(comp)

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
		slices.Sort(connRooms)

		doors = append(doors, SuggestedDoor{
			Blocks:         comp,
			CenterCol:      round2(sumC / float64(len(comp))),
			CenterRow:      round2(sumR / float64(len(comp))),
			EntryHits:      entries,
			ExitHits:       exits,
			HandoffHits:    handoffs,
			ConnectedRooms: connRooms,
			Confidence:     round2(math.Min(0.99, float64(totalScore)/32.0)),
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

	suggestedBlocks := make(map[int]struct{})
	for _, sd := range doors {
		for _, b := range sd.Blocks {
			suggestedBlocks[b] = struct{}{}
		}
	}
	// Omit non-suggested cells with >= doorDwellHeatmapMinSec dwell so door and furniture heatmaps never overlap.
	for b := range heatmap {
		if _, ok := suggestedBlocks[b]; ok {
			continue
		}
		if d.DwellSeconds[b] >= doorDwellHeatmapMinSec && !st.isExplicitEntrance(did, b) {
			delete(heatmap, b)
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
