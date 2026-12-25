-- +goose Up

-- One row per uploaded session replay chunk (sdk.recordings.v1), written by
-- `pug cron recordings`. The chunk itself is `bytes` bytes of the file `object` in
-- file storage, from `object_offset`. A file holds a session's chunks of one batch,
-- under recordings/<session_day>/<project_id>/<session_id>/.
--
-- A retried chunk is inserted again. The version keeps a counted row over an
-- uncounted one whatever the order they arrive in, then the latest: a retry that
-- lost the counting race must not uncount its session once parts merge. Read
-- with FINAL.
--
-- Partitioned by the session's start day (UTC), so `pug cron retention` drops
-- whole days after 30 of them, and one session never spans two partitions.
CREATE TABLE IF NOT EXISTS recording_chunks (
    project_id         LowCardinality(String),
    org_id             LowCardinality(String),
    session_day        Date,
    session_id         UUID,
    stream_id          UUID,
    seq                UInt32,
    distinct_id        String,
    session_started_at DateTime64(3),
    stream_started_at  DateTime64(3),
    first_event_at     DateTime64(3),
    last_event_at      DateTime64(3),
    page_url           String,
    platform           LowCardinality(String),
    trigger            LowCardinality(String),
    rage_clicks        UInt32,
    dead_clicks        UInt32,
    bytes              UInt32,
    object             String,
    object_offset      UInt64,
    counted            UInt8,
    bot                UInt8,
    sdk_version        LowCardinality(String),
    received_at        DateTime64(3),
    version            UInt64 MATERIALIZED toUInt64(counted) * 10000000000000 + toUInt64(toUnixTimestamp64Milli(received_at)),
    INDEX distinct_id_bf distinct_id TYPE bloom_filter GRANULARITY 4
) ENGINE = ReplacingMergeTree(version)
PARTITION BY toYYYYMMDD(session_day)
ORDER BY (project_id, session_id, stream_id, seq);

-- One row per recorded session, aggregated from recording_chunks for the
-- dashboard's Recordings page. The view fires on every insert, while
-- recording_chunks drops a duplicate only when parts merge, so a chunk re-sent
-- after NATS's duplicate window, or saved again after a failed run, reaches it
-- twice: per-chunk counts are kept per (stream, seq) with maxMap and summed when
-- read, so a repeat can't count twice.
-- Read with the -Merge functions, grouped by (project_id, session_day, session_id).
CREATE TABLE IF NOT EXISTS recording_sessions (
    project_id  LowCardinality(String),
    session_day Date,
    session_id  UUID,
    distinct_id SimpleAggregateFunction(any, String),
    platform    SimpleAggregateFunction(any, LowCardinality(String)),
    trigger     SimpleAggregateFunction(any, LowCardinality(String)),
    first_at    SimpleAggregateFunction(min, DateTime64(3)),
    last_at     SimpleAggregateFunction(max, DateTime64(3)),
    streams     AggregateFunction(uniqExact, UUID),
    pages       AggregateFunction(groupUniqArrayIf(50), String, UInt8),
    first_page  AggregateFunction(argMinIf, String, DateTime64(3), UInt8),
    rage        AggregateFunction(maxMap, Array(UInt64), Array(UInt32)),
    dead        AggregateFunction(maxMap, Array(UInt64), Array(UInt32)),
    counted     SimpleAggregateFunction(max, UInt8),
    bot         SimpleAggregateFunction(max, UInt8)
) ENGINE = AggregatingMergeTree()
PARTITION BY toYYYYMMDD(session_day)
ORDER BY (project_id, session_day, session_id);

CREATE MATERIALIZED VIEW IF NOT EXISTS recording_sessions_mv TO recording_sessions AS
SELECT
    project_id,
    session_day,
    session_id,
    any(distinct_id)                                        AS distinct_id,
    any(platform)                                           AS platform,
    any(trigger)                                            AS trigger,
    min(first_event_at)                                     AS first_at,
    max(last_event_at)                                      AS last_at,
    uniqExactState(stream_id)                               AS streams,
    groupUniqArrayIfState(50)(page_url, page_url != '')     AS pages,
    argMinIfState(page_url, first_event_at, page_url != '') AS first_page,
    maxMapState([cityHash64(stream_id, seq)], [rage_clicks]) AS rage,
    maxMapState([cityHash64(stream_id, seq)], [dead_clicks]) AS dead,
    max(counted)                                            AS counted,
    max(bot)                                                AS bot
FROM recording_chunks
GROUP BY project_id, session_day, session_id;

-- +goose Down
DROP VIEW IF EXISTS recording_sessions_mv;
DROP TABLE IF EXISTS recording_sessions;
DROP TABLE IF EXISTS recording_chunks;
