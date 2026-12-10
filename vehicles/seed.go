package vehicles

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/freebeamer/core/pkg/vehicleprofile"
	"github.com/freebeamer/vehicles/federation"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	ErrBadBundle = errors.New("vehicles: the history sent by the other garage is not acceptable")
	ErrSeeded    = errors.New("vehicles: this transfer has already been used to create a vehicle")
)

var shaRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func badBundle(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBadBundle, fmt.Sprintf(format, args...))
}

// validateManifest checks a manifest against the transfer it answers and
// against the limits, before anything is downloaded.
func (s *Server) validateManifest(m *Manifest, t Transfer) error {
	if m.Format != ManifestFormat || m.Version != ManifestVersion {
		return badBundle("unsupported format %q version %d", m.Format, m.Version)
	}
	if m.TransferID != t.ID || m.SourceServerURL != t.PeerServerURL || m.RequesterServerURL != s.fed.ServerURL {
		return badBundle("it was made for another transfer")
	}
	if m.Vehicle.VIN != t.VIN {
		return badBundle("it is for another VIN")
	}
	if strings.TrimSpace(m.Vehicle.ECUModel.Vendor) == "" || strings.TrimSpace(m.Vehicle.ECUModel.Family) == "" {
		return badBundle("the ECU model is missing")
	}
	if len(m.Blobs) > maxBundleBlobs {
		return badBundle("%d files is more than the limit of %d", len(m.Blobs), maxBundleBlobs)
	}
	sizes := map[string]int64{}
	var total int64
	for _, b := range m.Blobs {
		if !shaRe.MatchString(b.SHA256) || b.Size <= 0 || b.Size > maxReadingsBytes {
			return badBundle("a file entry is malformed or too large")
		}
		if _, dup := sizes[b.SHA256]; dup {
			return badBundle("a file is listed twice")
		}
		sizes[b.SHA256] = b.Size
		total += b.Size
	}
	if total > maxBundleBytes {
		return badBundle("%d bytes is more than the limit of %d", total, int64(maxBundleBytes))
	}
	listed := func(f ManifestFile, max int64) error {
		size, ok := sizes[f.SHA256]
		if !ok || size != f.Size || f.Size > max {
			return badBundle("file %s is not listed, or is too large", f.SHA256)
		}
		return nil
	}
	numbers := map[int]bool{}
	for _, it := range m.Iterations {
		if it.Number <= 0 || numbers[it.Number] {
			return badBundle("iteration numbers must be positive and unique")
		}
		if it.ParentNumber != nil && (!numbers[*it.ParentNumber]) {
			return badBundle("iteration %d's parent must come before it", it.Number)
		}
		numbers[it.Number] = true
		if it.Kind != "stock" && it.Kind != "tune" && it.Kind != "revert" {
			return badBundle("iteration %d has an unknown kind", it.Number)
		}
		if err := listed(it.BIN, MaxBINSize); err != nil {
			return err
		}
		if it.Definition != nil {
			if err := listed(*it.Definition, MaxDefinitionSize); err != nil {
				return err
			}
			if _, err := definitionFormat("x." + it.DefinitionFormat); err != nil {
				return badBundle("iteration %d has an unknown definition format", it.Number)
			}
		}
		if len(it.Notes) > 10000 || len(it.Technician) > 200 {
			return badBundle("iteration %d's notes or technician are too long", it.Number)
		}
	}
	for i, ss := range m.Sessions {
		if err := listed(ManifestFile{SHA256: ss.Readings.SHA256, Size: ss.Readings.Size}, maxReadingsBytes); err != nil {
			return err
		}
		if ss.CatalogID == "" || ss.CatalogVersion <= 0 || ss.EndedAt.Before(ss.StartedAt) || ss.Readings.Count < 0 {
			return badBundle("session %d is malformed", i+1)
		}
		if ss.MapIteration != nil && !numbers[*ss.MapIteration] {
			return badBundle("session %d refers to an iteration that isn't included", i+1)
		}
		if len(ss.Notes) > 10000 || len(ss.Technician) > 200 {
			return badBundle("session %d's notes or technician are too long", i+1)
		}
	}
	if m.Profile != nil {
		if err := vehicleprofile.Validate(*m.Profile); err != nil {
			return badBundle("the binding profile is invalid: %v", err)
		}
		if m.Profile.ECUFamily != "" && !strings.EqualFold(m.Profile.ECUFamily, m.Vehicle.ECUModel.Family) {
			return badBundle("the binding profile is for another ECU family")
		}
	}
	return nil
}

