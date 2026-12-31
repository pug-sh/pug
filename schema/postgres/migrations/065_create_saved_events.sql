-- +goose Up
-- One name for several events that mean the same. events is an array of common.v1.EventFilter in protojson, and version
-- counts the writes to a row: it is the saved event's etag. A deleted one stays without its events, so that whatever still
-- uses it can be told its name (docs/architecture/saved-events.md).
create table saved_events (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  display_name text not null check (char_length(display_name) between 1 and 40),
  events jsonb not null,
  version bigint not null default 1,
  create_time timestamptz not null default now(),
  update_time timestamptz not null default now(),
  delete_time timestamptz
);

create index saved_events_project_idx on saved_events (project_id);
create unique index saved_events_project_name on saved_events (project_id, lower(display_name)) where delete_time is null;

create trigger update_timestamp before
update on saved_events for each row execute procedure moddatetime(update_time);

-- +goose Down
drop table saved_events;
