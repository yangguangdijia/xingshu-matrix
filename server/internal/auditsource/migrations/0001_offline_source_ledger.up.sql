CREATE TABLE audit_offline_sources (
    tenant_id TEXT COLLATE "C" NOT NULL,
    source_id TEXT COLLATE "C" NOT NULL,
    cluster_id TEXT COLLATE "C" NOT NULL,
    namespace TEXT COLLATE "C" NOT NULL,
    import_version INTEGER NOT NULL CHECK (import_version = 1),
    stages TEXT[] NOT NULL CHECK (cardinality(stages) BETWEEN 1 AND 4),
    include_subject BOOLEAN NOT NULL,
    include_object_name BOOLEAN NOT NULL,
    include_subresource BOOLEAN NOT NULL,
    include_response_code BOOLEAN NOT NULL,
    retention_seconds INTEGER NOT NULL CHECK (retention_seconds BETWEEN 1 AND 31622400),
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    intake_totals JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(intake_totals) = 'object'),
    live_records BIGINT NOT NULL DEFAULT 0 CHECK (live_records >= 0),
    live_requests BIGINT NOT NULL DEFAULT 0 CHECK (live_requests BETWEEN 0 AND live_records),
    live_aggregates BIGINT NOT NULL DEFAULT 0 CHECK (live_aggregates BETWEEN 0 AND live_requests),
    PRIMARY KEY (tenant_id, source_id, cluster_id),
    UNIQUE (tenant_id, source_id)
);

CREATE TABLE audit_offline_requests (
    tenant_id TEXT COLLATE "C" NOT NULL,
    source_id TEXT COLLATE "C" NOT NULL,
    cluster_id TEXT COLLATE "C" NOT NULL,
    request_key BYTEA NOT NULL CHECK (octet_length(request_key) = 32),
    request_at TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, source_id, cluster_id, request_key),
    FOREIGN KEY (tenant_id, source_id, cluster_id)
        REFERENCES audit_offline_sources (tenant_id, source_id, cluster_id)
);

CREATE INDEX audit_offline_requests_retention_idx
    ON audit_offline_requests (tenant_id, source_id, cluster_id, request_at)
    WHERE request_at IS NOT NULL;

CREATE TABLE audit_offline_records (
    tenant_id TEXT COLLATE "C" NOT NULL,
    source_id TEXT COLLATE "C" NOT NULL,
    cluster_id TEXT COLLATE "C" NOT NULL,
    request_key BYTEA NOT NULL,
    stage TEXT COLLATE "C" NOT NULL CHECK (stage IN ('RequestReceived', 'ResponseStarted', 'ResponseComplete', 'Panic')),
    state TEXT NOT NULL CHECK (state IN ('admitted', 'blocked', 'shape_blocked', 'conflict', 'shape_conflict')),
    approved_digest BYTEA CHECK (octet_length(approved_digest) = 32),
    metadata JSONB CHECK (jsonb_typeof(metadata) = 'object'),
    CHECK ((approved_digest IS NULL) = (metadata IS NULL)),
    CHECK (state <> 'admitted' OR metadata IS NOT NULL),
    CHECK (state NOT IN ('blocked', 'shape_blocked') OR metadata IS NULL),
    PRIMARY KEY (tenant_id, source_id, cluster_id, request_key, stage),
    FOREIGN KEY (tenant_id, source_id, cluster_id, request_key)
        REFERENCES audit_offline_requests (tenant_id, source_id, cluster_id, request_key)
);
