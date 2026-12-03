package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices"
	"github.com/charles-d-burton/lumicore/internal/mqtt"
	"github.com/charles-d-burton/lumicore/internal/tracker"
	"github.com/charles-d-burton/lumicore/internal/ws"
)

//go:embed ui/index.html
var webUIHTML []byte

// DeviceMeta describes one Aqara device discovered via HomeKit/Matter/Zigbee or manual config.
type DeviceMeta struct {
	Serial   string `json:"serial"`
	DID      string `json:"did"`
	Model    string `json:"model,omitempty"`
	Driver   string `json:"driver"`
	Name     string `json:"name"`
	Area     string `json:"area,omitempty"`
	Occupied bool   `json:"occupied"`
}

// DeviceState combines metadata, driver-reported entity values, live tracking, zone correlations, and backups.
type DeviceState struct {
	Meta          DeviceMeta                `json:"meta"`
	Values        map[string]any            `json:"values"`
	Attributes    map[string]map[string]any `json:"attributes,omitempty"`
	Tracking      tracker.RoomSnapshot      `json:"tracking"`
	Zones         []aqara.Zone              `json:"zones,omitempty"`
	LocalEntities []tracker.LocalEntity     `json:"local_entities,omitempty"`
	ZoneLinks     []tracker.ZoneLink        `json:"zone_links,omitempty"`
	IgnoredZones  []string                  `json:"ignored_zones,omitempty"`
	Doors         tracker.DoorReport        `json:"doors,omitempty"`
	DoorPresence  tracker.DoorZonePresence  `json:"door_presence,omitempty"`
	Layout        tracker.LayoutReport      `json:"layout,omitempty"`
	Learning      *devices.LearningReport   `json:"learning,omitempty"`
	Backups       []string                  `json:"backups,omitempty"`
}

// HubSnapshot is the complete state payload returned by GET /api/v1/devices and WS init.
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

// Server exposes LumiCore's HTTP REST + WebSocket API for Home Assistant and optional MQTT Discovery.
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
	devices map[string]*DeviceMeta
	drivers map[string]devices.Driver
	values  map[string]map[string]any
	attrs   map[string]map[string]map[string]any
	zones   map[string][]aqara.Zone

	wsMu      sync.RWMutex
	wsClients map[*ws.Conn]struct{}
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
		devices:    make(map[string]*DeviceMeta),
		drivers:    make(map[string]devices.Driver),
		values:     make(map[string]map[string]any),
		attrs:      make(map[string]map[string]map[string]any),
		zones:      make(map[string][]aqara.Zone),
		wsClients:  make(map[*ws.Conn]struct{}),
	}
	allOpts := append([]tracker.LiveOption{tracker.WithDoorLearner(doorLearner)}, liveOpts...)
	s.live = tracker.NewLiveTracker(cloud, leases, filterCfg, s.onTrackEvent, log, allOpts...)
	doorLearner.SetTransitionCallback(s.onTransitionEvent)
	return s
}

func (s *Server) Start(ctx context.Context) {
	s.loadPersistedDevices()
	if s.mqttClient != nil {
		s.mqttClient.Start(ctx)
	}
	s.live.Start(ctx)
	if s.cloud.Status().SignedIn {
		go s.refreshAllDevices()
	}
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
		cp.Occupied = false // always start unoccupied until HA sends live occupancy
		list = append(list, cp)
	}
	s.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool { return list[i].DID < list[j].DID })
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func (s *Server) loadPersistedDevices() {
	path := s.devicesFilePath()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var list []DeviceMeta
	if err := json.Unmarshal(raw, &list); err != nil {
		return
	}
	for _, m := range list {
		if _, err := s.registerDeviceInternal(m.Serial, m.Model, m.Driver, m.Name, m.Area, false); err != nil {
			s.log.Warn("ignoring persisted device", "serial", m.Serial, "err", err)
		}
	}
}

