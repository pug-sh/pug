-- +goose Up
-- When the nightly job last began to test an idea, unless a test was stored since. So the ideas that it couldn't test have one,
-- also one whose test brought it down, and they come last the next night.
alter table ideas add column attempt_time timestamptz;

-- +goose Down
alter table ideas drop column attempt_time;
