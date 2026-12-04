package server

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices"
	"github.com/charles-d-burton/lumicore/internal/mqtt"
	"github.com/charles-d-burton/lumicore/internal/persist"
	"github.com/charles-d-burton/lumicore/internal/tracker"
	"github.com/charles-d-burton/lumicore/internal/ws"
)

//go:embed ui/index.html
var webUIHTML []byte

// DeviceMeta describes a registered Aqara or local 2D presence device.
type DeviceMeta struct {
	Serial   string `json:"serial"`
	DID      string `json:"did"`
	Model    string `json:"model,omitempty"`
	Driver   string `json:"driver"`
	Name     string `json:"name"`
	Area     string `json:"area,omitempty"`
	Occupied bool   `json:"occupied"`
}

// DeviceState combines metadata, driver values, live tracking, zones, and learned layout.
type DeviceState struct {
	Meta          DeviceMeta                `json:"meta"`
	Values        map[string]any            `json:"values"`
	Attributes    map[string]map[string]any `json:"attributes,omitempty"`
	Tracking      tracker.RoomSnapshot      `json:"tracking"`
	Zones         []aqara.Zone              `json:"zones,omitempty"`
	LocalEntities []tracker.LocalEntity     `json:"local_entities,omitempty"`
	ZoneLinks     []tracker.ZoneLink        `json:"zone_links,omitempty"`
	IgnoredZones  []string                  `json:"ignored_zones,omitempty"`
	Doors         tracker.DoorReport        `json:"doors"`
	DoorPresence  tracker.DoorZonePresence  `json:"door_presence"`
	Layout        tracker.LayoutReport      `json:"layout"`
	Learning      *devices.LearningReport   `json:"learning,omitempty"`
	Backups       []string                  `json:"backups,omitempty"`
}

// HubSnapshot is the complete hub payload returned by GET /api/v1/devices and WS init.
type HubSnapshot struct {
	Session           aqara.SessionStatus       `json:"session"`
	OccupancyGated    bool                      `json:"occupancy_gated"`
	OverlapDedup      bool                      `json:"overlap_dedup"`
	OverlapDedupCount int                       `json:"overlap_dedup_count"`
	ActiveOverlaps    []tracker.ActiveOverlap   `json:"active_overlaps,omitempty"`
	RecentTransitions []tracker.TransitionEvent `json:"recent_transitions,omitempty"`
	TotalPeopleCount  int                       `json:"total_people_count"`
	MultiplePeople    bool                      `json:"multiple_people"`
	Drivers           []devices.DriverInfo      `json:"drivers"`
	Devices           map[string]DeviceState    `json:"devices"`
}

// Server exposes LumiCore's HTTP REST and WebSocket API.
type Server struct {
	cloud      *aqara.Client
	registry   *devices.Registry
	leases     *tracker.LeaseManager
	live       *tracker.LiveTracker
	correlator *tracker.ZoneCorrelator
	doors      *tracker.DoorLearner
	mqttClient *mqtt.Client
	stateDir   string
	apiToken   string
	log        *slog.Logger

	mu      sync.RWMutex
	runCtx  context.Context
	devices map[string]*DeviceMeta
	drivers map[string]devices.Driver
	values  map[string]map[string]any
	attrs   map[string]map[string]map[string]any
	zones   map[string][]aqara.Zone
	backups map[string][]string

	wsMu      sync.RWMutex
	wsClients map[*ws.Conn]struct{}
}

type localZoneStore interface {
	AttachStateDir(dir string)
	LoadZones(did string) ([]aqara.Zone, error)
	SaveZone(did string, z aqara.Zone, isNew bool) ([]aqara.Zone, error)
	DeleteZone(did string, rangeID int) ([]aqara.Zone, error)
}

