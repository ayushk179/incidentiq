-- +goose Up
-- Alert-triggered incidents (Grafana Alerting webhook). Added as a separate
-- migration rather than folded into 00001: schemas evolve, and existing
-- databases must upgrade in place. Existing rows become source = 'api'.
ALTER TABLE incidents
    ADD COLUMN source           TEXT        NOT NULL DEFAULT 'api'
        CHECK (source IN ('api', 'grafana_alert')),
    ADD COLUMN alert_group_key  TEXT,
    ADD COLUMN alert_started_at TIMESTAMPTZ,
    ADD COLUMN alert_payload    JSONB,
    ADD CONSTRAINT incidents_alert_fields_check
        CHECK (source = 'api' OR (alert_group_key IS NOT NULL AND alert_started_at IS NOT NULL));

-- Idempotency: Grafana re-sends a firing group (repeat interval, group
-- changes). One investigation per (group, episode); an episode is identified
-- by the earliest startsAt in the group, which stays fixed while it fires.
CREATE UNIQUE INDEX uq_incidents_alert_group
    ON incidents (alert_group_key, alert_started_at) WHERE source = 'grafana_alert';

-- +goose Down
DROP INDEX uq_incidents_alert_group;
ALTER TABLE incidents
    DROP CONSTRAINT incidents_alert_fields_check,
    DROP COLUMN alert_payload,
    DROP COLUMN alert_started_at,
    DROP COLUMN alert_group_key,
    DROP COLUMN source;
