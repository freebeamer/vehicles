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
| `GET /healthz` | none | Checks the database; reports `live_ingest` |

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