func (s *Server) Stop() {
	s.live.Stop()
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

// RegisterDevice binds a discovered Aqara or local 2D mmWave device to its matching Driver.
func (s *Server) RegisterDevice(serial, model, driverName, name, area string, occupied bool) (DeviceMeta, error) {
	meta, err := s.registerDeviceInternal(serial, model, driverName, name, area, occupied)
	if err != nil {
		return DeviceMeta{}, err
	}
	s.savePersistedDevices()
	return meta, nil
}

type localZoneStore interface {
	AttachStateDir(dir string)
	LoadZones(did string) ([]aqara.Zone, error)
	SaveZone(did string, z aqara.Zone, isNew bool) ([]aqara.Zone, error)
	DeleteZone(did string, rangeID int) ([]aqara.Zone, error)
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

// RefreshDevice runs the device's registered Driver.Refresh against Aqara Cloud.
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
	for k, v := range res.Values {
		s.values[did][k] = v
	}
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

func (s *Server) Snapshot() HubSnapshot {
	s.mu.RLock()
	dids := make([]string, 0, len(s.devices))
	for d := range s.devices {
		dids = append(dids, d)
	}
	s.mu.RUnlock()
	sort.Strings(dids)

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
			if ds.Tracking.PeopleCount > maxRoom {
				maxRoom = ds.Tracking.PeopleCount
			}
			if ds.Tracking.MultiplePeople {
				anyMulti = true
			}
		}
	}
	overlaps := s.doors.ActiveOverlaps(now)
	dedup := s.doors.OverlapDedupCount(now, roomPeople)
	total := rawTotal - dedup
	if total < maxRoom {
		total = maxRoom
	}
	if total < 0 {
		total = 0
	}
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
	meta := s.devices[did]
	drv := s.drivers[did]
	vals := make(map[string]any, len(s.values[did])+4)
	for k, v := range s.values[did] {
		vals[k] = v
	}
	attrs := make(map[string]map[string]any, len(s.attrs[did])+2)
	for k, v := range s.attrs[did] {
		attrs[k] = v
	}
	zones := append([]aqara.Zone(nil), s.zones[did]...)
	s.mu.RUnlock()

	var m DeviceMeta
	if meta != nil {
		m = *meta
	} else {
		m = DeviceMeta{DID: did}
	}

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

	backups, _ := aqara.ListBackups(filepath.Join(s.stateDir, "backups", strings.ToLower(m.Serial)), 20)
	if cs, ok := attrs["cloud_status"]; ok {
		cs["backups"] = backups
	}
	zoneLinks := s.correlator.Resolve(did, zones)
	ignored := s.correlator.IgnoredZones(did)
	dp := s.doors.DoorPresence(did, time.Now())
	vals["in_door_zone"] = dp.InDoorZone
	doorAttrs := map[string]any{
		"in_door_zone": dp.InDoorZone,
	}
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

func (s *Server) onTrackEvent(snap tracker.RoomSnapshot) {
	// If exactly one specific local zone entity is ON and exactly one Aqara zone has a radar target,
	// reinforce empirical co-occurrence correlation even when HomeKit fired before cloud streaming started.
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
	meta := s.devices[snap.DID]
	s.mu.RUnlock()

	if s.mqttClient != nil && meta != nil {
		s.mqttClient.PublishRoomSnapshot(meta.Serial, meta.Name, meta.Area, meta.Model, snap)
	}
	hub := s.Snapshot()
	ds := s.deviceState(snap.DID)
	s.broadcast(map[string]any{
		"type":                "device_updated",
		"did":                 snap.DID,
		"device":              ds,
		"total_people_count":  hub.TotalPeopleCount,
		"multiple_people":     hub.MultiplePeople,
		"overlap_dedup_count": hub.OverlapDedupCount,
		"active_overlaps":     hub.ActiveOverlaps,
	})
}

func (s *Server) onTransitionEvent(ev tracker.TransitionEvent) {
	hub := s.Snapshot()
	s.broadcast(map[string]any{
		"type":                "transition",
		"event":               ev,
		"total_people_count":  hub.TotalPeopleCount,
		"multiple_people":     hub.MultiplePeople,
		"overlap_dedup_count": hub.OverlapDedupCount,
		"active_overlaps":     hub.ActiveOverlaps,
	})
}

func (s *Server) broadcast(msg any) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	text := string(raw)
	s.wsMu.RLock()
	clients := make([]*ws.Conn, 0, len(s.wsClients))
	for c := range s.wsClients {
		clients = append(clients, c)
	}
	s.wsMu.RUnlock()

	for _, c := range clients {
		if err := c.WriteText(text); err != nil {
			s.removeWSClient(c)
		}
	}
}

