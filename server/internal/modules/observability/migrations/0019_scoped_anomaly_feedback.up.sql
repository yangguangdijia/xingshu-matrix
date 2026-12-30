CREATE TABLE obs_scoped_anomaly_feedback (
    tenant_id UUID NOT NULL,
    environment TEXT NOT NULL,
    cluster_id BIGINT NOT NULL CHECK (cluster_id > 0),
    namespace TEXT NOT NULL,
    subject_id BIGINT NOT NULL CHECK (subject_id > 0),
    projection_id UUID NOT NULL,
    projection_version UUID NOT NULL,
    rule_version TEXT NOT NULL,
    series_id UUID NOT NULL,
    detection_kind TEXT NOT NULL CHECK (detection_kind IN ('seasonal','change_point','outlier','exhaustion')),
    action TEXT NOT NULL CHECK (action IN ('split','false_positive')),
    reason TEXT NOT NULL CHECK (reason IN ('separate_signal','known_expected','data_quality','threshold_mismatch','other')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id,environment,cluster_id,namespace,subject_id,projection_id,projection_version,rule_version,series_id,detection_kind,action),
    CHECK ((action = 'split') = (reason = 'separate_signal'))
);
