-- +goose Up
-- A project's tries to get more people to do what an idea says. The one that runs for an outcome has no end_time. state is a
-- dashboard.ideas.v1.Try in protojson, without its times, as the last night left it. look_time is when pug last began to look at
-- it, which the nightly job does once a day.
create table idea_tries (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  idea_id char(20) not null references ideas (id) on delete cascade,
  outcome_key bytea not null,
  state jsonb not null,
  start_time timestamptz not null,
  look_time timestamptz not null,
  end_time timestamptz
);
create unique index idea_tries_one_runs on idea_tries (project_id, outcome_key) where end_time is null;
create index idea_tries_project_idx on idea_tries (project_id);
create index idea_tries_idea_idx on idea_tries (idea_id);

-- +goose Down
drop table idea_tries;