func (s *Server) removeWSClient(c *ws.Conn) {
	s.wsMu.Lock()
	delete(s.wsClients, c)
	s.wsMu.Unlock()
	_ = c.Close()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/drivers", s.handleListDrivers)
	mux.HandleFunc("GET /api/v1/auth/status", s.handleAuthStatus)
	mux.HandleFunc("POST /api/v1/auth/login", s.handleAuthLogin)
	mux.HandleFunc("POST /api/v1/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("GET /api/v1/devices", s.handleListDevices)
	mux.HandleFunc("POST /api/v1/devices", s.handleRegisterDevices)
	mux.HandleFunc("POST /api/v1/devices/{did}/occupancy", s.handleSetOccupancy)
	mux.HandleFunc("POST /api/v1/devices/{did}/targets", s.handleIngestTargets)
	mux.HandleFunc("POST /api/v1/devices/{did}/lease", s.handleViewerLease)
	mux.HandleFunc("POST /api/v1/devices/{did}/refresh", s.handleRefreshDevice)
	mux.HandleFunc("POST /api/v1/devices/{did}/command", s.handleDeviceCommand)
	mux.HandleFunc("POST /api/v1/devices/{did}/zones", s.handleSaveZone)
	mux.HandleFunc("DELETE /api/v1/devices/{did}/zones/{range_id}", s.handleDeleteZone)
	mux.HandleFunc("POST /api/v1/devices/{did}/zones/backup", s.handleBackupZones)
	mux.HandleFunc("POST /api/v1/devices/{did}/zone-links", s.handleSetZoneLink)
	mux.HandleFunc("POST /api/v1/devices/{did}/ignored-zones", s.handleSetIgnoredZones)
	mux.HandleFunc("GET /api/v1/devices/{did}/learning", s.handleGetLearning)
	mux.HandleFunc("POST /api/v1/devices/{did}/learning/apply", s.handleApplyLearning)
	mux.HandleFunc("POST /api/v1/devices/{did}/learning/reset", s.handleResetLearning)
	mux.HandleFunc("POST /api/v1/devices/{did}/doors/apply", s.handleApplyDoors)
	mux.HandleFunc("POST /api/v1/devices/{did}/doors/reset", s.handleResetDoors)
	mux.HandleFunc("GET /api/v1/transitions", s.handleListTransitions)
	mux.HandleFunc("POST /api/v1/config", s.handleUpdateConfig)
	mux.HandleFunc("GET /api/v1/ws", s.handleWS)

	return s.authMiddleware(mux)
}

func (s *Server) handleIndex(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(webUIHTML)
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	if s.apiToken == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/api/v1/health" {
			next.ServeHTTP(w, r)
			return
		}
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if tok != s.apiToken {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	hub := s.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"service":            "lumicore",
		"signed_in":          hub.Session.SignedIn,
		"device_count":       len(hub.Devices),
		"supported_models":   s.registry.AllSupportedModels(),
		"occupancy_gated":    hub.OccupancyGated,
		"total_people_count": hub.TotalPeopleCount,
	})
}

