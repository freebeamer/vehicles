package vehicles

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/freebeamer/core/pkg/relayapi"
	"github.com/freebeamer/core/pkg/telemetry"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

func envelope(session string, seq uint64, device string, rpm float64) relayapi.LiveEnvelope {
	received := time.Now().UTC()
	return relayapi.LiveEnvelope{
		Version: telemetry.ContractVersion, Sequence: &seq, ReceivedAt: &received, DeviceID: device,
		Session:   &telemetry.Session{ID: session, CatalogID: telemetry.MG1CatalogID, CatalogVersion: telemetry.MG1CatalogVersion},
		Timestamp: received.Add(-50 * time.Millisecond), Values: map[string]float64{"RPM": rpm, "LOAD": 42.5},
	}
}

func TestStoreLiveSessions(t *testing.T) {
	s := testStore(t)
	b, _ := NewBlobStore(t.TempDir())
	ctx := t.Context()
	garage, tech := uuid.New(), uuid.New()
	v, _ := s.RegisterVehicle(ctx, garage, n55("WBAFR7C5XDC123456"), tech)
	s.AddIteration(ctx, garage, v.ID, NewIteration{BIN: stage(t, b, "stock"), TechnicianID: tech})

	nine := 9
	if _, _, err := s.StartLiveSession(ctx, garage, v.ID, NewLiveSession{MapIteration: &nine, TechnicianID: tech}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown iteration: %v", err)
	}
	if _, _, err := s.StartLiveSession(ctx, uuid.New(), v.ID, NewLiveSession{TechnicianID: tech}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other garage: %v", err)
	}
	one := 1
	ls, veh, err := s.StartLiveSession(ctx, garage, v.ID, NewLiveSession{MapIteration: &one, Notes: " dyno pull ", TechnicianID: tech})
	if err != nil || ls.CatalogID != telemetry.MG1CatalogID || *ls.MapIteration != 1 || *ls.TechnicianID != tech || ls.Notes != "dyno pull" || ls.EndedAt != nil {
		t.Fatalf("start: %+v %v", ls, err)
	}
	ts := ls.TelemetrySession(veh)
	if len(ts.ID) != 32 || ts.Vehicle.Label != "BMW 535i" || ts.Vehicle.ECUFamily != "MEVD17.2.6" || ts.Vehicle.Software != "75P9EJ0B" {
		t.Fatalf("telemetry session: %+v %+v", ts, ts.Vehicle)
	}
	id := ts.ID

	// Traffic of sessions this service didn't start is ignored.
	for _, other := range []string{"00112233445566778899aabbccddeeff", ls.ID.String(), strings.ToUpper(id), "x"} {
		if _, err := s.RecordReading(ctx, envelope(other, 0, "phone", 800)); !errors.Is(err, ErrUnknownSession) {
			t.Fatalf("%s: %v", other, err)
		}
	}
	if _, err := s.RecordReading(ctx, relayapi.LiveEnvelope{DeviceID: "phone", Values: map[string]float64{"RPM": 1}}); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("legacy sample: %v", err)
	}

	for seq := uint64(0); seq < 5; seq++ {
		if stored, err := s.RecordReading(ctx, envelope(id, seq, "phone-1", 800+float64(seq))); err != nil || !stored {
			t.Fatalf("reading %d: %v %v", seq, stored, err)
		}
	}
	if stored, err := s.RecordReading(ctx, envelope(id, 2, "phone-1", 802)); err != nil || stored {
		t.Fatalf("repeat: %v %v", stored, err)
	}
	if _, err := s.RecordReading(ctx, envelope(id, 5, "someone-else", 1)); !errors.Is(err, ErrRejectedReading) {
		t.Fatalf("other device: %v", err)
	}
	wrongCatalog := envelope(id, 6, "phone-1", 1)
	wrongCatalog.Session.CatalogVersion = 99
	if _, err := s.RecordReading(ctx, wrongCatalog); !errors.Is(err, ErrRejectedReading) {
		t.Fatalf("other catalog: %v", err)
	}
	bad := envelope(id, 7, "phone-1", 1)
	bad.Values["NOT_A_CHANNEL"] = 1
	if _, err := s.RecordReading(ctx, bad); !errors.Is(err, ErrRejectedReading) {
		t.Fatalf("unknown channel: %v", err)
	}

	ls, _ = s.LiveSession(ctx, garage, v.ID, ls.ID)
	if ls.ReadingCount != 5 || ls.RejectedCount != 3 || ls.DeviceID != "phone-1" || ls.LastReadingAt == nil {
		t.Fatalf("counters: %+v", ls)
	}

	page, more, err := s.Readings(ctx, garage, v.ID, ls.ID, -1, 3)
	if err != nil || len(page) != 3 || !more || page[0].Sequence != 0 || page[2].Values["RPM"] != 802 || page[0].Values["LOAD"] != 42.5 {
		t.Fatalf("page 1: %+v %v %v", page, more, err)
	}
	if page, more, _ = s.Readings(ctx, garage, v.ID, ls.ID, 2, 3); len(page) != 2 || more || page[1].Sequence != 4 {
		t.Fatalf("page 2: %+v %v", page, more)
	}
	if _, _, err := s.Readings(ctx, uuid.New(), v.ID, ls.ID, -1, 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other garage reads readings: %v", err)
	}

	other := uuid.New()
	ended, err := s.EndLiveSession(ctx, garage, v.ID, ls.ID, other)
	if err != nil || ended.EndedAt == nil || *ended.EndedBy != other || ended.EndReason != "ended" {
		t.Fatalf("end: %+v %v", ended, err)
	}
	if _, err := s.EndLiveSession(ctx, garage, v.ID, ls.ID, other); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("end twice: %v", err)
	}
	// A phone's offline spool can deliver after the session ended.
	if stored, err := s.RecordReading(ctx, envelope(id, 5, "phone-1", 805)); err != nil || !stored {
		t.Fatalf("late reading: %v %v", stored, err)
	}

	// Idle: an open session with old activity gets ended at that time.
	idle, _, _ := s.StartLiveSession(ctx, garage, v.ID, NewLiveSession{TechnicianID: tech})
	fresh, _, _ := s.StartLiveSession(ctx, garage, v.ID, NewLiveSession{TechnicianID: tech})
	old := now().Add(-2 * time.Hour)
	s.pool.Exec(ctx, `UPDATE live_sessions SET started_at = $2 WHERE id = $1`, idle.ID, old)
	if n, err := s.CloseIdleSessions(ctx, 30*time.Minute); err != nil || n != 1 {
		t.Fatalf("idle sweep: %d %v", n, err)
	}
	if got, _ := s.LiveSession(ctx, garage, v.ID, idle.ID); got.EndReason != "idle" || !got.EndedAt.Equal(old) {
		t.Fatalf("idle session: %+v", got)
	}
	if got, _ := s.LiveSession(ctx, garage, v.ID, fresh.ID); got.EndedAt != nil {
		t.Fatal("fresh session was ended")
	}

	recoverable, _ := s.RecoverableSessions(ctx, now().Add(-35*time.Minute))
	if len(recoverable) != 2 { // the ended one (recent reading) and the fresh one; not the idle one
		t.Fatalf("recoverable: %v", recoverable)
	}
	if list, _ := s.LiveSessions(ctx, garage, v.ID, 0); len(list) != 3 {
		t.Fatalf("list: %d", len(list))
	}

	s.ArchiveVehicle(ctx, garage, v.ID, tech)
	if _, _, err := s.StartLiveSession(ctx, garage, v.ID, NewLiveSession{TechnicianID: tech}); !errors.Is(err, ErrArchived) {
		t.Fatalf("start on archived vehicle: %v", err)
	}
}

