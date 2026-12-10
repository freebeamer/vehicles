package vehicles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/freebeamer/core/pkg/relayapi"
	"github.com/freebeamer/core/pkg/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	ErrUnknownSession  = errors.New("vehicles: not a recorded live session")
	ErrRejectedReading = errors.New("vehicles: reading refused")
	ErrSessionEnded    = errors.New("vehicles: live session already ended")
)

type LiveSession struct {
	ID                 uuid.UUID  `json:"id"`
	VehicleID          uuid.UUID  `json:"vehicle_id"`
	TechnicianID       *uuid.UUID `json:"technician_id,omitempty"`
	ImportedTransfer   *uuid.UUID `json:"imported_transfer,omitempty"`
	ImportedTechnician string     `json:"imported_technician,omitempty"`
	MapIterationID     *uuid.UUID `json:"map_iteration_id,omitempty"`
	MapIteration       *int       `json:"map_iteration,omitempty"` // its number
	CatalogID          string     `json:"catalog_id"`
	CatalogVersion     int        `json:"catalog_version"`
	Notes              string     `json:"notes"`
	DeviceID           string     `json:"device_id,omitempty"`
	StartedAt          time.Time  `json:"started_at"`
	EndedAt            *time.Time `json:"ended_at,omitempty"`
	EndedBy            *uuid.UUID `json:"ended_by,omitempty"`
	EndReason          string     `json:"end_reason,omitempty"`
	LastReadingAt      *time.Time `json:"last_reading_at,omitempty"`
	ReadingCount       int64      `json:"reading_count"`
	RejectedCount      int64      `json:"rejected_count"`
}

type Reading struct {
	Sequence   int64              `json:"sequence"`
	Timestamp  time.Time          `json:"timestamp"`
	ReceivedAt time.Time          `json:"received_at"`
	Values     map[string]float64 `json:"values"`
}

// TelemetrySessionID is how a session ID travels in telemetry samples:
// 32 lowercase hex digits, the same form telemetry.NewSession makes.
func TelemetrySessionID(id uuid.UUID) string { return strings.ReplaceAll(id.String(), "-", "") }

