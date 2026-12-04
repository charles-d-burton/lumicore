package server

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/charles-d-burton/lumicore/internal/ws"
)

func (s *Server) broadcast(msg any) {
	s.wsMu.RLock()
	if len(s.wsClients) == 0 {
		s.wsMu.RUnlock()
		return
	}
	clients := make([]*ws.Conn, 0, len(s.wsClients))
	for c := range s.wsClients {
		clients = append(clients, c)
	}
	s.wsMu.RUnlock()

	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	for _, c := range clients {
		if err := c.WriteTextBytes(raw); err != nil {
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
	if err := conn.WriteTextBytes(initPayload); err != nil {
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