func (s *Server) handleListDrivers(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"drivers":          s.registry.AllInfo(),
		"supported_models": s.registry.AllSupportedModels(),
	})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.cloud.Status())
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Account  string `json:"account"`
		Password string `json:"password"`
		Country  string `json:"country"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	st, err := s.cloud.Login(r.Context(), req.Account, req.Password, req.Country)
	if err != nil {
		code := http.StatusUnauthorized
		var ae *aqara.APIError
		if errors.As(err, &ae) && !ae.HasCode {
			code = http.StatusBadGateway
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	s.live.NotifyAuthRestored()
	go s.refreshAllDevices()
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, _ *http.Request) {
	if err := s.cloud.Logout(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"signed_in": false})
}

func (s *Server) handleListDevices(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.Snapshot())
}

func (s *Server) handleRegisterDevices(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Devices []struct {
			Serial        string                `json:"serial"`
			DID           string                `json:"did"`
			Model         string                `json:"model"`
			Driver        string                `json:"driver"`
			Name          string                `json:"name"`
			Area          string                `json:"area"`
			Occupied      bool                  `json:"occupied"`
			LocalEntities []tracker.LocalEntity `json:"local_entities"`
		} `json:"devices"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	registered := make([]DeviceMeta, 0, len(req.Devices))
	for _, d := range req.Devices {
		id := strings.TrimSpace(d.Serial)
		if id == "" {
			id = strings.TrimSpace(d.DID)
		}
		meta, err := s.RegisterDevice(id, d.Model, d.Driver, d.Name, d.Area, d.Occupied)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if len(d.LocalEntities) > 0 {
			s.correlator.SetLocalEntities(meta.DID, d.LocalEntities)
		}
		registered = append(registered, meta)
	}
	if s.cloud.Status().SignedIn {
		go s.refreshAllDevices()
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": registered})
}

func (s *Server) applyOccupancyUpdate(did string, occupied bool, entityID string, entityOccupied *bool) {
	s.mu.Lock()
	if m, ok := s.devices[did]; ok {
		m.Occupied = occupied
	}
	s.mu.Unlock()
	if entityID != "" && entityOccupied != nil {
		s.correlator.UpdateLocalState(did, entityID, *entityOccupied)
		if *entityOccupied {
			if active := s.live.ActiveRangeIDs(did); len(active) > 0 {
				s.correlator.ObserveLocalOn(did, entityID, active)
			}
		}
	}
	s.live.SetOccupied(did, occupied)
}

