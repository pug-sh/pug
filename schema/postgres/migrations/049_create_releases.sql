-- +goose Up
-- The sites pug looks at to notice when a new version of one goes out (docs/architecture/releases.md).
-- internal/core/releases is the one writer of both tables.
create table release_sites (
  project_id char(20) not null references projects (id) on delete cascade,
  -- Lower case, without a leading www.
  hostname varchar(253) not null,
  -- When pug last looked there for one of the project's public keys, and the last look that found one. Events can name any
  -- host, and the key is what makes a site the project's own.
  look_time timestamptz not null,
  key_found_time timestamptz,
  -- The key that look found (api_keys.id). No foreign key, since one that is gone tells the next pass to look again.
  found_key_id char(20),
  -- The last read that found files of the site's own, and the digest of their names. The read after it has to agree before
  -- they count as a version.
  read_time timestamptz,
  read_version varchar(16) not null default '',
  -- When the site last turned PugBot away, whichever project it was asked for. It is left alone for a day after that.
  turned_away_time timestamptz,
  primary key (project_id, hostname)
);

-- The versions of a project's sites and apps that pug has seen, new ones and those it found when it first looked.
create table releases (
  id char(20) primary key,
  project_id char(20) not null references projects (id) on delete cascade,
  kind varchar(10) not null constraint releases_kind_check check (kind in ('website', 'app')),
  -- A site's hostname, or an app's $platform.
  target varchar(253) not null,
  -- The digest of the names of a site's files, or an app's $appVersion.
  version varchar(32) not null,
  -- The digest of each of a site's file names. Empty for an app.
  files text[] not null default '{}',
  -- When the version before it was last seen. Null for a version that wasn't new when pug first saw it.
  after_time timestamptz,
  seen_time timestamptz not null,
  last_seen_time timestamptz not null,
  -- How many visitors had an app's version, and how many its platform had in all, over the same 24 hours. Null for a site.
  visitor_count bigint,
  platform_visitor_count bigint,
  constraint releases_time_check check (after_time <= seen_time and seen_time <= last_seen_time)
);

create index releases_target_idx on releases (project_id, kind, target, last_seen_time);

create index releases_new_idx on releases (project_id, seen_time) where after_time is not null;

-- +goose Down
drop table releases;
drop table release_sites;
