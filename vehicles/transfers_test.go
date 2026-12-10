package vehicles

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/freebeamer/accounts/pkg/token"
	"github.com/freebeamer/vehicles/federation"
	"github.com/google/uuid"
)

type fakeSettings struct{ off atomic.Bool }

func (f *fakeSettings) IncomingTransfersEnabled(context.Context, uuid.UUID) (bool, error) {
	return !f.off.Load(), nil
}

// deployment is one garage's server: a discovery document (what the
// garage service publishes) and this vehicles service.
type deployment struct {
	*harness
	garage    uuid.UUID
	server    *Server
	key       ed25519.PrivateKey
	settings  *fakeSettings
	identity  *httptest.Server // serves /.well-known/freebeamer
	api       *httptest.Server // this vehicles service
	published atomic.Value     // ed25519.PublicKey to publish
	endorsed  atomic.Value     // []federation.Endorsement to publish
	current   atomic.Pointer[Server]
	config    Config
	clock     *testClock
}

// rotate restarts the deployment's vehicles service with a new server
// key, publishing an endorsement by the old key if endorse is set.
func (d *deployment) rotate(t *testing.T, endorse bool) {
	t.Helper()
	_, next, _ := ed25519.GenerateKey(rand.Reader)
	if endorse {
		list, _ := d.endorsed.Load().([]federation.Endorsement)
		d.endorsed.Store(append(list, federation.Endorse(d.key, next.Public().(ed25519.PublicKey))))
	}
	d.key = next
	d.published.Store(next.Public().(ed25519.PublicKey))
	cfg := d.config
	fc := *cfg.Federation
	fc.Key = next
	cfg.Federation = &fc
	server, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	d.server = server
	d.current.Store(server)
}

type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

func host(u string) string { return strings.TrimPrefix(u, "http://") }

// newFederation starts two deployments that may talk to each other
// over loopback.
func newFederation(t *testing.T) (a, b *deployment) {
	t.Helper()
	clock := &testClock{at: time.Now().UTC()}
	deps := []*deployment{{}, {}}
	for i, d := range deps {
		name := []string{"Sofia Tuning", "Plovdiv Performance"}[i]
		d.clock = clock
		d.garage = uuid.New()
		d.settings = &fakeSettings{}
		_, d.key, _ = ed25519.GenerateKey(rand.Reader)
		d.published.Store(d.key.Public().(ed25519.PublicKey))
		d.identity = httptest.NewUnstartedServer(nil)
		d.api = httptest.NewUnstartedServer(nil)
		d.identity.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pub := d.published.Load().(ed25519.PublicKey)
			transfers := "accepting"
			if d.settings.off.Load() {
				transfers = "disabled"
			}
			endorsements, _ := d.endorsed.Load().([]federation.Endorsement)
			json.NewEncoder(w).Encode(map[string]any{
				"freebeamer": 1, "server_url": "http://" + d.identity.Listener.Addr().String(), "garage_name": name,
				"endorsements":   endorsements,
				"federation_api": "http://" + d.api.Listener.Addr().String(), "transfers": transfers,
				"keys": []map[string]string{{"id": federation.KeyID(pub), "ed25519_public_key": base64.StdEncoding.EncodeToString(pub)}},
			})
		})
		d.identity.Start()
		t.Cleanup(d.identity.Close)
	}
	var allow federation.AllowList
	for _, d := range deps {
		allow = append(allow, d.identity.Listener.Addr().String(), d.api.Listener.Addr().String())
	}
	for _, d := range deps {
		s := testStore(t)
		_, tokenKey, _ := ed25519.GenerateKey(rand.Reader)
		signer := token.NewSigner(tokenKey)
		blobs, err := NewBlobStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		d.config = Config{Store: s, Blobs: blobs, Verifier: localVerifier{token.NewVerifier(signer.Public())},
			Federation: &FederationConfig{
				ServerURL: "http://" + d.identity.Listener.Addr().String(), APIURL: "http://" + d.api.Listener.Addr().String(),
				GarageID: d.garage, Key: d.key, Allow: allow, Settings: d.settings, Now: clock.now,
			}}
		d.server, err = NewServer(d.config)
		if err != nil {
			t.Fatal(err)
		}
		d.current.Store(d.server)
		d.api.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			d.current.Load().Handler().ServeHTTP(w, r)
		})
		d.api.Start()
		t.Cleanup(d.api.Close)
		d.harness = &harness{t: t, store: s, srv: d.api, signer: signer, blobs: blobs}
	}
	return deps[0], deps[1]
}

