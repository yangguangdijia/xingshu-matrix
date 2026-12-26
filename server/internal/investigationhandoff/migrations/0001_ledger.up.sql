CREATE TABLE investigation_cases (
    tenant_id TEXT COLLATE "C" NOT NULL CHECK (tenant_id <> ''),
    case_id TEXT COLLATE "C" NOT NULL CHECK (case_id <> ''),
    state JSONB NOT NULL CHECK (jsonb_typeof(state) = 'object'),
    PRIMARY KEY (tenant_id, case_id)
);

CREATE TABLE investigation_work (
    tenant_id TEXT COLLATE "C" NOT NULL CHECK (tenant_id <> ''),
    scope_id TEXT COLLATE "C" NOT NULL CHECK (scope_id <> ''),
    work_id TEXT COLLATE "C" NOT NULL CHECK (work_id <> ''),
    case_id TEXT COLLATE "C" NOT NULL CHECK (case_id <> ''),
    active BOOLEAN NOT NULL DEFAULT TRUE,
    state JSONB NOT NULL CHECK (jsonb_typeof(state) = 'object'),
    basis JSONB NOT NULL CHECK (jsonb_typeof(basis) = 'object'),
    PRIMARY KEY (tenant_id, scope_id, work_id),
    FOREIGN KEY (tenant_id, case_id) REFERENCES investigation_cases (tenant_id, case_id)
);

CREATE UNIQUE INDEX investigation_work_active_scope_idx
    ON investigation_work (tenant_id, case_id, scope_id)
    WHERE active;

CREATE TABLE investigation_case_events (
    tenant_id TEXT COLLATE "C" NOT NULL CHECK (tenant_id <> ''),
    case_id TEXT COLLATE "C" NOT NULL CHECK (case_id <> ''),
    revision NUMERIC(20,0) NOT NULL,
    event JSONB NOT NULL CHECK (jsonb_typeof(event) = 'object'),
    catalog JSONB CHECK (catalog IS NULL OR jsonb_typeof(catalog) = 'array'),
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, case_id, revision),
    FOREIGN KEY (tenant_id, case_id) REFERENCES investigation_cases (tenant_id, case_id)
);

CREATE TABLE investigation_local_events (
    tenant_id TEXT COLLATE "C" NOT NULL CHECK (tenant_id <> ''),
    scope_id TEXT COLLATE "C" NOT NULL CHECK (scope_id <> ''),
    work_id TEXT COLLATE "C" NOT NULL CHECK (work_id <> ''),
    revision NUMERIC(20,0) NOT NULL,
    event JSONB NOT NULL CHECK (jsonb_typeof(event) = 'object'),
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, scope_id, work_id, revision),
    FOREIGN KEY (tenant_id, scope_id, work_id) REFERENCES investigation_work (tenant_id, scope_id, work_id)
);
