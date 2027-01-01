CREATE TABLE obs_scoped_incident_references (
    id UUID PRIMARY KEY,
    incident_id UUID NOT NULL REFERENCES obs_scoped_incidents(id),
    reference JSONB NOT NULL CHECK (jsonb_typeof(reference) = 'object'),
    actor_id BIGINT NOT NULL CHECK (actor_id > 0),
    linked_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (incident_id, reference)
);
