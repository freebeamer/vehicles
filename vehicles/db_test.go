package vehicles

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/freebeamer/accounts/pkg/token"
	"github.com/freebeamer/core/pkg/checksum/bmw/mevd1726"
	"github.com/freebeamer/core/pkg/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Database tests need a PostgreSQL the tests may create and drop
// schemas in, e.g.
//
//	FREEBEAMER_VEHICLES_TEST_DATABASE_URL=postgres://test:test@127.0.0.1:5432/vehicles_test?sslmode=disable go test ./...
const testDBEnv = "FREEBEAMER_VEHICLES_TEST_DATABASE_URL"

var mevdID = uuid.MustParse("0b7c3f5e-6a1d-4f0e-9b8a-2d5c7e1f3a90")

func testStore(t *testing.T) *Store {
	t.Helper()
	url := os.Getenv(testDBEnv)
	if url == "" {
		t.Skipf("%s not set", testDBEnv)
	}
	ctx := context.Background()
	schema := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	cfg, _ := pgxpool.ParseConfig(url)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("second migrate must be a no-op: %v", err)
	}
	return NewStore(pool)
}

func n55(vin string) VehicleDetails {
	year := 2013
	return VehicleDetails{ECUModelID: mevdID, VIN: vin, Make: "BMW", Model: "535i", Year: &year, Engine: "N55", InstalledSoftware: "75P9EJ0B"}
}

// validProfile passes core's vehicleprofile.Validate.
func validProfile(family string) *types.VehicleProfile {
	return &types.VehicleProfile{
		ID: "p1", Label: "Boost table to MAP", ECUFamily: family,
		Workspace: types.BindingWorkspace{DefinitionID: "def", DefinitionSHA256: strings.Repeat("ab", 32), OriginalSHA256: strings.Repeat("cd", 32), OriginalSize: 4 << 20},
		Catalogs:  []types.BindingCatalog{{ID: "mhd.mg1.monitor", Version: 1}},
		Bindings: []types.AxisBinding{{ParameterID: "boost_target", Axis: "x", ChannelID: "RPM", ChannelMeaning: "engine-speed",
			AxisMeaning: "engine-speed", SourceUnit: "rpm", TargetUnit: "rpm", Scale: 1}},
	}
}

func TestSeededECUModel(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	m, err := s.ECUModel(ctx, mevdID)
	if err != nil || m.Vendor != "Bosch" || m.Family != "MEVD17.2.6" || m.TelemetryCatalogID != "" {
		t.Fatalf("seed: %+v %v", m, err)
	}
	if m.ChecksumProviderID != mevd1726.ProviderID {
		t.Fatalf("seeded checksum provider %q, core's is %q", m.ChecksumProviderID, mevd1726.ProviderID)
	}
	if _, err := s.AddECUModel(ctx, "Bosch", "MEVD17.2.6", "", ""); !errors.Is(err, ErrDuplicateECU) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := s.AddECUModel(ctx, " ", "X", "", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("blank vendor: %v", err)
	}
	mg1, err := s.AddECUModel(ctx, " Bosch ", "MG1CS003", "", "mhd.mg1.monitor")
	if err != nil || mg1.Vendor != "Bosch" || mg1.TelemetryCatalogID != "mhd.mg1.monitor" || mg1.ChecksumProviderID != "" {
		t.Fatalf("add: %+v %v", mg1, err)
	}
	if list, _ := s.ECUModels(ctx); len(list) != 2 {
		t.Fatalf("list: %+v", list)
	}
}

