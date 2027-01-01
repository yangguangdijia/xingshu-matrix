CREATE TABLE obs_scoped_probe_state (
    tenant_id UUID NOT NULL,
    environment TEXT NOT NULL CHECK (environment <> ''),
    cluster_id BIGINT NOT NULL CHECK (cluster_id > 0),
    namespace TEXT NOT NULL CHECK (namespace <> ''),
    subject_id BIGINT NOT NULL CHECK (subject_id > 0),
    check_id UUID NOT NULL,
    policy_version UUID NOT NULL,
    last_round TIMESTAMPTZ NOT NULL,
    digest TEXT NOT NULL CHECK (length(digest) = 64),
    active_from TIMESTAMPTZ,
    PRIMARY KEY (tenant_id,environment,cluster_id,namespace,subject_id,check_id,policy_version),
    CHECK (active_from IS NULL OR active_from <= last_round)
);

CREATE TABLE obs_scoped_probe_signals (
    tenant_id UUID NOT NULL,
    environment TEXT NOT NULL,
    cluster_id BIGINT NOT NULL,
    namespace TEXT NOT NULL,
    subject_id BIGINT NOT NULL,
    check_id UUID NOT NULL,
    policy_version UUID NOT NULL,
    active_from TIMESTAMPTZ NOT NULL,
    recovered_at TIMESTAMPTZ NOT NULL CHECK (recovered_at > active_from),
    PRIMARY KEY (tenant_id,environment,cluster_id,namespace,subject_id,check_id,policy_version,active_from)
);
