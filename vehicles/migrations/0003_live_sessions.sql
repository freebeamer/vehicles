-- Phase 5: live sessions. A technician starts a session for a vehicle;
-- the phone streams it through the relay with the session's ID; the
-- ingester stores every reading permanently.

CREATE TABLE live_sessions (
    id                  UUID PRIMARY KEY,   -- the telemetry session ID, as 32 hex digits on the wire
    vehicle_id          UUID NOT NULL REFERENCES vehicles(id),
    technician_id       UUID,               -- auth tuner ID from the access token
    imported_transfer   UUID,               -- phase 7: seeded from another garage
    imported_technician TEXT,
    map_iteration_id    UUID REFERENCES map_iterations(id),  -- what was flashed, if the technician said
    catalog_id          TEXT NOT NULL,
    catalog_version     INTEGER NOT NULL,
    notes               TEXT NOT NULL DEFAULT '' CHECK (length(notes) <= 10000),
    device_id           TEXT,               -- the phone that transmitted, pinned by the first reading
    started_at          TIMESTAMPTZ NOT NULL,
    ended_at            TIMESTAMPTZ,
    ended_by            UUID,
    end_reason          TEXT CHECK (end_reason IN ('ended', 'idle')),
    last_reading_at     TIMESTAMPTZ,
    reading_count       BIGINT NOT NULL DEFAULT 0,
    rejected_count      BIGINT NOT NULL DEFAULT 0,  -- readings refused: other device, other catalog, invalid values
    CHECK (technician_id IS NOT NULL OR imported_transfer IS NOT NULL),
    CHECK ((ended_at IS NULL) = (end_reason IS NULL))
);

CREATE INDEX live_sessions_vehicle ON live_sessions (vehicle_id, started_at DESC);
CREATE INDEX live_sessions_open ON live_sessions (started_at) WHERE ended_at IS NULL;

-- Kept forever: nothing deletes from this table.
CREATE TABLE live_readings (
    session_id  UUID NOT NULL REFERENCES live_sessions(id),
    sequence    BIGINT NOT NULL CHECK (sequence >= 0),
    ts_client   TIMESTAMPTZ NOT NULL,   -- the phone's clock
    ts_received TIMESTAMPTZ NOT NULL,   -- when the relay received it
    values_json JSONB NOT NULL,         -- channel ID -> value, per the session's catalog
    PRIMARY KEY (session_id, sequence)
);
