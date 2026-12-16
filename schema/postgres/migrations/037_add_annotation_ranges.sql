-- +goose Up
-- btree_gist lets one GiST index hold project_id beside a note's span. It is a trusted extension (Postgres 13 and
-- up), so CREATE on the database is enough to create it, which is less than migration 001's moddatetime needs.
-- Where an operator creates extensions beforehand, btree_gist goes beside moddatetime.
create extension if not exists btree_gist;

-- #290's first unnamed table check, the 24-hour cap, which Postgres named annotations_check.
alter table annotations drop constraint annotations_check;

-- A burst note keeps the 24-hour cap, which the burst pass's recount depends on. A person's range runs 1 minute to
-- 400 days, written as 9600 hours: timestamptz + '400 days' counts calendar days in the session's time zone, and
-- across a DST change would miss the API's 34,560,000 seconds by an hour. An ongoing note has no end until it ends.
--
-- span is what List overlaps its window with. A point is [start, start], since [start, start) is empty and overlaps
-- nothing. A person's range is [start, end), end exclusive. A burst note keeps [start, end], both ends being
-- visitors' arrivals. An ongoing note's span has no upper bound.
alter table annotations
  add constraint annotations_span_length check (
    end_time is null
    or (origin = 'ORIGIN_BURST'
        and end_time between start_time and start_time + interval '24 hours')
    or (origin <> 'ORIGIN_BURST'
        and end_time between start_time + interval '1 minute' and start_time + interval '9600 hours')),
  add column ongoing boolean not null default false,
  add constraint annotations_ongoing_has_no_end check (not ongoing or end_time is null),
  add column span tstzrange generated always as (
    case
      when ongoing then tstzrange(start_time, null, '[)')
      when end_time is null then tstzrange(start_time, start_time, '[]')
      when origin = 'ORIGIN_BURST' then tstzrange(start_time, end_time, '[]')
      else tstzrange(start_time, end_time, '[)')
    end
  ) stored;

create index annotations_project_span_idx on annotations using gist (project_id, span);

-- +goose Down
drop index annotations_project_span_idx;
update annotations set end_time = null where origin = 'ORIGIN_PERSON' and end_time is not null;
alter table annotations
  drop column span,
  drop constraint annotations_ongoing_has_no_end,
  drop column ongoing,
  drop constraint annotations_span_length,
  add constraint annotations_check check (end_time is null or end_time between start_time and start_time + interval '24 hours');
