CREATE TABLE cmdb_types (
    code TEXT PRIMARY KEY,
    layer TEXT NOT NULL,
    persistable BOOLEAN NOT NULL DEFAULT true
);
INSERT INTO cmdb_types(code,layer,persistable) VALUES
    ('idc','infrastructure',true), ('region','infrastructure',true), ('zone','infrastructure',true),
    ('vpc','infrastructure',true), ('subnet','infrastructure',true), ('host','infrastructure',true),
    ('vcenter','infrastructure',true), ('load_balancer','infrastructure',true),
    ('cluster','container',true), ('node','container',true), ('namespace','container',true),
    ('workload','container',true), ('pod','container',false), ('service','container',true), ('ingress','container',true),
    ('database','data',true), ('middleware','data',true), ('object_bucket','data',true),
    ('domain','application',true), ('certificate','application',true), ('app_service','application',true);

CREATE TABLE cmdb_business_systems (
    id BIGSERIAL PRIMARY KEY,
    env TEXT NOT NULL,
    code TEXT NOT NULL,
    name TEXT NOT NULL,
    parent_id BIGINT,
    depth SMALLINT NOT NULL CHECK(depth BETWEEN 0 AND 5),
    parent_depth SMALLINT GENERATED ALWAYS AS (depth - 1) STORED,
    level TEXT NOT NULL,
    UNIQUE(env, code),
    UNIQUE(env, id),
    UNIQUE(env, id, depth),
    FOREIGN KEY(env, parent_id, parent_depth) REFERENCES cmdb_business_systems(env, id, depth),
    CHECK ((depth=0 AND parent_id IS NULL AND level='system') OR
           (depth BETWEEN 1 AND 4 AND parent_id IS NOT NULL AND level='subsystem') OR
           (depth BETWEEN 1 AND 5 AND parent_id IS NOT NULL AND level='component'))
);

ALTER TABLE cmdb_resources ADD COLUMN component_id BIGINT,
    ADD COLUMN owner_user TEXT NOT NULL DEFAULT '',
    ADD FOREIGN KEY(env, component_id) REFERENCES cmdb_business_systems(env, id);
CREATE INDEX cmdb_resources_component_idx ON cmdb_resources(env, component_id) WHERE component_id IS NOT NULL;
