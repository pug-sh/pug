-- +goose Up
-- A name on the customer's own domain that pug runs is an endpoint too (docs/architecture/own-domain.md). Its address is the
-- name alone, as data.example.com.
alter table endpoints
  drop constraint endpoints_kind_check,
  -- Where the name's DNS record has to point, worked out once, when it was entered. '' for a proxy.
  add column target text not null default '',
  -- What that record held instead when pug last looked, or ''.
  add column found_target text not null default '',
  add constraint endpoints_kind_check check (kind in ('proxy', 'name')),
  add constraint endpoints_target_check check ((kind = 'name') = (target <> ''));

-- The project's names in endpoints, as proxies has the addresses of its proxies.
alter table projects add column names text[] not null default '{}';

-- The names that pug may have set up at Cloudflare, each once, whoever's they are. A row goes only once Cloudflare has deleted
-- the name, so it can outlive the endpoint and its project.
create table edge_names (
  name text primary key,
  -- Where its record led when pug last saw it. Every org has another target for a name, so this says whose it is.
  target text not null,
  -- When somebody deleted it. Cloudflare then has to delete it too, unless another project needs it, and deletes no name
  -- without this: a mistake in endpoints must not take down every customer's.
  drop_time timestamptz,
  -- Until then pug asks Cloudflare nothing about the name. Cloudflare takes few calls, and the last ones may still be on their
  -- way.
  next_ask_time timestamptz not null default now(),
  create_time timestamptz not null default now()
);

-- +goose Down
drop table edge_names;
alter table projects drop column names;
delete from endpoints where kind = 'name';
alter table endpoints
  drop constraint endpoints_target_check,
  drop constraint endpoints_kind_check,
  drop column found_target,
  drop column target,
  add constraint endpoints_kind_check check (kind = 'proxy');
