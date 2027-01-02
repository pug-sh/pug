-- +goose Up
-- A project's tries to get more people to do what an idea says. The one that runs for an outcome has no end_time. state is a
-- dashboard.ideas.v1.Try in protojson, without its id and its times, as the last night left it. ending_nights is on how many
-- nights in a row pug has said by now what ends a try after two weeks. look_time is when pug last began to look at it, which the
-- nightly job does once a day. No try ends before it began: a press has its time from before pug reads who came, so the later of
-- two can be stored first, and a deletion goes by the clock of the database.
create table idea_tries (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  idea_id char(20) not null references ideas (id) on delete cascade,
  outcome_key bytea not null,
  state jsonb not null,
  ending_nights int not null default 0,
  start_time timestamptz not null,
  look_time timestamptz not null,
  end_time timestamptz
);
create unique index idea_tries_one_runs on idea_tries (project_id, outcome_key) where end_time is null;
create index idea_tries_project_idx on idea_tries (project_id);
create index idea_tries_idea_idx on idea_tries (idea_id);

-- Deleting an idea ends its try. A trigger does it, since a server from before this migration deletes ideas too, as during a
-- rollout or after a rollback, and knows of no tries.
-- +goose StatementBegin
create function ideas_end_try() returns trigger language plpgsql as $$
begin
  update idea_tries set end_time = greatest(now(), start_time) where idea_id = new.id and end_time is null;
  return null;
end
$$;
-- +goose StatementEnd

create trigger ideas_end_try after update of delete_time on ideas
  for each row when (old.delete_time is null and new.delete_time is not null) execute function ideas_end_try();

-- +goose Down
drop trigger ideas_end_try on ideas;
drop function ideas_end_try();
drop table idea_tries;
