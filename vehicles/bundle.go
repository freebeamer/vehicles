package vehicles

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/freebeamer/core/pkg/types"
	"github.com/freebeamer/vehicles/federation"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// A history bundle is a signed JSON manifest plus the files it lists by
// SHA-256: BINs, definition files, and one NDJSON file of readings per
// live session. Only what the approved scope includes is listed.
// Technicians appear by name; account IDs, emails and customer details
// are never included.

const (
	ManifestFormat  = "freebeamer-vehicle-history"
	ManifestVersion = 1

	maxManifestBytes = 8 << 20
	maxBundleBlobs   = 5000
	maxReadingsBytes = 1 << 30
	maxBundleBytes   = 8 << 30
)

type Manifest struct {
	Format             string                `json:"format"`
	Version            int                   `json:"version"`
	TransferID         uuid.UUID             `json:"transfer_id"`
	SourceServerURL    string                `json:"source_server_url"`
	RequesterServerURL string                `json:"requester_server_url"`
	CreatedAt          time.Time             `json:"created_at"`
	Scope              Scope                 `json:"scope"`
	Vehicle            ManifestVehicle       `json:"vehicle"`
	Profile            *types.VehicleProfile `json:"profile,omitempty"`
	Iterations         []ManifestIteration   `json:"iterations"`
	Sessions           []ManifestSession     `json:"sessions"`
	// Blobs lists every file once: what the requester may download.
	Blobs []ManifestBlob `json:"blobs"`
}

type ManifestVehicle struct {
	VIN               string `json:"vin"`
	Make              string `json:"make"`
	Model             string `json:"model"`
	Year              *int   `json:"year,omitempty"`
	Engine            string `json:"engine"`
	InstalledSoftware string `json:"installed_software"`
	ECUModel          struct {
		Vendor string `json:"vendor"`
		Family string `json:"family"`
	} `json:"ecu_model"`
}

type ManifestFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Name   string `json:"name"`
}

type ManifestIteration struct {
	Number           int           `json:"number"`
	ParentNumber     *int          `json:"parent_number,omitempty"`
	Kind             string        `json:"kind"`
	BIN              ManifestFile  `json:"bin"`
	Definition       *ManifestFile `json:"definition,omitempty"`
	DefinitionFormat string        `json:"definition_format,omitempty"`
	// The holder's checksum result, for reference; the requester checks
	// the BIN again itself.
	ChecksumProvider string    `json:"checksum_provider,omitempty"`
	ChecksumValid    *bool     `json:"checksum_valid,omitempty"`
	ChecksumSummary  string    `json:"checksum_summary"`
	Notes            string    `json:"notes"`
	Technician       string    `json:"technician"`
	CreatedAt        time.Time `json:"created_at"`
}

type ManifestSession struct {
	CatalogID      string           `json:"catalog_id"`
	CatalogVersion int              `json:"catalog_version"`
	Notes          string           `json:"notes"`
	StartedAt      time.Time        `json:"started_at"`
	EndedAt        time.Time        `json:"ended_at"`
	MapIteration   *int             `json:"map_iteration,omitempty"`
	Technician     string           `json:"technician"`
	Readings       ManifestReadings `json:"readings"`
}

type ManifestReadings struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Count  int64  `json:"count"`
}

type ManifestBlob struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// readingLine is one line of a session's readings file.
type readingLine struct {
	Sequence   int64              `json:"sequence"`
	Timestamp  time.Time          `json:"timestamp"`
	ReceivedAt time.Time          `json:"received_at"`
	Values     map[string]float64 `json:"values"`
}