// fakeRelay serves /v1/live (pushing what's sent on feed) and
// /v1/sessions/{id}/samples (from retained), like the real relay.
type fakeRelay struct {
	*httptest.Server
	feed     chan relayapi.LiveEnvelope
	mu       sync.Mutex
	retained []relayapi.LiveEnvelope
	conns    int
	drop     chan struct{}
	noReplay bool
}

func newFakeRelay(t *testing.T) *fakeRelay {
	f := &fakeRelay{feed: make(chan relayapi.LiveEnvelope, 100), drop: make(chan struct{}, 1)}
	mux := http.NewServeMux()
	upgrader := websocket.Upgrader{}
	auth := func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer relay-admin" }
	mux.HandleFunc("GET /v1/live", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		f.mu.Lock()
		f.conns++
		f.mu.Unlock()
		for {
			select {
			case env := <-f.feed:
				if conn.WriteJSON(env) != nil {
					return
				}
			case <-f.drop:
				return
			case <-r.Context().Done():
				return
			}
		}
	})
	mux.HandleFunc("GET /v1/sessions/{session}/samples", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.noReplay {
			http.NotFound(w, r)
			return
		}
		after, _ := strconv.ParseInt(r.URL.Query().Get("after_sequence"), 10, 64)
		if r.URL.Query().Get("after_sequence") == "" {
			after = -1
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		out := sessionSamples{Samples: []relayapi.LiveEnvelope{}}
		for _, env := range f.retained {
			if env.Session.ID == r.PathValue("session") && int64(*env.Sequence) > after {
				if len(out.Samples) == 2 { // small pages, to exercise paging
					out.More = true
					break
				}
				out.Samples = append(out.Samples, env)
			}
		}
		json.NewEncoder(w).Encode(out)
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeRelay) retain(env relayapi.LiveEnvelope) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retained = append(f.retained, env)
}

