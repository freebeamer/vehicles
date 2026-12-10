package vehicles

import (
	"errors"
	"net/http"

	"github.com/freebeamer/vehicles/federation"
	"github.com/google/uuid"
)

func (s *Server) routeTransfers() {
	m := s.mux
	// Members of this server's federated garage, with account tokens.
	m.HandleFunc("POST /v1/transfers", s.member("vehicles.transfer", s.federatedGarage(s.postTransfer)))
	m.HandleFunc("GET /v1/transfers", s.member("vehicles.read", s.federatedGarage(s.listTransfers)))
	m.HandleFunc("GET /v1/transfers/{transfer}", s.member("vehicles.read", s.federatedGarage(s.getTransfer)))
	m.HandleFunc("POST /v1/transfers/{transfer}/approve", s.member("vehicles.transfer.approve", s.federatedGarage(s.approve)))
	m.HandleFunc("POST /v1/transfers/{transfer}/decline", s.member("vehicles.transfer.approve", s.federatedGarage(s.decline)))
	m.HandleFunc("POST /v1/vehicles/seed", s.member("vehicles.transfer", s.federatedGarage(s.postSeed)))
	m.HandleFunc("GET /v1/federation/peers", s.member("garage.manage", s.federatedGarage(s.listPeers)))
	m.HandleFunc("POST /v1/federation/peers/block", s.member("garage.manage", s.federatedGarage(s.blockPeer(true))))
	m.HandleFunc("POST /v1/federation/peers/unblock", s.member("garage.manage", s.federatedGarage(s.blockPeer(false))))
	m.HandleFunc("POST /v1/federation/peers/accept-key", s.member("garage.manage", s.federatedGarage(s.acceptKey)))

	// Other servers, with signed calls; account tokens are never accepted.
	m.HandleFunc("POST /federation/v1/transfer-requests", s.acceptingTransfers(s.federated(64<<10, s.receiveTransferRequest)))
	m.HandleFunc("POST /federation/v1/transfer-requests/{transfer}/decision", s.federated(16<<10, s.receiveDecision))
	m.HandleFunc("GET /federation/v1/bundles/{transfer}/manifest", s.federated(0, s.serveManifest))
	m.HandleFunc("GET /federation/v1/bundles/{transfer}/blobs/{sha256}", s.federated(0, s.serveBundleBlob))
}

// federatedGarage refuses callers outside the garage this server
// federates for.
func (s *Server) federatedGarage(next memberHandler) memberHandler {
	return func(w http.ResponseWriter, r *http.Request, c caller) {
		if s.fed == nil || c.garageID != s.fed.GarageID {
			writeError(w, http.StatusConflict, "federation_unavailable", ErrFederationOff.Error())
			return
		}
		next(w, r, c)
	}
}

// acceptingTransfers answers 403 transfers_disabled while the garage has
// incoming requests turned off, before the body is read.
func (s *Server) acceptingTransfers(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.fed == nil {
			writeError(w, http.StatusNotFound, "not_found", "")
			return
		}
		on, err := s.fed.Settings.IncomingTransfersEnabled(r.Context(), s.fed.GarageID)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "try again later")
			return
		}
		if !on {
			writeError(w, http.StatusForbidden, "transfers_disabled", "this garage doesn't accept transfer requests")
			return
		}
		next(w, r)
	}
}

func transferError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrTransfersOff):
		writeError(w, http.StatusConflict, "transfers_disabled", err.Error())
	case errors.Is(err, ErrPeerKeyChanged):
		writeError(w, http.StatusConflict, "peer_key_changed", err.Error())
	case errors.Is(err, ErrPeerBlocked):
		writeError(w, http.StatusConflict, "peer_blocked", err.Error())
	case errors.Is(err, ErrSelf):
		writeError(w, http.StatusBadRequest, "invalid", err.Error())
	case errors.Is(err, federation.ErrNotFederated), errors.Is(err, ErrPeerRefused), errors.Is(err, ErrTooManyRequests):
		writeError(w, http.StatusBadGateway, "peer_refused", err.Error())
	case errors.Is(err, ErrTransferState):
		writeError(w, http.StatusConflict, "transfer_state", err.Error())
	case errors.Is(err, ErrBundleExpired):
		writeError(w, http.StatusGone, "bundle_expired", err.Error())
	case errors.Is(err, ErrSeeded):
		writeError(w, http.StatusConflict, "already_seeded", err.Error())
	case errors.Is(err, ErrBadBundle), errors.Is(err, federation.ErrManifestSignature):
		writeError(w, http.StatusBadGateway, "bad_bundle", err.Error())
	case errors.Is(err, federation.ErrUnreachable):
		writeError(w, http.StatusBadGateway, "peer_unreachable", "could not reach the other garage's server")
	case errors.Is(err, federation.ErrPeerURL):
		writeError(w, http.StatusBadRequest, "invalid", err.Error())
	default:
		storeError(w, r, err)
	}
}

