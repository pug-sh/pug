-- +goose Up
-- One choice for each kind of alert email. subscribed stays the traffic gap emails', which is all that a release before
-- this one reads it as. Null is no choice, so the role's default holds.
alter table alert_subscriptions alter column subscribed drop not null;
alter table alert_subscriptions add column traffic_source_subscribed boolean;

-- Someone who turned alerts off was told they would get no more, so a new kind starts off for them.
update alert_subscriptions set traffic_source_subscribed = false where not subscribed;

-- What the note said when its email was queued: a later pass changes the note, and every try must send the same email.
-- Null for an email queued before this column, which reads the note.
alter table alert_emails add column details jsonb;

-- +goose Down
-- A release before this one would send these as traffic gap emails.
update alert_emails e set state = 'canceled', error = 'rolled back to a release without this kind'
from annotations a
where a.id = e.annotation_id and a.origin <> 'ORIGIN_TRAFFIC_GAP' and e.state = 'pending';
alter table alert_emails drop column details;
delete from alert_subscriptions where subscribed is null;
alter table alert_subscriptions drop column traffic_source_subscribed;
alter table alert_subscriptions alter column subscribed set not null;
