-- +goose Up
-- The links to single charts that a project's people made on Insights. insight_query, view_mode and visualization are as in
-- dashboard_tiles, and granularity and rolling_range are proto enum names. A link has either a rolling_range, whose dates
-- move along, or a range that stays.
-- share_token is the secret in its address. password_hash is the bcrypt hash of the password it asks for, null without one
-- and never empty, so that nothing takes an empty one for that.
create table insight_shares (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  share_token char(64) not null unique,
  display_name varchar(150) not null,
  insight_query jsonb not null,
  view_mode text not null,
  visualization jsonb not null default '{}'::jsonb,
  granularity text not null,
  rolling_range text,
  range_from timestamptz,
  range_to timestamptz,
  allow_date_changes boolean not null default false,
  password_hash text constraint insight_shares_password_hash_check check (password_hash <> ''),
  created_by char(20) references customers (id) on delete set null,
  create_time timestamptz not null default now(),
  update_time timestamptz not null default now(),
  constraint insight_shares_dates check (
    case when rolling_range is null then range_from is not null and range_to is not null and range_from < range_to
    else range_from is null and range_to is null end)
);
-- For the list, its limit, and a deleted project.
create index insight_shares_project_idx on insight_shares (project_id, create_time);

create trigger update_timestamp before
update on insight_shares for each row execute procedure moddatetime(update_time);

-- +goose Down
drop table insight_shares;