func TestStoreVehicles(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	garageA, garageB := uuid.New(), uuid.New()
	tech := uuid.New()

	// Many vehicles, across garages, share one ECU model.
	v1, err := s.RegisterVehicle(ctx, garageA, n55(" wbafr7c5 xdc123456 "), tech)
	if err != nil {
		t.Fatal(err)
	}
	if v1.VIN != "WBAFR7C5XDC123456" || v1.Label != "BMW 535i" || v1.ECUModel.Family != "MEVD17.2.6" || v1.RegisteredBy != tech || v1.UpdatedBy != tech {
		t.Fatalf("registered: %+v", v1)
	}
	if _, err := s.RegisterVehicle(ctx, garageA, n55("WBA-FR7C5X-DC123456"), tech); !errors.Is(err, ErrDuplicateVIN) {
		t.Fatalf("same VIN, same garage: %v", err)
	}
	vB, err := s.RegisterVehicle(ctx, garageB, n55("WBAFR7C5XDC123456"), uuid.New())
	if err != nil {
		t.Fatalf("same VIN in another garage: %v", err)
	}
	if vB.ECUModel.ID != v1.ECUModel.ID {
		t.Fatal("ECU model not shared")
	}
	noVIN, err := s.RegisterVehicle(ctx, garageA, n55(""), tech)
	if err != nil || noVIN.VIN != "" {
		t.Fatalf("no VIN: %+v %v", noVIN, err)
	}
	if _, err := s.RegisterVehicle(ctx, garageA, n55(""), tech); err != nil {
		t.Fatalf("two vehicles without VIN: %v", err)
	}

	for name, d := range map[string]VehicleDetails{
		"bad VIN (has O)": n55("WBAFR7C5XDC12345O"),
		"short VIN":       n55("WBAFR7C5"),
		"no make":         {ECUModelID: mevdID, Model: "x"},
		"no ECU":          {Make: "BMW", Model: "x"},
		"unknown ECU":     {ECUModelID: uuid.New(), Make: "BMW", Model: "x"},
		"year":            func() VehicleDetails { d := n55(""); y := 1900; d.Year = &y; return d }(),
	} {
		if _, err := s.RegisterVehicle(ctx, garageA, d, tech); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}

	// Garage scoping.
	if _, err := s.Vehicle(ctx, garageB, v1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("garage B reads A's vehicle: %v", err)
	}
	if _, err := s.UpdateVehicle(ctx, garageB, v1.ID, n55(""), tech); !errors.Is(err, ErrNotFound) {
		t.Fatalf("garage B edits A's vehicle: %v", err)
	}

	editor := uuid.New()
	d := n55("WBAFR7C5XDC123456")
	d.InstalledSoftware, d.Label = "75P9EJ0C", "Customer 535i"
	v1, err = s.UpdateVehicle(ctx, garageA, v1.ID, d, editor)
	if err != nil || v1.InstalledSoftware != "75P9EJ0C" || v1.Label != "Customer 535i" || v1.UpdatedBy != editor || v1.RegisteredBy != tech {
		t.Fatalf("update: %+v %v", v1, err)
	}

	list, _ := s.Vehicles(ctx, garageA, VehicleFilter{})
	if len(list) != 3 {
		t.Fatalf("list: %d", len(list))
	}
	if list, _ = s.Vehicles(ctx, garageA, VehicleFilter{VIN: "wbafr7c5xdc123456"}); len(list) != 1 || list[0].ID != v1.ID {
		t.Fatalf("by VIN: %+v", list)
	}
	if list, _ = s.Vehicles(ctx, garageA, VehicleFilter{Search: "customer"}); len(list) != 1 {
		t.Fatalf("search: %+v", list)
	}
	if list, _ = s.Vehicles(ctx, garageA, VehicleFilter{Search: "%"}); len(list) != 0 {
		t.Fatalf("search wildcard not escaped: %d results", len(list))
	}

	// Archive: read-only, hidden by default, frees the VIN.
	archived, err := s.ArchiveVehicle(ctx, garageA, v1.ID, editor)
	if err != nil || archived.ArchivedAt == nil || *archived.ArchivedBy != editor {
		t.Fatalf("archive: %+v %v", archived, err)
	}
	if _, err := s.UpdateVehicle(ctx, garageA, v1.ID, d, editor); !errors.Is(err, ErrArchived) {
		t.Fatalf("edit archived: %v", err)
	}
	if list, _ = s.Vehicles(ctx, garageA, VehicleFilter{}); len(list) != 2 {
		t.Fatalf("archived listed by default: %d", len(list))
	}
	if list, _ = s.Vehicles(ctx, garageA, VehicleFilter{IncludeArchived: true}); len(list) != 3 {
		t.Fatalf("include_archived: %d", len(list))
	}
	again, err := s.RegisterVehicle(ctx, garageA, n55("WBAFR7C5XDC123456"), tech)
	if err != nil {
		t.Fatalf("re-register after archive: %v", err)
	}
	if _, err := s.RestoreVehicle(ctx, garageA, v1.ID, editor); !errors.Is(err, ErrDuplicateVIN) {
		t.Fatalf("restore while VIN is taken: %v", err)
	}
	s.ArchiveVehicle(ctx, garageA, again.ID, editor)
	if restored, err := s.RestoreVehicle(ctx, garageA, v1.ID, editor); err != nil || restored.ArchivedAt != nil {
		t.Fatalf("restore: %+v %v", restored, err)
	}
}

