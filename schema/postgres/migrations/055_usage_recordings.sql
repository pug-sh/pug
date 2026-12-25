-- +goose Up
-- Session replay recordings counted per day and per period, beside the events,
-- by where they were made. The meter counts a session on the day it started,
-- once its recording reaches the project's minimum length. Nothing bills on
-- these yet: the billing meter reads event_count alone.
alter table usage_daily
  add column web_recording_count bigint not null default 0,
  add column app_recording_count bigint not null default 0;
alter table usage_periods
  add column web_recording_count bigint not null default 0,
  add column app_recording_count bigint not null default 0;

-- +goose Down
alter table usage_periods drop column app_recording_count, drop column web_recording_count;
alter table usage_daily drop column app_recording_count, drop column web_recording_count;
