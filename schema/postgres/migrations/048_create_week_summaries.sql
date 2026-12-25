-- +goose Up
-- How a project's week went, worked out once on the Monday after, for the email about it. week is that week's Monday by
-- the project's clock, so a project that changes its zone gets no second one. A quiet week has a row too, and no email.
-- details is a shared.findings.v1.WeekSummary as JSON. It doesn't change while an email about it can still be sent, so
-- every try says the same. It copies notes, which people may delete, so it leaves out who wrote them and is emptied after
-- a week. internal/core/weeksummary is the one writer.
create table week_summaries (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  week date not null,
  quiet boolean not null,
  details jsonb not null,
  create_time timestamptz not null,
  unique (project_id, week)
);

-- An alert email is about a note or a week.
alter table alert_emails alter column annotation_id drop not null;
alter table alert_emails add column week_summary_id char(20) references week_summaries (id) on delete cascade;
alter table alert_emails add constraint alert_emails_one_subject check (num_nonnulls(annotation_id, week_summary_id) = 1);
alter table alert_emails add constraint alert_emails_week_customer unique (week_summary_id, customer_id);

-- Null is no choice, and without one nobody gets this kind, whatever their role.
alter table alert_subscriptions add column week_summary_subscribed boolean;

-- +goose Down
alter table alert_subscriptions drop column week_summary_subscribed;
delete from alert_emails where week_summary_id is not null;
alter table alert_emails drop column week_summary_id;
alter table alert_emails alter column annotation_id set not null;
drop table week_summaries;
