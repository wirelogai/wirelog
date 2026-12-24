-- Add _path_clean column: URL path with ID segments replaced by {id}.
-- Enables high-cardinality path grouping (e.g. /dashboard/focus/{id}).

ALTER TABLE events ADD COLUMN IF NOT EXISTS _path_clean LowCardinality(String) DEFAULT '' AFTER _path;
ALTER TABLE events_by_user ADD COLUMN IF NOT EXISTS _path_clean LowCardinality(String) DEFAULT '' AFTER _path;

-- Add session-level landing/exit path_clean columns.
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS landing_path_clean AggregateFunction(argMin, String, DateTime64(3, 'UTC')) AFTER landing_path;
ALTER TABLE sessions_agg ADD COLUMN IF NOT EXISTS exit_path_clean AggregateFunction(argMax, String, DateTime64(3, 'UTC')) AFTER exit_path;

-- Recreate materialized views to include the new columns.
DROP VIEW IF EXISTS events_by_user_mv;
CREATE MATERIALIZED VIEW events_by_user_mv TO events_by_user AS
SELECT * FROM events;

DROP VIEW IF EXISTS sessions_agg_mv;
CREATE MATERIALIZED VIEW sessions_agg_mv TO sessions_agg AS
SELECT
    project_id,
    session_id,
    minSimpleState(time) AS min_time,
    maxSimpleState(time) AS max_time,
    sumSimpleState(toUInt64(1)) AS event_count,
    argMinState(_url, time) AS landing_url,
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
    argMaxState(_url, time) AS exit_url,
    argMinState(_path, time) AS landing_path,
    argMinState(_path_clean, time) AS landing_path_clean,
    argMaxState(_path, time) AS exit_path,
    argMaxState(_path_clean, time) AS exit_path_clean,
    argMinState(_hostname, time) AS landing_hostname,
    argMaxState(event_type, time) AS last_event,
    argMinState(user_id, time) AS first_user_id,
    argMinState(device_id, time) AS first_device_id
FROM events
WHERE session_id != ''
GROUP BY project_id, session_id