func TestStoreProfiles(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	garage, tech := uuid.New(), uuid.New()
	v, _ := s.RegisterVehicle(ctx, garage, n55(""), tech)

	// Every vehicle has exactly one profile from registration.
	p, err := s.Profile(ctx, garage, v.ID)
	if err != nil || p.BindingProfile != nil || p.UpdatedBy != tech {
		t.Fatalf("new profile: %+v %v", p, err)
	}
	if _, err := s.Profile(ctx, uuid.New(), v.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other garage reads profile: %v", err)
	}

	bad := validProfile("MEVD17.2.6")
	bad.Bindings[0].Scale = 0
	if _, err := s.SetBindingProfile(ctx, garage, v.ID, bad, tech); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid profile: %v", err)
	}
	if _, err := s.SetBindingProfile(ctx, garage, v.ID, validProfile("MG1CS003"), tech); !errors.Is(err, ErrProfileMismatch) {
		t.Fatalf("wrong ECU family: %v", err)
	}
	other := uuid.New()
	p, err = s.SetBindingProfile(ctx, garage, v.ID, validProfile("mevd17.2.6"), other)
	if err != nil || p.BindingProfile == nil || p.BindingProfile.Bindings[0].ChannelID != "RPM" || p.UpdatedBy != other {
		t.Fatalf("set: %+v %v", p, err)
	}
	if p, err = s.SetBindingProfile(ctx, garage, v.ID, nil, tech); err != nil || p.BindingProfile != nil {
		t.Fatalf("clear: %+v %v", p, err)
	}
	s.ArchiveVehicle(ctx, garage, v.ID, tech)
	if _, err := s.SetBindingProfile(ctx, garage, v.ID, validProfile(""), tech); !errors.Is(err, ErrArchived) {
		t.Fatalf("profile of archived vehicle: %v", err)
	}
}

// ---- HTTP ----

type localVerifier struct{ v *token.Verifier }

func (l localVerifier) Verify(_ context.Context, raw string) (token.Claims, error) {
	return l.v.Verify(raw)
}

type harness struct {
	t      *testing.T
	store  *Store
	srv    *httptest.Server
	signer *token.Signer
	blobs  *BlobStore
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	s := testStore(t)
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	signer := token.NewSigner(key)
	blobs, err := NewBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Config{Store: s, Blobs: blobs, Verifier: localVerifier{token.NewVerifier(signer.Public())}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.Handler())
	t.Cleanup(srv.Close)
	return &harness{t: t, store: s, srv: srv, signer: signer, blobs: blobs}
}

var (
	technicianRights = []string{"vehicles.read", "vehicles.write", "maps.read", "maps.upload", "live.record", "live.read"}
	viewerRights     = []string{"vehicles.read", "maps.read", "live.read"}
)

func (h *harness) token(garage, account uuid.UUID, rights []string) string {
	now := time.Now()
	raw, err := h.signer.Sign(token.Claims{AccountID: account.String(), Name: "someone", GarageID: garage.String(),
		Rights: rights, IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix(), ID: uuid.NewString()})
	if err != nil {
		h.t.Fatal(err)
	}
	return raw
}