func (d *deployment) url() string { return "http://" + d.identity.Listener.Addr().String() }

var (
	managerRights = []string{"vehicles.read", "vehicles.write", "maps.read", "maps.upload", "live.record", "live.read",
		"vehicles.transfer", "vehicles.transfer.approve", "garage.manage"}
	transferTechRights = append(append([]string{}, technicianRights...), "vehicles.transfer")
)

func (d *deployment) named(account uuid.UUID, name string, rights []string) string {
	now := time.Now()
	raw, err := d.signer.Sign(token.Claims{AccountID: account.String(), Name: name, GarageID: d.garage.String(),
		Rights: rights, IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix(), ID: uuid.NewString()})
	if err != nil {
		d.t.Fatal(err)
	}
	return raw
}

func TestTransferBetweenServers(t *testing.T) {
	a, b := newFederation(t)
	ctx := context.Background()
	const vin = "WBAFR7C5XDC123456"

	// Garage A's history of the car: a profile, two iterations (the
	// second with a definition) and a recorded live session.
	annaID := uuid.New()
	anna := a.named(annaID, "Anna Petrova", managerRights)
	var v Vehicle
	if code := a.do("POST", "/v1/vehicles", anna, map[string]any{"ecu_model_id": mevdID, "vin": vin, "make": "BMW", "model": "535i", "year": 2013, "engine": "N55", "installed_software": "75P9EJ0B"}, &v); code != 201 {
		t.Fatalf("register at A: %d", code)
	}
	if _, err := a.store.SetBindingProfile(ctx, a.garage, v.ID, validProfile("MEVD17.2.6"), annaID); err != nil {
		t.Fatal(err)
	}
	stockBIN := bytes.Repeat([]byte{0xA5}, 4096)
	tuneBIN := bytes.Repeat([]byte{0x5A}, 4096)
	uploadIteration(t, a.harness, anna, v.ID, stockBIN, nil, "stock")
	uploadIteration(t, a.harness, anna, v.ID, tuneBIN, []byte("<XDFFORMAT/>"), "tune")
	one := 2
	ls, veh, err := a.store.StartLiveSession(ctx, a.garage, v.ID, NewLiveSession{MapIteration: &one, Notes: "dyno", TechnicianID: annaID, TechnicianName: "Anna Petrova"})
	if err != nil {
		t.Fatal(err)
	}
	sid := ls.TelemetrySession(veh).ID
	for seq := uint64(0); seq < 3; seq++ {
		if _, err := a.store.RecordReading(ctx, envelope(sid, seq, "phone", 800+float64(seq))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.store.EndLiveSession(ctx, a.garage, v.ID, ls.ID, annaID); err != nil {
		t.Fatal(err)
	}

	// Garage B's technician asks A for the car's history.
	borisID := uuid.New()
	boris := b.named(borisID, "Boris Ivanov", transferTechRights)
	var out Transfer
	if code := b.do("POST", "/v1/transfers", boris, map[string]any{"vin": strings.ToLower(vin), "source_server_url": a.url() + "/", "message": "car moved to us"}, &out); code != 201 {
		t.Fatalf("request: %d", code)
	}
	if out.Status != "sent" || out.Direction != "out" || out.PeerGarageName != "Sofia Tuning" || out.VIN != vin || out.RequesterName != "Boris Ivanov" {
		t.Fatalf("sent: %+v", out)
	}
	// A request for a VIN A doesn't have is accepted the same way …
	var unmatched Transfer
	if code := b.do("POST", "/v1/transfers", boris, map[string]any{"vin": "WBA3A5C50CF256651", "source_server_url": a.url()}, &unmatched); code != 201 {
		t.Fatalf("unmatched request: %d", code)
	}
	// … but only the matching one shows in A's inbox.
	var inbox struct{ Transfers []Transfer }
	a.do("GET", "/v1/transfers?direction=in", anna, nil, &inbox)
	if len(inbox.Transfers) != 1 || inbox.Transfers[0].ID != out.ID || inbox.Transfers[0].VehicleLabel != "BMW 535i" ||
		inbox.Transfers[0].PeerGarageName != "Plovdiv Performance" || inbox.Transfers[0].RequesterName != "Boris Ivanov" || inbox.Transfers[0].Message != "car moved to us" {
		t.Fatalf("inbox: %+v", inbox.Transfers)
	}
	if code := a.do("GET", "/v1/transfers/"+unmatched.ID.String(), anna, nil, nil); code != 404 {
		t.Fatalf("unmatched request visible: %d", code)
	}

	// Rights: a technician can't approve; B can't seed before approval.
	if code := a.do("POST", "/v1/transfers/"+out.ID.String()+"/approve", a.named(uuid.New(), "T", transferTechRights), map[string]any{"scope": Scope{Maps: true}}, nil); code != 403 {
		t.Fatalf("technician approve: %d", code)
	}
	var e errorBody
	if code := b.do("POST", "/v1/vehicles/seed", boris, map[string]any{"transfer_id": out.ID}, &e); code != 409 || e.Error != "transfer_state" {
		t.Fatalf("seed before approval: %d %+v", code, e)
	}

	// A approves everything; B hears about it at once.
	var approved Transfer
	if code := a.do("POST", "/v1/transfers/"+out.ID.String()+"/approve", anna, map[string]any{"scope": Scope{Profile: true, Maps: true, Definitions: true, Readings: true}}, &approved); code != 200 {
		t.Fatalf("approve: %d", code)
	}
	if approved.Status != "approved" || approved.DecisionDelivered == nil || !*approved.DecisionDelivered || approved.BundleExpiresAt == nil {
		t.Fatalf("approved: %+v", approved)
	}
	var got Transfer
	b.do("GET", "/v1/transfers/"+out.ID.String(), boris, nil, &got)
	if got.Status != "approved" || got.BundleExpiresAt == nil {
		t.Fatalf("B after approval: %+v", got)
	}

	// B seeds the vehicle from the bundle.
	var seeded Vehicle
	if code := b.do("POST", "/v1/vehicles/seed", boris, map[string]any{"transfer_id": out.ID}, &seeded); code != 201 {
		t.Fatalf("seed: %d", code)
	}
	if seeded.VIN != vin || seeded.GarageID != b.garage || seeded.SeededFrom == nil || *seeded.SeededFrom != out.ID || seeded.RegisteredBy != borisID || seeded.ECUModel.Family != "MEVD17.2.6" {
		t.Fatalf("seeded: %+v", seeded)
	}
	p, _ := b.store.Profile(ctx, b.garage, seeded.ID)
	if p.BindingProfile == nil || p.BindingProfile.ID != "p1" {
		t.Fatalf("profile: %+v", p)
	}
	its, _ := b.store.Iterations(ctx, b.garage, seeded.ID)
	if len(its) != 2 {
		t.Fatalf("iterations: %+v", its)
	}
	for _, it := range its {
		if it.TechnicianID != nil || it.ImportedTransfer == nil || *it.ImportedTransfer != out.ID || it.ImportedTechnician != "Anna Petrova" {
			t.Fatalf("imported iteration %d: %+v", it.Number, it)
		}
		if it.ChecksumSummary != "no checksum provider recognised this image" {
			t.Fatalf("B's own check: %q", it.ChecksumSummary)
		}
	}
	tune, _ := b.store.Iteration(ctx, b.garage, seeded.ID, 2, nil)
	if tune.Kind != "tune" || tune.ParentNumber == nil || *tune.ParentNumber != 1 || tune.Definition == nil || tune.DefinitionFormat != "xdf" {
		t.Fatalf("tune iteration: %+v", tune)
	}
	data, err := b.blobs.Read(tune.BIN.SHA256)
	if err != nil || !bytes.Equal(data, tuneBIN) {
		t.Fatalf("BIN at B: %v", err)
	}
	sessions, err := b.store.LiveSessions(ctx, b.garage, seeded.ID, 10)
	if err != nil || len(sessions) != 1 || sessions[0].ReadingCount != 3 || sessions[0].ImportedTechnician != "Anna Petrova" ||
		sessions[0].MapIteration == nil || *sessions[0].MapIteration != 2 || sessions[0].Notes != "dyno" || sessions[0].TechnicianID != nil {
		t.Fatalf("sessions: %+v %v", sessions, err)
	}
	readings, _, err := b.store.Readings(ctx, b.garage, seeded.ID, sessions[0].ID, -1, 100)
	if err != nil || len(readings) != 3 || readings[2].Values["RPM"] != 802 {
		t.Fatalf("readings: %+v %v", readings, err)
	}
	// New work at B continues the numbering.
	if it := uploadIteration(t, b.harness, boris, seeded.ID, bytes.Repeat([]byte{1}, 4096), nil, ""); it.Number != 3 {
		t.Fatalf("next iteration: %d", it.Number)
	}
	// A is unchanged.
	if v2, _ := a.store.Vehicle(ctx, a.garage, v.ID); v2.ArchivedAt != nil {
		t.Fatal("approval changed A's vehicle")
	}

	// Seeding again is refused.
	if code := b.do("POST", "/v1/vehicles/seed", boris, map[string]any{"transfer_id": out.ID}, &e); code != 409 || e.Error != "already_seeded" {
		t.Fatalf("seed twice: %d %+v", code, e)
	}

	// Unanswered requests are declined after 14 days, matched or not,
	// so B can't tell whether A has the car.
	var second Transfer
	if code := b.do("POST", "/v1/transfers", boris, map[string]any{"vin": vin, "source_server_url": a.url()}, &second); code != 201 {
		t.Fatalf("second request: %d", code)
	}
	a.clock.add(15 * 24 * time.Hour)
	if err := a.server.SweepTransfers(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{unmatched.ID, second.ID} {
		b.do("GET", "/v1/transfers/"+id.String(), boris, nil, &got)
		if got.Status != "declined" {
			t.Fatalf("after 14 days: %+v", got)
		}
	}
	// The approved bundle has expired by now.
	resp := signedGet(t, b, a, "/federation/v1/bundles/"+out.ID.String()+"/manifest")
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("expired bundle: %d", resp.StatusCode)
	}
}

func TestTransferRefusals(t *testing.T) {
	a, b := newFederation(t)
	const vin = "WBAFR7C5XDC123456"
	boris := b.named(uuid.New(), "Boris", transferTechRights)
	anna := a.named(uuid.New(), "Anna", managerRights)
	var e errorBody

	// A has transfers turned off: refused at once, nothing stored.
	a.settings.off.Store(true)
	if code := b.do("POST", "/v1/transfers", boris, map[string]any{"vin": vin, "source_server_url": a.url()}, &e); code != 409 || e.Error != "transfers_disabled" {
		t.Fatalf("transfers off: %d %+v", code, e)
	}
	// Even a server that skips the discovery check is refused before the body is read.
	resp := signedPost(t, b, a, "/federation/v1/transfer-requests", wireTransferRequest{ID: uuid.New(), VIN: vin})
	if resp.StatusCode != 403 {
		t.Fatalf("direct while off: %d", resp.StatusCode)
	}
	a.settings.off.Store(false)
	var outbox struct{ Transfers []Transfer }
	b.do("GET", "/v1/transfers?direction=out", boris, nil, &outbox)
	if len(outbox.Transfers) != 0 {
		t.Fatalf("stored while off: %+v", outbox.Transfers)
	}

	// Not a member of the federated garage.
	other := b.token(uuid.New(), uuid.New(), transferTechRights)
	if code := b.do("POST", "/v1/transfers", other, map[string]any{"vin": vin, "source_server_url": a.url()}, &e); code != 409 || e.Error != "federation_unavailable" {
		t.Fatalf("other garage: %d %+v", code, e)
	}
	// Internal addresses that aren't allow-listed, and itself.
	if code := b.do("POST", "/v1/transfers", boris, map[string]any{"vin": vin, "source_server_url": "http://10.0.0.1"}, &e); code != 400 {
		t.Fatalf("internal URL: %d %+v", code, e)
	}
	if code := b.do("POST", "/v1/transfers", boris, map[string]any{"vin": vin, "source_server_url": b.url()}, &e); code != 400 {
		t.Fatalf("self: %d %+v", code, e)
	}

	// Signed calls: unsigned, replayed, and from a server that changed its key.
	plain, _ := http.Post(a.api.URL+"/federation/v1/transfer-requests", "application/json", strings.NewReader(`{}`))
	if plain.StatusCode != 401 {
		t.Fatalf("unsigned: %d", plain.StatusCode)
	}
	body, _ := json.Marshal(wireTransferRequest{ID: uuid.New(), VIN: vin})
	req := signedRequest(t, b, a, http.MethodPost, "/federation/v1/transfer-requests", body)
	if r := send(t, req, body); r.StatusCode != 202 {
		t.Fatalf("first: %d", r.StatusCode)
	}
	if r := send(t, req, body); r.StatusCode != 401 {
		t.Fatalf("replay: %d", r.StatusCode)
	}
	_, newKey, _ := ed25519.GenerateKey(rand.Reader)
	b.key = newKey
	b.published.Store(newKey.Public().(ed25519.PublicKey))
	if r := signedPost(t, b, a, "/federation/v1/transfer-requests", wireTransferRequest{ID: uuid.New(), VIN: vin}); r.StatusCode != 401 {
		t.Fatalf("changed key: %d", r.StatusCode)
	}
	var peers struct{ Peers []Peer }
	a.do("GET", "/v1/federation/peers", anna, nil, &peers)
	if len(peers.Peers) != 1 || peers.Peers[0].PendingKeyID != federation.KeyID(newKey.Public().(ed25519.PublicKey)) {
		t.Fatalf("pending key: %+v", peers.Peers)
	}
	if code := a.do("POST", "/v1/federation/peers/accept-key", anna, map[string]string{"server_url": b.url(), "key_id": peers.Peers[0].PendingKeyID}, nil); code != 200 {
		t.Fatalf("accept key: %d", code)
	}
	if r := signedPost(t, b, a, "/federation/v1/transfer-requests", wireTransferRequest{ID: uuid.New(), VIN: vin}); r.StatusCode != 202 {
		t.Fatalf("after accepting the key: %d", r.StatusCode)
	}

	// A blocks B.
	if code := a.do("POST", "/v1/federation/peers/block", anna, map[string]string{"server_url": b.url()}, nil); code != 200 {
		t.Fatalf("block: %d", code)
	}
	if r := signedPost(t, b, a, "/federation/v1/transfer-requests", wireTransferRequest{ID: uuid.New(), VIN: vin}); r.StatusCode != 403 {
		t.Fatalf("blocked: %d", r.StatusCode)
	}
}

// signedRequest signs a call from one deployment's server to another's.
func signedRequest(t *testing.T, from, to *deployment, method, path string, body []byte) *http.Request {
	t.Helper()
	req, _ := http.NewRequest(method, to.api.URL+path, bytes.NewReader(body))
	s := &federation.Signer{ServerURL: from.url(), Key: from.key}
	if err := s.Sign(req, body); err != nil {
		t.Fatal(err)
	}
	return req
}

func send(t *testing.T, req *http.Request, body []byte) *http.Response {
	t.Helper()
	req.Body = io.NopCloser(bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func signedPost(t *testing.T, from, to *deployment, path string, v any) *http.Response {
	body, _ := json.Marshal(v)
	return send(t, signedRequest(t, from, to, http.MethodPost, path, body), body)
}

func signedGet(t *testing.T, from, to *deployment, path string) *http.Response {
	// Signed for the deployments' shared clock, which a test may move on.
	req, _ := http.NewRequest(http.MethodGet, to.api.URL+path, nil)
	s := &federation.Signer{ServerURL: from.url(), Key: from.key, Now: from.clock.now}
	if err := s.Sign(req, nil); err != nil {
		t.Fatal(err)
	}
	return send(t, req, nil)
}

// uploadIteration stores an iteration through the HTTP API.
func uploadIteration(t *testing.T, h *harness, bearer string, vehicle uuid.UUID, bin, xdf []byte, kind string) Iteration {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("bin", "image.bin")
	part.Write(bin)
	if xdf != nil {
		part, _ = mw.CreateFormFile("definition", "maps.xdf")
		part.Write(xdf)
	}
	if kind != "" {
		mw.WriteField("kind", kind)
	}
	mw.Close()
	ct := mw.FormDataContentType()
	req, _ := http.NewRequest("POST", h.srv.URL+"/v1/vehicles/"+vehicle.String()+"/iterations", &buf)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var it Iteration
	json.NewDecoder(resp.Body).Decode(&it)
	if resp.StatusCode != 201 {
		t.Fatalf("upload: %d", resp.StatusCode)
	}
	return it
}

func TestKeyRotation(t *testing.T) {
	a, b := newFederation(t)
	ctx := context.Background()
	const vin = "WBAFR7C5XDC123456"
	annaID := uuid.New()
	anna := a.named(annaID, "Anna", managerRights)
	boris := b.named(uuid.New(), "Boris", transferTechRights)
	var v Vehicle
	if code := a.do("POST", "/v1/vehicles", anna, map[string]any{"ecu_model_id": mevdID, "vin": vin, "make": "BMW", "model": "535i"}, &v); code != 201 {
		t.Fatalf("register: %d", code)
	}
	uploadIteration(t, a.harness, anna, v.ID, bytes.Repeat([]byte{7}, 4096), nil, "")

	// B asks while A has its first key; B pins it.
	var r1 Transfer
	if code := b.do("POST", "/v1/transfers", boris, map[string]any{"vin": vin, "source_server_url": a.url()}, &r1); code != 201 {
		t.Fatalf("request: %d", code)
	}
	first, _ := b.store.Peer(ctx, a.url())

	// A rotates its key, endorsed by the old one, then approves. Its
	// decision reaches B signed with the new key, which B follows.
	a.rotate(t, true)
	var approved Transfer
	if code := a.do("POST", "/v1/transfers/"+r1.ID.String()+"/approve", anna, map[string]any{"scope": Scope{Maps: true}}, &approved); code != 200 || !*approved.DecisionDelivered {
		t.Fatalf("approve after rotating: %d %+v", code, approved)
	}
	pinned, _ := b.store.Peer(ctx, a.url())
	if pinned.KeyID == first.KeyID || pinned.KeyID != federation.KeyID(a.key.Public().(ed25519.PublicKey)) || pinned.PendingKeyID != "" {
		t.Fatalf("B didn't follow the rotation: %+v", pinned)
	}

	// A rotates again before B seeds; the manifest, signed as it is
	// served, verifies with the key B follows to.
	a.rotate(t, true)
	var seeded Vehicle
	if code := b.do("POST", "/v1/vehicles/seed", boris, map[string]any{"transfer_id": r1.ID}, &seeded); code != 201 {
		t.Fatalf("seed across a rotation: %d", code)
	}

	// A key change nobody endorsed waits for a manager at B.
	a.rotate(t, false)
	var e errorBody
	if code := b.do("POST", "/v1/transfers", boris, map[string]any{"vin": "WBA3A5C50CF256651", "source_server_url": a.url()}, &e); code != 409 || e.Error != "peer_key_changed" {
		t.Fatalf("unendorsed change: %d %+v", code, e)
	}
	held, _ := b.store.Peer(ctx, a.url())
	if held.PendingKeyID != federation.KeyID(a.key.Public().(ed25519.PublicKey)) {
		t.Fatalf("pending: %+v", held)
	}
}
