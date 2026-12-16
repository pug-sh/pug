-- +goose Up
-- The query of the chart a person wrote the note on, as shared.insights.v1.InsightQuerySpec in protojson. Null on a
-- burst note and on a note written off any chart.
alter table annotations add column chart_query jsonb;

-- +goose Down
alter table annotations drop column chart_query;
