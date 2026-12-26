-- +goose Up
-- A project's session replay settings. Recording is off until an admin turns it
-- on; the other defaults are what it starts with then: a tenth of sessions, ten
-- seconds at least, 5,000 recordings per usage period, no triggers, page text
-- visible. The checks match UpdateMetaRequest.recording's rules. Constant
-- defaults add the columns without rewriting the table.
alter table projects
    add column recording_enabled boolean not null default false,
    add column recording_share double precision not null default 0.1
        constraint projects_recording_share_check check (recording_share >= 0 and recording_share <= 1),
    add column recording_min_duration_ms integer not null default 10000
        constraint projects_recording_min_duration_ms_check check (recording_min_duration_ms >= 0 and recording_min_duration_ms <= 600000),
    add column recording_monthly_cap bigint not null default 5000
        constraint projects_recording_monthly_cap_check check (recording_monthly_cap >= 0 and recording_monthly_cap <= 100000000),
    add column recording_mask_all_text boolean not null default false,
    -- {"rage_clicks": bool, "dead_clicks": bool, "event_names": [string]}, written by
    -- recordings.EncodeTriggers.
    add column recording_triggers jsonb not null default '{}';

-- +goose Down
alter table projects
    drop column recording_triggers,
    drop column recording_mask_all_text,
    drop column recording_monthly_cap,
    drop column recording_min_duration_ms,
    drop column recording_share,
    drop column recording_enabled;
