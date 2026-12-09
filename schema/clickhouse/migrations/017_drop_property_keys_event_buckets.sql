-- +goose Up

-- Nothing reads the bucket table since 016.
DROP VIEW IF EXISTS property_keys_event_buckets_mv;
DROP TABLE IF EXISTS property_keys_event_buckets;

-- +goose Down

-- Recreates both as 015 left them. Nothing is backfilled.
CREATE TABLE IF NOT EXISTS property_keys_event_buckets (
    project_id  String,
    map_type    LowCardinality(String),
    kind        LowCardinality(String),
    bucket_time DateTime64(3),
    key         String,
    value_type  LowCardinality(String),
    event_count UInt64,
    last_seen   DateTime64(3)
) ENGINE = ReplacingMergeTree(last_seen)
PARTITION BY toYYYYMM(bucket_time)
ORDER BY (project_id, map_type, kind, bucket_time, key, value_type);

CREATE MATERIALIZED VIEW IF NOT EXISTS property_keys_event_buckets_mv
REFRESH EVERY 5 MINUTE APPEND TO property_keys_event_buckets AS
SELECT
    project_id,
    map_type,
    kind,
    bucket_time,
    key,
    value_type,
    event_count,
    last_seen
FROM (
    SELECT
        project_id,
        'auto'                           AS map_type,
        kind,
        toStartOfFiveMinutes(occur_time) AS bucket_time,
        tupleElement(kv, 1)              AS key,
        variantType(tupleElement(kv, 2)) AS value_type,
        count()                          AS event_count,
        max(occur_time)                  AS last_seen
    FROM events FINAL
    ARRAY JOIN arrayZip(mapKeys(auto_properties), mapValues(auto_properties)) AS kv
    WHERE
        notEmpty(auto_properties)
        AND occur_time >= toDateTime64(toStartOfFiveMinutes(now() - INTERVAL 15 MINUTE), 3)
        AND occur_time <  toDateTime64(toStartOfFiveMinutes(now() - INTERVAL 5 MINUTE) + INTERVAL 5 MINUTE, 3)
    GROUP BY project_id, map_type, kind, bucket_time, key, value_type

    UNION ALL

    SELECT
        project_id,
        'custom'                        AS map_type,
        kind,
        toStartOfFiveMinutes(occur_time) AS bucket_time,
        tupleElement(kv, 1)             AS key,
        variantType(tupleElement(kv, 2)) AS value_type,
        count()                         AS event_count,
        max(occur_time)                 AS last_seen
    FROM events FINAL
    ARRAY JOIN arrayZip(mapKeys(custom_properties), mapValues(custom_properties)) AS kv
    WHERE
        notEmpty(custom_properties)
        AND occur_time >= toDateTime64(toStartOfFiveMinutes(now() - INTERVAL 15 MINUTE), 3)
        AND occur_time <  toDateTime64(toStartOfFiveMinutes(now() - INTERVAL 5 MINUTE) + INTERVAL 5 MINUTE, 3)
    GROUP BY project_id, map_type, kind, bucket_time, key, value_type
);
