-- Background L7 health probe state, one row per registered cluster, created by
-- the probe sweep. probe_* is the connection configuration of the last stored
-- attempt; verified_* is the configuration of the last successful one.
CREATE TABLE IF NOT EXISTS cluster_health_state (
    cluster_id            BIGINT PRIMARY KEY REFERENCES cluster_clusters(id) ON DELETE CASCADE,
    state                 VARCHAR(16) NOT NULL DEFAULT 'unknown'
                          CHECK (state IN ('unknown', 'healthy', 'unreachable')),
    consecutive_failures  INTEGER     NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    enabled               BOOLEAN     NOT NULL DEFAULT TRUE,
    generation            BIGINT      NOT NULL DEFAULT 0,
    lease_until           TIMESTAMPTZ,
    next_probe_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    probe_updated_at      TIMESTAMPTZ,
    probe_fingerprint     VARCHAR(64) NOT NULL DEFAULT '',
    verified_updated_at   TIMESTAMPTZ,
    verified_fingerprint  VARCHAR(64) NOT NULL DEFAULT '',
    probed_at             TIMESTAMPTZ,
    last_success_at       TIMESTAMPTZ,
    state_changed_at      TIMESTAMPTZ,
    last_error            VARCHAR(64) NOT NULL DEFAULT '',
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS cluster_health_state_due_idx
    ON cluster_health_state (next_probe_at, cluster_id) WHERE enabled;
