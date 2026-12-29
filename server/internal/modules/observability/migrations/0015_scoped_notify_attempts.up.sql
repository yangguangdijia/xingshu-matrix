CREATE TABLE obs_scoped_notify_budget (
    tenant_id UUID NOT NULL,
    recipient_id UUID NOT NULL,
    minute_start TIMESTAMPTZ NOT NULL,
    used INT NOT NULL CHECK (used > 0),
    PRIMARY KEY (tenant_id,recipient_id,minute_start)
);

CREATE TABLE obs_scoped_notify_channel_budget (
    tenant_id UUID NOT NULL,
    channel_id BIGINT NOT NULL,
    minute_start TIMESTAMPTZ NOT NULL,
    used INT NOT NULL CHECK (used > 0),
    PRIMARY KEY (tenant_id,channel_id,minute_start)
);

CREATE TABLE obs_scoped_notify_attempts (
    outbox_id BIGINT NOT NULL REFERENCES obs_scoped_notify_outbox(id),
    attempt INT NOT NULL CHECK (attempt BETWEEN 1 AND 4),
    attempt_id UUID NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK (state IN ('in_flight','delivered','not_sent','rejected','unknown')),
    receipt_id UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    finished_at TIMESTAMPTZ,
    PRIMARY KEY (outbox_id,attempt),
    CHECK ((state = 'delivered') = (receipt_id IS NOT NULL)),
    CHECK ((state = 'in_flight') = (finished_at IS NULL))
);
CREATE UNIQUE INDEX obs_scoped_notify_receipt ON obs_scoped_notify_attempts(receipt_id) WHERE receipt_id IS NOT NULL;
