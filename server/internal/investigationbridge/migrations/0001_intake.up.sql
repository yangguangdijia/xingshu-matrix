CREATE TABLE investigation_manual_intake (
    tenant_id TEXT COLLATE "C" NOT NULL,
    subject_id TEXT COLLATE "C" NOT NULL,
    request_id TEXT COLLATE "C" NOT NULL,
    binding JSONB NOT NULL CHECK (jsonb_typeof(binding) = 'object'),
    PRIMARY KEY (tenant_id, subject_id, request_id)
);

CREATE TABLE investigation_manual_intake_audit (
    tenant_id TEXT COLLATE "C" NOT NULL,
    subject_id TEXT COLLATE "C" NOT NULL,
    request_id TEXT COLLATE "C" NOT NULL,
    audience TEXT NOT NULL CHECK (audience = 'matrix'),
    action TEXT NOT NULL CHECK (action = 'record_manual_request'),
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, subject_id, request_id),
    FOREIGN KEY (tenant_id, subject_id, request_id)
        REFERENCES investigation_manual_intake (tenant_id, subject_id, request_id)
);
