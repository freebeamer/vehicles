package vehicles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/freebeamer/vehicles/federation"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// A transfer has the same ID on both servers. At the requester (B) its
// direction is "out"; at the holder (A) it is "in".
//
//	out: sent → approved → seeded, or sent → declined | expired
//	in:  pending → approved | declined | expired (unanswered)
type Transfer struct {
	ID                uuid.UUID  `json:"id"`
	Direction         string     `json:"direction"`
	PeerServerURL     string     `json:"peer_server_url"`
	PeerGarageName    string     `json:"peer_garage_name"`
	VIN               string     `json:"vin"`
	Message           string     `json:"message"`
	RequestedBy       *uuid.UUID `json:"requested_by,omitempty"`
	RequesterName     string     `json:"requester_name,omitempty"`
	Status            string     `json:"status"`
	VehicleID         *uuid.UUID `json:"vehicle_id,omitempty"`
	VehicleLabel      string     `json:"vehicle_label,omitempty"`
	Scope             *Scope     `json:"scope,omitempty"`
	DecidedBy         *uuid.UUID `json:"decided_by,omitempty"`
	BundleExpiresAt   *time.Time `json:"bundle_expires_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	DecidedAt         *time.Time `json:"decided_at,omitempty"`
	DecisionDelivered *bool      `json:"decision_delivered,omitempty"` // in: the requester has our answer
	SeededAt          *time.Time `json:"seeded_at,omitempty"`

	manifestSHA string
	manifestSig []byte
	garageID    uuid.UUID
}

// Scope is what an approval sends. Definitions need maps.
type Scope struct {
	Profile     bool `json:"profile"`
	Maps        bool `json:"maps"`
	Definitions bool `json:"definitions"`
	Readings    bool `json:"readings"`
}

var (
	ErrFederationOff    = errors.New("vehicles: history transfers aren't set up for this garage on this server")
	ErrTransferState    = errors.New("vehicles: the transfer isn't in a state that allows that")
	ErrBundleExpired    = errors.New("vehicles: the approved history is no longer available; ask again")
	ErrTransfersOff     = errors.New("vehicles: that garage doesn't accept transfer requests")
	ErrPeerRefused      = errors.New("vehicles: that garage refused the request")
	ErrSelf             = errors.New("vehicles: that is this server")
	ErrTooManyRequests  = errors.New("vehicles: too many transfer requests from that server")
	maxRequestsPerHour  = 30
	transferMessageMax  = 2000
	outUnansweredExpiry = 30 * 24 * time.Hour
)

const transferColumns = `t.id, t.direction, t.peer_server_url, p.garage_name, t.vin, t.message, t.requested_by, t.requester_name,
	t.status, t.vehicle_id, COALESCE(v.label, ''), t.scope_json, t.decided_by, t.bundle_expires_at, t.created_at, t.decided_at,
	t.decision_delivered_at, t.seeded_at, COALESCE(t.manifest_sha256, ''), t.manifest_signature, t.garage_id`

const transferFrom = ` FROM vehicle_transfers t
	JOIN federation_peers p ON p.server_url = t.peer_server_url
	LEFT JOIN vehicles v ON v.id = t.vehicle_id `

func scanTransfer(row pgx.Row) (Transfer, error) {
	var t Transfer
	var scope []byte
	var delivered *time.Time
	err := row.Scan(&t.ID, &t.Direction, &t.PeerServerURL, &t.PeerGarageName, &t.VIN, &t.Message, &t.RequestedBy, &t.RequesterName,
		&t.Status, &t.VehicleID, &t.VehicleLabel, &scope, &t.DecidedBy, &t.BundleExpiresAt, &t.CreatedAt, &t.DecidedAt,
		&delivered, &t.SeededAt, &t.manifestSHA, &t.manifestSig, &t.garageID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Transfer{}, ErrNotFound
	}
	if err != nil {
		return Transfer{}, err
	}
	if scope != nil {
		t.Scope = &Scope{}
		if err := json.Unmarshal(scope, t.Scope); err != nil {
			return Transfer{}, err
		}
	}
	if t.Direction == "in" && t.DecidedAt != nil {
		d := delivered != nil
		t.DecisionDelivered = &d
	}
	return t, nil
}

// Transfer returns one of a garage's transfers. Incoming requests that
// matched none of its vehicles are not shown, so nobody at the garage
// learns which VINs were asked about.
func (s *Store) Transfer(ctx context.Context, garageID, id uuid.UUID) (Transfer, error) {
	return scanTransfer(s.pool.QueryRow(ctx, `SELECT `+transferColumns+transferFrom+`
		WHERE t.garage_id = $1 AND t.id = $2 AND (t.direction = 'out' OR t.vehicle_id IS NOT NULL)`, garageID, id))
}

func (s *Store) Transfers(ctx context.Context, garageID uuid.UUID, direction string) ([]Transfer, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+transferColumns+transferFrom+`
		WHERE t.garage_id = $1 AND t.direction = $2 AND (t.direction = 'out' OR t.vehicle_id IS NOT NULL)
		ORDER BY t.created_at DESC LIMIT 500`, garageID, direction)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Transfer{}
	for rows.Next() {
		t, err := scanTransfer(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

// transferForPeer finds a transfer by ID as seen by the peer it is with.
func (s *Store) transferForPeer(ctx context.Context, id uuid.UUID, direction, peer string) (Transfer, error) {
	return scanTransfer(s.pool.QueryRow(ctx, `SELECT `+transferColumns+transferFrom+`
		WHERE t.id = $1 AND t.direction = $2 AND t.peer_server_url = $3`, id, direction, peer))
}

// ---- B: asking for a car's history ----

type TransferRequest struct {
	VIN             string `json:"vin"`
	SourceServerURL string `json:"source_server_url"`
	Message         string `json:"message"`
}

// federationWire is what servers send each other.
type wireTransferRequest struct {
	ID            uuid.UUID `json:"id"`
	VIN           string    `json:"vin"`
	Message       string    `json:"message"`
	RequesterName string    `json:"requester_name"`
}

type wireDecision struct {
	Status          string     `json:"status"` // approved | declined
	BundleExpiresAt *time.Time `json:"bundle_expires_at,omitempty"`
}

func (s *Server) requestTransfer(ctx context.Context, c caller, in TransferRequest) (Transfer, error) {
	f := s.fed
	vin, err := NormalizeVIN(in.VIN)
	if err != nil || vin == "" {
		return Transfer{}, fmt.Errorf("%w: a valid 17-character VIN is required", ErrInvalid)
	}
	message := strings.TrimSpace(in.Message)
	if len(message) > transferMessageMax {
		return Transfer{}, fmt.Errorf("%w: the message is limited to %d characters", ErrInvalid, transferMessageMax)
	}
	source, err := f.Allow.CanonicalURL(in.SourceServerURL)
	if err != nil {
		return Transfer{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if source == f.ServerURL {
		return Transfer{}, ErrSelf
	}
	peer, identity, err := s.contactPeer(ctx, source)
	if err != nil {
		return Transfer{}, err
	}
	if identity.Transfers == "disabled" {
		return Transfer{}, ErrTransfersOff
	}
	id := uuid.New()
	if _, err := s.store.pool.Exec(ctx, `INSERT INTO vehicle_transfers (id, garage_id, direction, peer_server_url, vin, message, requested_by, requester_name, status, created_at)
		VALUES ($1, $2, 'out', $3, $4, $5, $6, $7, 'sent', $8)`, id, c.garageID, source, vin, message, c.accountID, c.name, f.now()); err != nil {
		return Transfer{}, err
	}
	resp, err := s.signedCall(ctx, peer, http.MethodPost, "/federation/v1/transfer-requests",
		wireTransferRequest{ID: id, VIN: vin, Message: message, RequesterName: c.name}, 64<<10)
	if err == nil && resp.Status != http.StatusAccepted {
		var e errorBody
		json.Unmarshal(resp.Body, &e)
		switch {
		case resp.Status == http.StatusForbidden && e.Error == "transfers_disabled":
			err = ErrTransfersOff
		case resp.Status == http.StatusUnauthorized && e.Error == "peer_key_changed":
			err = fmt.Errorf("%w: that garage has yet to accept this server's new key", ErrPeerRefused)
		case resp.Status == http.StatusTooManyRequests:
			err = ErrTooManyRequests
		default:
			err = fmt.Errorf("%w (%d %s)", ErrPeerRefused, resp.Status, e.Error)
		}
	}
	if err != nil {
		// Nothing was asked: forget it.
		s.store.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM vehicle_transfers WHERE id = $1`, id)
		return Transfer{}, err
	}
	return s.store.Transfer(ctx, c.garageID, id)
}

