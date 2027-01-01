-- +goose Up

-- Passive events: those that can come while the person isn't there, such as a push that
-- arrives or a renewed subscription. They don't say when somebody was last active, and a
-- session of nothing else is no visit.
--
--   events.passive         what the event's $passive says, else what its kind says
--   last_active_state      when the last event came that isn't passive
--   last_passive_state     when the last passive one came
--   active_sessions_state  the sessions with an event that isn't passive
--
-- The default of events.passive lists the kinds that are passive in the catalog
-- (proto/common/events/v1), and TestPassiveDefaultMatchesTheCatalog compares the two.
-- Events from before this migration have only the default, which ClickHouse works out as
-- it reads them, and so do those that a worker of an older version writes. A kind that
-- becomes passive later needs a migration that changes the default. Parts written or
-- merged since this one keep what they have then, and the others follow the new list.
--
-- last_active_state and active_sessions_state start out with what the table says of all
-- of somebody's events, which is right for whoever never had a passive one. Migration 026
-- works them out for everybody else. last_seen_state and sessions_state stay, still
-- filled from every event, for a server of an older version.

ALTER TABLE events
    ADD COLUMN IF NOT EXISTS passive Bool DEFAULT kind IN (
        'ad_spend', 'app_update', 'chat_message_received', 'invoice_failed', 'invoice_paid',
        'mcp_tools_listed', 'notification_received', 'order_refunded', 'payment_failed',
        'payment_succeeded', 'refund_failed', 'subscription_renewed',
        'subscription_trial_will_end', 'support_ticket_resolved', 'trial_converted');

ALTER TABLE distinct_id_activity_states
    ADD COLUMN IF NOT EXISTS last_active_state AggregateFunction(max, DateTime64(3)) DEFAULT last_seen_state,
    ADD COLUMN IF NOT EXISTS last_passive_state AggregateFunction(max, DateTime64(3)),
    ADD COLUMN IF NOT EXISTS active_sessions_state AggregateFunction(uniq, UUID) DEFAULT sessions_state;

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
    maxStateIf(occur_time, NOT passive)      AS last_active_state,
    maxStateIf(occur_time, passive)          AS last_passive_state,
    uniqStateIf(session_id, NOT passive)     AS active_sessions_state,
    toUInt8(bot)                             AS bot
FROM events
WHERE NOT startsWith(distinct_id, 'cookieless-')
GROUP BY project_id, distinct_id, bot;

-- +goose Down

-- The view as migration 022 left it. Passive events count again in what people see as
-- "last seen", since last_seen_state and sessions_state were filled from them all along.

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

ALTER TABLE distinct_id_activity_states
    DROP COLUMN IF EXISTS last_active_state,
    DROP COLUMN IF EXISTS last_passive_state,
    DROP COLUMN IF EXISTS active_sessions_state;

ALTER TABLE events DROP COLUMN IF EXISTS passive;
