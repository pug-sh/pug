-- +goose Up

-- A person's last known place and client: each from the latest event that says any
-- of it, whole. The latest_*_state columns hold what the latest event says, and one
-- from a server says nothing, so it took the country, browser and device from the
-- person's profile until their next visit.
--
--   last_place_state   country, region, city
--   last_client_state  browser, browser_version, os, os_version, device
--
-- Both groups are a copy of internal/core/clickhouse/last_known.go's, and
-- TestLastKnownMatchesMigration022 compares them. The view fills the columns from
-- here on, and migration 023 does it for the rows that are already there. The
-- latest_*_state columns stay, still filled, for a server of an older version.

ALTER TABLE distinct_id_activity_states
    ADD COLUMN IF NOT EXISTS last_place_state AggregateFunction(argMax, Tuple(String, String, String), DateTime64(3)),
    ADD COLUMN IF NOT EXISTS last_client_state AggregateFunction(argMax, Tuple(String, String, String, String, String), DateTime64(3));

ALTER TABLE distinct_id_activity_states_mv MODIFY QUERY
SELECT
    project_id,
    distinct_id,
    minState(occur_time)                     AS first_seen_state,
    maxState(occur_time)                     AS last_seen_state,
    countState()                             AS total_events_state,
    sumState(toUInt64(kind = 'page_view'))   AS pageviews_state,
    uniqState(session_id)                    AS sessions_state,
    argMaxState(browser, occur_time)         AS latest_browser_state,
    argMaxState(browser_version, occur_time) AS latest_browser_version_state,
    argMaxState(os, occur_time)              AS latest_os_state,
    argMaxState(os_version, occur_time)      AS latest_os_version_state,
    argMaxState(device, occur_time)          AS latest_device_state,
    argMaxState(country, occur_time)         AS latest_country_state,
    argMaxState(region, occur_time)          AS latest_region_state,
    argMaxState(city, occur_time)            AS latest_city_state,
    argMaxStateIf((toString(country), toString(region), toString(city)), occur_time,
        country != '' OR region != '' OR city != '') AS last_place_state,
    argMaxStateIf((toString(browser), toString(browser_version), toString(os), toString(os_version), toString(device)), occur_time,
        browser != '' OR browser_version != '' OR os != '' OR os_version != '' OR device != '') AS last_client_state,
    toUInt8(bot)                             AS bot
FROM events
WHERE NOT startsWith(distinct_id, 'cookieless-')
GROUP BY project_id, distinct_id, bot;

-- +goose Down

-- The view as migration 013 left it.

ALTER TABLE distinct_id_activity_states_mv MODIFY QUERY
SELECT
    project_id,
    distinct_id,
    minState(occur_time)                     AS first_seen_state,
    maxState(occur_time)                     AS last_seen_state,
    countState()                             AS total_events_state,
    sumState(toUInt64(kind = 'page_view'))   AS pageviews_state,
    uniqState(session_id)                    AS sessions_state,
    argMaxState(browser, occur_time)         AS latest_browser_state,
    argMaxState(browser_version, occur_time) AS latest_browser_version_state,
    argMaxState(os, occur_time)              AS latest_os_state,
    argMaxState(os_version, occur_time)      AS latest_os_version_state,
    argMaxState(device, occur_time)          AS latest_device_state,
    argMaxState(country, occur_time)         AS latest_country_state,
    argMaxState(region, occur_time)          AS latest_region_state,
    argMaxState(city, occur_time)            AS latest_city_state,
    toUInt8(bot)                             AS bot
FROM events
WHERE NOT startsWith(distinct_id, 'cookieless-')
GROUP BY project_id, distinct_id, bot;

ALTER TABLE distinct_id_activity_states
    DROP COLUMN IF EXISTS last_place_state,
    DROP COLUMN IF EXISTS last_client_state;