// New constructs a LumiCore Server wired to the given device driver Registry.
func New(
	cloud *aqara.Client,
	registry *devices.Registry,
	leases *tracker.LeaseManager,
	filterCfg tracker.FilterConfig,
	mqttClient *mqtt.Client,
	stateDir string,
	apiToken string,
	log *slog.Logger,
	liveOpts ...tracker.LiveOption,
) *Server {
	if log == nil {
		log = slog.Default()
	}
	corrPath := ""
	doorsPath := ""
	if stateDir != "" {
		corrPath = filepath.Join(stateDir, "correlations.json")
		doorsPath = filepath.Join(stateDir, "doors.json")
	}
	doorLearner := tracker.NewDoorLearner(doorsPath)
	s := &Server{
		cloud:      cloud,
		registry:   registry,
		leases:     leases,
		correlator: tracker.NewZoneCorrelator(corrPath),
		doors:      doorLearner,
		mqttClient: mqttClient,
		stateDir:   stateDir,
		apiToken:   apiToken,
		log:        log,
		runCtx:     context.Background(),
		devices:    make(map[string]*DeviceMeta),
		drivers:    make(map[string]devices.Driver),
		values:     make(map[string]map[string]any),
		attrs:      make(map[string]map[string]map[string]any),
		zones:      make(map[string][]aqara.Zone),
		backups:    make(map[string][]string),
		wsClients:  make(map[*ws.Conn]struct{}),
	}
	allOpts := append([]tracker.LiveOption{tracker.WithDoorLearner(doorLearner)}, liveOpts...)
	s.live = tracker.NewLiveTracker(cloud, leases, filterCfg, s.onTrackEvent, log, allOpts...)
	doorLearner.SetTransitionCallback(s.onTransitionEvent)
	return s
}

// Start loads persisted devices and starts background tracking and MQTT loops.
func (s *Server) Start(ctx context.Context) {
	s.mu.Lock()
	s.runCtx = ctx
	s.mu.Unlock()
	s.loadPersistedDevices()
	if s.mqttClient != nil {
		s.mqttClient.Start(ctx)
	}
	s.live.Start(ctx)
	if s.cloud.Status().SignedIn {
		go s.refreshAllDevices(ctx)
	}
}

// Stop gracefully shuts down tracking, learners, drivers, WebSockets, and MQTT.
func (s *Server) Stop() {
	s.live.Stop()
	if s.doors != nil {
		_ = s.doors.Close()
	}
	if s.correlator != nil {
		_ = s.correlator.Close()
	}
	if s.registry != nil {
		_ = s.registry.Close()
	}
	s.wsMu.Lock()
	for c := range s.wsClients {
		_ = c.Close()
	}
	clear(s.wsClients)
	s.wsMu.Unlock()
	if s.mqttClient != nil {
		s.mqttClient.Stop()
	}
}