func (s *Server) handleSetOccupancy(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	var req struct {
		Occupied       bool   `json:"occupied"`
		EntityID       string `json:"entity_id"`
		EntityOccupied *bool  `json:"entity_occupied"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	s.applyOccupancyUpdate(did, req.Occupied, req.EntityID, req.EntityOccupied)
	writeJSON(w, http.StatusOK, s.live.Snapshot(did))
}

type targetInput struct {
	ID   int     `json:"id"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Unit string  `json:"unit"` // "mm" (default, LD2450/EPL), "cm", "m", or "grid"
}

func normalizeTargetInputs(in []targetInput, defaultUnit string) []aqara.RawTarget {
	out := make([]aqara.RawTarget, 0, len(in))
	for i, t := range in {
		id := t.ID
		if id <= 0 {
			id = i + 1
		}
		unit := strings.TrimSpace(t.Unit)
		if unit == "" {
			unit = strings.TrimSpace(defaultUnit)
		}
		var col, row float64
		switch strings.ToLower(unit) {
		case "grid":
			col, row = t.X, t.Y
		case "m", "meter", "meters":
			col = aqara.GridHalfWidth - t.X/0.5
			row = t.Y / 0.5
		case "cm":
			col, row = aqara.ToGrid(t.X, t.Y)
		default: // "mm" (ESPHome LD2450, Everything Presence Lite, Apollo MTR-1)
			col = aqara.GridHalfWidth - t.X/500.0
			row = t.Y / 500.0
		}
		out = append(out, aqara.RawTarget{
			ID:         id,
			TargetType: aqara.TargetPerson,
			X:          t.X,
			Y:          t.Y,
			Col:        math.Round(col*100) / 100,
			Row:        math.Round(row*100) / 100,
		})
	}
	return out
}

func (s *Server) handleIngestTargets(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	var req struct {
		Unit    string        `json:"unit"`
		Targets []targetInput `json:"targets"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	s.live.IngestLocalFrame(did, normalizeTargetInputs(req.Targets, req.Unit))
	writeJSON(w, http.StatusOK, s.live.Snapshot(did))
}

func (s *Server) handleViewerLease(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	var req struct {
		ViewerID string `json:"viewer_id"`
		Seconds  int    `json:"seconds"`
		Release  bool   `json:"release"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.ViewerID == "" {
		req.ViewerID = "default"
	}
	if req.Release {
		s.live.ReleaseViewer(did, req.ViewerID)
	} else {
		s.live.LeaseViewer(did, req.ViewerID, time.Duration(req.Seconds)*time.Second)
	}
	writeJSON(w, http.StatusOK, s.live.Snapshot(did))
}

func (s *Server) handleRefreshDevice(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	ds, err := s.RefreshDevice(r.Context(), did)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, aqara.ErrAuth) {
			status = http.StatusUnauthorized
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ds)
}

func (s *Server) handleDeviceCommand(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	var req struct {
		Command string         `json:"command"`
		Payload map[string]any `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	switch req.Command {
	case "refresh":
		s.handleRefreshDevice(w, r)
		return
	case "backup_zones":
		s.handleBackupZones(w, r)
		return
	}
	s.mu.RLock()
	drv := s.drivers[did]
	s.mu.RUnlock()
	if drv == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown device"})
		return
	}
	if err := drv.HandleCommand(r.Context(), s.cloud, did, req.Command, req.Payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ds, err := s.RefreshDevice(r.Context(), did)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "refresh_error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ds)
}

func (s *Server) backupDirFor(did string) string {
	s.mu.RLock()
	meta := s.devices[did]
	s.mu.RUnlock()
	folder := strings.TrimPrefix(did, "lumi1.")
	if meta != nil && meta.Serial != "" {
		folder = strings.ToLower(meta.Serial)
	}
	return filepath.Join(s.stateDir, "backups", folder)
}

func (s *Server) autoBackupZones(ctx context.Context, did, reason string) {
	s.mu.RLock()
	drv := s.drivers[did]
	s.mu.RUnlock()
	if lzs, ok := drv.(localZoneStore); ok {
		if zs, err := lzs.LoadZones(did); err == nil && len(zs) > 0 {
			_, _ = aqara.WriteBackup(s.backupDirFor(did), zs, time.Now(), reason)
		}
		return
	}
	zones, err := s.cloud.ListZones(ctx, did)
	if err != nil || len(zones) == 0 {
		return
	}
	_, _ = aqara.WriteBackup(s.backupDirFor(did), zones, time.Now(), reason)
}

func (s *Server) handleSaveZone(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	var req struct {
		Zone  aqara.Zone `json:"zone"`
		IsNew bool       `json:"is_new"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	req.Zone.DeviceID = did
	if err := aqara.ValidateZone(req.Zone, did, req.IsNew); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.autoBackupZones(r.Context(), did, "pre_zone_save")
	s.mu.RLock()
	drv := s.drivers[did]
	s.mu.RUnlock()
	if lzs, ok := drv.(localZoneStore); ok {
		if _, err := lzs.SaveZone(did, req.Zone, req.IsNew); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	} else if err := s.cloud.SetZone(r.Context(), did, req.Zone, req.IsNew); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, aqara.ErrAuth) {
			status = http.StatusUnauthorized
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	ds, err := s.RefreshDevice(r.Context(), did)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "refresh_error": err.Error()})
		return
	}
	// If this edited detection zone is correlated to a HomeKit entity, notify HA so it can sync display name.
	if !req.IsNew && req.Zone.RangeID > 0 && strings.TrimSpace(req.Zone.Name) != "" {
		if linked := s.correlator.LinkedEntityFor(did, ds.Zones, req.Zone.RangeID); linked != "" {
			s.broadcast(map[string]any{
				"type":             "zone_renamed",
				"did":              did,
				"range_id":         req.Zone.RangeID,
				"name":             req.Zone.Name,
				"linked_entity_id": linked,
			})
		}
	}
	writeJSON(w, http.StatusOK, ds)
}

