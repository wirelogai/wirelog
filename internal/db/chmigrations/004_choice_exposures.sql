CREATE TABLE IF NOT EXISTS choice_exposures (
    project_id UUID,
    insert_id String,
    environment_key LowCardinality(String),
    choice_key LowCardinality(String),
    choice_version String,
    variant_key LowCardinality(String),
    randomization_unit LowCardinality(String),
    subject_key_hash String,
    subject_key_present UInt8,
    user_id String DEFAULT '',
    device_id String DEFAULT '',
    session_id String DEFAULT '',
    assignment_id String,
    allocation_key String,
    reason LowCardinality(String),
    payload_hash String,
    exposed_at DateTime64(3, 'UTC'),
    _server_time DateTime64(3, 'UTC') DEFAULT now64(3),
    _date Date DEFAULT toDate(exposed_at),

    INDEX idx_exposure_subject subject_key_hash TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_exposure_assignment assignment_id TYPE bloom_filter(0.01) GRANULARITY 1
)
ENGINE = ReplacingMergeTree(_server_time)
PARTITION BY toYYYYMM(_date)
ORDER BY (project_id, choice_key, environment_key, randomization_unit, subject_key_hash, exposed_at, insert_id)
SETTINGS index_granularity = 8192;

DROP TABLE IF EXISTS choice_exposures_mv;
CREATE MATERIALIZED VIEW choice_exposures_mv
TO choice_exposures
AS SELECT
    project_id,
    insert_id,
    event_properties['environment_key'] AS environment_key,
    event_properties['choice_key'] AS choice_key,
    event_properties['choice_version'] AS choice_version,
    event_properties['variant_key'] AS variant_key,
    event_properties['randomization_unit'] AS randomization_unit,
    event_properties['subject_key_hash'] AS subject_key_hash,
    toUInt8(event_properties['subject_key_hash'] != '') AS subject_key_present,
    user_id,
    device_id,
    session_id,
    event_properties['assignment_id'] AS assignment_id,
    event_properties['allocation_key'] AS allocation_key,
    event_properties['reason'] AS reason,
    event_properties['payload_hash'] AS payload_hash,
    time AS exposed_at,
    _server_time,
    _date
FROM events
WHERE event_type = 'wirelog.exposure'
  AND event_properties['choice_key'] != ''
  AND event_properties['variant_key'] != '';
