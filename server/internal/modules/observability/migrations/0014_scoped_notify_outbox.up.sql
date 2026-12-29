CREATE TABLE obs_scoped_notify_outbox (
    id BIGSERIAL PRIMARY KEY,
    tenant_id UUID NOT NULL,
    recipient_id UUID NOT NULL,
    channel_id BIGINT NOT NULL CHECK (channel_id > 0),
    channel_type TEXT NOT NULL CHECK (channel_type IN ('webhook','email')),
    policy_version UUID NOT NULL,
    environment TEXT NOT NULL CHECK (environment <> ''),
    cluster_id BIGINT NOT NULL CHECK (cluster_id > 0),
    namespace TEXT NOT NULL CHECK (namespace <> ''),
    state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','in_flight','retry','delivered','rejected','dead','unknown')),
    item_count INT NOT NULL DEFAULT 0 CHECK (item_count BETWEEN 0 AND 20),
    attempts INT NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 4),
    due_at TIMESTAMPTZ NOT NULL,
    lease_until TIMESTAMPTZ,
    CHECK ((state = 'in_flight') = (lease_until IS NOT NULL))
);
CREATE INDEX obs_scoped_notify_outbox_due ON obs_scoped_notify_outbox(due_at,id) WHERE state IN ('queued','retry');
CREATE INDEX obs_scoped_notify_outbox_leased ON obs_scoped_notify_outbox(lease_until,id) WHERE state='in_flight';

CREATE TABLE obs_scoped_notify_items (
    outbox_id BIGINT NOT NULL REFERENCES obs_scoped_notify_outbox(id),
    tenant_id UUID NOT NULL,
    recipient_id UUID NOT NULL,
    channel_id BIGINT NOT NULL,
    source_id UUID NOT NULL,
    source_kind TEXT NOT NULL,
    binding_id UUID NOT NULL,
    fingerprint TEXT NOT NULL,
    starts_at TIMESTAMPTZ NOT NULL,
    event_status TEXT NOT NULL CHECK (event_status IN ('firing','resolved')),
    PRIMARY KEY (tenant_id,recipient_id,channel_id,source_id,source_kind,binding_id,fingerprint,starts_at,event_status)
);
CREATE INDEX obs_scoped_notify_items_outbox ON obs_scoped_notify_items(outbox_id);
