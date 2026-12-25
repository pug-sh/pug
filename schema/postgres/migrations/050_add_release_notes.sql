-- +goose Up
-- One more kind of note pug writes: a new version of one of the project's websites or apps went out. It keeps its
-- details and group key as 041's origins do. Each check below lists every origin it covers, so a migration after this
-- one that adds another lists these too.
alter table annotations drop constraint annotations_origin_check;
alter table annotations add constraint annotations_origin_check check (origin in
  ('ORIGIN_PERSON', 'ORIGIN_BURST', 'ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP', 'ORIGIN_MILESTONE',
   'ORIGIN_PAGE_LAUNCH', 'ORIGIN_COOKIELESS_SHIFT', 'ORIGIN_RELEASE'));

-- group_key is website:<hostname>:<date> for the versions of a website on one day, and app:<version> for an app's.
alter table annotations
  drop constraint annotations_details_kind,
  drop constraint annotations_group_key_kind,
  add constraint annotations_details_kind check
    ((origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP', 'ORIGIN_MILESTONE', 'ORIGIN_PAGE_LAUNCH',
      'ORIGIN_COOKIELESS_SHIFT', 'ORIGIN_RELEASE')) = (details is not null)),
  add constraint annotations_group_key_kind check
    ((origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP', 'ORIGIN_MILESTONE', 'ORIGIN_PAGE_LAUNCH',
      'ORIGIN_COOKIELESS_SHIFT', 'ORIGIN_RELEASE')) = (group_key is not null));

-- +goose Down
-- Lossy: the new origin's notes go, since 043's checks have no room for them.
delete from annotations where origin = 'ORIGIN_RELEASE';
alter table annotations
  drop constraint annotations_details_kind,
  drop constraint annotations_group_key_kind,
  add constraint annotations_details_kind check
    ((origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP', 'ORIGIN_MILESTONE', 'ORIGIN_PAGE_LAUNCH',
      'ORIGIN_COOKIELESS_SHIFT')) = (details is not null)),
  add constraint annotations_group_key_kind check
    ((origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP', 'ORIGIN_MILESTONE', 'ORIGIN_PAGE_LAUNCH',
      'ORIGIN_COOKIELESS_SHIFT')) = (group_key is not null));
alter table annotations drop constraint annotations_origin_check;
alter table annotations add constraint annotations_origin_check check (origin in
  ('ORIGIN_PERSON', 'ORIGIN_BURST', 'ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP', 'ORIGIN_MILESTONE',
   'ORIGIN_PAGE_LAUNCH', 'ORIGIN_COOKIELESS_SHIFT'));
