CREATE TABLE obs_private_inspection_reports (
    id                 UUID        PRIMARY KEY,
    tenant_id          UUID        NOT NULL,
    subject_id         BIGINT      NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    cluster_id         BIGINT      NOT NULL CHECK (cluster_id > 0),
    namespace          TEXT        NOT NULL CHECK (namespace <> ''),
    datasource_id      BIGINT      NOT NULL CHECK (datasource_id > 0),
    report_day         DATE        NOT NULL,
    projection_version UUID       NOT NULL,
    rule_version       TEXT        NOT NULL,
    delegation_id      UUID        NOT NULL,
    job_id             BIGINT      UNIQUE,
    expires_at         TIMESTAMPTZ NOT NULL,
    generated_at       TIMESTAMPTZ,
    truncated          BOOLEAN     NOT NULL DEFAULT FALSE,
    evidence           JSONB,
    CHECK ((generated_at IS NULL AND evidence IS NULL) OR
           (generated_at IS NOT NULL AND evidence IS NOT NULL AND jsonb_typeof(evidence) = 'array')),
    UNIQUE (tenant_id, subject_id, cluster_id, namespace, report_day, projection_version, rule_version)
);
CREATE INDEX obs_private_inspection_reports_expiry ON obs_private_inspection_reports (expires_at, id);
