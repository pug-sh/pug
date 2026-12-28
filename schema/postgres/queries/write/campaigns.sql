-- name: CreateCampaign :one
insert into campaigns (id, name, notification_data, project_id, scheduled_time, status)
values (@id, @name, @notification_data, @project_id, @scheduled_time, @status)
returning *;

-- name: DeleteCampaign :exec
delete from campaigns
where id = @id and project_id = @project_id;

-- name: UpdateCampaign :one
-- Takes no edit of a campaign that a delivery has: what goes out was read before it.
-- The scheduler only picks up scheduled campaigns, so one whose delivery failed has to
-- be scheduled again when it gets another time.
update campaigns
set name = coalesce(nullif(@name::text, ''), name),
    notification_data = coalesce(nullif(@notification_data::text, '')::jsonb, notification_data),
    scheduled_time = coalesce(@scheduled_time, scheduled_time),
    status = case when status = 'in-progress' and @scheduled_time <> scheduled_time then 'scheduled' else status end
where id = @id and project_id = @project_id
  and (status <> 'in-progress' or start_time is null
    or start_time <= now() - make_interval(secs => @claim_seconds::float8))
returning *;

-- name: ClaimDueCampaign :one
-- A queued message is only a hint, so this checks the campaign itself, and that it
-- still has the time it was queued for. start_time says when a delivery took it, and
-- for claim_seconds from then no other can.
-- In-progress is saved before the first send: left scheduled, a campaign whose
-- delivery failed would be queued on every poll.
update campaigns
set status = 'in-progress', start_time = now()
where id = @id and project_id = @project_id and scheduled_time = coalesce(@scheduled_time, scheduled_time)
  and status in ('scheduled', 'in-progress') and scheduled_time <= now()
  and (start_time is null or start_time <= now() - make_interval(secs => @claim_seconds::float8))
returning *;

-- name: EndDelivery :exec
-- Saves what came of a delivery, unless another has the campaign by now or an edit
-- has scheduled it again. One that failed stays in-progress and gives up its claim,
-- for a retry or an edit.
update campaigns
set status = @status::text,
    start_time = case when @status::text = 'in-progress' then null else start_time end
where id = @id and start_time = @start_time and status = 'in-progress';

-- name: UpdateCampaignStatus :one
update campaigns
set status = @status
where id = @id
returning *;