func parseTelemetrySessionID(raw string) (uuid.UUID, bool) {
	if len(raw) != 32 {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(raw)
	if err != nil || TelemetrySessionID(id) != raw {
		return uuid.Nil, false
	}
	return id, true
}

// TelemetrySession is what the phone puts in every sample of the
// session: the ID, the catalog, and the vehicle claim from the registry.
func (ls LiveSession) TelemetrySession(v Vehicle) telemetry.Session {
	return telemetry.Session{
		ID: TelemetrySessionID(ls.ID), CatalogID: ls.CatalogID, CatalogVersion: ls.CatalogVersion,
		Vehicle: &telemetry.VehicleClaim{Label: v.Label, ECUFamily: v.ECUModel.Family, Software: v.InstalledSoftware},
	}
}

type NewLiveSession struct {
	MapIteration   *int // the iteration number flashed on the car, if known
	Notes          string
	TechnicianID   uuid.UUID
	TechnicianName string
}

// StartLiveSession opens a recording for a vehicle. The catalog is the
// vehicle ECU model's, or core's MG1 monitor catalog (the only one the
// relay accepts today) when the model has none established.
func (s *Store) StartLiveSession(ctx context.Context, garageID, vehicleID uuid.UUID, in NewLiveSession) (LiveSession, Vehicle, error) {
	if len(in.Notes) > 10000 {
		return LiveSession{}, Vehicle{}, fmt.Errorf("%w: notes are limited to 10000 characters", ErrInvalid)
	}
	v, err := s.Vehicle(ctx, garageID, vehicleID)
	if err != nil {
		return LiveSession{}, Vehicle{}, err
	}
	if v.ArchivedAt != nil {
		return LiveSession{}, Vehicle{}, ErrArchived
	}
	catalog := v.ECUModel.TelemetryCatalogID
	if catalog == "" {
		catalog = telemetry.MG1CatalogID
	}
	if catalog != telemetry.MG1CatalogID {
		return LiveSession{}, Vehicle{}, fmt.Errorf("%w: live-data catalog %s is not supported by this server", ErrInvalid, catalog)
	}
	var iteration *uuid.UUID
	if in.MapIteration != nil {
		var id uuid.UUID
		err := s.pool.QueryRow(ctx, `SELECT id FROM map_iterations WHERE vehicle_id = $1 AND number = $2`, vehicleID, *in.MapIteration).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return LiveSession{}, Vehicle{}, fmt.Errorf("%w: the vehicle has no iteration %d", ErrInvalid, *in.MapIteration)
		}
		if err != nil {
			return LiveSession{}, Vehicle{}, err
		}
		iteration = &id
	}
	id := uuid.New()
	_, err = s.pool.Exec(ctx, `INSERT INTO live_sessions (id, vehicle_id, technician_id, technician_name, map_iteration_id, catalog_id, catalog_version, notes, started_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		id, vehicleID, in.TechnicianID, in.TechnicianName, iteration, catalog, telemetry.MG1CatalogVersion, strings.TrimSpace(in.Notes), now())
	if err != nil {
		return LiveSession{}, Vehicle{}, err
	}
	ls, err := s.LiveSession(ctx, garageID, vehicleID, id)
	return ls, v, err
}

const liveColumns = `l.id, l.vehicle_id, l.technician_id, l.imported_transfer, COALESCE(l.imported_technician, ''),
	l.map_iteration_id, mi.number, l.catalog_id, l.catalog_version, l.notes, COALESCE(l.device_id, ''),
	l.started_at, l.ended_at, l.ended_by, COALESCE(l.end_reason, ''), l.last_reading_at, l.reading_count, l.rejected_count`

const liveFrom = ` FROM live_sessions l
	JOIN vehicles v ON v.id = l.vehicle_id
	LEFT JOIN map_iterations mi ON mi.id = l.map_iteration_id `

func scanLive(row pgx.Row) (LiveSession, error) {
	var ls LiveSession
	err := row.Scan(&ls.ID, &ls.VehicleID, &ls.TechnicianID, &ls.ImportedTransfer, &ls.ImportedTechnician,
		&ls.MapIterationID, &ls.MapIteration, &ls.CatalogID, &ls.CatalogVersion, &ls.Notes, &ls.DeviceID,
		&ls.StartedAt, &ls.EndedAt, &ls.EndedBy, &ls.EndReason, &ls.LastReadingAt, &ls.ReadingCount, &ls.RejectedCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return LiveSession{}, ErrNotFound
	}
	return ls, err
}

func (s *Store) LiveSession(ctx context.Context, garageID, vehicleID, id uuid.UUID) (LiveSession, error) {
	return scanLive(s.pool.QueryRow(ctx, `SELECT `+liveColumns+liveFrom+`WHERE v.garage_id = $1 AND l.vehicle_id = $2 AND l.id = $3`, garageID, vehicleID, id))
}

// LiveSessions lists a vehicle's sessions, newest first.
func (s *Store) LiveSessions(ctx context.Context, garageID, vehicleID uuid.UUID, limit int) ([]LiveSession, error) {
	if _, err := s.Vehicle(ctx, garageID, vehicleID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT `+liveColumns+liveFrom+`WHERE v.garage_id = $1 AND l.vehicle_id = $2
		ORDER BY l.started_at DESC, l.id LIMIT $3`, garageID, vehicleID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (LiveSession, error) { return scanLive(row) })
}

// EndLiveSession marks the session ended. Readings that arrive later
// (a phone uploading its offline spool) are still stored.
func (s *Store) EndLiveSession(ctx context.Context, garageID, vehicleID, id, by uuid.UUID) (LiveSession, error) {
	ls, err := s.LiveSession(ctx, garageID, vehicleID, id)
	if err != nil {
		return LiveSession{}, err
	}
	if ls.EndedAt != nil {
		return LiveSession{}, ErrSessionEnded
	}
	tag, err := s.pool.Exec(ctx, `UPDATE live_sessions SET ended_at = $2, ended_by = $3, end_reason = 'ended' WHERE id = $1 AND ended_at IS NULL`, id, now(), by)
	if err != nil {
		return LiveSession{}, err
	}
	if tag.RowsAffected() == 0 {
		return LiveSession{}, ErrSessionEnded
	}
	return s.LiveSession(ctx, garageID, vehicleID, id)
}

