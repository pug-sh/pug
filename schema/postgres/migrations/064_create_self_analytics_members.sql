-- +goose Up
-- Each member's role as pug last looked at it, for the next look to compare with, since nothing else says that a role changed
-- (docs/architecture/self-analytics.md). internal/core/selfanalytics is the one writer. The columns are those of org_members.
create table self_analytics_members (
  project_id char(20) not null references projects (id) on delete cascade,
  org_id char(20) not null,
  customer_id char(20) not null,
  role varchar(30) not null,
  primary key (org_id, customer_id, project_id),
  -- Whoever leaves and comes back is a new member.
  foreign key (org_id, customer_id) references org_members (org_id, customer_id) on delete cascade
);

-- +goose Down
drop table self_analytics_members;
