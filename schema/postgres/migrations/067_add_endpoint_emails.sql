-- +goose Up
-- What people last heard from pug about an endpoint, by email or in Settings ('' for nothing yet), whether some of them may
-- not have heard it yet, and when they last heard that it had stopped.
alter table endpoints
  add column told text not null default '' check (told in ('', 'works', 'stopped')),
  add column telling boolean not null default false,
  add column stop_told_time timestamptz;

-- Nobody waits any more to hear that these work.
update endpoints set told = 'works' where answer_time is not null or event_time is not null;

-- +goose Down
alter table endpoints drop column told, drop column telling, drop column stop_told_time;