func (s *Server) baseContext() context.Context {
	s.mu.RLock()
	ctx := s.runCtx
	s.mu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (s *Server) devicesFilePath() string {
	if s.stateDir == "" {
		return ""
	}
	return filepath.Join(s.stateDir, "devices.json")
}

func (s *Server) savePersistedDevices() {
	path := s.devicesFilePath()
	if path == "" {
		return
	}
	s.mu.RLock()
	list := make([]DeviceMeta, 0, len(s.devices))
	for _, m := range s.devices {
		cp := *m
		cp.Occupied = false
		list = append(list, cp)
	}
	s.mu.RUnlock()
	slices.SortFunc(list, func(a, b DeviceMeta) int { return cmp.Compare(a.DID, b.DID) })
	_ = persist.WriteJSONAtomic(path, list)
}

func (s *Server) loadPersistedDevices() {
	var list []DeviceMeta
	ok, err := persist.ReadJSON(s.devicesFilePath(), &list)
	if err != nil || !ok {
		return
	}
	for _, m := range list {
		if _, err := s.registerDeviceInternal(m.Serial, m.Model, m.Driver, m.Name, m.Area, false); err != nil {
			s.log.Warn("ignoring persisted device", "serial", m.Serial, "err", err)
		}
	}
}

// RegisterDevice binds a discovered Aqara or local 2D mmWave device to its Driver.
func (s *Server) RegisterDevice(serial, model, driverName, name, area string, occupied bool) (DeviceMeta, error) {
	meta, err := s.registerDeviceInternal(serial, model, driverName, name, area, occupied)
	if err != nil {
		return DeviceMeta{}, err
	}
	s.savePersistedDevices()
	return meta, nil
}

func (s *Server) registerDeviceInternal(serial, model, driverName, name, area string, occupied bool) (DeviceMeta, error) {
	drv, ok := s.registry.Resolve(model, driverName, "fp2")
	if !ok {
		return DeviceMeta{}, fmt.Errorf("no LumiCore driver registered for model %q / driver %q", model, driverName)
	}
	drvInfo := drv.Info()
	isLocal2D := drvInfo.Name == "local2d"

	var did, cleanSerial string
	if isLocal2D {
		raw := strings.TrimSpace(serial)
		if raw == "" {
			return DeviceMeta{}, fmt.Errorf("local2d device identifier/serial is required")
		}
		cleanSerial = raw
		if strings.HasPrefix(raw, "local2d.") {
			did = raw
		} else {
			did = "local2d." + strings.ToLower(strings.NewReplacer(" ", "_", ":", "_", "/", "_").Replace(raw))
		}
	} else {
		var err error
		did, err = aqara.DIDFromSerial(serial)
		if err != nil {
			return DeviceMeta{}, err
		}
		cleanSerial = strings.ToUpper(strings.TrimSpace(serial))
	}
	if name == "" {
		suffix := cleanSerial
		if len(suffix) > 4 {
			suffix = suffix[len(suffix)-4:]
		}
		name = drvInfo.DisplayName + " " + suffix
	}
	meta := &DeviceMeta{
		Serial:   cleanSerial,
		DID:      did,
		Model:    strings.ToUpper(strings.TrimSpace(model)),
		Driver:   drvInfo.Name,
		Name:     name,
		Area:     area,
		Occupied: occupied,
	}

	s.mu.Lock()
	s.devices[did] = meta
	s.drivers[did] = drv
	if s.values[did] == nil {
		s.values[did] = make(map[string]any)
	}
	s.mu.Unlock()
	s.refreshBackups(did)

	if binder, ok := drv.(interface{ AttachDoorLearner(*tracker.DoorLearner) }); ok {
		binder.AttachDoorLearner(s.doors)
	}
	if lzs, ok := drv.(localZoneStore); ok {
		lzs.AttachStateDir(s.stateDir)
		if zs, err := lzs.LoadZones(did); err == nil && len(zs) > 0 {
			s.mu.Lock()
			s.zones[did] = zs
			s.mu.Unlock()
			s.live.SetZones(did, zs)
		}
	}

	if drvInfo.SupportsLiveTrack {
		s.doors.SetRoomName(did, name)
		if isLocal2D {
			s.live.EnsureLocalDevice(did)
		} else {
			s.live.EnsureDevice(did)
		}
		if ignored := s.correlator.IgnoredZones(did); len(ignored) > 0 {
			s.live.SetIgnoredZones(did, ignored)
		}
		s.live.SetOccupied(did, occupied)
	}
	return *meta, nil
}

// RefreshDevice runs Driver.Refresh for did and broadcasts the updated state.
func (s *Server) RefreshDevice(ctx context.Context, did string) (DeviceState, error) {
	s.mu.RLock()
	drv := s.drivers[did]
	s.mu.RUnlock()
	if drv == nil {
		return DeviceState{}, fmt.Errorf("unknown device %q", did)
	}
	res, err := drv.Refresh(ctx, s.cloud, did)
	if err != nil {
		return DeviceState{}, err
	}
	s.mu.Lock()
	if s.values[did] == nil {
		s.values[did] = make(map[string]any)
	}
	maps.Copy(s.values[did], res.Values)
	if res.Attributes != nil {
		s.attrs[did] = res.Attributes
	}
	if res.Zones != nil {
		s.zones[did] = res.Zones
	}
	s.mu.Unlock()

	if drv.Info().SupportsLiveTrack && res.Zones != nil {
		s.live.SetZones(did, res.Zones)
	}
	ds := s.deviceState(did)
	s.broadcast(map[string]any{"type": "device_updated", "device": ds})
	return ds, nil
}

// Snapshot returns the current HubSnapshot across all registered devices.
func (s *Server) Snapshot() HubSnapshot {
	s.mu.RLock()
	dids := make([]string, 0, len(s.devices))
	for d := range s.devices {
		dids = append(dids, d)
	}
	s.mu.RUnlock()
	slices.Sort(dids)

	now := time.Now()
	devs := make(map[string]DeviceState, len(dids))
	roomPeople := make(map[string]int, len(dids))
	rawTotal := 0
	maxRoom := 0
	anyMulti := false
	for _, did := range dids {
		ds := s.deviceState(did)
		devs[did] = ds
		if ds.Tracking.Available {
			roomPeople[did] = ds.Tracking.PeopleCount
			rawTotal += ds.Tracking.PeopleCount
			maxRoom = max(maxRoom, ds.Tracking.PeopleCount)
			if ds.Tracking.MultiplePeople {
				anyMulti = true
			}
		}
	}
	overlaps := s.doors.ActiveOverlaps(now)
	dedup := s.doors.OverlapDedupCount(now, roomPeople)
	total := max(rawTotal-dedup, maxRoom, 0)
	return HubSnapshot{
		Session:           s.cloud.Status(),
		OccupancyGated:    s.leases.IsOccupancyGated(),
		OverlapDedup:      s.doors.OverlapDedupEnabled(),
		OverlapDedupCount: rawTotal - total,
		ActiveOverlaps:    overlaps,
		RecentTransitions: s.doors.RecentTransitions(20),
		TotalPeopleCount:  total,
		MultiplePeople:    anyMulti || total >= 2,
		Drivers:           s.registry.AllInfo(),
		Devices:           devs,
	}
}

func (s *Server) deviceState(did string) DeviceState {
	s.mu.RLock()
	m := DeviceMeta{DID: did}
	if meta := s.devices[did]; meta != nil {
		m = *meta
	}
	drv := s.drivers[did]
	vals := make(map[string]any, len(s.values[did])+4)
	maps.Copy(vals, s.values[did])
	attrs := make(map[string]map[string]any, len(s.attrs[did])+2)
	for k, v := range s.attrs[did] {
		attrs[k] = maps.Clone(v)
	}
	zones := slices.Clone(s.zones[did])
	backups := slices.Clone(s.backups[did])
	s.mu.RUnlock()

	var snap tracker.RoomSnapshot
	if drv != nil && drv.Info().SupportsLiveTrack {
		snap = s.live.Snapshot(did)
		vals["people_count"] = snap.PeopleCount
		vals["raw_target_count"] = snap.RawTargetCount
		vals["multiple_people"] = snap.MultiplePeople
		vals["cloud_status"] = snap.CloudStatus
		attrs["people_count"] = map[string]any{
			"raw_target_count": snap.RawTargetCount,
			"clustered_count":  snap.ClusteredCount,
			"zone_counts":      snap.ZoneCounts,
			"clusters":         snap.Clusters,
			"streaming":        snap.Streaming,
			"cloud_status":     snap.CloudStatus,
		}
		attrs["cloud_status"] = map[string]any{
			"streaming":        snap.Streaming,
			"homekit_occupied": m.Occupied,
			"zone_count":       len(zones),
		}
	} else {
		snap = tracker.RoomSnapshot{
			DID:         did,
			Available:   s.cloud.Status().SignedIn,
			CloudStatus: tracker.StatusIdle,
			ZoneCounts:  map[string]int{},
		}
		vals["cloud_status"] = snap.CloudStatus
	}

	if cs, ok := attrs["cloud_status"]; ok {
		cs["backups"] = backups
	}
	zoneLinks := s.correlator.Resolve(did, zones)
	ignored := s.correlator.IgnoredZones(did)
	dp := s.doors.DoorPresence(did, time.Now())
	vals["in_door_zone"] = dp.InDoorZone
	doorAttrs := map[string]any{"in_door_zone": dp.InDoorZone}
	if dp.ActiveDoor != "" {
		doorAttrs["active_door"] = dp.ActiveDoor
	}
	if dp.Direction != "" {
		doorAttrs["direction"] = dp.Direction
	}
	if dp.LastTransition != nil {
		doorAttrs["last_transition"] = dp.LastTransition
	}
	attrs["in_door_zone"] = doorAttrs
	if pc, ok := attrs["people_count"]; ok {
		pc["in_door_zone"] = dp.InDoorZone
		if dp.ActiveDoor != "" {
			pc["active_door"] = dp.ActiveDoor
		}
		if dp.Direction != "" {
			pc["door_direction"] = dp.Direction
		}
		if dp.LastTransition != nil {
			pc["last_transition"] = dp.LastTransition
		}
		if len(ignored) > 0 {
			pc["ignored_zones"] = ignored
		}
		if len(zoneLinks) > 0 {
			linkMap := make(map[string]string, len(zoneLinks))
			for _, l := range zoneLinks {
				linkMap[l.ZoneName] = l.EntityID
			}
			pc["homekit_zone_links"] = linkMap
		}
	}
	var learning *devices.LearningReport
	if learner, ok := drv.(devices.Learner); ok {
		rep := learner.Report(did)
		learning = &rep
	}
	return DeviceState{
		Meta:          m,
		Values:        vals,
		Attributes:    attrs,
		Tracking:      snap,
		Zones:         zones,
		LocalEntities: s.correlator.LocalEntities(did),
		ZoneLinks:     zoneLinks,
		IgnoredZones:  ignored,
		Doors:         s.doors.Snapshot(did),
		DoorPresence:  dp,
		Layout:        s.doors.LayoutSnapshot(did),
		Learning:      learning,
		Backups:       backups,
	}
}

type hubSummary struct {
	totalPeople    int
	multiplePeople bool
	dedupCount     int
	activeOverlaps []tracker.ActiveOverlap
}

func (s *Server) hubSummary(now time.Time) hubSummary {
	s.mu.RLock()
	dids := make([]string, 0, len(s.devices))
	for did, drv := range s.drivers {
		if drv != nil && drv.Info().SupportsLiveTrack {
			dids = append(dids, did)
		}
	}
	s.mu.RUnlock()

	roomPeople := make(map[string]int, len(dids))
	rawTotal := 0
	maxRoom := 0
	anyMulti := false
	for _, did := range dids {
		snap := s.live.Snapshot(did)
		if snap.Available {
			roomPeople[did] = snap.PeopleCount
			rawTotal += snap.PeopleCount
			maxRoom = max(maxRoom, snap.PeopleCount)
			if snap.MultiplePeople {
				anyMulti = true
			}
		}
	}
	overlaps := s.doors.ActiveOverlaps(now)
	dedup := s.doors.OverlapDedupCount(now, roomPeople)
	total := max(rawTotal-dedup, maxRoom, 0)
	return hubSummary{
		totalPeople:    total,
		multiplePeople: anyMulti || total >= 2,
		dedupCount:     rawTotal - total,
		activeOverlaps: overlaps,
	}
}

func (s *Server) refreshBackups(did string) {
	list, _ := aqara.ListBackups(s.backupDirFor(did), 20)
	s.mu.Lock()
	s.backups[did] = list
	s.mu.Unlock()
}

func (s *Server) onTrackEvent(snap tracker.RoomSnapshot) {
	// Reinforce empirical correlation when a single local zone entity and single radar zone are active.
	if active := s.live.ActiveRangeIDs(snap.DID); len(active) == 1 {
		var onSpecific []string
		for _, le := range s.correlator.LocalEntities(snap.DID) {
			if le.State == "on" && !strings.HasSuffix(strings.ToLower(le.EntityID), "_presence_sensor_1") &&
				!strings.HasSuffix(strings.ToLower(le.Name), "presence") {
				onSpecific = append(onSpecific, le.EntityID)
			}
		}
		if len(onSpecific) == 1 {
			s.correlator.ObserveLocalOn(snap.DID, onSpecific[0], active)
		}
	}

	s.mu.RLock()
	var meta DeviceMeta
	hasMeta := false
	if m := s.devices[snap.DID]; m != nil {
		meta = *m
		hasMeta = true
	}
	s.mu.RUnlock()

	if s.mqttClient != nil && hasMeta {
		s.mqttClient.PublishRoomSnapshot(meta.Serial, meta.Name, meta.Area, meta.Model, snap)
	}
	sum := s.hubSummary(time.Now())
	ds := s.deviceState(snap.DID)
	s.broadcast(map[string]any{
		"type":                "device_updated",
		"did":                 snap.DID,
		"device":              ds,
		"total_people_count":  sum.totalPeople,
		"multiple_people":     sum.multiplePeople,
		"overlap_dedup_count": sum.dedupCount,
		"active_overlaps":     sum.activeOverlaps,
	})
}

func (s *Server) onTransitionEvent(ev tracker.TransitionEvent) {
	sum := s.hubSummary(time.Now())
	s.broadcast(map[string]any{
		"type":                "transition",
		"event":               ev,
		"total_people_count":  sum.totalPeople,
		"multiple_people":     sum.multiplePeople,
		"overlap_dedup_count": sum.dedupCount,
		"active_overlaps":     sum.activeOverlaps,
	})
}

func (s *Server) refreshAllDevices(parent context.Context) {
	s.mu.RLock()
	dids := make([]string, 0, len(s.devices))
	for d := range s.devices {
		dids = append(dids, d)
	}
	s.mu.RUnlock()

	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	for _, did := range dids {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.RefreshDevice(ctx, did); err != nil {
			s.log.Warn("device refresh failed", "did", did, "err", err)
			if errors.Is(err, aqara.ErrAuth) {
				return
			}
		}
	}
}

// ListenAndServe starts the HTTP/WebSocket server until ctx is canceled.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		s.log.Info("lumicore listening", "addr", addr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return fmt.Errorf("http server: %w", err)
	}
}