// Seed downloads an approved history, verifies it and creates the
// vehicle with its profile, iterations and sessions in one transaction.
func (s *Server) seed(ctx context.Context, c caller, transferID uuid.UUID) (Vehicle, error) {
	f := s.fed
	t, err := s.store.Transfer(ctx, c.garageID, transferID)
	if err != nil {
		return Vehicle{}, err
	}
	switch {
	case t.Direction != "out":
		return Vehicle{}, ErrTransferState
	case t.Status == "seeded":
		return Vehicle{}, ErrSeeded
	case t.Status != "approved":
		return Vehicle{}, ErrTransferState
	case t.BundleExpiresAt == nil || !f.now().Before(*t.BundleExpiresAt):
		return Vehicle{}, ErrBundleExpired
	}
	var exists bool
	if err := s.store.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM vehicles WHERE garage_id = $1 AND vin = $2 AND archived_at IS NULL)`,
		c.garageID, t.VIN).Scan(&exists); err != nil {
		return Vehicle{}, err
	}
	if exists {
		return Vehicle{}, fmt.Errorf("%w: archive the existing vehicle with this VIN first", ErrDuplicateVIN)
	}
	// Contact the holder afresh: this follows an endorsed key rotation
	// since the request, and refuses an unendorsed key change.
	peer, _, err := s.contactPeer(ctx, t.PeerServerURL)
	if err != nil {
		return Vehicle{}, err
	}

	resp, err := s.signedCall(ctx, peer, http.MethodGet, "/federation/v1/bundles/"+t.ID.String()+"/manifest", nil, maxManifestBytes)
	if err != nil {
		return Vehicle{}, err
	}
	switch resp.Status {
	case http.StatusOK:
	case http.StatusGone:
		return Vehicle{}, ErrBundleExpired
	default:
		return Vehicle{}, fmt.Errorf("%w (manifest: status %d)", ErrPeerRefused, resp.Status)
	}
	sigHeader := resp.Header.Get(federation.ManifestSignatureHeader)
	if kid := federation.ManifestKeyID(sigHeader); kid != "" && kid != peer.KeyID {
		// Signed with a key we haven't pinned: follow it if endorsed.
		if peer, err = s.repin(ctx, peer, kid); err != nil {
			return Vehicle{}, err
		}
	}
	if err := federation.VerifyManifest(sigHeader, peer.KeyID, peer.publicKey, resp.Body); err != nil {
		return Vehicle{}, err
	}
	var m Manifest
	if err := json.Unmarshal(resp.Body, &m); err != nil {
		return Vehicle{}, badBundle("unreadable manifest")
	}
	if err := s.validateManifest(&m, t); err != nil {
		return Vehicle{}, err
	}

	// Download every file, checking size and hash; BINs and definitions
	// are kept, readings are loaded into the database and dropped.
	readings := map[string]bool{}
	for _, ss := range m.Sessions {
		readings[ss.Readings.SHA256] = true
	}
	staged := map[string]*Staged{}
	defer func() {
		for _, st := range staged {
			st.Discard()
		}
	}()
	for _, b := range m.Blobs {
		if !readings[b.SHA256] && s.blobs.Has(b.SHA256) {
			continue
		}
		st, err := s.download(ctx, peer, t.ID, b, !readings[b.SHA256])
		if err != nil {
			return Vehicle{}, err
		}
		staged[b.SHA256] = st
	}

	vehicleID := uuid.New()
	err = pgx.BeginFunc(ctx, s.store.pool, func(tx pgx.Tx) error {
		at := f.now()
		var ecuID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM ecu_models WHERE lower(vendor) = lower($1) AND lower(family) = lower($2)`,
			strings.TrimSpace(m.Vehicle.ECUModel.Vendor), strings.TrimSpace(m.Vehicle.ECUModel.Family)).Scan(&ecuID)
		if errors.Is(err, pgx.ErrNoRows) {
			ecuID = uuid.New()
			_, err = tx.Exec(ctx, `INSERT INTO ecu_models (id, vendor, family, created_at) VALUES ($1, $2, $3, $4)`,
				ecuID, strings.TrimSpace(m.Vehicle.ECUModel.Vendor), strings.TrimSpace(m.Vehicle.ECUModel.Family), at)
		}
		if err != nil {
			return err
		}
		d := VehicleDetails{ECUModelID: ecuID, VIN: m.Vehicle.VIN, Make: m.Vehicle.Make, Model: m.Vehicle.Model,
			Year: m.Vehicle.Year, Engine: m.Vehicle.Engine, InstalledSoftware: m.Vehicle.InstalledSoftware}
		if err := d.normalize(); err != nil {
			return badBundle("vehicle details: %v", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO vehicles (id, garage_id, ecu_model_id, vin, make, model, year, engine, installed_software, label,
				registered_by, registered_at, updated_by, updated_at, seeded_from)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $11, $12, $13)`,
			vehicleID, c.garageID, ecuID, d.VIN, d.Make, d.Model, d.Year, d.Engine, d.InstalledSoftware, d.Label,
			c.accountID, at, t.ID); err != nil {
			return vehicleWriteError(err)
		}
		var profile []byte
		if m.Profile != nil {
			if profile, err = json.Marshal(m.Profile); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO vehicle_profiles (vehicle_id, binding_profile, updated_by, updated_at) VALUES ($1, $2, $3, $4)`,
			vehicleID, profile, c.accountID, at); err != nil {
			return err
		}
		for _, st := range staged {
			if readings[st.SHA256] {
				continue
			}
			if err := st.Commit(); err != nil {
				return err
			}
		}
		for _, b := range m.Blobs {
			if readings[b.SHA256] {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO blobs (sha256, size, created_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, b.SHA256, b.Size, at); err != nil {
				return err
			}
		}
		iterationIDs := map[int]uuid.UUID{}
		for _, it := range m.Iterations {
			bin, err := s.blobs.Read(it.BIN.SHA256)
			if err != nil {
				return err
			}
			// Our own check of the BIN, not the other garage's claim.
			in := Inspect(bin)
			id := uuid.New()
			iterationIDs[it.Number] = id
			var parent *uuid.UUID
			if it.ParentNumber != nil {
				p := iterationIDs[*it.ParentNumber]
				parent = &p
			}
			var defSHA, defName, defFmt *string
			if it.Definition != nil {
				name := cleanName(it.Definition.Name, "definition."+it.DefinitionFormat)
				defSHA, defName, defFmt = &it.Definition.SHA256, &name, &it.DefinitionFormat
			}
			if _, err := tx.Exec(ctx, `INSERT INTO map_iterations (id, vehicle_id, number, parent_id, kind, bin_sha256, bin_name,
					definition_sha256, definition_name, definition_format, checksum_provider, checksum_valid, checksum_summary,
					identified_family, identified_software, identified_confidence, notes, imported_transfer, imported_technician, created_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''),$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
				id, vehicleID, it.Number, parent, it.Kind, it.BIN.SHA256, cleanName(it.BIN.Name, "image.bin"),
				defSHA, defName, defFmt, in.ChecksumProvider, in.ChecksumValid, in.ChecksumSummary,
				in.Family, in.Software, in.Confidence, strings.TrimSpace(it.Notes), t.ID, strings.TrimSpace(it.Technician), it.CreatedAt.UTC()); err != nil {
				return err
			}
		}
		for _, ss := range m.Sessions {
			if err := s.importSession(ctx, tx, vehicleID, t.ID, ss, iterationIDs, staged[ss.Readings.SHA256]); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE vehicle_transfers SET status = 'seeded', vehicle_id = $2, seeded_at = $3 WHERE id = $1 AND status = 'approved'`,
			t.ID, vehicleID, at)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrSeeded
		}
		return nil
	})
	if err != nil {
		return Vehicle{}, err
	}
	return s.store.Vehicle(ctx, c.garageID, vehicleID)
}