// CloseIdleSessions ends open sessions with no reading (or, without
// any, no start) within idle. The end time is the last activity.
func (s *Store) CloseIdleSessions(ctx context.Context, idle time.Duration) (int64, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE live_sessions SET ended_at = COALESCE(last_reading_at, started_at), end_reason = 'idle'
		WHERE ended_at IS NULL AND COALESCE(last_reading_at, started_at) < $1`, now().Add(-idle))
	return tag.RowsAffected(), err
}

// RecoverableSessions are the sessions whose readings may still be in
// the relay's retention window: open, or ended since cutoff.
func (s *Store) RecoverableSessions(ctx context.Context, cutoff time.Time) ([]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM live_sessions WHERE ended_at IS NULL OR ended_at >= $1 OR last_reading_at >= $1`, cutoff)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// RecordReading stores one sample from the relay. Samples of sessions
// this service didn't start return ErrUnknownSession (the relay carries
// other traffic too). A sample from another device than the session's
// first, for another catalog, or with invalid values is counted on the
// session and refused. Repeats are ignored: stored is false.
func (s *Store) RecordReading(ctx context.Context, env relayapi.LiveEnvelope) (stored bool, err error) {
	if env.Session == nil || env.Sequence == nil {
		return false, ErrUnknownSession
	}
	id, ok := parseTelemetrySessionID(env.Session.ID)
	if !ok {
		return false, ErrUnknownSession
	}
	sample := telemetry.Sample{Version: env.Version, Session: env.Session, Sequence: env.Sequence, DeviceID: env.DeviceID, Timestamp: env.Timestamp, Values: env.Values}
	received := now()
	var reason string
	if env.ReceivedAt != nil {
		received = env.ReceivedAt.UTC()
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var catalog string
		var version int
		var device *string
		err := tx.QueryRow(ctx, `SELECT catalog_id, catalog_version, device_id FROM live_sessions WHERE id = $1 FOR UPDATE`, id).Scan(&catalog, &version, &device)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownSession
		}
		if err != nil {
			return err
		}
		switch {
		case sample.Validate() != nil:
			reason = "invalid sample"
		case env.Session.CatalogID != catalog || env.Session.CatalogVersion != version:
			reason = "catalog differs from the session's"
		case device != nil && *device != env.DeviceID:
			reason = "sent by a different device than the session's"
		}
		if reason != "" {
			// Committed, so the count survives; reported after.
			_, err := tx.Exec(ctx, `UPDATE live_sessions SET rejected_count = rejected_count + 1 WHERE id = $1`, id)
			return err
		}
		values, err := json.Marshal(env.Values)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO live_readings (session_id, sequence, ts_client, ts_received, values_json)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, id, int64(*env.Sequence), env.Timestamp.UTC(), received, values)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		stored = true
		_, err = tx.Exec(ctx, `UPDATE live_sessions SET reading_count = reading_count + 1,
				last_reading_at = GREATEST(last_reading_at, $2), device_id = COALESCE(device_id, $3)
			WHERE id = $1`, id, received, env.DeviceID)
		return err
	})
	if err == nil && reason != "" {
		return false, fmt.Errorf("%w: %s", ErrRejectedReading, reason)
	}
	return stored, err
}

// Readings returns up to limit readings after afterSequence (-1 for the
// start), in sequence order, and whether more follow.
func (s *Store) Readings(ctx context.Context, garageID, vehicleID, sessionID uuid.UUID, afterSequence int64, limit int) ([]Reading, bool, error) {
	if _, err := s.LiveSession(ctx, garageID, vehicleID, sessionID); err != nil {
		return nil, false, err
	}
	rows, err := s.pool.Query(ctx, `SELECT sequence, ts_client, ts_received, values_json FROM live_readings
		WHERE session_id = $1 AND sequence > $2 ORDER BY sequence LIMIT $3`, sessionID, afterSequence, limit+1)
	if err != nil {
		return nil, false, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Reading, error) {
		var r Reading
		var raw []byte
		if err := row.Scan(&r.Sequence, &r.Timestamp, &r.ReceivedAt, &raw); err != nil {
			return r, err
		}
		return r, json.Unmarshal(raw, &r.Values)
	})
	if err != nil {
		return nil, false, err
	}
	more := len(list) > limit
	if more {
		list = list[:limit]
	}
	return list, more, nil
}
