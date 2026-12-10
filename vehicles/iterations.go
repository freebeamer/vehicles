package vehicles

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/freebeamer/core/pkg/checksum"
	"github.com/freebeamer/core/pkg/checksum/bmw/mevd1726"
	"github.com/freebeamer/core/pkg/identify"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	ErrBadParent         = errors.New("vehicles: the vehicle has no iteration with that parent number")
	ErrUnknownDefinition = errors.New("vehicles: definition must be an .xdf, .a2l or .mapdef file")
)

type Iteration struct {
	ID                   uuid.UUID  `json:"id"`
	VehicleID            uuid.UUID  `json:"vehicle_id"`
	Number               int        `json:"number"`
	ParentID             *uuid.UUID `json:"parent_id,omitempty"`
	ParentNumber         *int       `json:"parent_number,omitempty"`
	Kind                 string     `json:"kind"`
	BIN                  FileRef    `json:"bin"`
	Definition           *FileRef   `json:"definition,omitempty"`
	DefinitionFormat     string     `json:"definition_format,omitempty"`
	ChecksumProvider     string     `json:"checksum_provider,omitempty"`
	ChecksumValid        *bool      `json:"checksum_valid,omitempty"`
	ChecksumSummary      string     `json:"checksum_summary"`
	IdentifiedFamily     string     `json:"identified_family,omitempty"`
	IdentifiedSoftware   []string   `json:"identified_software"`
	IdentifiedConfidence string     `json:"identified_confidence,omitempty"`
	Notes                string     `json:"notes"`
	TechnicianID         *uuid.UUID `json:"technician_id,omitempty"`
	ImportedTransfer     *uuid.UUID `json:"imported_transfer,omitempty"`
	ImportedTechnician   string     `json:"imported_technician,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	// Warnings are worked out from the above and the vehicle each time
	// the iteration is read; they are advice, not errors.
	Warnings []string `json:"warnings"`
}

type FileRef struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Name   string `json:"name"`
}

// NewIteration is one upload. Kind defaults to "stock" for a vehicle's
// first iteration and "tune" after that; ParentNumber defaults to the
// latest iteration.
type NewIteration struct {
	Kind           string
	ParentNumber   *int
	Notes          string
	BIN            *Staged
	BINName        string
	Definition     *Staged
	DefinitionName string
	TechnicianID   uuid.UUID
	TechnicianName string
}

// Inspection is what core reports about a BIN.
type Inspection struct {
	ChecksumProvider string
	ChecksumValid    *bool
	ChecksumSummary  string
	Family           string
	Software         []string
	Confidence       string
}

// checksums is the set of checksum providers core validates. Add new
// ones here as core gains them.
var checksums = func() *checksum.Registry {
	r, err := checksum.NewRegistry(mevd1726.New())
	if err != nil {
		panic(err)
	}
	return r
}()

// Inspect runs core's ECU identification and checksum verification.
func Inspect(bin []byte) Inspection {
	id := identify.Identify(bin)
	in := Inspection{Family: id.ECUFamily, Software: id.Software, Confidence: id.Confidence.String()}
	if in.Software == nil {
		in.Software = []string{}
	}
	provider, results, err := checksums.Verify(bin)
	switch {
	case errors.Is(err, checksum.ErrProviderNotFound):
		in.ChecksumSummary = "no checksum provider recognised this image"
	case errors.Is(err, checksum.ErrAmbiguousProvider):
		in.ChecksumSummary = "several checksum providers matched this image equally"
	case err != nil:
		valid := false
		in.ChecksumProvider, in.ChecksumValid, in.ChecksumSummary = provider, &valid, "verification failed: "+err.Error()
	default:
		valid := checksum.AllValid(results)
		good := 0
		var bad []string
		for _, r := range results {
			if r.Valid {
				good++
			} else {
				bad = append(bad, r.Name)
			}
		}
		in.ChecksumProvider, in.ChecksumValid = provider, &valid
		in.ChecksumSummary = fmt.Sprintf("%d of %d checksum regions valid", good, len(results))
		if len(bad) > 0 {
			in.ChecksumSummary += "; invalid: " + strings.Join(bad, ", ")
		}
	}
	return in
}

func definitionFormat(name string) (string, error) {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".xdf":
		return "xdf", nil
	case ".a2l":
		return "a2l", nil
	case ".mapdef":
		return "mapdef", nil
	}
	return "", ErrUnknownDefinition
}

// cleanName keeps only the base name of an uploaded file, for display
// and as the download file name.
func cleanName(name, fallback string) string {
	name = filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), `\`, "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == "/" {
		return fallback
	}
	if len(name) > 255 {
		name = name[len(name)-255:]
	}
	return name
}

// AddIteration records an upload as the vehicle's next iteration. The
// staged files are moved into the blob store before the database commit,
// so a recorded iteration always has its files; a failed commit can at
// worst leave an unreferenced file behind.
func (s *Store) AddIteration(ctx context.Context, garageID, vehicleID uuid.UUID, in NewIteration) (Iteration, error) {
	if in.BIN == nil {
		return Iteration{}, fmt.Errorf("%w: a BIN file is required", ErrInvalid)
	}
	var defFormat string
	if in.Definition != nil {
		var err error
		if defFormat, err = definitionFormat(in.DefinitionName); err != nil {
			return Iteration{}, err
		}
	}
	if in.Kind != "" && in.Kind != "stock" && in.Kind != "tune" && in.Kind != "revert" {
		return Iteration{}, fmt.Errorf("%w: kind must be stock, tune or revert", ErrInvalid)
	}
	if len(in.Notes) > 10000 {
		return Iteration{}, fmt.Errorf("%w: notes are limited to 10000 characters", ErrInvalid)
	}
	inspection := Inspect(in.BIN.Bytes)

	id := uuid.New()
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var archived *time.Time
		err := tx.QueryRow(ctx, `SELECT archived_at FROM vehicles WHERE garage_id = $1 AND id = $2 FOR UPDATE`, garageID, vehicleID).Scan(&archived)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if archived != nil {
			return ErrArchived
		}
		var latest *uuid.UUID
		var number int
		if err := tx.QueryRow(ctx, `SELECT (SELECT id FROM map_iterations WHERE vehicle_id = $1 ORDER BY number DESC LIMIT 1),
				COALESCE(max(number), 0) + 1 FROM map_iterations WHERE vehicle_id = $1`, vehicleID).Scan(&latest, &number); err != nil {
			return err
		}
		parent := latest
		if in.ParentNumber != nil {
			var id uuid.UUID
			err := tx.QueryRow(ctx, `SELECT id FROM map_iterations WHERE vehicle_id = $1 AND number = $2`, vehicleID, *in.ParentNumber).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrBadParent
			}
			if err != nil {
				return err
			}
			parent = &id
		}
		kind := in.Kind
		if kind == "" {
			kind = "tune"
			if number == 1 {
				kind = "stock"
			}
		}

		for _, f := range []*Staged{in.BIN, in.Definition} {
			if f == nil {
				continue
			}
			if err := f.Commit(); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO blobs (sha256, size, created_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, f.SHA256, f.Size, now()); err != nil {
				return err
			}
		}
		var defSHA, defName, defFmt *string
		if in.Definition != nil {
			name := cleanName(in.DefinitionName, "definition."+defFormat)
			defSHA, defName, defFmt = &in.Definition.SHA256, &name, &defFormat
		}
		_, err = tx.Exec(ctx, `INSERT INTO map_iterations (id, vehicle_id, number, parent_id, kind, bin_sha256, bin_name,
				definition_sha256, definition_name, definition_format, checksum_provider, checksum_valid, checksum_summary,
				identified_family, identified_software, identified_confidence, notes, technician_id, technician_name, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''),$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
			id, vehicleID, number, parent, kind, in.BIN.SHA256, cleanName(in.BINName, "image.bin"),
			defSHA, defName, defFmt, inspection.ChecksumProvider, inspection.ChecksumValid, inspection.ChecksumSummary,
			inspection.Family, inspection.Software, inspection.Confidence, strings.TrimSpace(in.Notes), in.TechnicianID, in.TechnicianName, now())
		return err
	})
	if err != nil {
		return Iteration{}, err
	}
	return s.Iteration(ctx, garageID, vehicleID, 0, &id)
}

