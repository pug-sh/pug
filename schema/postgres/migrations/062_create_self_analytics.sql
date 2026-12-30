-- +goose Up
-- What pug has told one of its own projects about its customers (docs/architecture/self-analytics.md).
-- internal/core/selfanalytics is the one writer of both tables.
create table self_analytics_events (
  -- The project that gets the events. Once the setting names another one, that one is told everything from the start.
  project_id char(20) not null references projects (id) on delete cascade,
  kind text not null,
  -- What the event is about, such as the customer who signed up. With kind it makes the event's id.
  key text not null,
  -- Who it is told of. Their events go when their account does, those still waiting included.
  customer_id char(20) not null references customers (id) on delete cascade,
  -- The event as it goes out, so that every try sends the same one. Emptied once the queue has it: the row that stays is the
  -- mark that the project was told.
  event jsonb,
  create_time timestamptz not null default now(),
  sent_time timestamptz,
  primary key (project_id, kind, key),
  constraint self_analytics_events_sent_check check ((event is null) = (sent_time is not null))
);

create index self_analytics_events_unsent_idx on self_analytics_events (project_id, create_time, kind, key) where sent_time is null;

-- Each subscription as pug last looked at it, for the next look to compare with. The columns are those of
-- billing_subscriptions.
create table self_analytics_subscriptions (
  project_id char(20) not null references projects (id) on delete cascade,
  subscription_id char(20) not null references billing_subscriptions (id) on delete cascade,
  status text not null,
  plan_slug varchar(50) not null,
  current_period_start timestamptz,
  primary key (project_id, subscription_id)
);

-- +goose Down
drop table self_analytics_subscriptions;
drop table self_analytics_events;
