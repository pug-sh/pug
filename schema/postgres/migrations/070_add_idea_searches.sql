-- +goose Up
-- pug looks for ideas by itself too: once a week it tries what many people did, for coming back and for each goal. What it tried is
-- a row of ideas like any other, tested in the same way, but not one of the project's own ideas. So it has a delete_time, as one that
-- somebody deleted, and what reads the project's ideas leaves out both. There are three kinds of rows:
--   The project's own has no delete_time, and its event and outcome.
--   One that pug tried has a delete_time, and its event and outcome. search_time is when a search last tried it. found says that it
--     never was the project's own: it has had its delete_time from the start. Postgres works that out, since an older server that
--     takes one over doesn't know of it. One that was the project's own, and that somebody deleted, still counts as tried for the
--     project's next ideas.
--   A deleted one has a delete_time, and only the keys of its event and outcome.
alter table ideas
  add column found boolean not null generated always as (coalesce(delete_time = create_time and event is not null, false)) stored,
  add column search_time timestamptz,
  drop constraint ideas_deleted,
  add constraint ideas_deleted check (
    case when delete_time is null then event is not null and outcome is not null
    else (event is null) = (outcome is null) and display_name = '' end);
-- For the list of what a search tried, or it would go through the deleted ones too.
create index ideas_tried_idx on ideas (project_id, outcome_key) where delete_time is not null and event is not null;

-- The last search of a project for an outcome, which has the key that ideas about it have. result is a dashboard.ideas.v1.Search in
-- protojson, without its outcome and what it tried. Both are null until a search has worked. step_keys are the keys of the events
-- that most of those who reached the outcome had done before. attempt_time is as in ideas.
create table idea_searches (
  project_id char(20) not null references projects (id) on delete cascade,
  outcome_key bytea not null,
  result jsonb,
  step_keys bytea[] not null default '{}',
  search_time timestamptz,
  attempt_time timestamptz,
  primary key (project_id, outcome_key),
  constraint idea_searches_done check ((result is null) = (search_time is null))
);

-- +goose Down
drop table idea_searches;
-- What pug found is no idea that somebody wrote down, and what somebody deleted had nothing but its keys.
delete from ideas where found;
update ideas set event = null, outcome = null where delete_time is not null;
drop index ideas_tried_idx;
alter table ideas
  drop constraint ideas_deleted,
  add constraint ideas_deleted check (
    case when delete_time is null then event is not null and outcome is not null
    else event is null and outcome is null and display_name = '' end),
  drop column search_time,
  drop column found;
