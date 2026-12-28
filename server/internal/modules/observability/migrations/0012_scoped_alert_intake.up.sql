CREATE TABLE obs_intake_unassigned (
    tenant_id       UUID NOT NULL,
    source_id       UUID NOT NULL,
    source_kind     TEXT NOT NULL CHECK (source_kind IN ('alertmanager','zabbix','webhook')),
    grant_version   UUID NOT NULL,
    reason          TEXT NOT NULL CHECK (reason = 'unmapped_route'),
    PRIMARY KEY (tenant_id, source_id, source_kind, grant_version, reason)
);

CREATE TABLE obs_intake_alerts (
    tenant_id       UUID NOT NULL,
    source_id       UUID NOT NULL,
    source_kind     TEXT NOT NULL CHECK (source_kind IN ('alertmanager','zabbix','webhook')),
    binding_id      UUID NOT NULL,
    environment     TEXT NOT NULL CHECK (environment <> ''),
    cluster_id      BIGINT NOT NULL CHECK (cluster_id > 0),
    namespace       TEXT NOT NULL CHECK (namespace <> ''),
    service         TEXT NOT NULL,
    fingerprint     TEXT NOT NULL CHECK (fingerprint <> ''),
    title           TEXT NOT NULL,
    description     TEXT NOT NULL,
    severity        TEXT NOT NULL CHECK (severity IN ('','critical','major','minor','info')),
    status          TEXT NOT NULL CHECK (status IN ('firing','resolved')),
    generator_url   TEXT NOT NULL,
    starts_at       TIMESTAMPTZ NOT NULL,
    ends_at         TIMESTAMPTZ,
    fire_count      BIGINT NOT NULL CHECK (fire_count > 0),
    last_received_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, source_id, source_kind, binding_id, fingerprint),
    CHECK ((status = 'firing' AND ends_at IS NULL AND fire_count > 0) OR
           (status = 'resolved' AND ends_at IS NOT NULL AND ends_at >= starts_at))
);
