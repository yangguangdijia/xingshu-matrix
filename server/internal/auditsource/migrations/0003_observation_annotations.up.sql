ALTER TABLE audit_offline_sources
    ADD COLUMN include_observation_annotations BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE audit_offline_records
    ADD COLUMN observation_annotation JSONB
        CHECK (observation_annotation IS NULL OR (state = 'admitted' AND jsonb_typeof(observation_annotation) = 'object'));