func (h *harness) do(method, path, bearer string, body, out any) int {
	h.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest(method, h.srv.URL+path, &buf)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func TestHTTPVehicles(t *testing.T) {
	h := newHarness(t)
	garageA, garageB := uuid.New(), uuid.New()
	techID := uuid.New()
	tech := h.token(garageA, techID, technicianRights)
	viewer := h.token(garageA, uuid.New(), viewerRights)
	other := h.token(garageB, uuid.New(), technicianRights)

	if code := h.do("GET", "/v1/vehicles", "", nil, nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	var models struct {
		ECUModels []ECUModel `json:"ecu_models"`
	}
	if code := h.do("GET", "/v1/ecu-models", viewer, nil, &models); code != 200 || len(models.ECUModels) != 1 {
		t.Fatalf("ECU models: %d %+v", code, models)
	}

	if code := h.do("POST", "/v1/vehicles", viewer, n55(""), nil); code != 403 {
		t.Fatalf("viewer registers: %d", code)
	}
	var v Vehicle
	if code := h.do("POST", "/v1/vehicles", tech, n55("WBAFR7C5XDC123456"), &v); code != 201 || v.RegisteredBy != techID || v.GarageID != garageA {
		t.Fatalf("register: %d %+v", code, v)
	}
	var e errorBody
	if code := h.do("POST", "/v1/vehicles", tech, n55("WBAFR7C5XDC123456"), &e); code != 409 || e.Error != "duplicate_vin" {
		t.Fatalf("duplicate VIN: %d %+v", code, e)
	}
	if code := h.do("POST", "/v1/vehicles", tech, n55("NOT-A-VIN"), &e); code != 400 || e.Error != "invalid" {
		t.Fatalf("bad VIN: %d %+v", code, e)
	}
	if code := h.do("POST", "/v1/vehicles", tech, map[string]any{"make": "BMW", "colour": "blue"}, nil); code != 400 {
		t.Fatalf("unknown field: %d", code)
	}

	path := "/v1/vehicles/" + v.ID.String()
	var got Vehicle
	if code := h.do("GET", path, viewer, nil, &got); code != 200 || got.VIN != v.VIN || got.ECUModel.Family != "MEVD17.2.6" {
		t.Fatalf("get: %d %+v", code, got)
	}
	if code := h.do("GET", path, other, nil, nil); code != 404 {
		t.Fatalf("other garage reads vehicle: %d", code)
	}
	var list struct{ Vehicles []Vehicle }
	if code := h.do("GET", "/v1/vehicles?vin=wbafr7c5xdc123456", viewer, nil, &list); code != 200 || len(list.Vehicles) != 1 {
		t.Fatalf("by VIN: %d %+v", code, list)
	}
	h.do("GET", "/v1/vehicles", other, nil, &list)
	if len(list.Vehicles) != 0 {
		t.Fatalf("garage B lists A's vehicles: %+v", list)
	}
	if code := h.do("GET", "/v1/vehicles?limit=0", viewer, nil, nil); code != 400 {
		t.Fatalf("bad limit: %d", code)
	}

	d := n55("WBAFR7C5XDC123456")
	d.Label = "Customer 535i"
	if code := h.do("PUT", path, viewer, d, nil); code != 403 {
		t.Fatalf("viewer edits: %d", code)
	}
	if code := h.do("PUT", path, tech, d, &got); code != 200 || got.Label != "Customer 535i" {
		t.Fatalf("update: %d %+v", code, got)
	}

	var p Profile
	if code := h.do("GET", path+"/profile", viewer, nil, &p); code != 200 || p.BindingProfile != nil {
		t.Fatalf("empty profile: %d %+v", code, p)
	}
	if code := h.do("PUT", path+"/profile", tech, profileRequest{validProfile("MG1CS003")}, &e); code != 422 || e.Error != "profile_mismatch" {
		t.Fatalf("mismatched profile: %d %+v", code, e)
	}
	if code := h.do("PUT", path+"/profile", tech, profileRequest{validProfile("MEVD17.2.6")}, &p); code != 200 || p.BindingProfile == nil {
		t.Fatalf("set profile: %d %+v", code, p)
	}
	if code := h.do("PUT", path+"/profile", other, profileRequest{nil}, nil); code != 404 {
		t.Fatalf("other garage clears profile: %d", code)
	}

	if code := h.do("POST", path+"/archive", tech, nil, &got); code != 200 || got.ArchivedAt == nil {
		t.Fatalf("archive: %d %+v", code, got)
	}
	if code := h.do("PUT", path, tech, d, &e); code != 409 || e.Error != "archived" {
		t.Fatalf("edit archived: %d %+v", code, e)
	}
	var restored Vehicle
	if code := h.do("POST", path+"/restore", tech, nil, &restored); code != 200 || restored.ArchivedAt != nil {
		t.Fatalf("restore: %d %+v", code, restored)
	}
	if code := h.do("GET", "/v1/vehicles/not-a-uuid", viewer, nil, nil); code != 404 {
		t.Fatalf("bad id: %d", code)
	}
}
