-- +goose Up
-- What a note shows besides its text: one emoji, which the dashboard draws as Twemoji 17 ('' for the
-- category's default), a category (a dashboard.annotations.v1.Category name), and a link (https only).
alter table annotations
  add column emoji text not null default '' check (octet_length(emoji) <= 64),
  add column category varchar(40) not null default 'CATEGORY_UNSPECIFIED' check (category in (
    'CATEGORY_UNSPECIFIED', 'CATEGORY_RELEASE', 'CATEGORY_CAMPAIGN', 'CATEGORY_INCIDENT',
    'CATEGORY_EXPERIMENT', 'CATEGORY_TRAFFIC', 'CATEGORY_DATA', 'CATEGORY_AUDIENCE', 'CATEGORY_OTHER')),
  add column uri text not null default '' check (uri = '' or (uri like 'https://%' and char_length(uri) <= 2048));

-- Burst notes written before this migration get what the burst pass now writes: Traffic, U+1F916.
update annotations set category = 'CATEGORY_TRAFFIC', emoji = chr(129302) where origin = 'ORIGIN_BURST';

-- +goose Down
alter table annotations drop column emoji, drop column category, drop column uri;
