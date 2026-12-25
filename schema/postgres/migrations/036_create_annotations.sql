-- +goose Up
create table annotations (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  start_time timestamptz not null,
  end_time timestamptz,
  text text not null check (char_length(text) between 1 and 500),
  origin varchar(30) not null check (origin in ('ORIGIN_PERSON', 'ORIGIN_BURST')),
  author_id char(20) references customers (id) on delete set null,
  burst jsonb,
  setup_key text,
  new_since_time timestamptz,
  delete_time timestamptz,
  create_time timestamptz not null default now(),
  update_time timestamptz not null default now(),
  check (end_time is null or end_time between start_time and start_time + interval '24 hours'),
  check ((origin = 'ORIGIN_BURST') = (burst is not null)),
  check ((origin = 'ORIGIN_BURST') = (setup_key is not null)),
  check ((origin = 'ORIGIN_BURST') = (new_since_time is not null)),
  check (new_since_time is null or new_since_time <= start_time),
  check (origin = 'ORIGIN_PERSON' or end_time is not null),
  check (origin = 'ORIGIN_BURST' or delete_time is null),
  check (origin = 'ORIGIN_PERSON' or author_id is null)
);

create index annotations_project_start_idx on annotations (project_id, start_time, id);

create index annotations_burst_setup_idx on annotations (project_id, setup_key, end_time)
where origin = 'ORIGIN_BURST';

create trigger update_timestamp before
update on annotations for each row execute procedure moddatetime(update_time);

-- +goose Down
drop table annotations;
