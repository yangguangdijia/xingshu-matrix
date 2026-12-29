CREATE TABLE cmdb_discovery_streams (
    stream TEXT PRIMARY KEY,
    env TEXT NOT NULL,
    source TEXT NOT NULL CHECK (source IN ('k8s','prometheus')),
    cluster_id BIGINT NOT NULL CHECK (cluster_id > 0),
    namespace TEXT NOT NULL,
    generation BIGINT NOT NULL CHECK (generation > 0),
    mode TEXT NOT NULL CHECK (mode IN ('complete','partial','delta','failed','not_scanned'))
);

CREATE TABLE cmdb_discovery_observations (
    stream TEXT NOT NULL REFERENCES cmdb_discovery_streams(stream) ON DELETE CASCADE,
    observation_key TEXT NOT NULL,
    merge_key TEXT NOT NULL,
    facts JSONB NOT NULL,
    last_seen_generation BIGINT NOT NULL,
    misses SMALLINT NOT NULL DEFAULT 0 CHECK (misses BETWEEN 0 AND 2),
    PRIMARY KEY(stream, observation_key)
);
CREATE INDEX cmdb_discovery_observations_merge_idx ON cmdb_discovery_observations(merge_key,stream);

CREATE TABLE cmdb_discovery_monitors (
    stream TEXT NOT NULL REFERENCES cmdb_discovery_streams(stream) ON DELETE CASCADE,
    target_id BIGINT NOT NULL REFERENCES cmdb_resources(id) ON DELETE CASCADE,
    misses SMALLINT NOT NULL DEFAULT 0 CHECK (misses BETWEEN 0 AND 2),
    PRIMARY KEY (stream,target_id)
);

CREATE TABLE cmdb_discovery_removals (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    resource_id BIGINT NOT NULL REFERENCES cmdb_resources(id) ON DELETE CASCADE,
    stream TEXT NOT NULL REFERENCES cmdb_discovery_streams(stream),
    observation_key TEXT NOT NULL,
    base_version BIGINT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','accepted','rejected','superseded')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_at TIMESTAMPTZ,
    FOREIGN KEY (stream,observation_key) REFERENCES cmdb_discovery_observations(stream,observation_key)
);
CREATE UNIQUE INDEX cmdb_discovery_removals_pending_idx ON cmdb_discovery_removals(resource_id) WHERE status='pending';
CREATE INDEX cmdb_discovery_removals_queue_idx ON cmdb_discovery_removals(stream,status,created_at,id);

INSERT INTO cmdb_types(code,layer) VALUES ('pvc','container');
