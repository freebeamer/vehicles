package vehicles

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freebeamer/accounts/pkg/token"
	"github.com/freebeamer/core/pkg/types"
	"github.com/google/uuid"
)

// Verifier checks access tokens; *token.RemoteVerifier in production.
type Verifier interface {
	Verify(ctx context.Context, raw string) (token.Claims, error)
}

type Config struct {
	Store    *Store
	Blobs    *BlobStore
	Verifier Verifier
	// Ingester, if set, records live readings; nil means no relay.
	Ingester *Ingester
	// Federation, if set, turns on history transfers with other servers.
	Federation *FederationConfig
}

type Server struct {
	store    *Store
	blobs    *BlobStore
	verifier Verifier
	ingester *Ingester
	fed      *fed
	mux      *http.ServeMux
}

func NewServer(cfg Config) (*Server, error) {
	if cfg.Store == nil || cfg.Blobs == nil || cfg.Verifier == nil {
		return nil, errors.New("vehicles: store, blob store and verifier are required")
	}
	f, err := newFed(cfg.Federation)
	if err != nil {
		return nil, err
	}
	s := &Server{store: cfg.Store, blobs: cfg.Blobs, verifier: cfg.Verifier, ingester: cfg.Ingester, fed: f, mux: http.NewServeMux()}
	m := s.mux
	m.HandleFunc("GET /healthz", s.healthz)
	m.HandleFunc("GET /v1/ecu-models", s.member("", s.listECUModels))
	m.HandleFunc("GET /v1/vehicles", s.member("vehicles.read", s.listVehicles))
	m.HandleFunc("POST /v1/vehicles", s.member("vehicles.write", s.registerVehicle))
	m.HandleFunc("GET /v1/vehicles/{vehicle}", s.member("vehicles.read", s.getVehicle))
	m.HandleFunc("PUT /v1/vehicles/{vehicle}", s.member("vehicles.write", s.updateVehicle))
	m.HandleFunc("POST /v1/vehicles/{vehicle}/archive", s.member("vehicles.write", s.archiveVehicle))
	m.HandleFunc("POST /v1/vehicles/{vehicle}/restore", s.member("vehicles.write", s.restoreVehicle))
	m.HandleFunc("GET /v1/vehicles/{vehicle}/profile", s.member("vehicles.read", s.getProfile))
	m.HandleFunc("PUT /v1/vehicles/{vehicle}/profile", s.member("vehicles.write", s.setProfile))
	s.routeIterations()
	s.routeLive()
	s.routeTransfers()
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) Serve(ctx context.Context, addr string) error {
	srv := &http.Server{Addr: addr, Handler: s.mux, ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

// ---- plumbing ----

type errorBody struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorBody{Error: code, Message: message})
}

// internalError logs only the route and error, never request bodies:
// they can hold VINs.
func internalError(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("vehicles: %s %s: %v", r.Method, r.URL.Path, err)
	writeError(w, http.StatusInternalServerError, "internal", "")
}

func decode(w http.ResponseWriter, r *http.Request, into any, limit int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return false
	}
	return true
}

// caller is the authenticated member a request acts for. Everything is
// scoped to the garage in their token; a vehicle of another garage is
// reported as not found.
type caller struct {
	garageID  uuid.UUID
	accountID uuid.UUID
	name      string // display name, for the record of who did the work
}

type memberHandler func(w http.ResponseWriter, r *http.Request, c caller)

// member verifies the access token and, when right is set, that the
// token grants it.
func (s *Server) member(right string, next memberHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || raw == "" {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing bearer token")
			return
		}
		claims, err := s.verifier.Verify(r.Context(), raw)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired access token")
			return
		}
		garageID, gerr := uuid.Parse(claims.GarageID)
		accountID, aerr := uuid.Parse(claims.AccountID)
		if gerr != nil || aerr != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "")
			return
		}
		if right != "" && !claims.Has(right) {
			writeError(w, http.StatusForbidden, "forbidden", "requires "+right)
			return
		}
		name := strings.TrimSpace(claims.Name)
		if len(name) > 200 {
			name = name[:200]
		}
		next(w, r, caller{garageID: garageID, accountID: accountID, name: name})
	}
}