// download fetches one listed file and checks its size and hash.
func (s *Server) download(ctx context.Context, peer Peer, transfer uuid.UUID, b ManifestBlob, keep bool) (*Staged, error) {
	resp, err := s.signedStream(ctx, peer, http.MethodGet, "/federation/v1/bundles/"+transfer.String()+"/blobs/"+b.SHA256, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return nil, ErrBundleExpired
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w (file %s: status %d)", ErrPeerRefused, b.SHA256, resp.StatusCode)
	}
	stage := s.blobs.StageFile
	if keep {
		stage = s.blobs.Stage
	}
	st, err := stage(resp.Body, b.Size)
	if err != nil {
		return nil, badBundle("file %s: %v", b.SHA256, err)
	}
	if st.SHA256 != b.SHA256 || st.Size != b.Size {
		st.Discard()
		return nil, badBundle("file %s does not match its hash", b.SHA256)
	}
	return st, nil
}

// importSession loads one session and its readings file.
func (s *Server) importSession(ctx context.Context, tx pgx.Tx, vehicleID, transfer uuid.UUID, ss ManifestSession, iterations map[int]uuid.UUID, file *Staged) error {
	if file == nil {
		return badBundle("readings file %s missing", ss.Readings.SHA256)
	}
	id := uuid.New()
	var iteration *uuid.UUID
	if ss.MapIteration != nil {
		it := iterations[*ss.MapIteration]
		iteration = &it
	}
	if _, err := tx.Exec(ctx, `INSERT INTO live_sessions (id, vehicle_id, imported_transfer, imported_technician, map_iteration_id, catalog_id, catalog_version,
			notes, started_at, ended_at, end_reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'ended')`,
		id, vehicleID, transfer, strings.TrimSpace(ss.Technician), iteration, ss.CatalogID, ss.CatalogVersion,
		strings.TrimSpace(ss.Notes), ss.StartedAt.UTC(), ss.EndedAt.UTC()); err != nil {
		return err
	}
	r, err := file.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	// Streamed into COPY a line at a time: a session's readings can be
	// far larger than memory should hold.
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	var count int64
	var last *time.Time
	malformed := badBundle("a reading in a session's readings file is malformed")
	n, err := tx.CopyFrom(ctx, pgx.Identifier{"live_readings"}, []string{"session_id", "sequence", "ts_client", "ts_received", "values_json"},
		pgx.CopyFromFunc(func() ([]any, error) {
			if !scanner.Scan() {
				if err := scanner.Err(); err != nil {
					return nil, badBundle("readings file %s: %v", ss.Readings.SHA256, err)
				}
				return nil, nil
			}
			var l readingLine
			if err := json.Unmarshal(scanner.Bytes(), &l); err != nil || l.Sequence < 0 || l.Values == nil {
				return nil, malformed
			}
			values, err := json.Marshal(l.Values)
			if err != nil {
				return nil, malformed
			}
			count++
			if received := l.ReceivedAt.UTC(); last == nil || received.After(*last) {
				last = &received
			}
			return []any{id, l.Sequence, l.Timestamp.UTC(), l.ReceivedAt.UTC(), values}, nil
		}))
	if err != nil {
		if errors.Is(err, ErrBadBundle) {
			return err
		}
		// e.g. a sequence number listed twice
		return badBundle("readings file %s could not be loaded: %v", ss.Readings.SHA256, err)
	}
	if n != ss.Readings.Count || count != n {
		return badBundle("readings file %s has %d readings, the manifest says %d", ss.Readings.SHA256, n, ss.Readings.Count)
	}
	_, err = tx.Exec(ctx, `UPDATE live_sessions SET reading_count = $2, last_reading_at = $3 WHERE id = $1`, id, n, last)
	return err
}
