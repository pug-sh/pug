-- +goose Up
-- Where a project's events come in besides pug's own address (docs/architecture/own-domain.md). There is one kind so far: a
-- proxy on the customer's own site.
create table endpoints (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  kind text not null check (kind = 'proxy'),
  -- Host and path, as www.example.com/data. The path keeps its capitals.
  address text not null check (char_length(address) between 1 and 400),
  -- The kind of proxy and its version as last seen, as cloudflare/1, or ''.
  proxy text not null default '',
  -- What pug's own calls to it found: the last problem, or '' after a right answer, since when they fail and how many did in
  -- a row, the last right answer and the last call.
  problem text not null default '',
  problem_time timestamptz,
  problem_count integer not null default 0,
  answer_time timestamptz,
  check_time timestamptz,
  -- The last event that came through it, to the minute.
  event_time timestamptz,
  created_by char(20) references customers (id) on delete set null,
  create_time timestamptz not null default now(),
  constraint endpoints_project_address unique (project_id, kind, address)
);

-- The addresses of the project's proxies in endpoints. Every call of an SDK has the project's row at hand, so pug knows
-- without asking whether to believe what a proxy says about the visitor.
alter table projects add column proxies text[] not null default '{}';

-- +goose Down
alter table projects drop column proxies;
drop table endpoints;
