package vehicles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/freebeamer/core/pkg/relayapi"
	"github.com/gorilla/websocket"
)

// Ingester records live readings from a relay. It follows the relay's
// live feed (GET /v1/live) and, after every (re)connect, asks the relay
// for each recent session's retained samples (GET
// /v1/sessions/{id}/samples) so nothing sent while it was away is lost,
// as long as the outage was shorter than the relay's retention.
type Ingester struct {
	Store       *Store
	RelayURL    string // http(s)://host[:port]
	AdminToken  string
	IdleTimeout time.Duration // open sessions with no reading for this long are ended
	// Retention is how long the relay keeps samples (its --prune-after).
	Retention time.Duration
	Client    *http.Client
	Logf      func(format string, args ...any)

	connected atomic.Bool
	stats     struct{ stored, duplicate, rejected atomic.Int64 }
}

// Status is reported on /healthz.
func (in *Ingester) Status() string {
	if in == nil {
		return "disabled"
	}
	if in.connected.Load() {
		return "connected"
	}
	return "disconnected"
}

func (in *Ingester) logf(format string, args ...any) {
	if in.Logf != nil {
		in.Logf(format, args...)
		return
	}
	log.Printf("vehicles: ingest: "+format, args...)
}

// Run follows the relay until ctx ends, reconnecting with backoff.
func (in *Ingester) Run(ctx context.Context) {
	if in.IdleTimeout <= 0 {
		in.IdleTimeout = 30 * time.Minute
	}
	if in.Retention <= 0 {
		in.Retention = 30 * time.Minute
	}
	if in.Client == nil {
		in.Client = &http.Client{Timeout: 30 * time.Second}
	}
	go in.sweepIdle(ctx)
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := in.follow(ctx)
		in.connected.Store(false)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		in.logf("relay feed lost: %v; reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (in *Ingester) sweepIdle(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		if n, err := in.Store.CloseIdleSessions(ctx, in.IdleTimeout); err != nil && ctx.Err() == nil {
			in.logf("closing idle sessions: %v", err)
		} else if n > 0 {
			in.logf("ended %d idle session(s)", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (in *Ingester) wsURL() (string, error) {
	u, err := url.Parse(strings.TrimRight(in.RelayURL, "/") + "/v1/live")
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("relay URL must be http or https")
	}
	return u.String(), nil
}

func (in *Ingester) follow(ctx context.Context) error {
	target, err := in.wsURL()
	if err != nil {
		return err
	}
	header := http.Header{"Authorization": {"Bearer " + in.AdminToken}}
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	conn, resp, err := websocket.DefaultDialer.DialContext(dialCtx, target, header)
	cancel()
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dial: %w (HTTP %d)", err, resp.StatusCode)
		}
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	in.connected.Store(true)
	in.logf("following %s", target)

	// Catch up only once subscribed, so the gap is covered from both
	// sides; anything seen twice is ignored by the sequence key.
	go in.recover(ctx)

	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(90 * time.Second)) })
	for {
		// The relay pings every 30 s; silence for 90 s means it's gone.
		conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		var env relayapi.LiveEnvelope
		if err := conn.ReadJSON(&env); err != nil {
			return err
		}
		in.record(ctx, env)
	}
}

func (in *Ingester) record(ctx context.Context, env relayapi.LiveEnvelope) {
	stored, err := in.Store.RecordReading(ctx, env)
	switch {
	case errors.Is(err, ErrUnknownSession):
	case errors.Is(err, ErrRejectedReading):
		in.stats.rejected.Add(1)
		in.logf("session %s sequence %d: %v", env.Session.ID, *env.Sequence, err)
	case err != nil:
		if ctx.Err() == nil {
			in.logf("storing a reading: %v", err)
		}
	case stored:
		in.stats.stored.Add(1)
	default:
		in.stats.duplicate.Add(1)
	}
}

func (in *Ingester) recover(ctx context.Context) {
	ids, err := in.Store.RecoverableSessions(ctx, now().Add(-in.Retention-5*time.Minute))
	if err != nil {
		in.logf("listing sessions to recover: %v", err)
		return
	}
	before := in.stats.stored.Load()
	for _, id := range ids {
		if err := in.recoverSession(ctx, TelemetrySessionID(id)); err != nil {
			if ctx.Err() == nil {
				in.logf("recovering session %s: %v", TelemetrySessionID(id), err)
			}
			if errors.Is(err, errNoRecoveryEndpoint) {
				return
			}
		}
	}
	if n := in.stats.stored.Load() - before; n > 0 || len(ids) > 0 {
		in.logf("recovery checked %d session(s), stored %d missed reading(s)", len(ids), n)
	}
}

var errNoRecoveryEndpoint = errors.New("relay has no GET /v1/sessions/{id}/samples; readings missed while disconnected can't be recovered")

type sessionSamples struct {
	Samples []relayapi.LiveEnvelope `json:"samples"`
	More    bool                    `json:"more"`
}

func (in *Ingester) recoverSession(ctx context.Context, sessionID string) error {
	after := int64(-1)
	for {
		u := strings.TrimRight(in.RelayURL, "/") + "/v1/sessions/" + url.PathEscape(sessionID) + "/samples?limit=1000"
		if after >= 0 {
			u += "&after_sequence=" + strconv.FormatInt(after, 10)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+in.AdminToken)
		resp, err := in.Client.Do(req)
		if err != nil {
			return err
		}
		var page sessionSamples
		switch {
		case resp.StatusCode == http.StatusNotFound:
			err = errNoRecoveryEndpoint
		case resp.StatusCode != http.StatusOK:
			err = fmt.Errorf("relay answered HTTP %d", resp.StatusCode)
		default:
			err = json.NewDecoder(resp.Body).Decode(&page)
		}
		resp.Body.Close()
		if err != nil {
			return err
		}
		for _, env := range page.Samples {
			in.record(ctx, env)
			if env.Sequence != nil {
				after = max(after, int64(*env.Sequence))
			}
		}
		if !page.More || len(page.Samples) == 0 {
			return nil
		}
	}
}
