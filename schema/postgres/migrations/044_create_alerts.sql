-- +goose Up
-- Whether a person gets a project's alert emails. A row is a choice someone made: without one, admins and members get
-- them and viewers don't (ListAlertRecipients). internal/core/alerts is the one writer of both tables.
create table alert_subscriptions (
  customer_id char(20) not null references customers (id) on delete cascade,
  project_id char(20) not null references projects (id) on delete cascade,
  subscribed boolean not null,
  create_time timestamptz not null default now(),
  update_time timestamptz not null default now(),
  primary key (customer_id, project_id)
);

create index alert_subscriptions_project_idx on alert_subscriptions (project_id);

create trigger update_timestamp before
update on alert_subscriptions for each row execute procedure moddatetime(update_time);

-- One person's email about one note, kept once it is sent so that nobody gets it twice. id is the provider's
-- idempotency key too. unsubscribe_token is stored whole, since every try must send the same link, and all it can do
-- is turn off one person's alerts for one project. error is why the last try failed, or why the email was canceled.
create table alert_emails (
  id char(20) primary key,
  annotation_id char(20) not null references annotations (id) on delete cascade,
  customer_id char(20) not null references customers (id) on delete cascade,
  unsubscribe_token text not null unique,
  state varchar(16) not null check (state in ('pending', 'sent', 'failed', 'canceled')),
  attempt_count int not null default 0,
  next_attempt_time timestamptz not null,
  error text,
  create_time timestamptz not null,
  sent_time timestamptz,
  unique (annotation_id, customer_id),
  check ((state = 'sent') = (sent_time is not null))
);

create index alert_emails_customer_idx on alert_emails (customer_id);

create index alert_emails_due_idx on alert_emails (next_attempt_time) where state = 'pending';

-- +goose Down
drop table alert_emails;
drop table alert_subscriptions;
