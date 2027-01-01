CREATE TABLE obs_scoped_incidents (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    environment TEXT NOT NULL CHECK (environment <> ''),
    cluster_id BIGINT NOT NULL CHECK (cluster_id > 0),
    namespace TEXT NOT NULL CHECK (namespace <> ''),
    title TEXT NOT NULL CHECK (title <> ''),
    severity TEXT NOT NULL CHECK (severity IN ('P1','P2','P3','P4')),
    status TEXT NOT NULL CHECK (status IN ('declared','acknowledged','mitigated','resolved','closed')),
    commander BIGINT,
    technical_lead BIGINT,
    communications_lead BIGINT,
    declared_at TIMESTAMPTZ NOT NULL,
    impact_started_at TIMESTAMPTZ,
    detected_at TIMESTAMPTZ,
    acknowledged_at TIMESTAMPTZ,
    mitigated_at TIMESTAMPTZ,
    resolved_at TIMESTAMPTZ,
    closed_at TIMESTAMPTZ,
    timeline_seq BIGINT NOT NULL CHECK (timeline_seq >= 1),
    CHECK (severity NOT IN ('P1','P2') OR commander IS NOT NULL),
    CHECK (impact_started_at IS NULL OR impact_started_at <= declared_at),
    CHECK (detected_at IS NULL OR detected_at <= declared_at),
    CHECK (impact_started_at IS NULL OR detected_at IS NULL OR impact_started_at <= detected_at),
    CHECK (acknowledged_at IS NULL OR acknowledged_at >= declared_at),
    CHECK (mitigated_at IS NULL OR (acknowledged_at IS NOT NULL AND mitigated_at >= acknowledged_at)),
    CHECK (resolved_at IS NULL OR (mitigated_at IS NOT NULL AND resolved_at >= mitigated_at)),
    CHECK (closed_at IS NULL OR (resolved_at IS NOT NULL AND closed_at >= resolved_at)),
    CHECK ((status = 'declared') = (acknowledged_at IS NULL)),
    CHECK ((status IN ('declared','acknowledged')) = (mitigated_at IS NULL)),
    CHECK ((status IN ('declared','acknowledged','mitigated')) = (resolved_at IS NULL)),
    CHECK ((status = 'closed') = (closed_at IS NOT NULL))
);

CREATE TABLE obs_scoped_incident_participants (
    incident_id UUID NOT NULL REFERENCES obs_scoped_incidents(id),
    subject_id BIGINT NOT NULL CHECK (subject_id > 0),
    PRIMARY KEY (incident_id, subject_id)
);

CREATE TABLE obs_scoped_incident_timeline (
    incident_id UUID NOT NULL REFERENCES obs_scoped_incidents(id),
    seq BIGINT NOT NULL CHECK (seq > 0),
    kind TEXT NOT NULL,
    actor_id BIGINT NOT NULL CHECK (actor_id > 0),
    occurred_at TIMESTAMPTZ NOT NULL,
    value TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (incident_id, seq)
);
