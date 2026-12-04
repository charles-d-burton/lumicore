package tracker

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

const (
	furnitureMinVisitedRoomCells = 18
	furnitureMinDwellSec         = doorMaxDwellSec
)

// FurnitureCluster represents a detected seating spot or enclosed solid obstacle.
type FurnitureCluster struct {
	Kind       string  `json:"kind"`
	Label      string  `json:"label"`
	Blocks     []int   `json:"blocks"`
	CenterCol  float64 `json:"center_col"`
	CenterRow  float64 `json:"center_row"`
	DwellSec   int     `json:"dwell_sec,omitempty"`
	Confidence float64 `json:"confidence"`
}

// LayoutReport summarizes learned seating spots, obstacles, and dwell heatmap for a room.
type LayoutReport struct {
	Ready         bool               `json:"ready"`
	WalkableCells int                `json:"walkable_cells"`
	DwellHeatmap  map[int]int        `json:"dwell_heatmap,omitempty"`
	Seating       []FurnitureCluster `json:"seating,omitempty"`
	Obstacles     []FurnitureCluster `json:"obstacles,omitempty"`
}

// LayoutSnapshot returns the latest furniture and obstacle layout for did.
func (dl *DoorLearner) LayoutSnapshot(did string) LayoutReport {
	snap := dl.store.Snapshot()
	ds, ok := snap.devices[did]
	if !ok {
		return LayoutReport{}
	}
	return cloneLayoutReport(ds.layout)
}

func cloneLayoutReport(src LayoutReport) LayoutReport {
	out := LayoutReport{
		Ready:         src.Ready,
		WalkableCells: src.WalkableCells,
		DwellHeatmap:  maps.Clone(src.DwellHeatmap),
	}
	if len(src.Seating) > 0 {
		out.Seating = make([]FurnitureCluster, len(src.Seating))
		for i, c := range src.Seating {
			cp := c
			cp.Blocks = slices.Clone(c.Blocks)
			out.Seating[i] = cp
		}
	}
	if len(src.Obstacles) > 0 {
		out.Obstacles = make([]FurnitureCluster, len(src.Obstacles))
		for i, c := range src.Obstacles {
			cp := c
			cp.Blocks = slices.Clone(c.Blocks)
			out.Obstacles[i] = cp
		}
	}
	return out
}

func (st *doorState) computeLayoutReport(did string, doorRep DoorReport) LayoutReport {
	d := st.data[did]
	if d == nil {
		return LayoutReport{}
	}
	edges := st.edgeBlocks[did]
	interf := st.interfBlocks[did]

	doorBlocks := st.explicitDoorBlocks(did)
	if doorBlocks == nil {
		doorBlocks = make(map[int]struct{})
	}
	for _, sd := range doorRep.SuggestedDoors {
		for _, b := range sd.Blocks {
			doorBlocks[b] = struct{}{}
		}
	}

	walkableCount := 0
	for b, v := range d.VisitedBlocks {
		if v > 0 {
			if _, ok := edges[b]; ok {
				continue
			}
			if _, ok := interf[b]; ok {
				continue
			}
			walkableCount++
		}
	}

	dwellMap := make(map[int]int)
	seatingCells := make(map[int]bool)
	for b, sec := range d.DwellSeconds {
		if _, ok := edges[b]; ok {
			continue
		}
		if _, ok := interf[b]; ok {
			continue
		}
		if _, ok := doorBlocks[b]; ok {
			continue
		}
		if sec >= doorDwellHeatmapMinSec {
			dwellMap[b] = int(math.Round(sec))
		}
		if sec >= furnitureMinDwellSec {
			seatingCells[b] = true
		}
	}

	seating := clusterSeating(seatingCells, d.DwellSeconds)
	ready := walkableCount >= furnitureMinVisitedRoomCells

	var obstacles []FurnitureCluster
	if ready {
		_, obstacleCells := computeOutsideAndObstacles(d.VisitedBlocks, edges, interf, doorBlocks)
		for b := range doorRep.Heatmap {
			delete(obstacleCells, b)
		}
		obstacles = clusterObstacles(obstacleCells)
	}

	return LayoutReport{
		Ready:         ready,
		WalkableCells: walkableCount,
		DwellHeatmap:  dwellMap,
		Seating:       seating,
		Obstacles:     obstacles,
	}
}

