-- Manifests are now signed as they are served, with the current server
-- key, so a key rotation doesn't invalidate bundles approved before it.
ALTER TABLE vehicle_transfers DROP COLUMN manifest_signature;