func (s *Server) handleDeleteZone(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	rangeID, err := strconv.Atoi(r.PathValue("range_id"))
	if err != nil || rangeID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid range_id"})
		return
	}
	s.autoBackupZones(r.Context(), did, "pre_zone_delete")
	s.mu.RLock()
	drv := s.drivers[did]
	s.mu.RUnlock()
	if lzs, ok := drv.(localZoneStore); ok {
		if _, err := lzs.DeleteZone(did, rangeID); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	} else if err := s.cloud.DeleteZones(r.Context(), did, []int{rangeID}); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, aqara.ErrAuth) {
			status = http.StatusUnauthorized
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	ds, err := s.RefreshDevice(r.Context(), did)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "refresh_error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ds)
}

func (s *Server) handleBackupZones(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	s.mu.RLock()
	drv := s.drivers[did]
	s.mu.RUnlock()
	var zones []aqara.Zone
	var err error
	if lzs, ok := drv.(localZoneStore); ok {
		zones, err = lzs.LoadZones(did)
	} else {
		zones, err = s.cloud.ListZones(r.Context(), did)
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	name, err := aqara.WriteBackup(s.backupDirFor(did), zones, time.Now(), "manual")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.broadcast(map[string]any{"type": "device_updated", "device": s.deviceState(did)})
	writeJSON(w, http.StatusOK, map[string]any{"backup": name, "zone_count": len(zones)})
}

func (s *Server) handleSetZoneLink(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	var req struct {
		RangeID  int    `json:"range_id"`
		EntityID string `json:"entity_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RangeID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid range_id is required"})
		return
	}
	s.correlator.SetManualLink(did, req.RangeID, req.EntityID)
	ds := s.deviceState(did)
	s.broadcast(map[string]any{"type": "device_updated", "device": ds})
	writeJSON(w, http.StatusOK, ds)
}

func (s *Server) handleSetIgnoredZones(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	var req struct {
		IgnoredZones []string `json:"ignored_zones"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	clean := s.correlator.SetIgnoredZones(did, req.IgnoredZones)
	s.live.SetIgnoredZones(did, clean)
	ds := s.deviceState(did)
	s.broadcast(map[string]any{"type": "device_updated", "device": ds})
	writeJSON(w, http.StatusOK, ds)
}

func (s *Server) handleGetLearning(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	s.mu.RLock()
	drv := s.drivers[did]
	s.mu.RUnlock()
	if drv == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown device"})
		return
	}
	learner, ok := drv.(devices.Learner)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "driver does not implement learning"})
		return
	}
	writeJSON(w, http.StatusOK, learner.Report(did))
}

func (s *Server) handleApplyLearning(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	s.mu.RLock()
	drv := s.drivers[did]
	s.mu.RUnlock()
	if drv == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown device"})
		return
	}
	learner, ok := drv.(devices.Learner)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "driver does not implement learning"})
		return
	}
	var payload map[string]any
	_ = json.NewDecoder(r.Body).Decode(&payload)
	if payload == nil {
		payload = map[string]any{}
	}
	if drv.Info().SupportsLiveTrack {
		s.autoBackupZones(r.Context(), did, "pre_learning_apply")
	}
	if err := learner.ApplyLearned(r.Context(), s.cloud, did, payload); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, aqara.ErrAuth) {
			status = http.StatusUnauthorized
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	ds, err := s.RefreshDevice(r.Context(), did)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "refresh_error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ds)
}

func (s *Server) handleResetLearning(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	s.mu.RLock()
	drv := s.drivers[did]
	s.mu.RUnlock()
	if drv == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown device"})
		return
	}
	learner, ok := drv.(devices.Learner)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "driver does not implement learning"})
		return
	}
	if err := learner.ResetLearned(did); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	ds := s.deviceState(did)
	s.broadcast(map[string]any{"type": "device_updated", "device": ds})
	writeJSON(w, http.StatusOK, ds)
}

