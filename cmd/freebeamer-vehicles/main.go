package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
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
	"github.com/freebeamer/vehicles/federation"
	"github.com/freebeamer/vehicles/vehicles"
	"github.com/google/uuid"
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
                      [--federation-key FILE --federation-garage-id ID --public-garage-url URL
                       --public-vehicles-url URL --garage-internal-url URL] [--federation-allow-hosts LIST]
  freebeamer-vehicles migrate [--database-url URL]
  freebeamer-vehicles federation-key create --out FILE
  freebeamer-vehicles federation-key rotate --current FILE --out FILE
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

Vehicle history transfers with other garages' servers are on when --federation-key is set
($FREEBEAMER_FEDERATION_KEY_FILE). They also need:
  --federation-garage-id   the garage this server federates for ($FREEBEAMER_FEDERATION_GARAGE_ID)
  --public-garage-url      this server's identity, serving /.well-known/freebeamer ($FREEBEAMER_PUBLIC_GARAGE_URL)
  --public-vehicles-url    this service's public URL, which peers call ($FREEBEAMER_PUBLIC_VEHICLES_URL)
  --garage-internal-url    the garage service's internal API, for the incoming-transfers setting
                           ($FREEBEAMER_GARAGE_INTERNAL_URL, with $FREEBEAMER_INTERNAL_TOKEN)
--federation-allow-hosts ($FREEBEAMER_FEDERATION_ALLOW_HOSTS, comma-separated host[:port]) lets
those peers be plain http on internal addresses: for tests only.
"federation-key create" writes a new server key and prints its public half for the garage service.
"federation-key rotate" writes a new key and prints, with its public half, an endorsement of it
by the current key. Add the endorsement to the garage service's FREEBEAMER_FEDERATION_KEY_ENDORSEMENTS
(keep earlier ones) and switch both services to the new key: other servers follow the rotation on
their own. Bundles approved before it stay valid.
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
	if len(args) >= 2 && args[0] == "federation-key" && args[1] == "create" {
		return federationKeyCreate(args[2:], stdout, stderr)
	}
	if len(args) >= 2 && args[0] == "federation-key" && args[1] == "rotate" {
		return federationKeyRotate(args[2:], stdout, stderr)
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
	fedKey := set.String("federation-key", os.Getenv("FREEBEAMER_FEDERATION_KEY_FILE"), "server key file; turns on history transfers")
	fedGarage := set.String("federation-garage-id", os.Getenv("FREEBEAMER_FEDERATION_GARAGE_ID"), "the garage this server federates for")
	publicGarage := set.String("public-garage-url", os.Getenv("FREEBEAMER_PUBLIC_GARAGE_URL"), "this server's public garage URL")
	publicVehicles := set.String("public-vehicles-url", os.Getenv("FREEBEAMER_PUBLIC_VEHICLES_URL"), "this service's public URL")
	garageInternal := set.String("garage-internal-url", os.Getenv("FREEBEAMER_GARAGE_INTERNAL_URL"), "garage service internal API")
	allowHosts := set.String("federation-allow-hosts", os.Getenv("FREEBEAMER_FEDERATION_ALLOW_HOSTS"), "peers that may be http and internal (tests)")
	if err := set.Parse(args); err != nil {
		return err
	}
	fedConfig, err := federationConfig(*fedKey, *fedGarage, *publicGarage, *publicVehicles, *garageInternal, *allowHosts)
	if err != nil {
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
	server, err := vehicles.NewServer(vehicles.Config{Store: store, Blobs: blobs, Verifier: token.NewRemoteVerifier(*jwksURL), Ingester: ingester, Federation: fedConfig})
	if err != nil {
		return err
	}
	if fedConfig != nil {
		fmt.Fprintf(stdout, "freebeamer-vehicles: history transfers on for garage %s as %s (key %s)\n",
			fedConfig.GarageID, fedConfig.ServerURL, federation.KeyID(fedConfig.Key.Public().(ed25519.PublicKey)))
		go server.RunTransferSweeper(ctx, time.Minute)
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

func federationConfig(keyFile, garageID, publicGarage, publicVehicles, garageInternal, allowHosts string) (*vehicles.FederationConfig, error) {
	if keyFile == "" {
		return nil, nil
	}
	key, err := federation.LoadKey(keyFile)
	if err != nil {
		return nil, err
	}
	gid, err := uuid.Parse(garageID)
	if err != nil {
		return nil, errors.New("--federation-key needs --federation-garage-id")
	}
	if publicGarage == "" || publicVehicles == "" || garageInternal == "" {
		return nil, errors.New("--federation-key needs --public-garage-url, --public-vehicles-url and --garage-internal-url")
	}
	internalToken := os.Getenv("FREEBEAMER_INTERNAL_TOKEN")
	if internalToken == "" {
		return nil, errors.New("--federation-key needs $FREEBEAMER_INTERNAL_TOKEN for the garage service's internal API")
	}
	var allow federation.AllowList
	for _, h := range strings.Split(allowHosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			allow = append(allow, h)
		}
	}
	return &vehicles.FederationConfig{
		ServerURL: publicGarage, APIURL: publicVehicles, GarageID: gid, Key: key, Allow: allow,
		Settings: &vehicles.GarageSettingsClient{URL: garageInternal, Token: internalToken},
	}, nil
}

// writeNewKey writes a new server key to path, which must not exist.
func writeNewKey(path string) (ed25519.PublicKey, error) {
	pemKey, pub, err := federation.GenerateKey()
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(pemKey); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	return pub, f.Close()
}

func federationKeyCreate(args []string, stdout, stderr io.Writer) error {
	set := flag.NewFlagSet("federation-key create", flag.ContinueOnError)
	set.SetOutput(stderr)
	out := set.String("out", "", "file to write the private key to (must not exist)")
	if err := set.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("--out is required")
	}
	pub, err := writeNewKey(*out)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "wrote %s (keep it secret; mount it into the vehicles service only)\n", *out)
	fmt.Fprintf(stdout, "key id: %s\n", federation.KeyID(pub))
	fmt.Fprintf(stdout, "public key, for the garage service's FREEBEAMER_FEDERATION_PUBLIC_KEY:\n%s\n", base64.StdEncoding.EncodeToString(pub))
	return nil
}

func federationKeyRotate(args []string, stdout, stderr io.Writer) error {
	set := flag.NewFlagSet("federation-key rotate", flag.ContinueOnError)
	set.SetOutput(stderr)
	current := set.String("current", "", "the server key in use")
	out := set.String("out", "", "file to write the new private key to (must not exist)")
	if err := set.Parse(args); err != nil {
		return err
	}
	if *current == "" || *out == "" {
		return errors.New("--current and --out are required")
	}
	old, err := federation.LoadKey(*current)
	if err != nil {
		return err
	}
	pub, err := writeNewKey(*out)
	if err != nil {
		return err
	}
	e := federation.Endorse(old, pub)
	fmt.Fprintf(stdout, "wrote %s (keep it secret; mount it into the vehicles service only)\n", *out)
	fmt.Fprintf(stdout, "key id: %s (was %s)\n", e.KeyID, e.By)
	fmt.Fprintf(stdout, "public key, for the garage service's FREEBEAMER_FEDERATION_PUBLIC_KEY:\n%s\n", e.PublicKey)
	fmt.Fprintf(stdout, "endorsement, to add to its FREEBEAMER_FEDERATION_KEY_ENDORSEMENTS (comma-separated, keep earlier ones):\n%s\n", e)
	return nil
}
