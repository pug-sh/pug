-- +goose Up
-- A project has a recordings cap only once its admin sets one. Every project had one
-- until now, 5,000 unless changed, which would hold back an org whose own number is
-- larger. recording_capped says whether recording_monthly_cap applies. The cap itself
-- isn't null when there is none: a server of the release before reads it as a number,
-- and would fail to read the project.
alter table projects add column recording_capped boolean not null default false;

-- A cap that somebody chose stays.
update projects set recording_capped = true where recording_monthly_cap <> 5000;

-- +goose Down
alter table projects drop column recording_capped;
