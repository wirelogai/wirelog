-- Clean ClickHouse baseline migration.

-- Primary events table: optimized for event-type-centric queries (trends, counts, distributions).
CREATE TABLE IF NOT EXISTS events (
    project_id UUID,
    insert_id String,
    event_type LowCardinality(String),
    event_properties Map(String, String),
    event_properties_num Map(String, Float64),
    event_properties_bool Map(String, UInt8),
    event_properties_null Array(String),
    user_id String DEFAULT '',
    device_id String DEFAULT '',
    session_id String DEFAULT '',
    user_properties Map(String, String),
    user_properties_num Map(String, Float64),
    user_properties_bool Map(String, UInt8),
    user_properties_null Array(String),

    _ip String DEFAULT '',
    _ua String DEFAULT '',
    _browser LowCardinality(String) DEFAULT '',
    _browser_version String DEFAULT '',
    _os LowCardinality(String) DEFAULT '',
    _os_version String DEFAULT '',
    _device_type LowCardinality(String) DEFAULT '',
    _platform LowCardinality(String) DEFAULT '',
    _library LowCardinality(String) DEFAULT '',
    _ingest_origin LowCardinality(String) DEFAULT 'unknown',
    _geo_source LowCardinality(String) DEFAULT '',
    _geo_country LowCardinality(String) DEFAULT '',
    _geo_region LowCardinality(String) DEFAULT '',
    _geo_region_code LowCardinality(String) DEFAULT '',
    _geo_city String DEFAULT '',
    _geo_continent LowCardinality(String) DEFAULT '',
    _geo_timezone LowCardinality(String) DEFAULT '',
    _geo_metro_code String DEFAULT '',
    _geo_postal_code String DEFAULT '',
    _geo_latitude String DEFAULT '',
    _geo_longitude String DEFAULT '',

    time DateTime64(3, 'UTC'),
    _server_time DateTime64(3, 'UTC') DEFAULT now64(3),
    _date Date DEFAULT toDate(time),

    INDEX idx_up_keys mapKeys(user_properties) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_up_values mapValues(user_properties) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_up_num_keys mapKeys(user_properties_num) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_up_bool_keys mapKeys(user_properties_bool) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_ep_keys mapKeys(event_properties) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_ep_values mapValues(event_properties) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_ep_num_keys mapKeys(event_properties_num) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_ep_bool_keys mapKeys(event_properties_bool) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_user_id user_id TYPE bloom_filter(0.01) GRANULARITY 1
)
ENGINE = ReplacingMergeTree(_server_time)
PARTITION BY toYYYYMM(_date)
ORDER BY (project_id, event_type, time, insert_id)
SETTINGS index_granularity = 8192;

ALTER TABLE events ADD COLUMN IF NOT EXISTS _ingest_origin LowCardinality(String) DEFAULT 'unknown';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_source LowCardinality(String) DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_country LowCardinality(String) DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_region LowCardinality(String) DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_region_code LowCardinality(String) DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_city String DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_continent LowCardinality(String) DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_timezone LowCardinality(String) DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_metro_code String DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_postal_code String DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_latitude String DEFAULT '';
ALTER TABLE events ADD COLUMN IF NOT EXISTS _geo_longitude String DEFAULT '';

