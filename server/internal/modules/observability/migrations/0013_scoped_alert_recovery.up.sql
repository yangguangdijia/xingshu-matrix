CREATE TABLE obs_intake_early_recoveries (
    tenant_id   UUID NOT NULL,
    source_id   UUID NOT NULL,
    source_kind TEXT NOT NULL CHECK (source_kind IN ('alertmanager','zabbix','webhook')),
    binding_id  UUID NOT NULL,
    fingerprint TEXT NOT NULL CHECK (fingerprint <> ''),
    starts_at    TIMESTAMPTZ NOT NULL,
    ends_at      TIMESTAMPTZ NOT NULL CHECK (ends_at >= starts_at),
    PRIMARY KEY (tenant_id, source_id, source_kind, binding_id, fingerprint, starts_at)
);
