-- +goose Up
-- Two more kinds of note pug writes: a milestone of the project's own, such as its best day yet, and a page that was
-- new and drew many visitors soon after. Both keep their details and group key as 041's origins do. Each check below
-- lists every origin it covers, so a migration after this one that adds another lists these too.
alter table annotations drop constraint annotations_origin_check;
alter table annotations add constraint annotations_origin_check check (origin in
  ('ORIGIN_PERSON', 'ORIGIN_BURST', 'ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP', 'ORIGIN_MILESTONE',
   'ORIGIN_PAGE_LAUNCH'));

-- group_key is best-day or first-ai for a milestone, and page: and a digest of the path for a page launch.
alter table annotations
  drop constraint annotations_details_kind,
  drop constraint annotations_group_key_kind,
  add constraint annotations_details_kind check
    ((origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP', 'ORIGIN_MILESTONE', 'ORIGIN_PAGE_LAUNCH'))
      = (details is not null)),
  add constraint annotations_group_key_kind check
    ((origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP', 'ORIGIN_MILESTONE', 'ORIGIN_PAGE_LAUNCH'))
      = (group_key is not null));

-- +goose Down
-- Lossy: the new origins' notes go, since 041's checks have no room for them.
delete from annotations where origin in ('ORIGIN_MILESTONE', 'ORIGIN_PAGE_LAUNCH');
alter table annotations
  drop constraint annotations_details_kind,
  drop constraint annotations_group_key_kind,
  add constraint annotations_details_kind check
    ((origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP')) = (details is not null)),
  add constraint annotations_group_key_kind check
    ((origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP')) = (group_key is not null));
alter table annotations drop constraint annotations_origin_check;
alter table annotations add constraint annotations_origin_check check (origin in
  ('ORIGIN_PERSON', 'ORIGIN_BURST', 'ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP'));