func (f *fakeRelay) connections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conns
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestIngesterFollowsAndRecovers(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	garage, tech := uuid.New(), uuid.New()
	v, _ := s.RegisterVehicle(ctx, garage, n55(""), tech)
	ls, _, _ := s.StartLiveSession(ctx, garage, v.ID, NewLiveSession{TechnicianID: tech})
	id := TelemetrySessionID(ls.ID)
	count := func(n int64) func() bool {
		return func() bool { got, _ := s.LiveSession(ctx, garage, v.ID, ls.ID); return got.ReadingCount == n }
	}

	relay := newFakeRelay(t)
	// Sent before the ingester connected: only the relay has them.
	for seq := uint64(0); seq < 5; seq++ {
		relay.retain(envelope(id, seq, "phone-1", float64(800+seq)))
	}
	relay.retain(envelope("00112233445566778899aabbccddeeff", 0, "phone-2", 1)) // not ours

	var logs []string
	var logMu sync.Mutex
	in := &Ingester{Store: s, RelayURL: relay.URL, AdminToken: "relay-admin", Logf: func(f string, a ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		logs = append(logs, f)
	}}
	if in.Status() != "disconnected" || (*Ingester)(nil).Status() != "disabled" {
		t.Fatal("status before start")
	}
	go in.Run(ctx)
	eventually(t, "recovery of 5 readings", count(5))
	if in.Status() != "connected" {
		t.Fatalf("status: %s", in.Status())
	}

	// Live, including a repeat of something recovered.
	relay.feed <- envelope(id, 4, "phone-1", 804)
	relay.feed <- envelope(id, 5, "phone-1", 805)
	relay.feed <- envelope(id, 6, "someone-else", 806)
	eventually(t, "a live reading", count(6))
	eventually(t, "the rejection", func() bool { got, _ := s.LiveSession(ctx, garage, v.ID, ls.ID); return got.RejectedCount == 1 })

	// The connection drops; readings arrive at the relay meanwhile.
	relay.retain(envelope(id, 7, "phone-1", 807))
	relay.retain(envelope(id, 8, "phone-1", 808))
	relay.drop <- struct{}{}
	eventually(t, "reconnect", func() bool { return relay.connections() >= 2 })
	eventually(t, "recovery after reconnect", count(8))

	readings, _, _ := s.Readings(ctx, garage, v.ID, ls.ID, -1, 100)
	for i, want := range []int64{0, 1, 2, 3, 4, 5, 7, 8} {
		if readings[i].Sequence != want {
			t.Fatalf("readings: %+v", readings)
		}
	}
}

func TestIngesterWithoutRecoveryEndpoint(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	garage, tech := uuid.New(), uuid.New()
	v, _ := s.RegisterVehicle(ctx, garage, n55(""), tech)
	ls, _, _ := s.StartLiveSession(ctx, garage, v.ID, NewLiveSession{TechnicianID: tech})
	relay := newFakeRelay(t)
	relay.noReplay = true
	var mu sync.Mutex
	var logs []string
	in := &Ingester{Store: s, RelayURL: relay.URL, AdminToken: "relay-admin", Logf: func(f string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		logs = append(logs, f)
	}}
	go in.Run(ctx)
	relay.feed <- envelope(TelemetrySessionID(ls.ID), 0, "phone-1", 800)
	eventually(t, "live reading from an older relay", func() bool { got, _ := s.LiveSession(ctx, garage, v.ID, ls.ID); return got.ReadingCount == 1 })
	eventually(t, "a log about the missing endpoint", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(strings.Join(logs, "|"), "recovering session")
	})
}

