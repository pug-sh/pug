-- +goose Up
-- When a third of the people on its platform first had an app's version (docs/architecture/releases.md, "The versions that
-- get a note"). Null for one that hasn't got that far, and for a website's.
alter table releases add column adopted_time timestamptz;

-- An app's version went out after the pass before the one that found it, and passes are 15 minutes apart. Until now after_time
-- was when any version was last out on that platform, which can be days back where few people use the app. The version's note
-- begins then too.
update releases set after_time = seen_time - interval '15 minutes'
where kind = 'app' and after_time < seen_time - interval '15 minutes';

update annotations set start_time = end_time - interval '15 minutes'
where origin = 'ORIGIN_RELEASE' and group_key like 'app:%' and start_time < end_time - interval '15 minutes';

-- +goose Down
alter table releases drop column adopted_time;
