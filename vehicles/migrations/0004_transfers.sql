-- Phase 7: vehicle history transfers between garages on different
-- servers (federation). See core/docs/vehicle-garage-accounts-services-plan.md.

-- Who did the work, as their name was when they did it: history bundles
-- carry names, never account IDs. Empty for work recorded before this.
ALTER TABLE map_iterations ADD COLUMN technician_name TEXT NOT NULL DEFAULT '' CHECK (length(technician_name) <= 200);
ALTER TABLE live_sessions  ADD COLUMN technician_name TEXT NOT NULL DEFAULT '' CHECK (length(technician_name) <= 200);

-- Other servers, each pinned to the key it showed on first contact.
-- A changed key is held in pending_* until a manager accepts it.
CREATE TABLE federation_peers (
    server_url         TEXT PRIMARY KEY,
    federation_api     TEXT NOT NULL,
    key_id             TEXT NOT NULL,
    public_key         BYTEA NOT NULL CHECK (length(public_key) = 32),
    garage_name        TEXT NOT NULL DEFAULT '',
    pending_key_id     TEXT,
    pending_public_key BYTEA CHECK (pending_public_key IS NULL OR length(pending_public_key) = 32),
    pending_since      TIMESTAMPTZ,
    first_seen         TIMESTAMPTZ NOT NULL,
    last_seen          TIMESTAMPTZ NOT NULL,
    blocked_at         TIMESTAMPTZ,
    blocked_by         UUID
);

-- Nonces of signed calls received in the last few minutes, so a call
-- can't be replayed.
CREATE TABLE federation_nonces (
    server_url TEXT NOT NULL,
    nonce      TEXT NOT NULL,
    seen_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (server_url, nonce)
);

CREATE TABLE vehicle_transfers (
    id                    UUID PRIMARY KEY,   -- the same ID on both servers
    garage_id             UUID NOT NULL,      -- our garage
    direction             TEXT NOT NULL CHECK (direction IN ('in', 'out')),  -- in: we hold the car's history; out: we asked
    peer_server_url       TEXT NOT NULL REFERENCES federation_peers(server_url),
    -- Personal data: only ever shown to members of garage_id, never logged.
    vin                   TEXT NOT NULL CHECK (vin ~ '^[A-HJ-NPR-Z0-9]{17}$'),
    message               TEXT NOT NULL DEFAULT '' CHECK (length(message) <= 2000),
    requested_by          UUID,               -- out: our technician
    requester_name        TEXT NOT NULL DEFAULT '' CHECK (length(requester_name) <= 200),
    status                TEXT NOT NULL CHECK (status IN ('sent', 'pending', 'approved', 'declined', 'expired', 'seeded')),
    vehicle_id            UUID REFERENCES vehicles(id),  -- in: the matching vehicle; out: the seeded one
    scope_json            JSONB,
    manifest_sha256       TEXT REFERENCES blobs(sha256),
    manifest_signature    BYTEA,
    decided_by            UUID,
    bundle_expires_at     TIMESTAMPTZ,
    created_at            TIMESTAMPTZ NOT NULL,
    decided_at            TIMESTAMPTZ,
    decision_delivered_at TIMESTAMPTZ,        -- in: the requester acknowledged our answer
    decision_attempts     INTEGER NOT NULL DEFAULT 0,
    decision_last_try     TIMESTAMPTZ,
    seeded_at             TIMESTAMPTZ
);
CREATE INDEX vehicle_transfers_list ON vehicle_transfers (garage_id, direction, created_at DESC);
CREATE INDEX vehicle_transfers_status ON vehicle_transfers (direction, status);
CREATE INDEX vehicle_transfers_peer ON vehicle_transfers (peer_server_url, created_at);