// ---- A: receiving a request ----

// receiveTransferRequest stores a request whether or not the VIN is one
// of ours: the answer is always 202, and an unmatched request is declined
// only when unanswered ones are, so the requester can't tell.
func (s *Server) receiveTransferRequest(w http.ResponseWriter, r *http.Request, p Peer, body []byte) {
	ctx := r.Context()
	f := s.fed
	var req wireTransferRequest
	if err := json.Unmarshal(body, &req); err != nil || req.ID == uuid.Nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request")
		return
	}
	vin, err := NormalizeVIN(req.VIN)
	if err != nil || vin == "" {
		writeError(w, http.StatusBadRequest, "invalid", "invalid VIN")
		return
	}
	message, name := strings.TrimSpace(req.Message), strings.TrimSpace(req.RequesterName)
	if len(message) > transferMessageMax {
		message = message[:transferMessageMax]
	}
	if len(name) > 200 {
		name = name[:200]
	}
	now := f.now()
	var recent int
	if err := s.store.pool.QueryRow(ctx, `SELECT count(*) FROM vehicle_transfers WHERE direction = 'in' AND peer_server_url = $1 AND created_at > $2`,
		p.ServerURL, now.Add(-time.Hour)).Scan(&recent); err != nil {
		internalError(w, r, err)
		return
	}
	if recent >= maxRequestsPerHour {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many transfer requests; try again later")
		return
	}
	var vehicleID *uuid.UUID
	var vid uuid.UUID
	err = s.store.pool.QueryRow(ctx, `SELECT id FROM vehicles WHERE garage_id = $1 AND vin = $2 AND archived_at IS NULL`, f.GarageID, vin).Scan(&vid)
	switch {
	case err == nil:
		vehicleID = &vid
	case !errors.Is(err, pgx.ErrNoRows):
		internalError(w, r, err)
		return
	}
	tag, err := s.store.pool.Exec(ctx, `INSERT INTO vehicle_transfers (id, garage_id, direction, peer_server_url, vin, message, requester_name, status, vehicle_id, created_at)
		VALUES ($1, $2, 'in', $3, $4, $5, $6, 'pending', $7, $8) ON CONFLICT (id) DO NOTHING`,
		req.ID, f.GarageID, p.ServerURL, vin, message, name, vehicleID, now)
	if err != nil {
		internalError(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		// A retry of the same request is fine; any other clash is not.
		if _, err := s.store.transferForPeer(ctx, req.ID, "in", p.ServerURL); err != nil {
			writeError(w, http.StatusConflict, "conflict", "")
			return
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "received"})
}

