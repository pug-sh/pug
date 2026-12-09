-- +goose Up

-- Filled on insert, so a key is listed however late its event arrives.
CREATE TABLE IF NOT EXISTS property_keys_event_monthly (
    project_id  String,
    map_type    LowCardinality(String),
    kind        LowCardinality(String),
    month       UInt32,
    key         String,
    value_type  LowCardinality(String),
    event_count SimpleAggregateFunction(sum, UInt64),
    first_seen  SimpleAggregateFunction(min, DateTime64(3)),
    last_seen   SimpleAggregateFunction(max, DateTime64(3))
) ENGINE = AggregatingMergeTree()
PARTITION BY month
ORDER BY (project_id, map_type, kind, month, key, value_type);

-- UTC months, since retention cuts on the first of a UTC month. toYYYYMM, since a
-- Date wraps an occur_time before 1970 or after 2149 to another month.
CREATE MATERIALIZED VIEW IF NOT EXISTS property_keys_event_monthly_mv TO property_keys_event_monthly AS
SELECT project_id, map_type, kind, month, key, value_type, event_count, first_seen, last_seen
FROM (
    SELECT
        project_id,
        'auto'                            AS map_type,
        kind,
        toYYYYMM(occur_time, 'UTC')       AS month,
        tupleElement(kv, 1)               AS key,
        variantType(tupleElement(kv, 2))  AS value_type,
        count()                           AS event_count,
        min(occur_time)                   AS first_seen,
        max(occur_time)                   AS last_seen
    FROM events
    ARRAY JOIN arrayZip(mapKeys(auto_properties), mapValues(auto_properties)) AS kv
    WHERE notEmpty(auto_properties)
    GROUP BY project_id, map_type, kind, month, key, value_type

    UNION ALL

    SELECT
        project_id,
        'custom'                          AS map_type,
        kind,
        toYYYYMM(occur_time, 'UTC')       AS month,
        tupleElement(kv, 1)               AS key,
        variantType(tupleElement(kv, 2))  AS value_type,
        count()                           AS event_count,
        min(occur_time)                   AS first_seen,
        max(occur_time)                   AS last_seen
    FROM events
    ARRAY JOIN arrayZip(mapKeys(custom_properties), mapValues(custom_properties)) AS kv
    WHERE notEmpty(custom_properties)
    GROUP BY project_id, map_type, kind, month, key, value_type
);

CREATE OR REPLACE VIEW property_keys AS
SELECT
    project_id,
    map_type,
    kind,
    key,
    value_type,
    CAST(event_count AS UInt64)      AS event_count,
    CAST(last_seen AS DateTime64(3)) AS last_seen,
    CAST(first_seen AS DateTime64(3)) AS first_seen
FROM property_keys_event_monthly
UNION ALL
SELECT
    project_id,
    map_type,
    kind,
    key,
    value_type,
    event_count,
    last_seen,
    last_seen AS first_seen
FROM property_keys_profile_current;

-- +goose Down

CREATE OR REPLACE VIEW property_keys AS
SELECT
    project_id,
    map_type,
    kind,
    key,
    value_type,
    event_count,
    last_seen
FROM property_keys_event_buckets
UNION ALL
SELECT
    project_id,
    map_type,
    kind,
    key,
    value_type,
    event_count,
    last_seen
FROM property_keys_profile_current;

DROP VIEW IF EXISTS property_keys_event_monthly_mv;
DROP TABLE IF EXISTS property_keys_event_monthly;
