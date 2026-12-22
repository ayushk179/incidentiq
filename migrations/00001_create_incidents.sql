-- +goose Up
CREATE TABLE incidents (
    id                UUID        PRIMARY KEY,
    title             TEXT        NOT NULL,
    description       TEXT        NOT NULL,
    services          TEXT[]      NOT NULL,
    request_id        TEXT,
    window_start      TIMESTAMPTZ NOT NULL,
    window_end        TIMESTAMPTZ NOT NULL,
    status            TEXT        NOT NULL
        CHECK (status IN ('PENDING','IN_PROGRESS','COMPLETED','FAILED')),
    attempt_count     INT         NOT NULL DEFAULT 0,
    retry_count       INT         NOT NULL DEFAULT 0,
    next_run_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    lease_token       UUID,
    lease_owner       TEXT,
    lease_expires_at  TIMESTAMPTZ,
    last_error        TEXT,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (window_end > window_start)
);

CREATE INDEX idx_incidents_claimable ON incidents (next_run_at) WHERE status = 'PENDING';
CREATE INDEX idx_incidents_leases    ON incidents (lease_expires_at) WHERE status = 'IN_PROGRESS';
CREATE INDEX idx_incidents_listing   ON incidents (created_at DESC, id DESC);

-- +goose Down
DROP TABLE incidents;
