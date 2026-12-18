-- The source remains owned by hosts. No FK or cascading delete: inventory
-- and human decisions must survive an agent being removed or re-enrolled.
CREATE TABLE cmdb_resources (
    id              BIGSERIAL PRIMARY KEY,
    uid             UUID NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    type            TEXT NOT NULL DEFAULT 'host',
    name            TEXT NOT NULL,
    ip              TEXT NOT NULL,
    env             TEXT NOT NULL,
    merge_key       TEXT NOT NULL,
    ref_module      TEXT NOT NULL DEFAULT 'hosts',
    ref_id          BIGINT NOT NULL,
    labels          JSONB NOT NULL,
    attributes      JSONB NOT NULL,
    business_system TEXT NOT NULL DEFAULT '',
    owner_team      TEXT NOT NULL DEFAULT '',
    criticality     TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','confirmed','ignored')),
    decided_by      TEXT NOT NULL DEFAULT '',
    decided_at      TIMESTAMPTZ,
    first_seen_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    version         BIGINT NOT NULL DEFAULT 1,
    UNIQUE(env,merge_key)
);
CREATE INDEX cmdb_resources_ip_env_idx ON cmdb_resources(ip,env);
CREATE INDEX cmdb_resources_env_status_idx ON cmdb_resources(env,status,id);
