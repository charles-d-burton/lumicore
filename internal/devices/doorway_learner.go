package devices

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/tracker"
)

// DoorwayLearner is an embeddable helper for 2D presence drivers backed by tracker.DoorLearner.
type DoorwayLearner struct {
	doors atomic.Pointer[tracker.DoorLearner]
	owned atomic.Pointer[tracker.DoorLearner]
}

// AttachDoorLearner binds the shared hub DoorLearner and closes any standalone learner.
func (l *DoorwayLearner) AttachDoorLearner(dl *tracker.DoorLearner) {
	if dl == nil {
		return
	}
	l.doors.Store(dl)
	if prev := l.owned.Swap(nil); prev != nil && prev != dl {
		_ = prev.Close()
	}
}

// Close releases any standalone DoorLearner lazily created by this driver.
func (l *DoorwayLearner) Close() error {
	if prev := l.owned.Swap(nil); prev != nil {
		l.doors.CompareAndSwap(prev, nil)
		return prev.Close()
	}
	return nil
}

// Learner returns the attached DoorLearner, lazily creating a standalone one if unset.
func (l *DoorwayLearner) Learner() *tracker.DoorLearner {
	if dl := l.doors.Load(); dl != nil {
		return dl
	}
	fresh := tracker.NewDoorLearner("")
	if l.doors.CompareAndSwap(nil, fresh) {
		l.owned.Store(fresh)
		return fresh
	}
	_ = fresh.Close()
	return l.doors.Load()
}

// LearningKind returns the learning kind identifier for 2D doorway and furniture discovery.
func (l *DoorwayLearner) LearningKind() string { return "doorways" }

// Report builds a LearningReport from the room's discovered doorways, seating, and obstacles.
func (l *DoorwayLearner) Report(did string) LearningReport {
	dl := l.Learner()
	if dl == nil {
		return LearningReport{Kind: l.LearningKind(), DisplayName: "Doorway & Furniture Discovery"}
	}
	rep := dl.Snapshot(did)
	layout := dl.LayoutSnapshot(did)
	suggestions := make([]LearningSuggestion, 0, len(rep.SuggestedDoors)+len(layout.Seating)+len(layout.Obstacles))
	for i, sd := range rep.SuggestedDoors {
		suggestions = append(suggestions, LearningSuggestion{
			ID:             fmt.Sprintf("doorway_%d", i+1),
			Label:          fmt.Sprintf("Doorway #%d", i+1),
			Confidence:     sd.Confidence,
			Summary:        fmt.Sprintf("In: %d, Out: %d, Handoffs: %d (%d cells)", sd.EntryHits, sd.ExitHits, sd.HandoffHits, len(sd.Blocks)),
			ConnectedRooms: sd.ConnectedRooms,
			Data: map[string]any{
				"kind":       "doorway",
				"blocks":     sd.Blocks,
				"center_col": sd.CenterCol,
				"center_row": sd.CenterRow,
			},
		})
	}
	for i, s := range layout.Seating {
		suggestions = append(suggestions, LearningSuggestion{
			ID:         fmt.Sprintf("seating_%d", i+1),
			Label:      s.Label,
			Confidence: s.Confidence,
			Summary:    fmt.Sprintf("Stationary dwell: %ds (%d cells)", s.DwellSec, len(s.Blocks)),
			Data: map[string]any{
				"kind":       "seating",
				"blocks":     s.Blocks,
				"center_col": s.CenterCol,
				"center_row": s.CenterRow,
			},
		})
	}
	for i, o := range layout.Obstacles {
		suggestions = append(suggestions, LearningSuggestion{
			ID:         fmt.Sprintf("obstacle_%d", i+1),
			Label:      o.Label,
			Confidence: o.Confidence,
			Summary:    fmt.Sprintf("Enclosed unvisited area (%d cells)", len(o.Blocks)),
			Data: map[string]any{
				"kind":       "obstacle",
				"blocks":     o.Blocks,
				"center_col": o.CenterCol,
				"center_row": o.CenterRow,
			},
		})
	}
	return LearningReport{
		Kind:        l.LearningKind(),
		DisplayName: "Doorway & Furniture Discovery",
		TotalEvents: rep.TotalEvents,
		Suggestions: suggestions,
		Details: map[string]any{
			"doors":  rep,
			"layout": layout,
		},
	}
}

// ResetLearned clears learned doorway and layout data for did.
func (l *DoorwayLearner) ResetLearned(did string) error {
	if dl := l.Learner(); dl != nil {
		dl.Reset(did)
	}
	return nil
}

// ResolveDoorBlocks extracts caller-provided blocks or falls back to discovered SuggestedDoors.
func (l *DoorwayLearner) ResolveDoorBlocks(did string, payload map[string]any) ([]int, error) {
	var blocks []int
	if raw, ok := payload["blocks"]; ok {
		switch v := raw.(type) {
		case []int:
			blocks = append(blocks, v...)
		case []any:
			for _, item := range v {
				switch n := item.(type) {
				case float64:
					blocks = append(blocks, int(n))
				case int:
					blocks = append(blocks, n)
				}
			}
		}
	}
	if len(blocks) == 0 {
		if dl := l.Learner(); dl != nil {
			for _, sd := range dl.Snapshot(did).SuggestedDoors {
				blocks = append(blocks, sd.Blocks...)
			}
		}
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("no doorway blocks discovered yet")
	}
	return blocks, nil
}

// MergeEntranceZone merges blocks into an existing Entrance/Exit zone or builds a new one.
func MergeEntranceZone(did string, curZones []aqara.Zone, blocks []int, payload map[string]any) (aqara.Zone, bool) {
	var target aqara.Zone
	isNew := true
	seen := make(map[int]struct{})
	for _, z := range curZones {
		if z.RegionType == aqara.RegionEntrance {
			target = z
			isNew = false
			for _, b := range z.BlockList {
				seen[b] = struct{}{}
			}
			break
		}
	}
	if isNew {
		name, _ := payload["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			name = "Entrance / Exit"
		}
		target = aqara.Zone{
			DeviceID:   did,
			Name:       name,
			RegionType: aqara.RegionEntrance,
			ColorID:    4,
		}
	}
	for _, b := range blocks {
		if b >= 1 && b <= aqara.GridBlockCount {
			seen[b] = struct{}{}
		}
	}
	merged := make([]int, 0, len(seen))
	for b := range seen {
		merged = append(merged, b)
	}
	slices.Sort(merged)
	target.DeviceID = did
	target.BlockList = merged
	return target, isNew
}