func (s *Server) postTransfer(w http.ResponseWriter, r *http.Request, c caller) {
	var req TransferRequest
	if !decode(w, r, &req, 16<<10) {
		return
	}
	t, err := s.requestTransfer(r.Context(), c, req)
	if err != nil {
		transferError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, t)
}

func (s *Server) listTransfers(w http.ResponseWriter, r *http.Request, c caller) {
	dir := r.URL.Query().Get("direction")
	if dir != "in" && dir != "out" {
		writeError(w, http.StatusBadRequest, "invalid", "direction must be in or out")
		return
	}
	list, err := s.store.Transfers(r.Context(), c.garageID, dir)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, map[string]any{"transfers": list})
	}
}

func transferID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("transfer"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "")
		return uuid.Nil, false
	}
	return id, true
}

func (s *Server) getTransfer(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := transferID(w, r)
	if !ok {
		return
	}
	t, err := s.store.Transfer(r.Context(), c.garageID, id)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, t)
	}
}

func (s *Server) approve(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := transferID(w, r)
	if !ok {
		return
	}
	var req struct {
		Scope Scope `json:"scope"`
	}
	if !decode(w, r, &req, 4<<10) {
		return
	}
	if req.Scope == (Scope{}) {
		writeError(w, http.StatusBadRequest, "invalid", "choose what to send: profile, maps, definitions and/or readings")
		return
	}
	t, err := s.decideTransfer(r.Context(), c, id, true, req.Scope)
	if err != nil {
		transferError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) decline(w http.ResponseWriter, r *http.Request, c caller) {
	id, ok := transferID(w, r)
	if !ok {
		return
	}
	t, err := s.decideTransfer(r.Context(), c, id, false, Scope{})
	if err != nil {
		transferError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) postSeed(w http.ResponseWriter, r *http.Request, c caller) {
	var req struct {
		TransferID uuid.UUID `json:"transfer_id"`
	}
	if !decode(w, r, &req, 4<<10) {
		return
	}
	v, err := s.seed(r.Context(), c, req.TransferID)
	if err != nil {
		transferError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) listPeers(w http.ResponseWriter, r *http.Request, c caller) {
	list, err := s.store.Peers(r.Context())
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, map[string]any{"peers": list})
	}
}

func (s *Server) blockPeer(block bool) memberHandler {
	return func(w http.ResponseWriter, r *http.Request, c caller) {
		var req struct {
			ServerURL string `json:"server_url"`
		}
		if !decode(w, r, &req, 4<<10) {
			return
		}
		url, err := s.fed.Allow.CanonicalURL(req.ServerURL)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		p, err := s.store.BlockPeer(r.Context(), url, block, c.accountID)
		if !storeError(w, r, err) {
			writeJSON(w, http.StatusOK, p)
		}
	}
}

func (s *Server) acceptKey(w http.ResponseWriter, r *http.Request, c caller) {
	var req struct {
		ServerURL string `json:"server_url"`
		KeyID     string `json:"key_id"`
	}
	if !decode(w, r, &req, 4<<10) {
		return
	}
	url, err := s.fed.Allow.CanonicalURL(req.ServerURL)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	p, err := s.store.AcceptPeerKey(r.Context(), url, req.KeyID)
	if !storeError(w, r, err) {
		writeJSON(w, http.StatusOK, p)
	}
}
