package vehicles

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/freebeamer/vehicles/federation"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// FederationConfig turns on vehicle history transfers with other
// garages' servers. One deployment federates for one garage.
type FederationConfig struct {
	// ServerURL is this deployment's public garage server URL, the one
	// serving /.well-known/freebeamer: its identity to peers.
	ServerURL string
	// APIURL is this service's public URL; peers call it.
	APIURL   string
	GarageID uuid.UUID
	Key      ed25519.PrivateKey
	// Allow lists hosts that may be http and internal (tests, private
	// networks); empty in normal deployments.
	Allow    federation.AllowList
	Settings GarageSettings
	// Client calls peers; defaults to federation.NewClient(Allow, 60s).
	Client *http.Client
	// BundleTTL is how long an approved history stays downloadable
	// (default 7 days); AnswerWithin is when unanswered requests are
	// declined (default 14 days).
	BundleTTL    time.Duration
	AnswerWithin time.Duration
	Now          func() time.Time
}

type fed struct {
	FederationConfig
	signer    *federation.Signer
	authority string // APIURL's host, as peers address us
	prefix    string // APIURL's path, which a proxy may strip
}

func newFed(c *FederationConfig) (*fed, error) {
	if c == nil {
		return nil, nil
	}
	if c.Key == nil || c.GarageID == uuid.Nil || c.Settings == nil {
		return nil, errors.New("vehicles: federation needs a server key, a garage ID and the garage's settings")
	}
	var err error
	if c.ServerURL, err = c.Allow.CanonicalURL(c.ServerURL); err != nil {
		return nil, fmt.Errorf("vehicles: federation server URL: %w", err)
	}
	if c.APIURL, err = c.Allow.CanonicalURL(c.APIURL); err != nil {
		return nil, fmt.Errorf("vehicles: federation API URL: %w", err)
	}
	if c.Client == nil {
		c.Client = federation.NewClient(c.Allow, 60*time.Second)
	}
	if c.BundleTTL == 0 {
		c.BundleTTL = 7 * 24 * time.Hour
	}
	if c.AnswerWithin == 0 {
		c.AnswerWithin = 14 * 24 * time.Hour
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	u, _ := url.Parse(c.APIURL)
	f := &fed{FederationConfig: *c, authority: u.Host, prefix: u.EscapedPath()}
	f.signer = &federation.Signer{ServerURL: c.ServerURL, Key: c.Key, Now: c.Now}
	return f, nil
}

func (f *fed) now() time.Time { return f.Now().UTC().Truncate(time.Microsecond) }

// ---- garage settings ----

// GarageSettings tells whether a garage accepts incoming transfer
// requests (its incoming_transfers_enabled setting).
type GarageSettings interface {
	IncomingTransfersEnabled(ctx context.Context, garageID uuid.UUID) (bool, error)
}

// GarageSettingsClient reads settings from the garage service's internal
// API and keeps them for at most 30 seconds, so turning transfers off
// takes effect within that time.
type GarageSettingsClient struct {
	URL   string // garage internal base URL
	Token string // FREEBEAMER_INTERNAL_TOKEN
	HTTP  *http.Client

	mu    sync.Mutex
	cache map[uuid.UUID]cachedSetting
}

type cachedSetting struct {
	enabled bool
	at      time.Time
}

const settingsTTL = 30 * time.Second

func (g *GarageSettingsClient) IncomingTransfersEnabled(ctx context.Context, garageID uuid.UUID) (bool, error) {
	g.mu.Lock()
	if c, ok := g.cache[garageID]; ok && time.Since(c.at) < settingsTTL {
		g.mu.Unlock()
		return c.enabled, nil
	}
	g.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(g.URL, "/")+"/internal/v1/garages/"+garageID.String()+"/settings", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+g.Token)
	client := g.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("vehicles: garage settings: status %d", resp.StatusCode)
	}
	var st struct {
		Enabled *bool `json:"incoming_transfers_enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&st); err != nil || st.Enabled == nil {
		return false, errors.New("vehicles: garage settings: unreadable answer")
	}
	g.mu.Lock()
	if g.cache == nil {
		g.cache = map[uuid.UUID]cachedSetting{}
	}
	g.cache[garageID] = cachedSetting{enabled: *st.Enabled, at: time.Now()}
	g.mu.Unlock()
	return *st.Enabled, nil
}

// ---- peers ----

var (
	ErrPeerKeyChanged = errors.New("vehicles: that server's key has changed since it was first seen; a manager must accept the new key")
	ErrPeerBlocked    = errors.New("vehicles: that server is blocked")
	ErrReplay         = errors.New("vehicles: signed call replayed")
)

type Peer struct {
	ServerURL     string     `json:"server_url"`
	FederationAPI string     `json:"federation_api"`
	GarageName    string     `json:"garage_name"`
	KeyID         string     `json:"key_id"`
	PendingKeyID  string     `json:"pending_key_id,omitempty"`
	PendingSince  *time.Time `json:"pending_since,omitempty"`
	FirstSeen     time.Time  `json:"first_seen"`
	LastSeen      time.Time  `json:"last_seen"`
	BlockedAt     *time.Time `json:"blocked_at,omitempty"`

	publicKey ed25519.PublicKey
}

const peerColumns = `server_url, federation_api, garage_name, key_id, public_key, COALESCE(pending_key_id, ''), pending_since, first_seen, last_seen, blocked_at`

func scanPeer(row pgx.Row) (Peer, error) {
	var p Peer
	var key []byte
	err := row.Scan(&p.ServerURL, &p.FederationAPI, &p.GarageName, &p.KeyID, &key, &p.PendingKeyID, &p.PendingSince, &p.FirstSeen, &p.LastSeen, &p.BlockedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Peer{}, ErrNotFound
	}
	p.publicKey = key
	return p, err
}

func (s *Store) Peer(ctx context.Context, serverURL string) (Peer, error) {
	return scanPeer(s.pool.QueryRow(ctx, `SELECT `+peerColumns+` FROM federation_peers WHERE server_url = $1`, serverURL))
}

func (s *Store) Peers(ctx context.Context) ([]Peer, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+peerColumns+` FROM federation_peers ORDER BY last_seen DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Peer{}
	for rows.Next() {
		p, err := scanPeer(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	return list, rows.Err()
}

// seePeer records what a peer's identity says. A new peer is pinned to
// keyID; for a known one, a different key is held as pending and
// ErrPeerKeyChanged returned.
func (s *Store) seePeer(ctx context.Context, id federation.Identity, keyID string, key ed25519.PublicKey, at time.Time) (Peer, error) {
	p, err := s.Peer(ctx, id.ServerURL)
	switch {
	case errors.Is(err, ErrNotFound):
		_, err := s.pool.Exec(ctx, `INSERT INTO federation_peers (server_url, federation_api, key_id, public_key, garage_name, first_seen, last_seen)
			VALUES ($1, $2, $3, $4, $5, $6, $6) ON CONFLICT (server_url) DO NOTHING`, id.ServerURL, id.FederationAPI, keyID, []byte(key), id.GarageName, at)
		if err != nil {
			return Peer{}, err
		}
		p, err := s.Peer(ctx, id.ServerURL)
		if err == nil && p.KeyID != keyID {
			return p, ErrPeerKeyChanged // pinned concurrently with another key
		}
		return p, err
	case err != nil:
		return Peer{}, err
	}
	if p.KeyID != keyID {
		// A rotation the pinned key endorsed: follow it.
		if pub, ok := id.Rotated(p.KeyID, p.publicKey, keyID); ok && pub.Equal(key) {
			if _, err := s.pool.Exec(ctx, `UPDATE federation_peers SET key_id = $2, public_key = $3, pending_key_id = NULL, pending_public_key = NULL,
					pending_since = NULL, federation_api = $4, garage_name = $5, last_seen = $6 WHERE server_url = $1 AND key_id = $7`,
				id.ServerURL, keyID, []byte(key), id.FederationAPI, id.GarageName, at, p.KeyID); err != nil {
				return Peer{}, err
			}
			log.Printf("vehicles: %s rotated its server key %s -> %s (endorsed)", id.ServerURL, p.KeyID, keyID)
			return s.Peer(ctx, id.ServerURL)
		}
		if p.PendingKeyID != keyID {
			if _, err := s.pool.Exec(ctx, `UPDATE federation_peers SET pending_key_id = $2, pending_public_key = $3, pending_since = $4 WHERE server_url = $1`,
				id.ServerURL, keyID, []byte(key), at); err != nil {
				return Peer{}, err
			}
		}
		return p, ErrPeerKeyChanged
	}
	if _, err := s.pool.Exec(ctx, `UPDATE federation_peers SET federation_api = $2, garage_name = $3, last_seen = $4 WHERE server_url = $1`,
		id.ServerURL, id.FederationAPI, id.GarageName, at); err != nil {
		return Peer{}, err
	}
	p.FederationAPI, p.GarageName, p.LastSeen = id.FederationAPI, id.GarageName, at
	return p, nil
}

// AcceptPeerKey replaces a peer's pinned key with the pending one, if
// keyID names it.
func (s *Store) AcceptPeerKey(ctx context.Context, serverURL, keyID string) (Peer, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE federation_peers SET key_id = pending_key_id, public_key = pending_public_key,
			pending_key_id = NULL, pending_public_key = NULL, pending_since = NULL
		WHERE server_url = $1 AND pending_key_id = $2`, serverURL, keyID)
	if err != nil {
		return Peer{}, err
	}
	if tag.RowsAffected() == 0 {
		return Peer{}, ErrNotFound
	}
	return s.Peer(ctx, serverURL)
}

func (s *Store) BlockPeer(ctx context.Context, serverURL string, block bool, by uuid.UUID) (Peer, error) {
	q := `UPDATE federation_peers SET blocked_at = NULL, blocked_by = NULL WHERE server_url = $1`
	args := []any{serverURL}
	if block {
		q = `UPDATE federation_peers SET blocked_at = COALESCE(blocked_at, $2), blocked_by = COALESCE(blocked_by, $3) WHERE server_url = $1`
		args = append(args, now(), by)
	}
	tag, err := s.pool.Exec(ctx, q, args...)
	if err != nil {
		return Peer{}, err
	}
	if tag.RowsAffected() == 0 {
		return Peer{}, ErrNotFound
	}
	return s.Peer(ctx, serverURL)
}

// useNonce records a signed call's nonce; a nonce seen before is a replay.
func (s *Store) useNonce(ctx context.Context, serverURL, nonce string, at time.Time) error {
	tag, err := s.pool.Exec(ctx, `INSERT INTO federation_nonces (server_url, nonce, seen_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, serverURL, nonce, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrReplay
	}
	return nil
}

func (s *Store) pruneNonces(ctx context.Context, before time.Time) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM federation_nonces WHERE seen_at < $1`, before)
	return err
}

// ---- outgoing calls ----

// contactPeer fetches a server's identity and records it (pinning its key
// on first contact). Blocked peers are refused.
func (s *Server) contactPeer(ctx context.Context, serverURL string) (Peer, federation.Identity, error) {
	f := s.fed
	id, err := federation.FetchIdentity(ctx, f.Client, f.Allow, serverURL)
	if err != nil {
		return Peer{}, id, err
	}
	keyID, key, _ := id.FirstKey()
	if known, err := s.store.Peer(ctx, serverURL); err == nil {
		if pub, ok := id.Key(known.KeyID); ok {
			keyID, key = known.KeyID, pub // still publishes the pinned key
		}
	}
	p, err := s.store.seePeer(ctx, id, keyID, key, f.now())
	if err != nil {
		return p, id, err
	}
	if p.BlockedAt != nil {
		return p, id, ErrPeerBlocked
	}
	return p, id, nil
}

// repin re-reads a peer's identity because it used keyID, which we
// haven't pinned. An endorsed rotation is followed; anything else is held
// for a manager (ErrPeerKeyChanged).
func (s *Server) repin(ctx context.Context, p Peer, keyID string) (Peer, error) {
	id, err := federation.FetchIdentity(ctx, s.fed.Client, s.fed.Allow, p.ServerURL)
	if err != nil {
		return p, err
	}
	key, ok := id.Key(keyID)
	if !ok {
		return p, federation.ErrManifestSignature
	}
	return s.store.seePeer(ctx, id, keyID, key, s.fed.now())
}

type peerResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

// signedCall sends a signed request to a peer's federation API and reads
// at most limit bytes of the answer.
func (s *Server) signedCall(ctx context.Context, p Peer, method, path string, body any, limit int64) (peerResponse, error) {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return peerResponse{}, err
		}
	}
	resp, err := s.signedStream(ctx, p, method, path, raw)
	if err != nil {
		return peerResponse{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return peerResponse{}, err
	}
	if int64(len(data)) > limit {
		return peerResponse{}, fmt.Errorf("vehicles: %s answered with more than %d bytes", p.ServerURL, limit)
	}
	return peerResponse{Status: resp.StatusCode, Header: resp.Header, Body: data}, nil
}

// signedStream sends a signed request; the caller closes the body.
func (s *Server) signedStream(ctx context.Context, p Peer, method, path string, raw []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.FederationAPI+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := s.fed.signer.Sign(req, raw); err != nil {
		return nil, err
	}
	resp, err := s.fed.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w %s: %w", federation.ErrUnreachable, p.ServerURL, err)
	}
	return resp, nil
}

// ---- incoming calls ----

type peerHandler func(w http.ResponseWriter, r *http.Request, p Peer, body []byte)

// federated verifies a signed call from a peer: signature over the body,
// clock, the pinned key (fetching and pinning it on first contact), not
// blocked, and a fresh nonce. Account tokens are never accepted here.
func (s *Server) federated(maxBody int64, next peerHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f := s.fed
		if f == nil {
			writeError(w, http.StatusNotFound, "not_found", "")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "")
			return
		}
		now := f.now()
		signed, err := federation.Parse(r, body, now)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "bad_signature", err.Error())
			return
		}
		serverURL, err := f.Allow.CanonicalURL(signed.ServerURL)
		if err != nil || serverURL != signed.ServerURL {
			writeError(w, http.StatusUnauthorized, "bad_signature", "FreeBeamer-Server must be the signer's canonical URL")
			return
		}
		ctx := r.Context()
		p, perr := s.store.Peer(ctx, serverURL)
		var key ed25519.PublicKey
		var fresh *federation.Identity
		switch {
		case perr == nil && p.KeyID == signed.KeyID:
			key = p.publicKey
		case perr == nil || errors.Is(perr, ErrNotFound):
			// First contact, or a key we haven't pinned: ask the server.
			id, err := federation.FetchIdentity(ctx, f.Client, f.Allow, serverURL)
			if err != nil {
				writeError(w, http.StatusUnauthorized, "unknown_peer", err.Error())
				return
			}
			pub, ok := id.Key(signed.KeyID)
			if !ok {
				writeError(w, http.StatusUnauthorized, "bad_signature", "signed with a key the server doesn't publish")
				return
			}
			key, fresh = pub, &id
		default:
			internalError(w, r, perr)
			return
		}
		if err := signed.Verify(r, f.authority, f.prefix+r.URL.EscapedPath(), key); err != nil {
			writeError(w, http.StatusUnauthorized, "bad_signature", err.Error())
			return
		}
		if fresh != nil {
			if p, err = s.store.seePeer(ctx, *fresh, signed.KeyID, key, now); errors.Is(err, ErrPeerKeyChanged) {
				writeError(w, http.StatusUnauthorized, "peer_key_changed", "this server's key changed; its managers must accept the new key")
				return
			} else if err != nil {
				internalError(w, r, err)
				return
			}
		}
		if p.BlockedAt != nil {
			writeError(w, http.StatusForbidden, "blocked", "this server does not accept requests from yours")
			return
		}
		if err := s.store.useNonce(ctx, serverURL, signed.Nonce, now); errors.Is(err, ErrReplay) {
			writeError(w, http.StatusUnauthorized, "replayed", "")
			return
		} else if err != nil {
			internalError(w, r, err)
			return
		}
		next(w, r, p, body)
	}
}
