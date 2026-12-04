package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/charles-d-burton/lumicore/internal/aqara"
	"github.com/charles-d-burton/lumicore/internal/devices"
)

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
			s.refreshBackups(did)
		}
		return
	}
	zones, err := s.cloud.ListZones(ctx, did)
	if err != nil || len(zones) == 0 {
		return
	}
	_, _ = aqara.WriteBackup(s.backupDirFor(did), zones, time.Now(), reason)
	s.refreshBackups(did)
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
	s.refreshBackups(did)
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

func (s *Server) lookupLearner(w http.ResponseWriter, did string) (devices.Driver, devices.Learner, bool) {
	s.mu.RLock()
	drv := s.drivers[did]
	s.mu.RUnlock()
	if drv == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown device"})
		return nil, nil, false
	}
	learner, ok := drv.(devices.Learner)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "driver does not implement learning"})
		return nil, nil, false
	}
	return drv, learner, true
}

func (s *Server) handleGetLearning(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	_, learner, ok := s.lookupLearner(w, did)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, learner.Report(did))
}

func (s *Server) handleApplyLearning(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	drv, learner, ok := s.lookupLearner(w, did)
	if !ok {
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
	_, learner, ok := s.lookupLearner(w, did)
	if !ok {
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

func (s *Server) handleResetFurniture(w http.ResponseWriter, r *http.Request) {
	did := r.PathValue("did")
	s.doors.ResetFurniture(did)
	ds := s.deviceState(did)
	s.broadcast(map[string]any{"type": "device_updated", "device": ds})
	writeJSON(w, http.StatusOK, ds)
}
