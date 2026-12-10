# freebeamer-vehicles

Cars and everything about them: ECU models, vehicles, profiles, map
iterations and recorded live readings. Phases 3–5 and 7 of
[the services plan](https://github.com/freebeamer/core/blob/main/docs/vehicle-garage-accounts-services-plan.md).

> [!WARNING]
> Experimental software. Work in progress: the registry (phase 3), map
> iterations (phase 4) and live sessions (phase 5) so far.

Every request carries an [accounts](https://github.com/freebeamer/accounts)
access token (sign in at [auth](https://github.com/freebeamer/auth), exchange
the session at accounts' `POST /v1/tokens`). This service verifies it with the
keys accounts publishes, and scopes everything to the garage in the token: a
vehicle of another garage is reported as not found. The token's account (the
auth tuner ID) is recorded as who registered or changed each vehicle.

## Model

- **ECU models** are shared by every garage on the server; many vehicles can
  have the same ECU model. Bosch MEVD17.2.6 is seeded, with its core checksum
  provider (`bosch.mevd17.2.6.75P9EJ0B`) and no live-data catalog yet. The
  operator adds others with `freebeamer-vehicles ecu-model add`.
- **Vehicles** belong to one garage. The VIN is optional, normalized to upper
  case without spaces or dashes, and must be 17 characters without I, O or Q.
  A garage can have one active vehicle per VIN. Archived vehicles are read-only
  and hidden by default, and they free the VIN for re-registration.
- **Profiles:** every vehicle has exactly one, created with it. It can hold a
  binding profile from core (`types.VehicleProfile`: map axes bound to live
  channels for one BIN and definition), checked with core's
  `vehicleprofile.Validate`. Its ECU family, if given, must match the
  vehicle's.
- **Map iterations:** every upload of a vehicle's BIN, with its definition
  (`.xdf`, `.a2l` or `.mapdef`) if given, is a numbered, immutable iteration
  (1, 2, 3 …). Each records:
  - its kind (`stock`, `tune` or `revert`) and its parent iteration;
  - the technician, from the access token, and any notes;
  - what core found in the BIN when it was uploaded: the ECU identification and
    the checksum verification.

  Invalid checksums never block an upload: a work-in-progress tune may have
  them. They come back as `warnings`, with mismatches against the vehicle's ECU
  model or installed software, and a BIN identical to its parent's.
- **Files** are stored on disk once per SHA-256 (`--blob-dir`), written to a
  temporary file and renamed into place. A download is checked against its
  hash first, so a damaged file is refused instead of served.
- **Live sessions:** a technician starts one for a vehicle, optionally naming
  the iteration flashed on it. The response's `telemetry_session` is what the
  phone sends as every sample's `session`: the session ID (32 hex digits), the
  live-data catalog, and the vehicle from the registry. Every reading the
  phone sends through the relay under that ID is stored, **permanently**, with
  the session's technician.
  - The first reading pins the session to its device. Readings from another
    device, for another catalog, or with invalid values are refused and
    counted (`rejected_count`).
  - A repeated reading is ignored, and one arriving after the session ended (a
    phone's offline spool) is still stored.
  - Sessions with no reading for `--idle-timeout` (30 minutes) are ended as
    `idle`.

  Bosch MEVD17.2.6 has no established live-data catalog yet, so its sessions
  use core's MG1 monitor catalog, and the start response says so.

### Recording from the relay

With `--relay-url` (and `$FREEBEAMER_RELAY_ADMIN_TOKEN`), the service follows
the relay's live feed (`/v1/live`) and keeps only the readings of sessions it
started. Whenever it (re)connects, it also fetches each recent session's
samples still held by the relay (`GET /v1/sessions/{id}/samples`). So an
outage shorter than the relay's retention (`--relay-retention`, its
`--prune-after`, 30 minutes) loses nothing. Against a relay without that
endpoint, only the live feed is recorded, and the log says so. `/healthz`
reports `live_ingest`: `connected`, `disconnected` or `disabled`.

The relay's admin token can do more than read: it can also pair and revoke
devices. A read-only service credential for the relay is planned with the
relay pairing work (phase 6).

VINs are personal data: only members of the vehicle's garage can see them, and
they are never logged.

## History transfers between garages

When a car moves from garage A to garage B, B asks A's server for its
history by VIN. Nothing leaves A until a manager there approves that request
and chooses what to send. B then creates the vehicle from it. A's records are
not changed. See the [plan](https://github.com/freebeamer/core/blob/main/docs/vehicle-garage-accounts-services-plan.md#vehicle-history-transfer-between-garages-federated)
for the full design.

- **Identity:** each server has an Ed25519 key (`federation-key create`). The
  garage service publishes its public half at `/.well-known/freebeamer`,
  along with `server_url`, `garage_name`, `federation_api` (this service's
  public URL) and whether transfers are accepted.
- **Signed calls:** server-to-server calls are signed with RFC 9421 HTTP
  message signatures (`ed25519`) over method, authority, path,
  `content-digest`, `date` and the signer's `FreeBeamer-Server` URL, with a
  nonce. Calls more than 5 minutes off, or reusing a nonce, are refused.
- **Key pinning:** a peer's key is pinned on first contact. A changed key is
  held until a manager accepts it (`accept-key`), unless the pinned key
  endorsed it (see "Rotating the server key").
- **Peer URLs:** they must be `https`. Connections to loopback, private,
  link-local and similar addresses are refused, checking the address
  actually dialled. `--federation-allow-hosts` lifts both rules for named
  hosts and is meant for tests.
- **Answers:** a request always gets `202`, whether or not A has the VIN.
  A's inbox only shows requests that match one of its vehicles. Requests
  left unanswered for 14 days, matched or not, are answered "declined", so
  the requester can't tell which garages have seen a car.
- **Turning requests off:** the garage setting `incoming_transfers_enabled`
  refuses new requests with `403 transfers_disabled` within 30 seconds of the
  change. Pending requests and approved bundles are unaffected. Up to 30
  requests an hour are accepted from each server, and a server can be
  blocked.
- **The bundle:** a JSON manifest signed with A's key, plus the files it
  lists by SHA-256: BINs, definitions if chosen, and one NDJSON file of
  readings per ended session. It names technicians, never account IDs or
  emails. It can be downloaded for 7 days, by the requesting server only.
- **Seeding at B:** B checks the signature, every file's size and hash, and
  the limits (5000 files, 1 GiB each, 8 GiB in all) before creating anything.
  It runs its own identification and checksum checks on each BIN. Then it
  creates the vehicle, profile, iterations (numbers kept) and sessions with
  readings in one transaction. Imported work carries `imported_transfer` and
  `imported_technician` and is never credited to a B account. Seeding a
  transfer twice, or while B has an active vehicle with that VIN, is refused.
- **One garage per deployment:** a deployment federates for one garage
  (`--federation-garage-id`).

Turn it on with `deploy/docker-compose.federation.yml` (see the comments in
it).

### Rotating the server key

```sh
freebeamer-vehicles federation-key rotate --current federation-key.pem --out federation-key.next.pem
```

This writes a new key and prints three things: its public half, and an
*endorsement*, which is the new key signed by the current one. To switch:

1. Set the new public key as the garage service's
   `FREEBEAMER_FEDERATION_PUBLIC_KEY`.
2. Add the endorsement to its `FREEBEAMER_FEDERATION_KEY_ENDORSEMENTS`, keeping
   the earlier ones. This list is comma-separated.
3. Point the vehicles service at the new key.
4. Restart both services.

Other servers find the endorsement in `/.well-known/freebeamer` the next
time they talk to yours. They follow the chain of endorsements from the key
they pinned to the new one, across any number of rotations, without a
manager's help. Manifests are signed when they are served, so bundles
approved before the rotation still verify.

A key change with no endorsement, such as after a lost or stolen key,
still waits at each peer until a manager there accepts it. Keep the old key
offline once the rotation is done. Iterations and sessions recorded from now on keep the technician's name
from their access token, for the bundle.

## API

| Method and path | Right | Purpose |
|---|---|---|
| `GET /v1/ecu-models` | any member | ECU models available on this server |
| `GET /v1/vehicles?q=&vin=&include_archived=true&limit=N` | `vehicles.read` | List and search the garage's vehicles, newest first |
| `POST /v1/vehicles` | `vehicles.write` | `{ecu_model_id, vin, make, model, year, engine, installed_software, label}`. `409 duplicate_vin` |
| `GET /v1/vehicles/{id}` | `vehicles.read` | One vehicle, with its ECU model |
| `PUT /v1/vehicles/{id}` | `vehicles.write` | Replace the editable fields. `409 archived` |
| `POST /v1/vehicles/{id}/archive` | `vehicles.write` | Archive |
| `POST /v1/vehicles/{id}/restore` | `vehicles.write` | Undo archive. `409 duplicate_vin` if the VIN was reused meanwhile |
| `GET /v1/vehicles/{id}/profile` | `vehicles.read` | The vehicle's profile |
| `PUT /v1/vehicles/{id}/profile` | `vehicles.write` | `{binding_profile}`; `null` clears it. `422 profile_mismatch` |
| `GET /v1/vehicles/{id}/iterations` | `maps.read` | The vehicle's iterations, oldest first |
| `POST /v1/vehicles/{id}/iterations` | `maps.upload` | `multipart/form-data`: `bin` file (up to 32 MiB), optional `definition` file (16 MiB), `kind`, `parent` (an iteration number; default the latest), `notes` |
| `GET /v1/vehicles/{id}/iterations/{n}` | `maps.read` | One iteration |
| `GET /v1/vehicles/{id}/iterations/{n}/bin` | `maps.read` | Download the BIN; `X-Content-SHA256` header |
| `GET /v1/vehicles/{id}/iterations/{n}/definition` | `maps.read` | Download the definition |
| `GET /v1/vehicles/{id}/live-sessions?limit=N` | `live.read` | The vehicle's live sessions, newest first |
| `POST /v1/vehicles/{id}/live-sessions` | `live.record` | Start one: `{map_iteration, notes}`, both optional. Returns `session`, `telemetry_session`, `warnings` |
| `GET /v1/vehicles/{id}/live-sessions/{session}` | `live.read` | One session, with `reading_count`, `rejected_count`, `device_id` |
| `POST /v1/vehicles/{id}/live-sessions/{session}/end` | `live.record` | End it. `409 session_ended` |
| `GET /v1/vehicles/{id}/live-sessions/{session}/readings?after_sequence=&limit=` | `live.read` | Readings in sequence order, up to 5000 a page, with `more` |
| `POST /v1/transfers` | `vehicles.transfer` | Ask another garage's server for a car's history: `{vin, source_server_url, message}`. `409 transfers_disabled`, `502 peer_refused` / `peer_unreachable` |
| `GET /v1/transfers?direction=in\|out` | `vehicles.read` | Requests received (only those matching one of the garage's vehicles) or sent |
| `GET /v1/transfers/{id}` | `vehicles.read` | One transfer |
| `POST /v1/transfers/{id}/approve` | `vehicles.transfer.approve` | `{scope: {profile, maps, definitions, readings}}`: build, sign and offer the history |
| `POST /v1/transfers/{id}/decline` | `vehicles.transfer.approve` | Decline |
| `POST /v1/vehicles/seed` | `vehicles.transfer` | `{transfer_id}`: download and verify an approved history and create the vehicle. `409 duplicate_vin`, `409 already_seeded`, `410 bundle_expired` |
| `GET /v1/federation/peers` | `garage.manage` | Servers this one has talked to, with pinned and pending keys |
| `POST /v1/federation/peers/block`, `…/unblock` | `garage.manage` | `{server_url}`: refuse (or accept again) one server's requests |
| `POST /v1/federation/peers/accept-key` | `garage.manage` | `{server_url, key_id}`: accept a server's changed key |
| `GET /healthz` | none | Checks the database; reports `live_ingest` and `federation` (with the server key ID) |

Transfer endpoints need the caller to be in the garage this server
federates for (`409 federation_unavailable` otherwise). Other servers call
`/federation/v1/…` with signed requests; account tokens are never accepted
there.

## Running

Start [accounts/deploy](https://github.com/freebeamer/accounts/tree/main/deploy)
first: it creates the `freebeamer` network and the Postgres with the
`vehicles` database. Then:

```sh
cd deploy
cp .env.example .env      # same value as accounts/deploy/.env
docker compose up -d --build
```

The service listens on `127.0.0.1:8099`. Map files are kept in the
`freebeamer-vehicles-files` volume: back it up together with the database.

## Tests

```sh
FREEBEAMER_VEHICLES_TEST_DATABASE_URL=postgres://… go test ./...
```

Without the variable the database tests skip. CI runs them against a
PostgreSQL service container.

`FREEBEAMER_MEVD_FIXTURE_DIR` adds a check against a real MEVD17.2.6 stock
read: the directory must hold core's private fixtures
`00000FEF81A001_original.bin` and `00000FEF81A001.xdf`. They aren't in this
repository or in CI.

## License

[MIT](LICENSE).
