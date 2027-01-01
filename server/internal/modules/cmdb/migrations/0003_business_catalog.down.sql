DROP INDEX cmdb_resources_component_idx;
ALTER TABLE cmdb_resources DROP COLUMN owner_user, DROP COLUMN component_id;
DROP TABLE cmdb_business_systems;
DROP TABLE cmdb_types;
