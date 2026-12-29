CREATE TABLE investigation_evidence_policies (
    tenant_id TEXT COLLATE "C" NOT NULL,
    scope_id TEXT COLLATE "C" NOT NULL,
    retention_seconds INTEGER NOT NULL CHECK (retention_seconds BETWEEN 1 AND 31622400),
    max_payloads INTEGER NOT NULL CHECK (max_payloads BETWEEN 1 AND 1000),
    observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    throttled_total BIGINT NOT NULL DEFAULT 0 CHECK (throttled_total >= 0),
    purged_total BIGINT NOT NULL DEFAULT 0 CHECK (purged_total >= 0),
    PRIMARY KEY (tenant_id, scope_id)
);

CREATE TABLE investigation_evidence_payloads (
    tenant_id TEXT COLLATE "C" NOT NULL,
    scope_id TEXT COLLATE "C" NOT NULL,
    evidence_key BYTEA NOT NULL CHECK (octet_length(evidence_key) = 32),
    envelope TEXT CHECK (octet_length(envelope) BETWEEN 1 AND 4096),
    expires_at TIMESTAMPTZ,
    hold_until TIMESTAMPTZ,
    hold_used BOOLEAN NOT NULL DEFAULT FALSE,
    CHECK ((envelope IS NULL) = (expires_at IS NULL)),
    CHECK (hold_until IS NULL OR (envelope IS NOT NULL AND hold_used AND hold_until > expires_at)),
    PRIMARY KEY (tenant_id, scope_id, evidence_key),
    FOREIGN KEY (tenant_id, scope_id) REFERENCES investigation_evidence_policies (tenant_id, scope_id)
);

CREATE INDEX investigation_evidence_expiry_idx
    ON investigation_evidence_payloads (tenant_id, scope_id, (COALESCE(hold_until, expires_at)))
    WHERE envelope IS NOT NULL;
