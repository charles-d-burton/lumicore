package server

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/tracker"
)

// Handler returns the HTTP router wrapped with optional Bearer token auth.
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
	mux.HandleFunc("POST /api/v1/devices/{did}/furniture/reset", s.handleResetFurniture)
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
	go s.refreshAllDevices(s.baseContext())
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
		go s.refreshAllDevices(s.baseContext())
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
	Unit string  `json:"unit"`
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
		default:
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
	snap := s.Snapshot()
	s.broadcast(map[string]any{"type": "snapshot", "hub": snap})
	writeJSON(w, http.StatusOK, snap)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
