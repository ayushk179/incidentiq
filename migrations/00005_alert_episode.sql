-- +goose Up
-- When an alert group was last notified while firing. A notification
-- continues the group's latest episode if any of its alerts started no
-- later than this: those alerts were firing during it. The group's
-- earliest start alone is not a stable key: it moves when the earliest
-- alert resolves while others keep firing.
ALTER TABLE incidents ADD COLUMN alert_last_seen_at TIMESTAMPTZ;
UPDATE incidents SET alert_last_seen_at = created_at WHERE source = 'grafana_alert';

-- +goose Down
ALTER TABLE incidents DROP COLUMN alert_last_seen_at;