-- User-centric events table: optimized for funnels, retention, cohorts, paths, and user lookup.
CREATE TABLE IF NOT EXISTS events_by_user (
    project_id UUID,
    insert_id String,
    event_type LowCardinality(String),
    event_properties Map(String, String),
    event_properties_num Map(String, Float64),
    event_properties_bool Map(String, UInt8),
    event_properties_null Array(String),
    user_id String DEFAULT '',
    device_id String DEFAULT '',
    session_id String DEFAULT '',
    user_properties Map(String, String),
    user_properties_num Map(String, Float64),
    user_properties_bool Map(String, UInt8),
    user_properties_null Array(String),

    _ip String DEFAULT '',
    _ua String DEFAULT '',
    _browser LowCardinality(String) DEFAULT '',
    _browser_version String DEFAULT '',
    _os LowCardinality(String) DEFAULT '',
    _os_version String DEFAULT '',
    _device_type LowCardinality(String) DEFAULT '',
    _platform LowCardinality(String) DEFAULT '',
    _library LowCardinality(String) DEFAULT '',
    _ingest_origin LowCardinality(String) DEFAULT 'unknown',
    _geo_source LowCardinality(String) DEFAULT '',
    _geo_country LowCardinality(String) DEFAULT '',
    _geo_region LowCardinality(String) DEFAULT '',
    _geo_region_code LowCardinality(String) DEFAULT '',
    _geo_city String DEFAULT '',
    _geo_continent LowCardinality(String) DEFAULT '',
    _geo_timezone LowCardinality(String) DEFAULT '',
    _geo_metro_code String DEFAULT '',
    _geo_postal_code String DEFAULT '',
    _geo_latitude String DEFAULT '',
    _geo_longitude String DEFAULT '',

    time DateTime64(3, 'UTC'),
    _server_time DateTime64(3, 'UTC') DEFAULT now64(3),
    _date Date DEFAULT toDate(time),

    INDEX idx_event_type event_type TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_ep_keys mapKeys(event_properties) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_ep_values mapValues(event_properties) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_ep_num_keys mapKeys(event_properties_num) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_ep_bool_keys mapKeys(event_properties_bool) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_session_id session_id TYPE bloom_filter(0.01) GRANULARITY 1
)
ENGINE = ReplacingMergeTree(_server_time)
PARTITION BY toYYYYMM(_date)
ORDER BY (project_id, user_id, time, event_type, insert_id)
SETTINGS index_granularity = 8192;

ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _ingest_origin LowCardinality(String) DEFAULT 'unknown';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_source LowCardinality(String) DEFAULT '';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_country LowCardinality(String) DEFAULT '';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_region LowCardinality(String) DEFAULT '';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_region_code LowCardinality(String) DEFAULT '';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_city String DEFAULT '';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_continent LowCardinality(String) DEFAULT '';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_timezone LowCardinality(String) DEFAULT '';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_metro_code String DEFAULT '';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_postal_code String DEFAULT '';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_latitude String DEFAULT '';
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _geo_longitude String DEFAULT '';

-- Materialized view: automatically populates events_by_user on every INSERT into events.
DROP TABLE IF EXISTS events_by_user_mv;
CREATE MATERIALIZED VIEW events_by_user_mv
TO events_by_user
AS SELECT * FROM events;

-- Device-to-user identity mapping for anonymous-to-identified stitching.
-- Latest mapping per (project_id, device_id) wins.
CREATE TABLE IF NOT EXISTS device_user_map (
    project_id UUID,
    device_id String,
    user_id String,
    updated_at DateTime64(3, 'UTC') DEFAULT now64(3)
)
ENGINE = ReplacingMergeTree(updated_at)
ORDER BY (project_id, device_id)
SETTINGS index_granularity = 8192;

-- Latest user profile per (project_id, user_id) for analyst/user-directory queries.
CREATE TABLE IF NOT EXISTS user_profiles (
    project_id UUID,
    user_id String,
    email String DEFAULT '',
    email_domain LowCardinality(String) DEFAULT '',
    user_properties Map(String, String),
    user_properties_num Map(String, Float64),
    user_properties_bool Map(String, UInt8),
    user_properties_null Array(String),
    first_seen DateTime64(3, 'UTC'),
    last_seen DateTime64(3, 'UTC'),
    updated_at DateTime64(3, 'UTC') DEFAULT now64(3),

    INDEX idx_profile_email email TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_profile_email_domain email_domain TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_profile_keys mapKeys(user_properties) TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX idx_profile_values mapValues(user_properties) TYPE bloom_filter(0.01) GRANULARITY 1
)
ENGINE = ReplacingMergeTree(updated_at)
ORDER BY (project_id, user_id)
SETTINGS index_granularity = 8192;

