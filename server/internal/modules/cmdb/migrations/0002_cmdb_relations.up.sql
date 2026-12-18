CREATE TABLE cmdb_relations (
    id BIGSERIAL PRIMARY KEY,
    from_id BIGINT NOT NULL REFERENCES cmdb_resources(id) ON DELETE CASCADE,
    to_id BIGINT NOT NULL REFERENCES cmdb_resources(id) ON DELETE CASCADE,
    type TEXT NOT NULL,
    source_id TEXT NOT NULL DEFAULT '',
    inferred BOOLEAN NOT NULL DEFAULT false,
    evidence JSONB NOT NULL DEFAULT '{}'::jsonb,
    confidence DOUBLE PRECISION NOT NULL DEFAULT 1 CHECK (confidence BETWEEN 0 AND 1),
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(from_id, to_id, type, source_id),
    CHECK (from_id <> to_id)
);
CREATE INDEX cmdb_relations_from_idx ON cmdb_relations(from_id);
CREATE INDEX cmdb_relations_to_idx ON cmdb_relations(to_id);
