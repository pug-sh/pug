-- +goose Up
-- Two more kinds of note pug writes: one for a traffic source that brought far more visitors than usual, and one
-- for a project whose visitors fell far below usual. Burst notes keep their own columns; 036's checks tie burst,
-- setup_key and new_since_time to ORIGIN_BURST alone, so the new origins have none of them. 036's check that every
-- note but a person's has an end covers the new ones, and so does 038's 400-day trigger, which applies to every
-- origin but bursts. A new origin's span falls in span's last branch, [start, end), as a person's range does.
alter table annotations drop constraint annotations_origin_check;
alter table annotations add constraint annotations_origin_check check (origin in
  ('ORIGIN_PERSON', 'ORIGIN_BURST', 'ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP'));

-- details is the origin's details message in protojson. group_key is what one source's notes have in common:
-- referrer:<domain> for a traffic source and project for a gap. It is not unique, since a source can surge again
-- next month, and that is a new note.
alter table annotations
  add column details jsonb,
  add column group_key text,
  add constraint annotations_details_kind check
    ((origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP')) = (details is not null)),
  add constraint annotations_group_key_kind check
    ((origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP')) = (group_key is not null));

-- 036's unnamed "origin = 'ORIGIN_BURST' or delete_time is null", by the name Postgres gave it. Every note pug
-- writes is dismissed by soft delete, so that a later pass finds it and doesn't write it again; a person's note is
-- deleted outright.
alter table annotations drop constraint annotations_check6;
alter table annotations add constraint annotations_delete_time_kind
  check (origin <> 'ORIGIN_PERSON' or delete_time is null);

-- The pass looks up a source's latest note by its key.
create index annotations_group_idx on annotations (project_id, origin, group_key, end_time)
  where group_key is not null;

-- +goose Down
-- Lossy: the new origins' notes go, since 036's checks have no room for them.
delete from annotations where origin in ('ORIGIN_TRAFFIC_SOURCE', 'ORIGIN_TRAFFIC_GAP');
drop index annotations_group_idx;
alter table annotations
  drop constraint annotations_delete_time_kind,
  drop constraint annotations_group_key_kind,
  drop constraint annotations_details_kind,
  drop column group_key,
  drop column details,
  add constraint annotations_check6 check (origin = 'ORIGIN_BURST' or delete_time is null);
alter table annotations drop constraint annotations_origin_check;
alter table annotations add constraint annotations_origin_check check (origin in ('ORIGIN_PERSON', 'ORIGIN_BURST'));