func storeError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "")
	case errors.Is(err, ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid", err.Error())
	case errors.Is(err, ErrDuplicateVIN):
		writeError(w, http.StatusConflict, "duplicate_vin", err.Error())
	case errors.Is(err, ErrArchived):
		writeError(w, http.StatusConflict, "archived", "archived vehicles are read-only; restore it first")
	case errors.Is(err, ErrProfileMismatch):
		writeError(w, http.StatusUnprocessableEntity, "profile_mismatch", err.Error())
	default:
		internalError(w, r, err)
	}
	return true
}

func vehicleID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("vehicle"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "")
		return uuid.Nil, false
	}
	return id, true
}

// ---- handlers ----

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database_unavailable", "")
		return
	}
	health := map[string]string{"status": "ok", "live_ingest": s.ingester.Status(), "federation": "disabled"}
	if s.fed != nil {
		health["federation"], health["federation_key_id"] = "enabled", s.fed.signer.KeyID()
	}
	writeJSON(w, http.StatusOK, health)
}

func (s *Server) listECUModels(w http.ResponseWriter, r *http.Request, c caller) {
	models, err := s.store.ECUModels(r.Context())
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, map[string]any{"ecu_models": models})
	}
}

func (s *Server) listVehicles(w http.ResponseWriter, r *http.Request, c caller) {
	q := r.URL.Query()
	f := VehicleFilter{VIN: q.Get("vin"), Search: q.Get("q"), IncludeArchived: q.Get("include_archived") == "true"}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeError(w, http.StatusBadRequest, "invalid", "limit must be 1–500")
			return
		}
		f.Limit = n
	}
	list, err := s.store.Vehicles(r.Context(), c.garageID, f)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, map[string]any{"vehicles": list})
	}
}

func (s *Server) registerVehicle(w http.ResponseWriter, r *http.Request, c caller) {
	var d VehicleDetails
	if !decode(w, r, &d, 16<<10) {
		return
	}
	v, err := s.store.RegisterVehicle(r.Context(), c.garageID, d, c.accountID)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusCreated, v)
	}
}

func (s *Server) getVehicle(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := vehicleID(w, r)
	if !ok {
		return
	}
	v, err := s.store.Vehicle(r.Context(), c.garageID, id)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, v)
	}
}

func (s *Server) updateVehicle(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := vehicleID(w, r)
	if !ok {
		return
	}
	var d VehicleDetails
	if !decode(w, r, &d, 16<<10) {
		return
	}
	v, err := s.store.UpdateVehicle(r.Context(), c.garageID, id, d, c.accountID)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, v)
	}
}

func (s *Server) archiveVehicle(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := vehicleID(w, r)
	if !ok {
		return
	}
	v, err := s.store.ArchiveVehicle(r.Context(), c.garageID, id, c.accountID)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, v)
	}
}

func (s *Server) restoreVehicle(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := vehicleID(w, r)
	if !ok {
		return
	}
	v, err := s.store.RestoreVehicle(r.Context(), c.garageID, id, c.accountID)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, v)
	}
}

func (s *Server) getProfile(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := vehicleID(w, r)
	if !ok {
		return
	}
	p, err := s.store.Profile(r.Context(), c.garageID, id)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, p)
	}
}

type profileRequest struct {
	// BindingProfile is a core vehicle profile; null clears it.
	BindingProfile *types.VehicleProfile `json:"binding_profile"`
}

func (s *Server) setProfile(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := vehicleID(w, r)
	if !ok {
		return
	}
	var req profileRequest
	if !decode(w, r, &req, 1<<20) {
		return
	}
	p, err := s.store.SetBindingProfile(r.Context(), c.garageID, id, req.BindingProfile, c.accountID)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, p)
	}
}