// layoutGeometry computes exterior unvisited cells and strictly interior obstacles
// without depending on learned doors to avoid circularity.
func (st *doorState) layoutGeometry(did string, d *persistedDeviceDoors) (outside map[int]bool, interiorObstacles map[int]bool) {
	edges := st.edgeBlocks[did]
	interf := st.interfBlocks[did]
	explicitDoors := st.explicitDoorBlocks(did)

	walkableCount := 0
	for b, v := range d.VisitedBlocks {
		if v > 0 {
			if _, ok := edges[b]; ok {
				continue
			}
			if _, ok := interf[b]; ok {
				continue
			}
			walkableCount++
		}
	}

	outside, rawObstacles := computeOutsideAndObstacles(d.VisitedBlocks, edges, interf, explicitDoors)
	if walkableCount < furnitureMinVisitedRoomCells || len(rawObstacles) == 0 {
		return outside, nil
	}

	interiorObstacles = make(map[int]bool, len(rawObstacles))
	for b := range rawObstacles {
		r := (b - 1) / aqara.GridColumns
		c := (b - 1) % aqara.GridColumns
		if r == 0 || r == aqara.GridRows-1 || c == 0 || c == aqara.GridColumns-1 {
			continue
		}
		touchesWallOrDoor := false
		for _, off := range [][2]int{{-1, 0}, {1, 0}, {0, -1}, {0, 1}} {
			nb := aqara.BlockID(r+off[0], c+off[1])
			if nb == 0 {
				touchesWallOrDoor = true
				break
			}
			if _, ok := edges[nb]; ok {
				touchesWallOrDoor = true
				break
			}
			if _, ok := explicitDoors[nb]; ok {
				touchesWallOrDoor = true
				break
			}
		}
		if !touchesWallOrDoor {
			interiorObstacles[b] = true
		}
	}
	return outside, interiorObstacles
}

func clusterSeating(cells map[int]bool, dwell map[int]float64) []FurnitureCluster {
	comps := connectedComponents8(cells)
	out := make([]FurnitureCluster, 0, len(comps))
	for _, comp := range comps {
		slices.Sort(comp)
		var sumC, sumR, totalDwell, maxDwell float64
		for _, b := range comp {
			sumC += float64((b-1)%aqara.GridColumns) + 0.5
			sumR += float64((b-1)/aqara.GridColumns) + 0.5
			sec := dwell[b]
			totalDwell += sec
			maxDwell = max(maxDwell, sec)
		}
		out = append(out, FurnitureCluster{
			Kind:       "seating",
			Label:      inferSeatingLabel(len(comp), maxDwell),
			Blocks:     comp,
			CenterCol:  round2(sumC / float64(len(comp))),
			CenterRow:  round2(sumR / float64(len(comp))),
			DwellSec:   int(math.Round(totalDwell)),
			Confidence: round2(math.Min(0.99, maxDwell/120.0)),
		})
	}
	slices.SortFunc(out, func(a, b FurnitureCluster) int {
		if a.DwellSec != b.DwellSec {
			return cmp.Compare(b.DwellSec, a.DwellSec)
		}
		return cmp.Compare(a.Blocks[0], b.Blocks[0])
	})
	return out
}

func inferSeatingLabel(cellCount int, maxDwell float64) string {
	switch {
	case cellCount <= 2:
		return "Chair / Desk Seat"
	case cellCount >= 5 && maxDwell >= 120:
		return "Bed / Large Lounge"
	default:
		return "Couch / Seating Area"
	}
}