// ---- A: deciding ----

func (s *Server) decideTransfer(ctx context.Context, c caller, id uuid.UUID, approve bool, scope Scope) (Transfer, error) {
	f := s.fed
	t, err := s.store.Transfer(ctx, c.garageID, id)
	if err != nil {
		return Transfer{}, err
	}
	if t.Direction != "in" || t.Status != "pending" {
		return Transfer{}, ErrTransferState
	}
	now := f.now()
	if !approve {
		tag, err := s.store.pool.Exec(ctx, `UPDATE vehicle_transfers SET status = 'declined', decided_by = $2, decided_at = $3
			WHERE id = $1 AND status = 'pending'`, id, c.accountID, now)
		if err != nil {
			return Transfer{}, err
		}
		if tag.RowsAffected() == 0 {
			return Transfer{}, ErrTransferState
		}
	} else {
		if scope.Definitions && !scope.Maps {
			return Transfer{}, fmt.Errorf("%w: definitions are sent with maps", ErrInvalid)
		}
		if err := s.approveTransfer(ctx, t, c.accountID, scope, now); err != nil {
			return Transfer{}, err
		}
	}
	s.deliverDecision(ctx, id)
	return s.store.Transfer(ctx, c.garageID, id)
}

// deliverDecision tells the requester our answer. If it can't be
// reached, the sweeper tries again later.
func (s *Server) deliverDecision(ctx context.Context, id uuid.UUID) {
	var peerURL, status string
	var expires *time.Time
	err := s.store.pool.QueryRow(ctx, `SELECT peer_server_url, status, bundle_expires_at FROM vehicle_transfers
		WHERE id = $1 AND direction = 'in' AND decided_at IS NOT NULL AND decision_delivered_at IS NULL`, id).Scan(&peerURL, &status, &expires)
	if err != nil {
		return
	}
	now := s.fed.now()
	s.store.pool.Exec(ctx, `UPDATE vehicle_transfers SET decision_attempts = decision_attempts + 1, decision_last_try = $2 WHERE id = $1`, id, now)
	p, err := s.store.Peer(ctx, peerURL)
	if err != nil {
		return
	}
	d := wireDecision{Status: "declined"}
	if status == "approved" {
		d = wireDecision{Status: "approved", BundleExpiresAt: expires}
	}
	resp, err := s.signedCall(ctx, p, http.MethodPost, "/federation/v1/transfer-requests/"+id.String()+"/decision", d, 64<<10)
	if err != nil {
		log.Printf("vehicles: transfer %s: decision not delivered: %v", id, err)
		return
	}
	// 404: the requester doesn't know this transfer (any more); stop trying.
	if resp.Status == http.StatusOK || resp.Status == http.StatusNotFound {
		s.store.pool.Exec(ctx, `UPDATE vehicle_transfers SET decision_delivered_at = $2 WHERE id = $1`, id, now)
		return
	}
	log.Printf("vehicles: transfer %s: decision not delivered: status %d", id, resp.Status)
}

