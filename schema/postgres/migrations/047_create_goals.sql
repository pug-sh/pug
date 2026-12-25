-- +goose Up
-- What a project wants its visitors to do. event is a common.v1.EventFilter in protojson, and version counts the writes
-- to a goal: it is the goal's etag.
create table goals (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  display_name text not null check (char_length(display_name) between 1 and 40),
  event jsonb not null,
  version bigint not null default 1,
  create_time timestamptz not null default now(),
  update_time timestamptz not null default now(),
  constraint goals_project_name unique (project_id, display_name)
);

create trigger update_timestamp before
update on goals for each row execute procedure moddatetime(update_time);

-- +goose Down
drop table goals;
