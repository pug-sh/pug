-- +goose Up
-- When a third of the people on its platform first had an app's version (docs/architecture/releases.md, "The versions that
-- get a note"). Null for one that hasn't got that far, and for a website's.
alter table releases add column adopted_time timestamptz;

-- An app's version went out after the pass before the one that found it, and passes are 15 minutes apart. Until now after_time
-- was when any version was last out on that platform, which can be days back where few people use the app. The 15 minutes are
-- an estimate: a version found after the job had paused can have gone out earlier, and nothing stored says when it paused.
--
-- A note that pug wrote about a version begins and ends where that does, so it moves too, and first, while both still agree.
-- One that an operator put in may say another time, and stays.
update annotations n set start_time = r.seen_time - interval '15 minutes'
from releases r
where n.origin = 'ORIGIN_RELEASE' and n.project_id = r.project_id and n.group_key = 'app:' || r.version and r.kind = 'app'
  and n.start_time = r.after_time and n.end_time = r.seen_time and r.after_time < r.seen_time - interval '15 minutes';

update releases set after_time = seen_time - interval '15 minutes'
where kind = 'app' and after_time < seen_time - interval '15 minutes';

-- +goose Down
alter table releases drop column adopted_time;
