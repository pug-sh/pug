-- +goose Up

-- Filter raw occur_time: under FINAL the sort key is the only index, and it can't use toStartOfFiveMinutes(occur_time).
ALTER TABLE property_keys_event_buckets_mv MODIFY QUERY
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

-- +goose Down

ALTER TABLE property_keys_event_buckets_mv MODIFY QUERY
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
        AND toStartOfFiveMinutes(occur_time) BETWEEN toStartOfFiveMinutes(now() - INTERVAL 15 MINUTE)
                                                  AND toStartOfFiveMinutes(now() - INTERVAL 5 MINUTE)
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
        AND toStartOfFiveMinutes(occur_time) BETWEEN toStartOfFiveMinutes(now() - INTERVAL 15 MINUTE)
                                                  AND toStartOfFiveMinutes(now() - INTERVAL 5 MINUTE)
    GROUP BY project_id, map_type, kind, bucket_time, key, value_type
);