func (s *Server) handleApplyDoors(w http.ResponseWriter, r *http.Request) {
	s.handleApplyLearning(w, r)
}

func (s *Server) handleResetDoors(w http.ResponseWriter, r *http.Request) {
	s.handleResetLearning(w, r)
}

func (s *Server) handleListTransitions(w http.ResponseWriter, _ *http.Request) {
	hub := s.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"overlap_dedup":       hub.OverlapDedup,
		"overlap_dedup_count": hub.OverlapDedupCount,
		"active_overlaps":     hub.ActiveOverlaps,
		"recent_transitions":  hub.RecentTransitions,
	})
}

func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OccupancyGated      *bool    `json:"occupancy_gated"`
		OverlapDedup        *bool    `json:"overlap_dedup"`
		MinSeparationBlocks *float64 `json:"min_separation_blocks"`
		DwellIncreaseSec    *int     `json:"dwell_increase_sec"`
		DwellDecreaseSec    *int     `json:"dwell_decrease_sec"`
		StaleTimeoutSec     *int     `json:"stale_timeout_sec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.OccupancyGated != nil {
		s.leases.SetOccupancyGated(*req.OccupancyGated)
	}
	if req.OverlapDedup != nil {
		s.doors.SetOverlapDedup(*req.OverlapDedup)
	}
	var fc tracker.FilterConfig
	if req.MinSeparationBlocks != nil {
		fc.MinSeparationBlocks = *req.MinSeparationBlocks
	}
	if req.DwellIncreaseSec != nil {
		fc.DwellIncrease = time.Duration(*req.DwellIncreaseSec) * time.Second
	}
	if req.DwellDecreaseSec != nil {
		fc.DwellDecrease = time.Duration(*req.DwellDecreaseSec) * time.Second
	}
	if req.StaleTimeoutSec != nil {
		fc.StaleTimeout = time.Duration(*req.StaleTimeoutSec) * time.Second
	}
	s.live.UpdateFilterConfig(fc)
	s.broadcast(map[string]any{"type": "snapshot", "hub": s.Snapshot()})
	writeJSON(w, http.StatusOK, s.Snapshot())
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := ws.Upgrade(w, r)
	if err != nil {
		return
	}
	s.wsMu.Lock()
	s.wsClients[conn] = struct{}{}
	s.wsMu.Unlock()
	defer s.removeWSClient(conn)

	initPayload, _ := json.Marshal(map[string]any{"type": "snapshot", "hub": s.Snapshot()})
	if err := conn.WriteText(string(initPayload)); err != nil {
		return
	}

	for {
		msg, err := conn.ReadText(60 * time.Second)
		if err != nil {
			if err := conn.Ping(); err != nil {
				return
			}
			continue
		}
		var cmd struct {
			Type           string        `json:"type"`
			DID            string        `json:"did"`
			Occupied       bool          `json:"occupied"`
			EntityID       string        `json:"entity_id"`
			EntityOccupied *bool         `json:"entity_occupied"`
			Unit           string        `json:"unit"`
			Targets        []targetInput `json:"targets"`
		}
		if json.Unmarshal([]byte(msg), &cmd) == nil && cmd.DID != "" {
			switch cmd.Type {
			case "occupancy":
				s.applyOccupancyUpdate(cmd.DID, cmd.Occupied, cmd.EntityID, cmd.EntityOccupied)
			case "targets":
				s.live.IngestLocalFrame(cmd.DID, normalizeTargetInputs(cmd.Targets, cmd.Unit))
			}
		}
	}
}

func (s *Server) refreshAllDevices() {
	s.mu.RLock()
	dids := make([]string, 0, len(s.devices))
	for d := range s.devices {
		dids = append(dids, d)
	}
	s.mu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, did := range dids {
		if _, err := s.RefreshDevice(ctx, did); err != nil {
			s.log.Warn("device refresh failed", "did", did, "err", err)
			if errors.Is(err, aqara.ErrAuth) {
				return
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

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
