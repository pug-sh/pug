-- +goose Up
-- What a project's people think makes visitors come back or reach a goal, such as "whoever takes the tour signs up more
-- often". event is a common.v1.EventFilter, outcome a dashboard.ideas.v1.Outcome and test an IdeaTest, all in protojson.
-- A deleted idea stays: it was tried, and the more were tried for an outcome, the more it takes for the next to hold up.
-- tried_count is how many there were for this outcome when the idea was written down, itself included.
create table ideas (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  display_name text not null default '' check (char_length(display_name) <= 40),
  event jsonb not null,
  outcome jsonb not null,
  tried_count integer not null check (tried_count > 0),
  test jsonb,
  test_time timestamptz,
  created_by char(20) references customers (id) on delete set null,
  create_time timestamptz not null default now(),
  delete_time timestamptz,
  constraint ideas_tested check ((test is null) = (test_time is null))
);

create index ideas_project on ideas (project_id);

-- +goose Down
drop table ideas;
