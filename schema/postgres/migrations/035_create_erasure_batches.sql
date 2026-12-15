-- +goose Up
-- The erasure pass (pug cron erasure) queues the ClickHouse deletes of many erase
-- requests together, as a batch, and mails each org's admins once its requests are
-- done. See docs/architecture/erasure.md.

-- One batch of deletes: a statement per table and number, each a mutation whose
-- marker names the batch and number.
create table erasure_batches (
  id          char(20)    primary key,
  create_time timestamptz not null default now(),
  -- When the batch's last scheduled row check ran; null until then.
  checked_at  timestamptz
);

-- One row per statement per table.
create table erasure_statements (
  batch_id   char(20)    not null references erasure_batches(id) on delete cascade,
  table_name text        not null,
  -- The statement's number in its batch, the <n> in its marker.
  statement  integer     not null check (statement >= 0),
  -- ClickHouse's time right after the statement was queued, its cut: a row inserted
  -- later isn't one it deletes. Null until it is queued.
  queued_at  timestamptz,
  -- When a pass saw its mutation done; null until then.
  done_at    timestamptz,
  primary key (batch_id, table_name, statement)
);

-- One mail to an org's admins about the requests a pass completed.
create table erasure_notices (
  id          char(20)    primary key,
  org_id      char(20)    not null references orgs(id) on delete cascade,
  create_time timestamptz not null default now(),
  -- When its mail jobs were published; null until then.
  sent_at     timestamptz
);

-- An erase request's place in a batch: one statement number, or several consecutive
-- ones of its own, the same numbers on every table. done_tables are the tables it is
-- done on. Requeueing or reopening a request clears batch_id, first_statement,
-- statement_count and done_tables.
alter table compliance_requests
  add column batch_id        char(20) references erasure_batches(id) on delete set null,
  add column first_statement integer,
  add column statement_count integer,
  add column done_tables     text[]   not null default '{}',
  add column notice_id       char(20) references erasure_notices(id) on delete set null,
  -- A request in a batch has a statement number there and at least one statement: a
  -- pass would read one with none as done on every table, and complete an erasure
  -- that deleted nothing.
  add constraint compliance_requests_batch_place_check check (
    batch_id is null
    or (first_statement is not null and first_statement >= 0
        and statement_count is not null and statement_count >= 1)
  );

-- The pass reads open erase requests oldest first.
create index compliance_requests_open_erase
  on compliance_requests (requested_at, id)
  where kind = 'erase' and status in ('pending', 'processing');

-- The pass reads a batch's requests, and the ones in no batch, by batch_id.
create index compliance_requests_open_batch
  on compliance_requests (batch_id)
  where kind = 'erase' and status = 'processing';

create index compliance_requests_notice
  on compliance_requests (notice_id) where notice_id is not null;

-- +goose Down
drop index if exists compliance_requests_notice;
drop index if exists compliance_requests_open_batch;
drop index if exists compliance_requests_open_erase;
alter table compliance_requests
  drop constraint if exists compliance_requests_batch_place_check,
  drop column if exists notice_id,
  drop column if exists done_tables,
  drop column if exists statement_count,
  drop column if exists first_statement,
  drop column if exists batch_id;
drop table if exists erasure_notices;
drop table if exists erasure_statements;
drop table if exists erasure_batches;
