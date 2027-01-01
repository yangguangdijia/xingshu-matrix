CREATE TABLE obs_scoped_inspection_findings (
    tenant_id UUID NOT NULL,
    subject_id BIGINT NOT NULL CHECK (subject_id > 0),
    environment TEXT NOT NULL CHECK (environment <> ''),
    cluster_id BIGINT NOT NULL CHECK (cluster_id > 0),
    namespace TEXT NOT NULL CHECK (namespace <> ''),
    source_id UUID NOT NULL,
    projection_version UUID NOT NULL,
    rule_version TEXT NOT NULL,
    observed_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL CHECK (expires_at > observed_at),
    state JSONB NOT NULL CHECK (jsonb_typeof(state) = 'object'),
    PRIMARY KEY (tenant_id, subject_id, environment, cluster_id, namespace, source_id, projection_version, rule_version)
);
CREATE INDEX obs_scoped_inspection_findings_expiry ON obs_scoped_inspection_findings(expires_at);
