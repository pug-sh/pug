-- +goose Up
-- The query of the chart a person wrote the note on, as shared.insights.v1.InsightQuerySpec in protojson. Null on a
-- burst note and on a note written off any chart.
alter table annotations add column chart_query jsonb;
-- How many times the note was written, which its etag is. A counter, not update_time: moddatetime stamps the
-- transaction's start time, so two writes in one transaction would leave one etag.
alter table annotations add column version bigint not null default 0;

-- Every update adds one, whatever the writer sets: a query that doesn't know the column, such as an older server's
-- during a rolling upgrade, still moves the etag, so a write at an etag read before it is refused.
-- +goose StatementBegin
create function annotations_bump_version() returns trigger language plpgsql as $$
begin
  new.version := old.version + 1;
  return new;
end
$$;
-- +goose StatementEnd

create trigger annotations_bump_version before update on annotations
  for each row execute function annotations_bump_version();

-- +goose Down
drop trigger annotations_bump_version on annotations;
drop function annotations_bump_version();
alter table annotations drop column version;
alter table annotations drop column chart_query;
