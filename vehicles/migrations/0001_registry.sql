-- Phase 3: ECU models, vehicles and their profiles.
-- Account IDs (registered_by, updated_by, ...) are auth tuner IDs and
-- garage IDs belong to the garage service; neither is a foreign key,
-- because those tables live in other databases.

-- ECU models are shared by every garage on this server: many vehicles,
-- across garages, can have the same ECU model.
CREATE TABLE ecu_models (
    id                   UUID PRIMARY KEY,
    vendor               TEXT NOT NULL CHECK (btrim(vendor) <> '' AND length(vendor) <= 100),
    family               TEXT NOT NULL CHECK (btrim(family) <> '' AND length(family) <= 100),
    checksum_provider_id TEXT,   -- core/pkg/checksum provider that verifies this ECU's firmware
    telemetry_catalog_id TEXT,   -- live-data catalog, once one is established for this ECU
    created_at           TIMESTAMPTZ NOT NULL,
    UNIQUE (vendor, family)
);

CREATE TABLE vehicles (
    id                 UUID PRIMARY KEY,
    garage_id          UUID NOT NULL,
    ecu_model_id       UUID NOT NULL REFERENCES ecu_models(id),
    -- Personal data: only ever returned to members of garage_id, never logged.
    vin                TEXT CHECK (vin ~ '^[A-HJ-NPR-Z0-9]{17}$'),
    make               TEXT NOT NULL CHECK (btrim(make) <> '' AND length(make) <= 100),
    model              TEXT NOT NULL CHECK (btrim(model) <> '' AND length(model) <= 100),
    year               INTEGER CHECK (year BETWEEN 1950 AND 2100),
    engine             TEXT NOT NULL DEFAULT '' CHECK (length(engine) <= 100),
    installed_software TEXT NOT NULL DEFAULT '' CHECK (length(installed_software) <= 100),
    label              TEXT NOT NULL CHECK (btrim(label) <> '' AND length(label) <= 200),
    registered_by      UUID NOT NULL,
    registered_at      TIMESTAMPTZ NOT NULL,
    updated_by         UUID NOT NULL,
    updated_at         TIMESTAMPTZ NOT NULL,
    seeded_from        UUID,           -- vehicle_transfers.id, when imported (phase 7)
    archived_at        TIMESTAMPTZ,
    archived_by        UUID
);

-- One active vehicle per VIN per garage. Archived vehicles keep their
-- VIN, so a car can be registered again (or seeded from a transfer)
-- after its old record is archived.
CREATE UNIQUE INDEX vehicles_active_vin ON vehicles (garage_id, vin) WHERE vin IS NOT NULL AND archived_at IS NULL;
CREATE INDEX vehicles_garage ON vehicles (garage_id, registered_at DESC);
CREATE INDEX vehicles_ecu_model ON vehicles (ecu_model_id);

-- Exactly one per vehicle, created with it. binding_profile is a
-- core/pkg/vehicleprofile record (map axes bound to live-data channels
-- for one BIN and definition); it stays NULL until one is attached.
CREATE TABLE vehicle_profiles (
    vehicle_id      UUID PRIMARY KEY REFERENCES vehicles(id),
    binding_profile JSONB,
    updated_by      UUID NOT NULL,
    updated_at      TIMESTAMPTZ NOT NULL
);

INSERT INTO ecu_models (id, vendor, family, checksum_provider_id, created_at) VALUES
    ('0b7c3f5e-6a1d-4f0e-9b8a-2d5c7e1f3a90', 'Bosch', 'MEVD17.2.6', 'bosch.mevd17.2.6.75P9EJ0B', now());
