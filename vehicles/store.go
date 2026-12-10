package vehicles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/freebeamer/core/pkg/types"
	"github.com/freebeamer/core/pkg/vehicleprofile"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound        = errors.New("vehicles: not found")
	ErrInvalid         = errors.New("vehicles: invalid input")
	ErrDuplicateVIN    = errors.New("vehicles: this garage already has an active vehicle with that VIN")
	ErrDuplicateECU    = errors.New("vehicles: that ECU model already exists")
	ErrArchived        = errors.New("vehicles: vehicle is archived")
	ErrProfileMismatch = errors.New("vehicles: profile ECU family doesn't match the vehicle's ECU model")
)

type ECUModel struct {
	ID                 uuid.UUID `json:"id"`
	Vendor             string    `json:"vendor"`
	Family             string    `json:"family"`
	ChecksumProviderID string    `json:"checksum_provider_id,omitempty"`
	TelemetryCatalogID string    `json:"telemetry_catalog_id,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}

type Vehicle struct {
	ID                uuid.UUID  `json:"id"`
	GarageID          uuid.UUID  `json:"garage_id"`
	ECUModel          ECUModel   `json:"ecu_model"`
	VIN               string     `json:"vin,omitempty"`
	Make              string     `json:"make"`
	Model             string     `json:"model"`
	Year              *int       `json:"year,omitempty"`
	Engine            string     `json:"engine"`
	InstalledSoftware string     `json:"installed_software"`
	Label             string     `json:"label"`
	RegisteredBy      uuid.UUID  `json:"registered_by"`
	RegisteredAt      time.Time  `json:"registered_at"`
	UpdatedBy         uuid.UUID  `json:"updated_by"`
	UpdatedAt         time.Time  `json:"updated_at"`
	SeededFrom        *uuid.UUID `json:"seeded_from,omitempty"`
	ArchivedAt        *time.Time `json:"archived_at,omitempty"`
	ArchivedBy        *uuid.UUID `json:"archived_by,omitempty"`
}

type Profile struct {
	VehicleID      uuid.UUID             `json:"vehicle_id"`
	BindingProfile *types.VehicleProfile `json:"binding_profile"`
	UpdatedBy      uuid.UUID             `json:"updated_by"`
	UpdatedAt      time.Time             `json:"updated_at"`
}

// VehicleDetails are the fields a technician enters. ECUModelID is set
// at registration and can be corrected later.
type VehicleDetails struct {
	ECUModelID        uuid.UUID `json:"ecu_model_id"`
	VIN               string    `json:"vin"`
	Make              string    `json:"make"`
	Model             string    `json:"model"`
	Year              *int      `json:"year,omitempty"`
	Engine            string    `json:"engine"`
	InstalledSoftware string    `json:"installed_software"`
	Label             string    `json:"label"`
}

var vinPattern = regexp.MustCompile(`^[A-HJ-NPR-Z0-9]{17}$`)

// NormalizeVIN upper-cases and strips spaces and dashes. An empty VIN is
// allowed (not every car's VIN is known at registration); anything else
// must be 17 characters without I, O or Q.
func NormalizeVIN(vin string) (string, error) {
	vin = strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(vin)))
	if vin != "" && !vinPattern.MatchString(vin) {
		return "", fmt.Errorf("%w: VIN must be 17 characters, letters and digits except I, O and Q", ErrInvalid)
	}
	return vin, nil
}

func (d *VehicleDetails) normalize() error {
	var err error
	if d.VIN, err = NormalizeVIN(d.VIN); err != nil {
		return err
	}
	d.Make, d.Model, d.Engine = strings.TrimSpace(d.Make), strings.TrimSpace(d.Model), strings.TrimSpace(d.Engine)
	d.InstalledSoftware, d.Label = strings.TrimSpace(d.InstalledSoftware), strings.TrimSpace(d.Label)
	if d.Label == "" {
		d.Label = strings.TrimSpace(d.Make + " " + d.Model)
	}
	switch {
	case d.ECUModelID == uuid.Nil:
		return fmt.Errorf("%w: ecu_model_id is required", ErrInvalid)
	case d.Make == "" || d.Model == "" || len(d.Make) > 100 || len(d.Model) > 100:
		return fmt.Errorf("%w: make and model are required (up to 100 characters)", ErrInvalid)
	case len(d.Engine) > 100 || len(d.InstalledSoftware) > 100 || len(d.Label) > 200:
		return fmt.Errorf("%w: a field is too long", ErrInvalid)
	case d.Year != nil && (*d.Year < 1950 || *d.Year > 2100):
		return fmt.Errorf("%w: year must be between 1950 and 2100", ErrInvalid)
	}
	return nil
}

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// ---- ECU models ----

const ecuColumns = `e.id, e.vendor, e.family, COALESCE(e.checksum_provider_id, ''), COALESCE(e.telemetry_catalog_id, ''), e.created_at`

func scanECU(row pgx.Row) (ECUModel, error) {
	var e ECUModel
	err := row.Scan(&e.ID, &e.Vendor, &e.Family, &e.ChecksumProviderID, &e.TelemetryCatalogID, &e.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ECUModel{}, ErrNotFound
	}
	return e, err
}

func (s *Store) ECUModels(ctx context.Context) ([]ECUModel, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+ecuColumns+` FROM ecu_models e ORDER BY e.vendor, e.family`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ECUModel, error) { return scanECU(row) })
}

func (s *Store) ECUModel(ctx context.Context, id uuid.UUID) (ECUModel, error) {
	return scanECU(s.pool.QueryRow(ctx, `SELECT `+ecuColumns+` FROM ecu_models e WHERE e.id = $1`, id))
}

// AddECUModel registers a new ECU model for every garage on this server.
// It is an operator action (CLI), not exposed over HTTP.
func (s *Store) AddECUModel(ctx context.Context, vendor, family, checksumProvider, telemetryCatalog string) (ECUModel, error) {
	vendor, family = strings.TrimSpace(vendor), strings.TrimSpace(family)
	if vendor == "" || family == "" || len(vendor) > 100 || len(family) > 100 {
		return ECUModel{}, fmt.Errorf("%w: vendor and family are required", ErrInvalid)
	}
	id := uuid.New()
	_, err := s.pool.Exec(ctx, `INSERT INTO ecu_models (id, vendor, family, checksum_provider_id, telemetry_catalog_id, created_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6)`, id, vendor, family, strings.TrimSpace(checksumProvider), strings.TrimSpace(telemetryCatalog), now())
	if isUnique(err) {
		return ECUModel{}, ErrDuplicateECU
	}
	if err != nil {
		return ECUModel{}, err
	}
	return s.ECUModel(ctx, id)
}

// ---- vehicles ----

const vehicleColumns = `v.id, v.garage_id, v.vin, v.make, v.model, v.year, v.engine, v.installed_software, v.label,
	v.registered_by, v.registered_at, v.updated_by, v.updated_at, v.seeded_from, v.archived_at, v.archived_by, ` + ecuColumns

const vehicleFrom = ` FROM vehicles v JOIN ecu_models e ON e.id = v.ecu_model_id `

func scanVehicle(row pgx.Row) (Vehicle, error) {
	var v Vehicle
	var vin *string
	err := row.Scan(&v.ID, &v.GarageID, &vin, &v.Make, &v.Model, &v.Year, &v.Engine, &v.InstalledSoftware, &v.Label,
		&v.RegisteredBy, &v.RegisteredAt, &v.UpdatedBy, &v.UpdatedAt, &v.SeededFrom, &v.ArchivedAt, &v.ArchivedBy,
		&v.ECUModel.ID, &v.ECUModel.Vendor, &v.ECUModel.Family, &v.ECUModel.ChecksumProviderID, &v.ECUModel.TelemetryCatalogID, &v.ECUModel.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Vehicle{}, ErrNotFound
	}
	if vin != nil {
		v.VIN = *vin
	}
	return v, err
}

// RegisterVehicle creates the vehicle and its (empty) profile together.
func (s *Store) RegisterVehicle(ctx context.Context, garageID uuid.UUID, d VehicleDetails, by uuid.UUID) (Vehicle, error) {
	if err := d.normalize(); err != nil {
		return Vehicle{}, err
	}
	id, t := uuid.New(), now()
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO vehicles (id, garage_id, ecu_model_id, vin, make, model, year, engine, installed_software, label,
				registered_by, registered_at, updated_by, updated_at)
			VALUES ($1,$2,$3,NULLIF($4,''),$5,$6,$7,$8,$9,$10,$11,$12,$11,$12)`,
			id, garageID, d.ECUModelID, d.VIN, d.Make, d.Model, d.Year, d.Engine, d.InstalledSoftware, d.Label, by, t)
		if err != nil {
			return vehicleWriteError(err)
		}
		_, err = tx.Exec(ctx, `INSERT INTO vehicle_profiles (vehicle_id, updated_by, updated_at) VALUES ($1, $2, $3)`, id, by, t)
		return err
	})
	if err != nil {
		return Vehicle{}, err
	}
	return s.Vehicle(ctx, garageID, id)
}

func vehicleWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "23505" && pgErr.ConstraintName == "vehicles_active_vin":
			return ErrDuplicateVIN
		case pgErr.Code == "23503":
			return fmt.Errorf("%w: unknown ECU model", ErrInvalid)
		}
	}
	return err
}

// Vehicle returns a vehicle of this garage. Vehicles of other garages
// are reported as not found.
func (s *Store) Vehicle(ctx context.Context, garageID, id uuid.UUID) (Vehicle, error) {
	return scanVehicle(s.pool.QueryRow(ctx, `SELECT `+vehicleColumns+vehicleFrom+`WHERE v.garage_id = $1 AND v.id = $2`, garageID, id))
}

type VehicleFilter struct {
	VIN             string
	Search          string // matched against label, make, model and VIN
	IncludeArchived bool
	Limit           int
}

func (s *Store) Vehicles(ctx context.Context, garageID uuid.UUID, f VehicleFilter) ([]Vehicle, error) {
	vin, err := NormalizeVIN(f.VIN)
	if err != nil {
		return nil, err
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	pattern := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(strings.TrimSpace(f.Search)) + "%"
	rows, err := s.pool.Query(ctx, `SELECT `+vehicleColumns+vehicleFrom+`
		WHERE v.garage_id = $1
		  AND ($2 = '' OR v.vin = $2)
		  AND ($3 = '%%' OR v.label ILIKE $3 OR v.make ILIKE $3 OR v.model ILIKE $3 OR v.vin ILIKE $3)
		  AND ($4 OR v.archived_at IS NULL)
		ORDER BY v.registered_at DESC, v.id
		LIMIT $5`, garageID, vin, pattern, f.IncludeArchived, f.Limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Vehicle, error) { return scanVehicle(row) })
}