// approveTransfer builds the bundle for an incoming request, signs its
// manifest and records the approval.
func (s *Server) approveTransfer(ctx context.Context, t Transfer, by uuid.UUID, scope Scope, at time.Time) error {
	f := s.fed
	if t.VehicleID == nil {
		return ErrTransferState
	}
	v, err := s.store.Vehicle(ctx, f.GarageID, *t.VehicleID)
	if err != nil {
		return err
	}
	m := Manifest{
		Format: ManifestFormat, Version: ManifestVersion, TransferID: t.ID,
		SourceServerURL: f.ServerURL, RequesterServerURL: t.PeerServerURL, CreatedAt: at, Scope: scope,
		Iterations: []ManifestIteration{}, Sessions: []ManifestSession{}, Blobs: []ManifestBlob{},
	}
	m.Vehicle = ManifestVehicle{VIN: v.VIN, Make: v.Make, Model: v.Model, Year: v.Year, Engine: v.Engine, InstalledSoftware: v.InstalledSoftware}
	m.Vehicle.ECUModel.Vendor, m.Vehicle.ECUModel.Family = v.ECUModel.Vendor, v.ECUModel.Family
	addBlob := func(sha string, size int64) {
		if !slices.ContainsFunc(m.Blobs, func(b ManifestBlob) bool { return b.SHA256 == sha }) {
			m.Blobs = append(m.Blobs, ManifestBlob{SHA256: sha, Size: size})
		}
	}
	if scope.Profile {
		p, err := s.store.Profile(ctx, f.GarageID, v.ID)
		if err != nil {
			return err
		}
		m.Profile = p.BindingProfile
	}
	if scope.Maps {
		its, err := s.store.Iterations(ctx, f.GarageID, v.ID)
		if err != nil {
			return err
		}
		names, err := s.workerNames(ctx, `SELECT number, technician_name, COALESCE(imported_technician, '') FROM map_iterations WHERE vehicle_id = $1`, v.ID)
		if err != nil {
			return err
		}
		slices.SortFunc(its, func(a, b Iteration) int { return a.Number - b.Number })
		for _, it := range its {
			mi := ManifestIteration{
				Number: it.Number, ParentNumber: it.ParentNumber, Kind: it.Kind,
				BIN:              ManifestFile{SHA256: it.BIN.SHA256, Size: it.BIN.Size, Name: it.BIN.Name},
				ChecksumProvider: it.ChecksumProvider, ChecksumValid: it.ChecksumValid, ChecksumSummary: it.ChecksumSummary,
				Notes: it.Notes, Technician: names[int64(it.Number)], CreatedAt: it.CreatedAt,
			}
			addBlob(it.BIN.SHA256, it.BIN.Size)
			if scope.Definitions && it.Definition != nil {
				d := *it.Definition
				mi.Definition = &ManifestFile{SHA256: d.SHA256, Size: d.Size, Name: d.Name}
				mi.DefinitionFormat = it.DefinitionFormat
				addBlob(d.SHA256, d.Size)
			}
			m.Iterations = append(m.Iterations, mi)
		}
	}
	var staged []*Staged
	defer func() {
		for _, st := range staged {
			st.Discard()
		}
	}()
	if scope.Readings {
		rows, err := s.store.pool.Query(ctx, `SELECT l.id, l.catalog_id, l.catalog_version, l.notes, l.started_at, l.ended_at,
				CASE WHEN $2 THEN i.number END, CASE WHEN l.technician_name <> '' THEN l.technician_name ELSE COALESCE(l.imported_technician, '') END
			FROM live_sessions l LEFT JOIN map_iterations i ON i.id = l.map_iteration_id
			WHERE l.vehicle_id = $1 AND l.ended_at IS NOT NULL AND l.reading_count > 0
			ORDER BY l.started_at`, v.ID, scope.Maps)
		if err != nil {
			return err
		}
		type sess struct {
			id uuid.UUID
			ms ManifestSession
		}
		var sessions []sess
		for rows.Next() {
			var x sess
			var ended *time.Time
			if err := rows.Scan(&x.id, &x.ms.CatalogID, &x.ms.CatalogVersion, &x.ms.Notes, &x.ms.StartedAt, &ended, &x.ms.MapIteration, &x.ms.Technician); err != nil {
				rows.Close()
				return err
			}
			x.ms.EndedAt = *ended
			sessions = append(sessions, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, x := range sessions {
			st, count, err := s.stageReadings(ctx, x.id)
			if err != nil {
				return err
			}
			staged = append(staged, st)
			x.ms.Readings = ManifestReadings{SHA256: st.SHA256, Size: st.Size, Count: count}
			addBlob(st.SHA256, st.Size)
			m.Sessions = append(m.Sessions, x.ms)
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	manifest, err := s.blobs.Stage(bytes.NewReader(raw), maxManifestBytes)
	if err != nil {
		return err
	}
	staged = append(staged, manifest)
	scopeJSON, _ := json.Marshal(scope)
	return pgx.BeginFunc(ctx, s.store.pool, func(tx pgx.Tx) error {
		for _, st := range staged {
			if err := st.Commit(); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO blobs (sha256, size, created_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, st.SHA256, st.Size, at); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE vehicle_transfers SET status = 'approved', scope_json = $2, manifest_sha256 = $3,
				decided_by = $4, decided_at = $5, bundle_expires_at = $6
			WHERE id = $1 AND status = 'pending'`, t.ID, scopeJSON, manifest.SHA256, by, at, at.Add(f.BundleTTL))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrTransferState
		}
		return nil
	})
}

// workerNames maps a row number to the name of who did the work: their
// name as recorded, or as imported.
func (s *Server) workerNames(ctx context.Context, q string, args ...any) (map[int64]string, error) {
	rows, err := s.store.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[int64]string{}
	for rows.Next() {
		var n int64
		var own, imported string
		if err := rows.Scan(&n, &own, &imported); err != nil {
			return nil, err
		}
		names[n] = own
		if own == "" {
			names[n] = imported
		}
	}
	return names, rows.Err()
}

// stageReadings writes a session's readings as NDJSON into a staged file.
func (s *Server) stageReadings(ctx context.Context, session uuid.UUID) (*Staged, int64, error) {
	pr, pw := io.Pipe()
	var count int64
	go func() {
		rows, err := s.store.pool.Query(ctx, `SELECT sequence, ts_client, ts_received, values_json FROM live_readings WHERE session_id = $1 ORDER BY sequence`, session)
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		defer rows.Close()
		bw := bufio.NewWriter(pw)
		enc := json.NewEncoder(bw)
		for rows.Next() {
			var l readingLine
			if err := rows.Scan(&l.Sequence, &l.Timestamp, &l.ReceivedAt, &l.Values); err != nil {
				pw.CloseWithError(err)
				return
			}
			if err := enc.Encode(l); err != nil {
				pw.CloseWithError(err)
				return
			}
			count++
		}
		if err := rows.Err(); err != nil {
			pw.CloseWithError(err)
			return
		}
		pw.CloseWithError(bw.Flush())
	}()
	st, err := s.blobs.StageFile(pr, maxReadingsBytes)
	pr.CloseWithError(errors.New("stopped reading"))
	if err != nil {
		return nil, 0, fmt.Errorf("vehicles: readings of session %s: %w", session, err)
	}
	return st, count, nil
}

// ---- A: serving the bundle to the requester ----

// approvedBundle is the transfer behind a bundle request, if the calling
// peer asked for it and it's still available.
func (s *Server) approvedBundle(w http.ResponseWriter, r *http.Request, p Peer) (Transfer, bool) {
	id, err := uuid.Parse(r.PathValue("transfer"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "")
		return Transfer{}, false
	}
	t, err := s.store.transferForPeer(r.Context(), id, "in", p.ServerURL)
	if errors.Is(err, ErrNotFound) || (err == nil && t.Status != "approved") {
		writeError(w, http.StatusNotFound, "not_found", "")
		return Transfer{}, false
	}
	if err != nil {
		internalError(w, r, err)
		return Transfer{}, false
	}
	if t.BundleExpiresAt == nil || !s.fed.now().Before(*t.BundleExpiresAt) {
		writeError(w, http.StatusGone, "expired", "this history is no longer available")
		return Transfer{}, false
	}
	return t, true
}

func (s *Server) serveManifest(w http.ResponseWriter, r *http.Request, p Peer, _ []byte) {
	t, ok := s.approvedBundle(w, r, p)
	if !ok {
		return
	}
	raw, err := s.blobs.Read(t.manifestSHA)
	if err != nil {
		internalError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	// Signed as it is served, with the current key, so a key rotation
	// doesn't invalidate bundles approved before it.
	w.Header().Set(federation.ManifestSignatureHeader, federation.ManifestHeader(s.fed.signer.KeyID(), federation.ManifestSignature(s.fed.Key, raw)))
	w.Write(raw)
}

func (s *Server) serveBundleBlob(w http.ResponseWriter, r *http.Request, p Peer, _ []byte) {
	t, ok := s.approvedBundle(w, r, p)
	if !ok {
		return
	}
	raw, err := s.blobs.Read(t.manifestSHA)
	if err != nil {
		internalError(w, r, err)
		return
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		internalError(w, r, err)
		return
	}
	sha := r.PathValue("sha256")
	if !slices.ContainsFunc(m.Blobs, func(b ManifestBlob) bool { return b.SHA256 == sha }) {
		writeError(w, http.StatusNotFound, "not_found", "")
		return
	}
	file, size, err := s.blobs.Open(sha)
	if err != nil {
		internalError(w, r, err)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprint(size))
	w.Header().Set("Cache-Control", "no-store")
	io.Copy(w, file)
}
