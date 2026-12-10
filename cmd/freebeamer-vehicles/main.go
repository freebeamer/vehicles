package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/freebeamer/accounts/pkg/token"
	"github.com/freebeamer/vehicles/vehicles"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

const usage = `freebeamer-vehicles: FreeBeamer vehicles, ECU models and profiles

Usage:
  freebeamer-vehicles serve [--addr HOST:PORT] [--database-url URL] [--blob-dir DIR] [--accounts-jwks-url URL]
                      [--relay-url URL] [--relay-retention DURATION] [--idle-timeout DURATION]
  freebeamer-vehicles migrate [--database-url URL]
  freebeamer-vehicles ecu-model list [--database-url URL]
  freebeamer-vehicles ecu-model add --vendor VENDOR --family FAMILY [--checksum-provider ID] [--telemetry-catalog ID] [--database-url URL]

ECU models are shared by every garage on this server; adding one is an
operator action.

--database-url defaults to $FREEBEAMER_VEHICLES_DATABASE_URL.
--blob-dir (where BINs and definitions are kept) defaults to $FREEBEAMER_VEHICLES_BLOB_DIR, then /data/blobs.
--relay-url defaults to $FREEBEAMER_RELAY_URL. With it, live readings are recorded from that
relay using the admin token in $FREEBEAMER_RELAY_ADMIN_TOKEN (environment only, so it never
shows in the process list). Without it, live sessions can be started but nothing is recorded.
--accounts-jwks-url defaults to $FREEBEAMER_ACCOUNTS_JWKS_URL, then http://freebeamer-accounts:8080/.well-known/jwks.json.
`

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) >= 2 && args[0] == "ecu-model" {
		switch args[1] {
		case "list":
			return ecuList(args[2:], stdout, stderr)
		case "add":
			return ecuAdd(args[2:], stdout, stderr)
		}
	}
	if len(args) == 0 {
		return errors.New(strings.TrimSpace(usage))
	}
	switch args[0] {
	case "serve":
		return serve(args[1:], stdout, stderr)
	case "migrate":
		return migrate(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	}
	return errors.New(strings.TrimSpace(usage))
}

func databaseFlag(set *flag.FlagSet) *string {
	return set.String("database-url", os.Getenv("FREEBEAMER_VEHICLES_DATABASE_URL"), "PostgreSQL connection URL")
}

func openStore(ctx context.Context, url string) (*pgxpool.Pool, *vehicles.Store, error) {
	if url == "" {
		return nil, nil, errors.New("--database-url or $FREEBEAMER_VEHICLES_DATABASE_URL is required")
	}
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, nil, err
	}
	if err := vehicles.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, nil, err
	}
	return pool, vehicles.NewStore(pool), nil
}

func serve(args []string, stdout, stderr io.Writer) error {
	set := flag.NewFlagSet("serve", flag.ContinueOnError)
	set.SetOutput(stderr)
	addr := set.String("addr", ":8080", "address to listen on")
	dbURL := databaseFlag(set)
	jwks := os.Getenv("FREEBEAMER_ACCOUNTS_JWKS_URL")
	if jwks == "" {
		jwks = "http://freebeamer-accounts:8080/.well-known/jwks.json"
	}
	jwksURL := set.String("accounts-jwks-url", jwks, "accounts public keys")
	blobDefault := os.Getenv("FREEBEAMER_VEHICLES_BLOB_DIR")
	if blobDefault == "" {
		blobDefault = "/data/blobs"
	}
	blobDir := set.String("blob-dir", blobDefault, "directory for map files")
	relayURL := set.String("relay-url", os.Getenv("FREEBEAMER_RELAY_URL"), "relay to record live readings from")
	relayRetention := set.Duration("relay-retention", 30*time.Minute, "the relay's --prune-after: how far back missed readings can be recovered")
	idleTimeout := set.Duration("idle-timeout", 30*time.Minute, "end live sessions with no reading for this long")
	if err := set.Parse(args); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	pool, store, err := openStore(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	blobs, err := vehicles.NewBlobStore(*blobDir)
	if err != nil {
		return err
	}
	var ingester *vehicles.Ingester
	if *relayURL != "" {
		adminToken := os.Getenv("FREEBEAMER_RELAY_ADMIN_TOKEN")
		if adminToken == "" {
			return errors.New("--relay-url needs $FREEBEAMER_RELAY_ADMIN_TOKEN")
		}
		ingester = &vehicles.Ingester{Store: store, RelayURL: *relayURL, AdminToken: adminToken, IdleTimeout: *idleTimeout, Retention: *relayRetention}
		go ingester.Run(ctx)
	} else {
		fmt.Fprintln(stdout, "freebeamer-vehicles: no --relay-url: live readings will not be recorded")
	}
	server, err := vehicles.NewServer(vehicles.Config{Store: store, Blobs: blobs, Verifier: token.NewRemoteVerifier(*jwksURL), Ingester: ingester})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "freebeamer-vehicles: listening on %s (tokens from %s)\n", *addr, *jwksURL)
	if err := server.Serve(ctx, *addr); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func migrate(args []string, stdout, stderr io.Writer) error {
	set := flag.NewFlagSet("migrate", flag.ContinueOnError)
	set.SetOutput(stderr)
	dbURL := databaseFlag(set)
	if err := set.Parse(args); err != nil {
		return err
	}
	pool, _, err := openStore(context.Background(), *dbURL)
	if err != nil {
		return err
	}
	pool.Close()
	fmt.Fprintln(stdout, "freebeamer-vehicles: schema up to date")
	return nil
}

func ecuList(args []string, stdout, stderr io.Writer) error {
	set := flag.NewFlagSet("ecu-model list", flag.ContinueOnError)
	set.SetOutput(stderr)
	dbURL := databaseFlag(set)
	if err := set.Parse(args); err != nil {
		return err
	}
	ctx := context.Background()
	pool, store, err := openStore(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	models, err := store.ECUModels(ctx)
	if err != nil {
		return err
	}
	for _, m := range models {
		fmt.Fprintf(stdout, "%s  %s %s  checksum=%s  catalog=%s\n", m.ID, m.Vendor, m.Family, orDash(m.ChecksumProviderID), orDash(m.TelemetryCatalogID))
	}
	return nil
}

func ecuAdd(args []string, stdout, stderr io.Writer) error {
	set := flag.NewFlagSet("ecu-model add", flag.ContinueOnError)
	set.SetOutput(stderr)
	vendor := set.String("vendor", "", "ECU vendor, e.g. Bosch")
	family := set.String("family", "", "ECU family, e.g. MEVD17.2.6")
	checksum := set.String("checksum-provider", "", "core checksum provider ID, if one is validated for it")
	catalog := set.String("telemetry-catalog", "", "live-data catalog ID, if one is established for it")
	dbURL := databaseFlag(set)
	if err := set.Parse(args); err != nil {
		return err
	}
	ctx := context.Background()
	pool, store, err := openStore(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	m, err := store.AddECUModel(ctx, *vendor, *family, *checksum, *catalog)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "added ECU model %s (%s %s)\n", m.ID, m.Vendor, m.Family)
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
