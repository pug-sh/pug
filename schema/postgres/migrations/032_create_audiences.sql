-- +goose Up
create table audiences (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  name varchar(150) not null check (name <> ''),
  rule_set jsonb not null,
  revision integer not null default 1 check (revision > 0),
  create_time timestamptz not null default now(),
  update_time timestamptz not null default now()
);

create index audiences_project_id_id_idx on audiences (project_id, id);

create trigger update_timestamp before
update on audiences for each row execute procedure moddatetime(update_time);

-- +goose Down
drop table audiences;