func TestHTTPLiveSessions(t *testing.T) {
	h := newHarness(t)
	garage, techID := uuid.New(), uuid.New()
	tech := h.token(garage, techID, technicianRights)
	viewer := h.token(garage, uuid.New(), viewerRights)
	outsider := h.token(uuid.New(), uuid.New(), technicianRights)
	v, _ := h.store.RegisterVehicle(t.Context(), garage, n55(""), techID)
	base := "/v1/vehicles/" + v.ID.String() + "/live-sessions"

	if code := h.do("POST", base, viewer, nil, nil); code != 403 {
		t.Fatalf("viewer starts: %d", code)
	}
	if code := h.do("POST", base, outsider, nil, nil); code != 404 {
		t.Fatalf("other garage starts: %d", code)
	}
	var started startLiveResponse
	if code := h.do("POST", base, tech, nil, &started); code != 201 || *started.Session.TechnicianID != techID || len(started.Telemetry.ID) != 32 ||
		started.Telemetry.CatalogID != telemetry.MG1CatalogID || started.Telemetry.Vehicle.Label != "BMW 535i" {
		t.Fatalf("start: %d %+v", code, started)
	}
	if w := strings.Join(started.Warnings, "|"); !strings.Contains(w, "no live-data catalog") || !strings.Contains(w, "isn't connected to a relay") {
		t.Fatalf("warnings: %v", started.Warnings)
	}
	var e errorBody
	if code := h.do("POST", base, tech, map[string]any{"map_iteration": 1}, &e); code != 400 {
		t.Fatalf("unknown iteration: %d %+v", code, e)
	}

	for seq := uint64(0); seq < 3; seq++ {
		h.store.RecordReading(t.Context(), envelope(started.Telemetry.ID, seq, "phone-1", float64(800+seq)))
	}
	// The session is addressable by UUID and by its telemetry form.
	var got LiveSession
	for _, sid := range []string{started.Session.ID.String(), started.Telemetry.ID} {
		if code := h.do("GET", base+"/"+sid, viewer, nil, &got); code != 200 || got.ReadingCount != 3 {
			t.Fatalf("get %s: %d %+v", sid, code, got)
		}
	}
	var page struct {
		Readings []Reading
		More     bool
	}
	path := base + "/" + started.Telemetry.ID
	if code := h.do("GET", path+"/readings?limit=2", viewer, nil, &page); code != 200 || len(page.Readings) != 2 || !page.More {
		t.Fatalf("readings: %d %+v", code, page)
	}
	if code := h.do("GET", path+"/readings?after_sequence=1", viewer, nil, &page); code != 200 || len(page.Readings) != 1 || page.Readings[0].Values["RPM"] != 802 {
		t.Fatalf("readings page 2: %d %+v", code, page)
	}
	for _, q := range []string{"?limit=0", "?limit=5001", "?after_sequence=-3"} {
		if code := h.do("GET", path+"/readings"+q, viewer, nil, nil); code != 400 {
			t.Fatalf("%s: %d", q, code)
		}
	}
	if code := h.do("GET", path+"/readings", outsider, nil, nil); code != 404 {
		t.Fatalf("other garage reads readings: %d", code)
	}
	var list struct {
		LiveSessions []LiveSession `json:"live_sessions"`
	}
	if code := h.do("GET", base, viewer, nil, &list); code != 200 || len(list.LiveSessions) != 1 {
		t.Fatalf("list: %d %+v", code, list)
	}

	if code := h.do("POST", path+"/end", viewer, nil, nil); code != 403 {
		t.Fatalf("viewer ends: %d", code)
	}
	if code := h.do("POST", path+"/end", tech, nil, &got); code != 200 || got.EndReason != "ended" {
		t.Fatalf("end: %d %+v", code, got)
	}
	if code := h.do("POST", path+"/end", tech, nil, &e); code != 409 || e.Error != "session_ended" {
		t.Fatalf("end twice: %d %+v", code, e)
	}
	if code := h.do("GET", base+"/nope", viewer, nil, nil); code != 404 {
		t.Fatalf("bad session id: %d", code)
	}
}