const iterationColumns = `i.id, i.vehicle_id, i.number, i.parent_id, p.number, i.kind,
	i.bin_sha256, bb.size, i.bin_name, i.definition_sha256, db.size, i.definition_name, COALESCE(i.definition_format, ''),
	COALESCE(i.checksum_provider, ''), i.checksum_valid, i.checksum_summary,
	i.identified_family, i.identified_software, i.identified_confidence, i.notes,
	i.technician_id, i.imported_transfer, COALESCE(i.imported_technician, ''), i.created_at`

const iterationFrom = ` FROM map_iterations i
	JOIN vehicles v ON v.id = i.vehicle_id
	JOIN blobs bb ON bb.sha256 = i.bin_sha256
	LEFT JOIN blobs db ON db.sha256 = i.definition_sha256
	LEFT JOIN map_iterations p ON p.id = i.parent_id `

func scanIteration(row pgx.Row) (Iteration, error) {
	var it Iteration
	var defSHA, defName *string
	var defSize *int64
	err := row.Scan(&it.ID, &it.VehicleID, &it.Number, &it.ParentID, &it.ParentNumber, &it.Kind,
		&it.BIN.SHA256, &it.BIN.Size, &it.BIN.Name, &defSHA, &defSize, &defName, &it.DefinitionFormat,
		&it.ChecksumProvider, &it.ChecksumValid, &it.ChecksumSummary,
		&it.IdentifiedFamily, &it.IdentifiedSoftware, &it.IdentifiedConfidence, &it.Notes,
		&it.TechnicianID, &it.ImportedTransfer, &it.ImportedTechnician, &it.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Iteration{}, ErrNotFound
	}
	if defSHA != nil {
		it.Definition = &FileRef{SHA256: *defSHA, Size: *defSize, Name: *defName}
	}
	return it, err
}