// ---- B: receiving the decision ----

func (s *Server) receiveDecision(w http.ResponseWriter, r *http.Request, p Peer, body []byte) {
	id, err := uuid.Parse(r.PathValue("transfer"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "")
		return
	}
	var d wireDecision
	if err := json.Unmarshal(body, &d); err != nil || (d.Status != "approved" && d.Status != "declined") ||
		(d.Status == "approved" && d.BundleExpiresAt == nil) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid decision")
		return
	}
	ctx := r.Context()
	t, err := s.store.transferForPeer(ctx, id, "out", p.ServerURL)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "")
		return
	}
	if err != nil {
		internalError(w, r, err)
		return
	}
	switch {
	case t.Status == "sent" || t.Status == "expired":
		var expires *time.Time
		if d.Status == "approved" {
			e := d.BundleExpiresAt.UTC()
			expires = &e
		}
		if _, err := s.store.pool.Exec(ctx, `UPDATE vehicle_transfers SET status = $2, bundle_expires_at = $3, decided_at = $4
			WHERE id = $1 AND status IN ('sent', 'expired')`, id, d.Status, expires, s.fed.now()); err != nil {
			internalError(w, r, err)
			return
		}
	case t.Status == d.Status || (t.Status == "seeded" && d.Status == "approved"):
		// Delivered again: already recorded.
	default:
		writeError(w, http.StatusConflict, "conflict", "a different decision was already received")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
}

// ---- sweeping ----

// SweepTransfers answers requests left unanswered (declined, so an
// unmatched VIN looks the same as an ignored one), retries undelivered
// decisions with backoff, expires our own unanswered requests and prunes
// old nonces. RunTransferSweeper calls it every minute.
func (s *Server) SweepTransfers(ctx context.Context) error {
	f := s.fed
	if f == nil {
		return nil
	}
	now := f.now()
	if _, err := s.store.pool.Exec(ctx, `UPDATE vehicle_transfers SET status = 'expired', decided_at = $2
		WHERE direction = 'in' AND status = 'pending' AND created_at < $1`, now.Add(-f.AnswerWithin), now); err != nil {
		return err
	}
	if _, err := s.store.pool.Exec(ctx, `UPDATE vehicle_transfers SET status = 'expired'
		WHERE direction = 'out' AND status = 'sent' AND created_at < $1`, now.Add(-outUnansweredExpiry)); err != nil {
		return err
	}
	// A signature is good for MaxSkew either side of its creation, so a
	// nonce must be remembered for at least twice that.
	if err := s.store.pruneNonces(ctx, now.Add(-2*federation.MaxSkew-5*time.Minute)); err != nil {
		return err
	}
	// Due: never tried, or the last try was long enough ago (doubling
	// from a minute up to six hours), within AnswerWithin of deciding.
	rows, err := s.store.pool.Query(ctx, `SELECT id FROM vehicle_transfers
		WHERE direction = 'in' AND decided_at IS NOT NULL AND decision_delivered_at IS NULL AND decided_at > $1
		  AND (decision_last_try IS NULL
		       OR decision_last_try + LEAST(interval '1 minute' * 2 ^ LEAST(decision_attempts, 10), interval '6 hours') <= $2)
		ORDER BY decided_at LIMIT 100`, now.Add(-f.AnswerWithin), now)
	if err != nil {
		return err
	}
	var due []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		due = append(due, id)
	}
	rows.Close()
	for _, id := range due {
		s.deliverDecision(ctx, id)
	}
	return rows.Err()
}

func (s *Server) RunTransferSweeper(ctx context.Context, every time.Duration) {
	if s.fed == nil {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := s.SweepTransfers(ctx); err != nil && ctx.Err() == nil {
			log.Printf("vehicles: transfer sweep: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
