DROP TABLE cmdb_changes;
DROP TABLE cmdb_inventory_items;
DROP TABLE cmdb_inventory_generations;

-- Older CMDB versions must not expose retired assets in confirmed topology.
UPDATE cmdb_resources SET status='ignored' WHERE status='retired';
ALTER TABLE cmdb_resources DROP CONSTRAINT cmdb_resources_status_check;
ALTER TABLE cmdb_resources ADD CHECK (status IN ('draft','confirmed','ignored'));