-- Session-centric aggregate table for attribution and session analytics.
CREATE TABLE IF NOT EXISTS sessions_agg (
    project_id UUID,
    session_id String,

    -- Scalar rollups.
    min_time SimpleAggregateFunction(min, DateTime64(3, 'UTC')),
    max_time SimpleAggregateFunction(max, DateTime64(3, 'UTC')),
    event_count SimpleAggregateFunction(sum, UInt64),

    -- Entry properties (first event in session by time).
    landing_url AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    referrer AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    referring_domain AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    utm_source AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    utm_medium AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    utm_campaign AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    utm_term AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    utm_content AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    gclid AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    fbclid AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    language AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    timezone AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    ingest_origin AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    geo_source AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    country AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    region AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    region_code AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    city AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    continent AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    geo_timezone AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    metro_code AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    postal_code AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    latitude AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    longitude AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    first_event AggregateFunction(argMin, String, DateTime64(3, 'UTC')),

    -- Exit properties (last event in session by time).
    exit_url AggregateFunction(argMax, String, DateTime64(3, 'UTC')),
    last_event AggregateFunction(argMax, String, DateTime64(3, 'UTC')),

    -- Identity seeds for query-time stitching via device_user_map.
    first_user_id AggregateFunction(argMin, String, DateTime64(3, 'UTC')),
    first_device_id AggregateFunction(argMin, String, DateTime64(3, 'UTC'))
)
ENGINE = AggregatingMergeTree()
ORDER BY (project_id, session_id)
SETTINGS index_granularity = 8192;

ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS language AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS timezone AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS ingest_origin AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS geo_source AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS country AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS region AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS region_code AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS city AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS continent AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS geo_timezone AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS metro_code AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS postal_code AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS latitude AggregateFunction(argMin, String, DateTime64(3, 'UTC'));
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS longitude AggregateFunction(argMin, String, DateTime64(3, 'UTC'));

-- Materialized view: automatically rolls up sessions_agg on every events insert.
DROP TABLE IF EXISTS sessions_agg_mv;
CREATE MATERIALIZED VIEW sessions_agg_mv
TO sessions_agg
AS SELECT
    project_id,
    session_id,
    minSimpleState(time) AS min_time,
    maxSimpleState(time) AS max_time,
    sumSimpleState(toUInt64(1)) AS event_count,
    argMinState(event_properties['url'], time) AS landing_url,
    argMinState(event_properties['referrer'], time) AS referrer,
    argMinState(event_properties['referring_domain'], time) AS referring_domain,
    argMinState(event_properties['utm_source'], time) AS utm_source,
    argMinState(event_properties['utm_medium'], time) AS utm_medium,
    argMinState(event_properties['utm_campaign'], time) AS utm_campaign,
    argMinState(event_properties['utm_term'], time) AS utm_term,
    argMinState(event_properties['utm_content'], time) AS utm_content,
    argMinState(event_properties['gclid'], time) AS gclid,
    argMinState(event_properties['fbclid'], time) AS fbclid,
    argMinIfState(event_properties['language'], time, _ingest_origin = 'client' AND event_properties['language'] != '') AS language,
    argMinIfState(event_properties['timezone'], time, _ingest_origin = 'client' AND event_properties['timezone'] != '') AS timezone,
    argMinState(_ingest_origin, time) AS ingest_origin,
    argMinIfState(_geo_source, time, _ingest_origin = 'client' AND _geo_source != '') AS geo_source,
    argMinIfState(_geo_country, time, _ingest_origin = 'client' AND _geo_source != '' AND _geo_country != '') AS country,
    argMinIfState(_geo_region, time, _ingest_origin = 'client' AND _geo_source != '' AND _geo_region != '') AS region,
    argMinIfState(_geo_region_code, time, _ingest_origin = 'client' AND _geo_source != '' AND _geo_region_code != '') AS region_code,
    argMinIfState(_geo_city, time, _ingest_origin = 'client' AND _geo_source != '' AND _geo_city != '') AS city,
    argMinIfState(_geo_continent, time, _ingest_origin = 'client' AND _geo_source != '' AND _geo_continent != '') AS continent,
    argMinIfState(_geo_timezone, time, _ingest_origin = 'client' AND _geo_source != '' AND _geo_timezone != '') AS geo_timezone,
    argMinIfState(_geo_metro_code, time, _ingest_origin = 'client' AND _geo_source != '' AND _geo_metro_code != '') AS metro_code,
    argMinIfState(_geo_postal_code, time, _ingest_origin = 'client' AND _geo_source != '' AND _geo_postal_code != '') AS postal_code,
    argMinIfState(_geo_latitude, time, _ingest_origin = 'client' AND _geo_source != '' AND _geo_latitude != '') AS latitude,
    argMinIfState(_geo_longitude, time, _ingest_origin = 'client' AND _geo_source != '' AND _geo_longitude != '') AS longitude,
    argMinState(event_type, time) AS first_event,
    argMaxState(event_properties['url'], time) AS exit_url,
    argMaxState(event_type, time) AS last_event,
    argMinState(user_id, time) AS first_user_id,
    argMinState(device_id, time) AS first_device_id
FROM events
WHERE session_id != ''
GROUP BY project_id, session_id;
