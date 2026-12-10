package vehicles

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/freebeamer/core/pkg/telemetry"
	"github.com/google/uuid"
)

const maxReadingsPage = 5000

func (s *Server) routeLive() {
	m := s.mux
	m.HandleFunc("GET /v1/vehicles/{vehicle}/live-sessions", s.member("live.read", s.listLiveSessions))
	m.HandleFunc("POST /v1/vehicles/{vehicle}/live-sessions", s.member("live.record", s.startLiveSession))
	m.HandleFunc("GET /v1/vehicles/{vehicle}/live-sessions/{session}", s.member("live.read", s.getLiveSession))
	m.HandleFunc("POST /v1/vehicles/{vehicle}/live-sessions/{session}/end", s.member("live.record", s.endLiveSession))
	m.HandleFunc("GET /v1/vehicles/{vehicle}/live-sessions/{session}/readings", s.member("live.read", s.listReadings))
}

func liveError(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, ErrSessionEnded) {
		writeError(w, http.StatusConflict, "session_ended", err.Error())
		return true
	}
	return storeError(w, r, err)
}

func sessionPath(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	vid, ok := vehicleID(w, r)
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	// Accept the session ID both as a UUID and in its 32-hex telemetry form.
	sid, err := uuid.Parse(r.PathValue("session"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "")
		return uuid.Nil, uuid.Nil, false
	}
	return vid, sid, true
}

type startLiveRequest struct {
	MapIteration *int   `json:"map_iteration,omitempty"`
	Notes        string `json:"notes,omitempty"`
}

type startLiveResponse struct {
	Session LiveSession `json:"session"`
	// Telemetry is what the phone sends as every sample's "session":
	// telemetry.Session with the ID, catalog and the vehicle claim.
	Telemetry telemetry.Session `json:"telemetry_session"`
	Warnings  []string          `json:"warnings"`
}

func (s *Server) startLiveSession(w http.ResponseWriter, r *http.Request, c caller) {
	vid, ok := vehicleID(w, r)
	if !ok {
		return
	}
	var req startLiveRequest
	if r.ContentLength != 0 && !decode(w, r, &req, 16<<10) {
		return
	}
	ls, v, err := s.store.StartLiveSession(r.Context(), c.garageID, vid, NewLiveSession{MapIteration: req.MapIteration, Notes: req.Notes, TechnicianID: c.accountID, TechnicianName: c.name})
	if liveError(w, r, err) {
		return
	}
	resp := startLiveResponse{Session: ls, Telemetry: ls.TelemetrySession(v), Warnings: []string{}}
	if v.ECUModel.TelemetryCatalogID == "" {
		resp.Warnings = append(resp.Warnings, "no live-data catalog is established for "+v.ECUModel.Vendor+" "+v.ECUModel.Family+"; readings use "+ls.CatalogID+" and may not mean the same on this ECU")
	}
	if s.ingester == nil {
		resp.Warnings = append(resp.Warnings, "this server isn't connected to a relay: readings will not be recorded")
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) listLiveSessions(w http.ResponseWriter, r *http.Request, c caller) {
	vid, ok := vehicleID(w, r)
	if !ok {
		return
	}
	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeError(w, http.StatusBadRequest, "invalid", "limit must be 1–500")
			return
		}
		limit = n
	}
	list, err := s.store.LiveSessions(r.Context(), c.garageID, vid, limit)
	if !liveError(w, r, err) {
		writeJSON(w, http.StatusOK, map[string]any{"live_sessions": list})
	}
}

func (s *Server) getLiveSession(w http.ResponseWriter, r *http.Request, c caller) {
	vid, sid, ok := sessionPath(w, r)
	if !ok {
		return
	}
	ls, err := s.store.LiveSession(r.Context(), c.garageID, vid, sid)
	if !liveError(w, r, err) {
		writeJSON(w, http.StatusOK, ls)
	}
}

func (s *Server) endLiveSession(w http.ResponseWriter, r *http.Request, c caller) {
	vid, sid, ok := sessionPath(w, r)
	if !ok {
		return
	}
	ls, err := s.store.EndLiveSession(r.Context(), c.garageID, vid, sid, c.accountID)
	if !liveError(w, r, err) {
		writeJSON(w, http.StatusOK, ls)
	}
}

func (s *Server) listReadings(w http.ResponseWriter, r *http.Request, c caller) {
	vid, sid, ok := sessionPath(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	after := int64(-1)
	if v := q.Get("after_sequence"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "invalid", "after_sequence must be a sequence number")
			return
		}
		after = n
	}
	limit := 1000
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxReadingsPage {
			writeError(w, http.StatusBadRequest, "invalid", "limit must be 1–5000")
			return
		}
		limit = n
	}
	list, more, err := s.store.Readings(r.Context(), c.garageID, vid, sid, after, limit)
	if !liveError(w, r, err) {
		writeJSON(w, http.StatusOK, map[string]any{"readings": list, "more": more})
	}
}
