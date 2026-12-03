package aqara

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	GridColumns    = 16
	GridRows       = 20
	GridBlockCount = GridColumns * GridRows
	UnitsPerBlock  = 50.0
	GridHalfWidth  = 8.0

	RegionDetection    = 0
	RegionInterference = 1
	RegionEntrance     = 2
	RegionEdge         = 3

	TargetPerson       = 0
	TargetInterference = 1
)

var backupNamePattern = regexp.MustCompile(`^zones-\d{8}T\d{6}(-\d+)?\.json$`)

type Zone struct {
	DeviceID    string `json:"deviceId"`
	BlockList   []int  `json:"blockList"`
	ColorID     int    `json:"colorId"`
	Name        string `json:"name"`
	RangeID     int    `json:"rangeId,omitempty"`
	RegionType  int    `json:"regionType"`
	Sensitivity int    `json:"sensitivity,omitempty"`
	TagID       string `json:"tagId,omitempty"`
	TagName     string `json:"tagName,omitempty"`
}

type RawTarget struct {
	ID         int     `json:"id"`
	TargetType int     `json:"targetType"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	RangeID    *int    `json:"zone,omitempty"`
	Col        float64 `json:"col"`
	Row        float64 `json:"row"`
}

type ZoneMap struct {
	Zones            []Zone
	EdgeBlocks       map[int]struct{}
	InterfBlocks     map[int]struct{}
	EntrBlocks       map[int]struct{}
	DetectionByBlock map[int][]Zone
	ByRangeID        map[int]Zone
}

func BuildZoneMap(zones []Zone) *ZoneMap {
	zm := &ZoneMap{
		Zones:            append([]Zone(nil), zones...),
		EdgeBlocks:       make(map[int]struct{}),
		InterfBlocks:     make(map[int]struct{}),
		EntrBlocks:       make(map[int]struct{}),
		DetectionByBlock: make(map[int][]Zone),
		ByRangeID:        make(map[int]Zone, len(zones)),
	}
	for _, z := range zones {
		if z.RangeID > 0 {
			zm.ByRangeID[z.RangeID] = z
		}
		for _, b := range z.BlockList {
			if b < 1 || b > GridBlockCount {
				continue
			}
			switch z.RegionType {
			case RegionEdge:
				zm.EdgeBlocks[b] = struct{}{}
			case RegionInterference:
				zm.InterfBlocks[b] = struct{}{}
			case RegionEntrance:
				zm.EntrBlocks[b] = struct{}{}
			case RegionDetection:
				zm.DetectionByBlock[b] = append(zm.DetectionByBlock[b], z)
			}
		}
	}
	return zm
}

func ToGrid(x, y float64) (col, row float64) {
	return GridHalfWidth - x/UnitsPerBlock, y / UnitsPerBlock
}

func BlockID(row, col int) int {
	if row < 0 || row >= GridRows || col < 0 || col >= GridColumns {
		return 0
	}
	return row*GridColumns + col + 1
}

func BlockAt(col, row float64) int {
	return BlockID(int(math.Floor(row)), int(math.Floor(col)))
}

func (zm *ZoneMap) IsMasked(col, row float64) bool {
	b := BlockAt(col, row)
	if b == 0 {
		return true
	}
	if zm == nil {
		return false
	}
	if _, ok := zm.EdgeBlocks[b]; ok {
		return true
	}
	if _, ok := zm.InterfBlocks[b]; ok {
		return true
	}
	return false
}

func (zm *ZoneMap) DetectionZonesAt(col, row float64) []Zone {
	if zm == nil {
		return nil
	}
	b := BlockAt(col, row)
	if b == 0 {
		return nil
	}
	return zm.DetectionByBlock[b]
}

func ValidateZone(z Zone, deviceID string, isNew bool) error {
	if isNew && z.RegionType != RegionDetection && z.RegionType != RegionEntrance {
		return fmt.Errorf("only detection or entrance zones may be created (regionType=%d)", z.RegionType)
	}
	if isNew && z.RangeID != 0 {
		return fmt.Errorf("new zone must not carry rangeId %d", z.RangeID)
	}
	if !isNew && z.RangeID <= 0 {
		return fmt.Errorf("zone edit requires positive rangeId, got %d", z.RangeID)
	}
	if z.DeviceID != deviceID {
		return fmt.Errorf("zone belongs to %q, not %q", z.DeviceID, deviceID)
	}
	if len(z.BlockList) == 0 {
		return fmt.Errorf("blockList is empty")
	}
	seen := make(map[int]struct{}, len(z.BlockList))
	for _, b := range z.BlockList {
		if b < 1 || b > GridBlockCount {
			return fmt.Errorf("block %d outside 1..%d", b, GridBlockCount)
		}
		if _, dup := seen[b]; dup {
			return fmt.Errorf("duplicate block %d", b)
		}
		seen[b] = struct{}{}
	}
	if z.RegionType < RegionDetection || z.RegionType > RegionEdge {
		return fmt.Errorf("invalid regionType %d", z.RegionType)
	}
	if z.RegionType == RegionDetection && (z.Sensitivity < 1 || z.Sensitivity > 3) {
		return fmt.Errorf("invalid sensitivity %d", z.Sensitivity)
	}
	if strings.TrimSpace(z.Name) == "" {
		return fmt.Errorf("zone name is empty")
	}
	return nil
}

func WireZone(z Zone, isNew bool) map[string]any {
	blocks := make([]int, len(z.BlockList))
	copy(blocks, z.BlockList)
	out := map[string]any{
		"deviceId":   z.DeviceID,
		"blockList":  blocks,
		"colorId":    z.ColorID,
		"name":       z.Name,
		"regionType": z.RegionType,
	}
	if !isNew {
		out["rangeId"] = z.RangeID
	}
	if z.RegionType == RegionDetection {
		out["sensitivity"] = z.Sensitivity
		out["tagId"] = z.TagID
		out["tagName"] = z.TagName
	}
	return out
}

type ZoneBackup struct {
	SavedAt float64 `json:"saved_at"`
	Reason  string  `json:"reason"`
	Zones   []Zone  `json:"zones"`
}

func WriteBackup(dir string, zones []Zone, now time.Time, reason string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	base := "zones-" + now.Local().Format("20060102T150405")
	name := base + ".json"
	path := filepath.Join(dir, name)
	for n := 1; ; n++ {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			break
		}
		name = fmt.Sprintf("%s-%d.json", base, n)
		path = filepath.Join(dir, name)
	}
	payload := ZoneBackup{
		SavedAt: float64(now.UnixNano()) / 1e9,
		Reason:  reason,
		Zones:   zones,
	}
	raw, err := json.MarshalIndent(payload, "", " ")
	if err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return name, nil
}

func ListBackups(dir string, limit int) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && backupNamePattern.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	if limit > 0 && len(names) > limit {
		names = names[:limit]
	}
	return names, nil
}

func ParseLiveTargets(raw any) []RawTarget {
	var slots []map[string]any
	switch v := raw.(type) {
	case string:
		if err := json.Unmarshal([]byte(v), &slots); err != nil {
			return nil
		}
	case []any:
		b, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		if err := json.Unmarshal(b, &slots); err != nil {
			return nil
		}
	default:
		return nil
	}
	out := make([]RawTarget, 0, len(slots))
	for _, slot := range slots {
		if fmt.Sprint(slot["state"]) != "1" {
			continue
		}
		x, okX := toFloat64(slot["x"])
		y, okY := toFloat64(slot["y"])
		if !okX || !okY {
			continue
		}
		col, row := ToGrid(x, y)
		t := RawTarget{
			ID:         toInt(slot["id"], 0),
			TargetType: toInt(slot["targetType"], TargetPerson),
			X:          x,
			Y:          y,
			Col:        math.Round(col*100) / 100,
			Row:        math.Round(row*100) / 100,
		}
		if rid, ok := toIntOK(slot["rangeId"]); ok {
			t.RangeID = &rid
		}
		out = append(out, t)
	}
	return out
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		var f float64
		_, err := fmt.Sscanf(n, "%f", &f)
		return f, err == nil
	default:
		return 0, false
	}
}

func toIntOK(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}

func toInt(v any, fallback int) int {
	if i, ok := toIntOK(v); ok {
		return i
	}
	return fallback
}
