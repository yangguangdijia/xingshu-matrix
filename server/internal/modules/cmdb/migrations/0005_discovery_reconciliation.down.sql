DELETE FROM cmdb_relations WHERE source_id IN (SELECT stream FROM cmdb_discovery_streams);
DROP TABLE cmdb_discovery_removals;
DELETE FROM cmdb_types WHERE code='pvc';
DROP TABLE cmdb_discovery_monitors;
DROP TABLE cmdb_discovery_observations;
DROP TABLE cmdb_discovery_streams;
