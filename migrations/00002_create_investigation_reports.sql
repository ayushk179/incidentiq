-- +goose Up
CREATE TABLE investigation_reports (
    id                UUID        PRIMARY KEY,
    incident_id       UUID        NOT NULL REFERENCES incidents(id),
    run_number        INT         NOT NULL,
    verdict           TEXT        NOT NULL
        CHECK (verdict IN ('ROOT_CAUSE_IDENTIFIED','INSUFFICIENT_EVIDENCE','NO_FAILURE_DETECTED')),
    summary           TEXT        NOT NULL,
    affected_services TEXT[]      NOT NULL,
    report            JSONB       NOT NULL,
    log_coverage      JSONB       NOT NULL,
    duration_ms       INT         NOT NULL,
    llm_provider      TEXT        NOT NULL,
    llm_model         TEXT        NOT NULL,
    prompt_tokens     INT,
    completion_tokens INT,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (incident_id, run_number)
);

-- +goose Down
DROP TABLE investigation_reports;
