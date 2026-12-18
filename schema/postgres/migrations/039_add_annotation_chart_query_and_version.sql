-- +goose Up
-- The query of the chart a person wrote the note on, as shared.insights.v1.InsightQuerySpec in protojson. Null on a
-- burst note and on a note written off any chart.
alter table annotations add column chart_query jsonb;
-- How many times the note was written, which its etag is. Every query that updates a note adds one. A counter, not
-- update_time: moddatetime stamps the transaction's start time, so two writes in one transaction would leave one etag.
alter table annotations add column version bigint not null default 0;

-- +goose Down
alter table annotations drop column version;
alter table annotations drop column chart_query;