// UpdateVehicle replaces the editable fields. Archived vehicles are
// read-only.
func (s *Store) UpdateVehicle(ctx context.Context, garageID, id uuid.UUID, d VehicleDetails, by uuid.UUID) (Vehicle, error) {
	if err := d.normalize(); err != nil {
		return Vehicle{}, err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE vehicles SET ecu_model_id=$3, vin=NULLIF($4,''), make=$5, model=$6, year=$7, engine=$8,
			installed_software=$9, label=$10, updated_by=$11, updated_at=$12
		WHERE garage_id=$1 AND id=$2 AND archived_at IS NULL`,
		garageID, id, d.ECUModelID, d.VIN, d.Make, d.Model, d.Year, d.Engine, d.InstalledSoftware, d.Label, by, now())
	if err != nil {
		return Vehicle{}, vehicleWriteError(err)
	}
	if tag.RowsAffected() == 0 {
		return Vehicle{}, s.missingOrArchived(ctx, garageID, id)
	}
	return s.Vehicle(ctx, garageID, id)
}

func (s *Store) missingOrArchived(ctx context.Context, garageID, id uuid.UUID) error {
	v, err := s.Vehicle(ctx, garageID, id)
	if err != nil {
		return err
	}
	if v.ArchivedAt != nil {
		return ErrArchived
	}
	return ErrNotFound
}

// ArchiveVehicle hides the vehicle from the default list and makes it
// read-only. Its history is kept. Archiving twice is a no-op.
func (s *Store) ArchiveVehicle(ctx context.Context, garageID, id uuid.UUID, by uuid.UUID) (Vehicle, error) {
	if _, err := s.pool.Exec(ctx, `UPDATE vehicles SET archived_at=$3, archived_by=$4 WHERE garage_id=$1 AND id=$2 AND archived_at IS NULL`,
		garageID, id, now(), by); err != nil {
		return Vehicle{}, err
	}
	return s.Vehicle(ctx, garageID, id)
}

// RestoreVehicle undoes ArchiveVehicle. It fails if another active
// vehicle of the garage has taken the VIN meanwhile.
func (s *Store) RestoreVehicle(ctx context.Context, garageID, id uuid.UUID, by uuid.UUID) (Vehicle, error) {
	_, err := s.pool.Exec(ctx, `UPDATE vehicles SET archived_at=NULL, archived_by=NULL, updated_by=$3, updated_at=$4
		WHERE garage_id=$1 AND id=$2 AND archived_at IS NOT NULL`, garageID, id, by, now())
	if err != nil {
		return Vehicle{}, vehicleWriteError(err)
	}
	return s.Vehicle(ctx, garageID, id)
}

// ---- profiles ----

func (s *Store) Profile(ctx context.Context, garageID, vehicleID uuid.UUID) (Profile, error) {
	var p Profile
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT p.vehicle_id, p.binding_profile, p.updated_by, p.updated_at
		FROM vehicle_profiles p JOIN vehicles v ON v.id = p.vehicle_id
		WHERE v.garage_id = $1 AND v.id = $2`, garageID, vehicleID).Scan(&p.VehicleID, &raw, &p.UpdatedBy, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, ErrNotFound
	}
	if err != nil {
		return Profile{}, err
	}
	if raw != nil {
		p.BindingProfile = &types.VehicleProfile{}
		if err := json.Unmarshal(raw, p.BindingProfile); err != nil {
			return Profile{}, err
		}
	}
	return p, nil
}

