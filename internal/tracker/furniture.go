package tracker

import (
	"fmt"
	"math"
	"sort"

	"github.com/charles-d-burton/lumicore/internal/aqara"
)

const (
	furnitureMinVisitedRoomCells = 18   // Need enough walked floor before inferring enclosed obstacles
	furnitureMinDwellSec         = 25.0 // >= 25s stationary dwell marks a seating/rest cell
)

// FurnitureCluster represents a detected seating/rest area (chair, desk, couch, bed)
// or an enclosed unvisited obstacle (table, kitchen island, dresser).
type FurnitureCluster struct {
	Kind       string  `json:"kind"`  // "seating" | "obstacle"
	Label      string  `json:"label"` // e.g. "Chair / Desk", "Couch / Lounge", "Bed / Rest", "Table / Obstacle"
	Blocks     []int   `json:"blocks"`
	CenterCol  float64 `json:"center_col"`
	CenterRow  float64 `json:"center_row"`
	DwellSec   int     `json:"dwell_sec,omitempty"`
	Confidence float64 `json:"confidence"`
}

// LayoutReport summarizes learned seating/rest spots, solid obstacles, and dwell heatmap for one room.
type LayoutReport struct {
	Ready         bool               `json:"ready"`
	WalkableCells int                `json:"walkable_cells"`
	DwellHeatmap  map[int]int        `json:"dwell_heatmap,omitempty"` // block -> rounded dwell seconds
	Seating       []FurnitureCluster `json:"seating,omitempty"`
	Obstacles     []FurnitureCluster `json:"obstacles,omitempty"`
}

// LayoutSnapshot infers seating/rest furniture (from high stationary dwell) and large solid
// obstacles/tables (from unvisited interior voids enclosed by walked floor) from the room's
// persisted 16x20 occupancy matrix.
func (dl *DoorLearner) LayoutSnapshot(did string) LayoutReport {
	dl.mu.RLock()
	defer dl.mu.RUnlock()

	d := dl.data[did]
	if d == nil {
		return LayoutReport{}
	}
	edges := dl.edgeBlocks[did]

	walkableCount := 0
	for b, v := range d.VisitedBlocks {
		if v > 0 {
			if _, isEdge := edges[b]; !isEdge {
				walkableCount++
			}
		}
	}

	dwellMap := make(map[int]int)
	seatingCells := make(map[int]bool)
	for b, sec := range d.DwellSeconds {
		if _, isEdge := edges[b]; isEdge {
			continue
		}
		if sec >= 5.0 {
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
		obstacleCells := findEnclosedObstacles(d.VisitedBlocks, edges)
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

func clusterSeating(cells map[int]bool, dwell map[int]float64) []FurnitureCluster {
	comps := connectedComponents8(cells)
	out := make([]FurnitureCluster, 0, len(comps))
	for _, comp := range comps {
		sort.Ints(comp)
		var sumC, sumR, totalDwell, maxDwell float64
		for _, b := range comp {
			sumC += float64((b-1)%aqara.GridColumns) + 0.5
			sumR += float64((b-1)/aqara.GridColumns) + 0.5
			sec := dwell[b]
			totalDwell += sec
			if sec > maxDwell {
				maxDwell = sec
			}
		}
		label := inferSeatingLabel(len(comp), maxDwell)
		conf := math.Min(0.99, maxDwell/120.0)
		out = append(out, FurnitureCluster{
			Kind:       "seating",
			Label:      label,
			Blocks:     comp,
			CenterCol:  round2(sumC / float64(len(comp))),
			CenterRow:  round2(sumR / float64(len(comp))),
			DwellSec:   int(math.Round(totalDwell)),
			Confidence: round2(conf),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DwellSec != out[j].DwellSec {
			return out[i].DwellSec > out[j].DwellSec
		}
		return out[i].Blocks[0] < out[j].Blocks[0]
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

// findEnclosedObstacles flood-fills from the outer grid border through unvisited cells;
// any unvisited non-edge cell that CANNOT reach the outside border (blocked on all sides by
// walked floor or Edge walls) is an interior solid obstacle (table, island, cabinet, dresser).
func findEnclosedObstacles(visited map[int]int, edges map[int]struct{}) map[int]bool {
	// Mark every cell occupied by walked space or explicit Edge walls as a barrier
	barrier := make(map[int]bool, len(visited)+len(edges))
	minR, maxR := aqara.GridRows, -1
	minC, maxC := aqara.GridColumns, -1
	for b, v := range visited {
		if v > 0 {
			barrier[b] = true
			r := (b - 1) / aqara.GridColumns
			c := (b - 1) % aqara.GridColumns
			if r < minR {
				minR = r
			}
			if r > maxR {
				maxR = r
			}
			if c < minC {
				minC = c
			}
			if c > maxC {
				maxC = c
			}
		}
	}
	for b := range edges {
		barrier[b] = true
	}
	if maxR < minR {
		return nil
	}

	// BFS flood-fill from all 4 outer borders of the 16x20 grid (4-connected)
	outside := make(map[int]bool)
	var queue []int
	push := func(r, c int) {
		b := aqara.BlockID(r, c)
		if b == 0 || barrier[b] || outside[b] {
			return
		}
		outside[b] = true
		queue = append(queue, b)
	}
	for c := 0; c < aqara.GridColumns; c++ {
		push(0, c)
		push(aqara.GridRows-1, c)
	}
	for r := 0; r < aqara.GridRows; r++ {
		push(r, 0)
		push(r, aqara.GridColumns-1)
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

	// Any unvisited, non-edge cell inside the room bounding box that wasn't reached from outside
	// is an enclosed obstacle (table, dresser, kitchen island, etc.)
	obstacles := make(map[int]bool)
	for r := minR; r <= maxR; r++ {
		for c := minC; c <= maxC; c++ {
			b := aqara.BlockID(r, c)
			if b == 0 || barrier[b] || outside[b] {
				continue
			}
			obstacles[b] = true
		}
	}
	return obstacles
}

func clusterObstacles(cells map[int]bool) []FurnitureCluster {
	comps := connectedComponents8(cells)
	out := make([]FurnitureCluster, 0, len(comps))
	for _, comp := range comps {
		// Require at least 2 cells (0.5 m^2) or keep single cell only if surrounded; 1 cell = 0.5m x 0.5m (small table/pillar)
		sort.Ints(comp)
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
		conf := math.Min(0.95, 0.55+float64(len(comp))*0.08)
		out = append(out, FurnitureCluster{
			Kind:       "obstacle",
			Label:      fmt.Sprintf("%s (%d cells)", label, len(comp)),
			Blocks:     comp,
			CenterCol:  round2(sumC / float64(len(comp))),
			CenterRow:  round2(sumR / float64(len(comp))),
			Confidence: round2(conf),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].Blocks) != len(out[j].Blocks) {
			return len(out[i].Blocks) > len(out[j].Blocks)
		}
		return out[i].Blocks[0] < out[j].Blocks[0]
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
