CREATE TABLE obs_scoped_oncall_swaps (
    tenant_id UUID NOT NULL,
    schedule_id UUID NOT NULL,
    request_id UUID NOT NULL,
    version UUID NOT NULL,
    environment TEXT NOT NULL,
    cluster_id BIGINT NOT NULL,
    namespace TEXT NOT NULL,
    layer INT NOT NULL CHECK (layer BETWEEN 1 AND 9),
    outgoing BIGINT NOT NULL CHECK (outgoing > 0),
    incoming BIGINT NOT NULL CHECK (incoming > 0 AND incoming <> outgoing),
    starts_at TIMESTAMPTZ NOT NULL,
    ends_at TIMESTAMPTZ NOT NULL CHECK (ends_at > starts_at),
    expires_at TIMESTAMPTZ NOT NULL CHECK (expires_at <= starts_at),
    confirmed_at TIMESTAMPTZ CHECK (confirmed_at < expires_at),
    handoff_ready_at TIMESTAMPTZ,
    handoff_acked_at TIMESTAMPTZ,
    PRIMARY KEY (tenant_id,schedule_id,request_id),
    CHECK (handoff_ready_at IS NULL OR (confirmed_at IS NOT NULL AND handoff_ready_at >= confirmed_at AND handoff_ready_at < ends_at)),
    CHECK (handoff_acked_at IS NULL OR (handoff_ready_at IS NOT NULL AND handoff_acked_at >= handoff_ready_at AND handoff_acked_at < ends_at))
);
CREATE INDEX obs_scoped_oncall_applied_swaps ON obs_scoped_oncall_swaps(tenant_id,schedule_id,version,layer,starts_at,ends_at) WHERE confirmed_at IS NOT NULL;

CREATE TABLE obs_scoped_oncall_claims (
    incident_id UUID PRIMARY KEY REFERENCES obs_scoped_incidents(id),
    schedule_id UUID NOT NULL,
    request_id UUID NOT NULL,
    actor_id BIGINT NOT NULL CHECK (actor_id > 0),
    claimed_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE obs_scoped_oncall_escalation_marks (
    incident_id UUID NOT NULL REFERENCES obs_scoped_incidents(id),
    schedule_id UUID NOT NULL,
    layer INT NOT NULL CHECK (layer BETWEEN 1 AND 9),
    PRIMARY KEY (incident_id,schedule_id,layer)
);