// Iteration returns one iteration of a vehicle of this garage, by number
// or (when id is set) by ID.
func (s *Store) Iteration(ctx context.Context, garageID, vehicleID uuid.UUID, number int, id *uuid.UUID) (Iteration, error) {
	v, err := s.Vehicle(ctx, garageID, vehicleID)
	if err != nil {
		return Iteration{}, err
	}
	it, err := scanIteration(s.pool.QueryRow(ctx, `SELECT `+iterationColumns+iterationFrom+`
		WHERE v.garage_id = $1 AND i.vehicle_id = $2 AND (i.number = $3 OR i.id = $4)`, garageID, vehicleID, number, id))
	if err != nil {
		return Iteration{}, err
	}
	s.addWarnings(ctx, v, &it)
	return it, nil
}

// Iterations lists a vehicle's iterations, oldest first.
func (s *Store) Iterations(ctx context.Context, garageID, vehicleID uuid.UUID) ([]Iteration, error) {
	v, err := s.Vehicle(ctx, garageID, vehicleID)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+iterationColumns+iterationFrom+`
		WHERE v.garage_id = $1 AND i.vehicle_id = $2 ORDER BY i.number`, garageID, vehicleID)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Iteration, error) { return scanIteration(row) })
	if err != nil {
		return nil, err
	}
	bins := map[uuid.UUID]string{}
	for _, it := range list {
		bins[it.ID] = it.BIN.SHA256
	}
	for i := range list {
		list[i].Warnings = warnings(v, list[i], bins)
	}
	return list, nil
}

func (s *Store) addWarnings(ctx context.Context, v Vehicle, it *Iteration) {
	bins := map[uuid.UUID]string{}
	if it.ParentID != nil {
		var sha string
		if err := s.pool.QueryRow(ctx, `SELECT bin_sha256 FROM map_iterations WHERE id = $1`, *it.ParentID).Scan(&sha); err == nil {
			bins[*it.ParentID] = sha
		}
	}
	it.Warnings = warnings(v, *it, bins)
}

// warnings compares what core found in the BIN with the vehicle record.
func warnings(v Vehicle, it Iteration, parentBins map[uuid.UUID]string) []string {
	out := []string{}
	switch {
	case it.ChecksumValid == nil:
		out = append(out, "checksums not verified: "+it.ChecksumSummary)
	case !*it.ChecksumValid:
		out = append(out, "checksums invalid: "+it.ChecksumSummary)
	}
	if want := v.ECUModel.ChecksumProviderID; want != "" && it.ChecksumProvider != "" && it.ChecksumProvider != want {
		out = append(out, fmt.Sprintf("checksummed as %s, but this vehicle's ECU model uses %s", it.ChecksumProvider, want))
	}
	if it.IdentifiedFamily != "" && !strings.EqualFold(it.IdentifiedFamily, v.ECUModel.Family) {
		out = append(out, fmt.Sprintf("image identifies as %s, but the vehicle's ECU model is %s", it.IdentifiedFamily, v.ECUModel.Family))
	}
	if sw := v.InstalledSoftware; sw != "" && len(it.IdentifiedSoftware) > 0 && !slices.ContainsFunc(it.IdentifiedSoftware, func(s string) bool { return strings.EqualFold(s, sw) }) {
		out = append(out, fmt.Sprintf("image software %s doesn't include the vehicle's installed software %s", strings.Join(it.IdentifiedSoftware, ", "), sw))
	}
	if it.ParentID != nil && parentBins[*it.ParentID] == it.BIN.SHA256 {
		out = append(out, "BIN is identical to the parent iteration")
	}
	return out
}