// computeOutsideAndObstacles flood-fills from the outer grid border and open doorways;
// any unvisited non-barrier cell unreachable from outside is an enclosed obstacle.
func computeOutsideAndObstacles(
	visited map[int]int,
	edges map[int]struct{},
	interf map[int]struct{},
	openDoors map[int]struct{},
) (outside map[int]bool, obstacles map[int]bool) {
	barrier := make(map[int]bool, len(visited)+len(edges)+len(interf))
	minR, maxR := aqara.GridRows, -1
	minC, maxC := aqara.GridColumns, -1
	for b, v := range visited {
		if v > 0 {
			if _, ok := openDoors[b]; !ok {
				barrier[b] = true
			}
			r := (b - 1) / aqara.GridColumns
			c := (b - 1) % aqara.GridColumns
			minR = min(minR, r)
			maxR = max(maxR, r)
			minC = min(minC, c)
			maxC = max(maxC, c)
		}
	}
	for b := range edges {
		barrier[b] = true
	}
	for b := range interf {
		barrier[b] = true
	}
	if maxR < minR {
		return nil, nil
	}

	outside = make(map[int]bool)
	var queue []int
	push := func(r, c int) {
		b := aqara.BlockID(r, c)
		if b == 0 || barrier[b] || outside[b] {
			return
		}
		outside[b] = true
		queue = append(queue, b)
	}
	for c := range aqara.GridColumns {
		push(0, c)
		push(aqara.GridRows-1, c)
	}
	for r := range aqara.GridRows {
		push(r, 0)
		push(r, aqara.GridColumns-1)
	}
	for b := range openDoors {
		if b >= 1 && b <= aqara.GridBlockCount && !barrier[b] && !outside[b] {
			outside[b] = true
			queue = append(queue, b)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		r := (cur - 1) / aqara.GridColumns
		c := (cur - 1) % aqara.GridColumns
		push(r-1, c)
		push(r+1, c)
		push(r, c-1)
		push(r, c+1)
	}

	obstacles = make(map[int]bool)
	for r := minR; r <= maxR; r++ {
		for c := minC; c <= maxC; c++ {
			b := aqara.BlockID(r, c)
			if b == 0 || barrier[b] || outside[b] {
				continue
			}
			if _, ok := openDoors[b]; ok {
				continue
			}
			obstacles[b] = true
		}
	}
	return outside, obstacles
}

func clusterObstacles(cells map[int]bool) []FurnitureCluster {
	comps := connectedComponents8(cells)
	out := make([]FurnitureCluster, 0, len(comps))
	for _, comp := range comps {
		slices.Sort(comp)
		var sumC, sumR float64
		for _, b := range comp {
			sumC += float64((b-1)%aqara.GridColumns) + 0.5
			sumR += float64((b-1)/aqara.GridColumns) + 0.5
		}
		label := "Small Table / Obstacle"
		if len(comp) >= 4 {
			label = "Large Furniture / Table"
		} else if len(comp) >= 2 {
			label = "Table / Cabinet"
		}
		out = append(out, FurnitureCluster{
			Kind:       "obstacle",
			Label:      fmt.Sprintf("%s (%d cells)", label, len(comp)),
			Blocks:     comp,
			CenterCol:  round2(sumC / float64(len(comp))),
			CenterRow:  round2(sumR / float64(len(comp))),
			Confidence: round2(math.Min(0.95, 0.55+float64(len(comp))*0.08)),
		})
	}
	slices.SortFunc(out, func(a, b FurnitureCluster) int {
		if len(a.Blocks) != len(b.Blocks) {
			return cmp.Compare(len(b.Blocks), len(a.Blocks))
		}
		return cmp.Compare(a.Blocks[0], b.Blocks[0])
	})
	return out
}

func connectedComponents8(cells map[int]bool) [][]int {
	visited := make(map[int]bool, len(cells))
	var comps [][]int
	for b := range cells {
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
					if nb > 0 && cells[nb] && !visited[nb] {
						visited[nb] = true
						queue = append(queue, nb)
					}
				}
			}
		}
		comps = append(comps, comp)
	}
	return comps
}
