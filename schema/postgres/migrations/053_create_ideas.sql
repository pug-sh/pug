-- +goose Up
-- What a project's people think makes visitors come back or reach a goal, such as "whoever takes the tour signs up more
-- often". event is a common.v1.EventFilter, outcome a dashboard.ideas.v1.Outcome and test an IdeaTest, all in protojson.
-- A deleted idea stays: it was tried, and the more were tried for an outcome, the more it takes for the next to hold up.
-- What it said is gone, since a filter can name a person. event_key and outcome_key are hashes, by which pug knows it when
-- somebody writes it again.
-- tried_count is how many there were for this outcome when the idea was written down, itself included.
create table ideas (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  display_name text not null default '' check (char_length(display_name) <= 40),
  event jsonb,
  outcome jsonb,
  event_key bytea not null,
  outcome_key bytea not null,
  tried_count integer not null check (tried_count > 0),
  test jsonb,
  test_time timestamptz,
  created_by char(20) references customers (id) on delete set null,
  create_time timestamptz not null default now(),
  delete_time timestamptz,
  constraint ideas_once unique (project_id, outcome_key, event_key),
  constraint ideas_tested check ((test is null) = (test_time is null)),
  constraint ideas_deleted check (
    case when delete_time is null then event is not null and outcome is not null
    else event is null and outcome is null and display_name = '' end)
);
-- For the list, its limit and what an outcome is stored as, or they would go through the deleted ones too.
create index ideas_kept_idx on ideas (project_id, outcome_key) where delete_time is null;

-- +goose Down
drop table ideas;