// SetBindingProfile attaches (or with nil, clears) the vehicle's binding
// profile. It must pass core's vehicleprofile.Validate, and if it names
// an ECU family that must be the vehicle's.
func (s *Store) SetBindingProfile(ctx context.Context, garageID, vehicleID uuid.UUID, profile *types.VehicleProfile, by uuid.UUID) (Profile, error) {
	var raw []byte
	if profile != nil {
		if err := vehicleprofile.Validate(*profile); err != nil {
			return Profile{}, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		v, err := s.Vehicle(ctx, garageID, vehicleID)
		if err != nil {
			return Profile{}, err
		}
		if profile.ECUFamily != "" && !strings.EqualFold(profile.ECUFamily, v.ECUModel.Family) {
			return Profile{}, ErrProfileMismatch
		}
		if raw, err = json.Marshal(profile); err != nil {
			return Profile{}, err
		}
	}
	tag, err := s.pool.Exec(ctx, `UPDATE vehicle_profiles p SET binding_profile=$3, updated_by=$4, updated_at=$5
		FROM vehicles v WHERE v.id = p.vehicle_id AND v.garage_id=$1 AND v.id=$2 AND v.archived_at IS NULL`,
		garageID, vehicleID, raw, by, now())
	if err != nil {
		return Profile{}, err
	}
	if tag.RowsAffected() == 0 {
		return Profile{}, s.missingOrArchived(ctx, garageID, vehicleID)
	}
	return s.Profile(ctx, garageID, vehicleID)
}

func isUnique(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }
