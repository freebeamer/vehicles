-- Phase 4: map iterations. Each upload of a vehicle's BIN (and,
-- optionally, its definition) is one numbered, immutable iteration.
-- File bytes live in the content-addressed blob store; this is the index.

CREATE TABLE blobs (
    sha256     TEXT PRIMARY KEY CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    size       BIGINT NOT NULL CHECK (size > 0),
    created_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE map_iterations (
    id                  UUID PRIMARY KEY,
    vehicle_id          UUID NOT NULL REFERENCES vehicles(id),
    number              INTEGER NOT NULL CHECK (number > 0),   -- 1, 2, 3 … per vehicle
    parent_id           UUID REFERENCES map_iterations(id),    -- the iteration this one was made from
    kind                TEXT NOT NULL CHECK (kind IN ('stock', 'tune', 'revert')),
    bin_sha256          TEXT NOT NULL REFERENCES blobs(sha256),
    bin_name            TEXT NOT NULL CHECK (length(bin_name) <= 255),
    definition_sha256   TEXT REFERENCES blobs(sha256),
    definition_name     TEXT CHECK (length(definition_name) <= 255),
    definition_format   TEXT CHECK (definition_format IN ('xdf', 'a2l', 'mapdef')),
    -- What core found in the BIN at upload time. Recorded, never used to
    -- refuse an upload: a work-in-progress tune may fail these.
    checksum_provider   TEXT,                -- NULL: no core provider recognised the image
    checksum_valid      BOOLEAN,
    checksum_summary    TEXT NOT NULL DEFAULT '',
    identified_family   TEXT NOT NULL DEFAULT '',
    identified_software TEXT[] NOT NULL DEFAULT '{}',
    identified_confidence TEXT NOT NULL DEFAULT '',
    notes               TEXT NOT NULL DEFAULT '' CHECK (length(notes) <= 10000),
    technician_id       UUID,                -- auth tuner ID from the access token
    imported_transfer   UUID,                -- phase 7: seeded from another garage
    imported_technician TEXT,
    created_at          TIMESTAMPTZ NOT NULL,
    UNIQUE (vehicle_id, number),
    CHECK ((definition_sha256 IS NULL) = (definition_name IS NULL) AND (definition_sha256 IS NULL) = (definition_format IS NULL)),
    CHECK (technician_id IS NOT NULL OR imported_transfer IS NOT NULL),
    CHECK (parent_id IS NULL OR parent_id <> id)
);

CREATE INDEX map_iterations_parent ON map_iterations (parent_id);
CREATE INDEX map_iterations_bin ON map_iterations (bin_sha256);
