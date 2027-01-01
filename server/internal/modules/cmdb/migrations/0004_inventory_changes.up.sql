ALTER TABLE cmdb_resources DROP CONSTRAINT cmdb_resources_status_check;
ALTER TABLE cmdb_resources ADD CHECK (status IN ('draft','confirmed','ignored','retired'));

CREATE TABLE cmdb_inventory_generations (
    env TEXT NOT NULL,
    source TEXT NOT NULL CHECK (source IN ('cluster','bastion','middleware')),
    generation BIGINT NOT NULL CHECK (generation > 0),
    PRIMARY KEY(env, source)
);

CREATE TABLE cmdb_inventory_items (
    env TEXT NOT NULL,
    source TEXT NOT NULL,
    ref_id BIGINT NOT NULL CHECK (ref_id > 0),
    misses SMALLINT NOT NULL DEFAULT 0 CHECK (misses BETWEEN 0 AND 2),
    PRIMARY KEY(env, source, ref_id),
    FOREIGN KEY(env, source) REFERENCES cmdb_inventory_generations(env, source)
);

CREATE TABLE cmdb_changes (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    env TEXT NOT NULL,
    source TEXT NOT NULL,
    ref_id BIGINT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('added','modified','removed')),
    before_facts JSONB,
    after_facts JSONB,
    base_version BIGINT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','accepted','rejected','superseded')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_by TEXT NOT NULL DEFAULT '',
    decided_at TIMESTAMPTZ,
    comment TEXT NOT NULL DEFAULT '',
    FOREIGN KEY(env, source, ref_id) REFERENCES cmdb_inventory_items(env, source, ref_id)
);
CREATE UNIQUE INDEX cmdb_changes_pending_idx ON cmdb_changes(env, source, ref_id) WHERE status='pending';
CREATE INDEX cmdb_changes_queue_idx ON cmdb_changes(env, status, created_at DESC, id);
CREATE INDEX cmdb_changes_rejection_idx ON cmdb_changes(env, source, ref_id, decided_at DESC) WHERE status='rejected';
