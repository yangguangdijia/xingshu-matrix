ALTER TABLE audit_offline_sources
    ADD COLUMN offline_adapter_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN offline_backpressure_total BIGINT NOT NULL DEFAULT 0 CHECK (offline_backpressure_total >= 0),
    ADD COLUMN offline_expired_pending_total BIGINT NOT NULL DEFAULT 0 CHECK (offline_expired_pending_total >= 0),
    ADD COLUMN offline_reported_missing_total BIGINT NOT NULL DEFAULT 0 CHECK (offline_reported_missing_total >= 0),
    ADD COLUMN offline_discarded_total BIGINT NOT NULL DEFAULT 0 CHECK (offline_discarded_total >= 0),
    ADD COLUMN offline_stopped_total BIGINT NOT NULL DEFAULT 0 CHECK (offline_stopped_total >= 0);

CREATE TABLE audit_offline_exports (
    tenant_id TEXT COLLATE "C" NOT NULL,
    source_id TEXT COLLATE "C" NOT NULL,
    cluster_id TEXT COLLATE "C" NOT NULL,
    export_id UUID NOT NULL,
    observed_at TIMESTAMPTZ,
    declared_rows INTEGER NOT NULL CHECK (declared_rows BETWEEN 0 AND 10000),
    next_offset INTEGER NOT NULL DEFAULT 0 CHECK (next_offset BETWEEN 0 AND declared_rows),
    state TEXT NOT NULL CHECK (state IN ('open', 'complete', 'stopped', 'expired')),
    CHECK ((state = 'expired') = (observed_at IS NULL)),
    CHECK ((state = 'expired') = (declared_rows = 0)),
    CHECK (state <> 'open' OR next_offset < declared_rows),
    CHECK (state <> 'complete' OR next_offset = declared_rows),
    PRIMARY KEY (tenant_id, source_id, cluster_id, export_id),
    FOREIGN KEY (tenant_id, source_id, cluster_id)
        REFERENCES audit_offline_sources (tenant_id, source_id, cluster_id)
);

CREATE INDEX audit_offline_exports_active_idx
    ON audit_offline_exports (tenant_id, source_id, cluster_id, observed_at)
    WHERE observed_at IS NOT NULL;

CREATE TABLE audit_offline_segments (
    tenant_id TEXT COLLATE "C" NOT NULL,
    source_id TEXT COLLATE "C" NOT NULL,
    cluster_id TEXT COLLATE "C" NOT NULL,
    export_id UUID NOT NULL,
    start_offset INTEGER NOT NULL CHECK (start_offset >= 0),
    row_count INTEGER NOT NULL CHECK (row_count BETWEEN 1 AND 500),
    disposition TEXT NOT NULL CHECK (disposition IN ('imported', 'missing', 'discarded')),
    confirmed_at TIMESTAMPTZ NOT NULL,
    replayed_at TIMESTAMPTZ,
    CHECK (replayed_at IS NULL OR disposition = 'missing'),
    PRIMARY KEY (tenant_id, source_id, cluster_id, export_id, start_offset),
    FOREIGN KEY (tenant_id, source_id, cluster_id, export_id)
        REFERENCES audit_offline_exports (tenant_id, source_id, cluster_id, export_id)
);
