-- name: CreateCampaign :one
insert into campaigns (id, name, notification_data, project_id, scheduled_time, status)
values (@id, @name, @notification_data, @project_id, @scheduled_time, @status)
returning *;

-- name: DeleteCampaign :exec
delete from campaigns
where id = @id and project_id = @project_id;

-- name: UpdateCampaign :one
-- The scheduler only picks up scheduled campaigns, so postponing one whose
-- delivery failed has to schedule it again.
update campaigns
set name = coalesce(nullif(@name::text, ''), name),
    notification_data = coalesce(nullif(@notification_data::text, '')::jsonb, notification_data),
    scheduled_time = coalesce(@scheduled_time, scheduled_time),
    status = case when status = 'in-progress' and @scheduled_time > now() then 'scheduled' else status end
where id = @id and project_id = @project_id
returning *;

-- name: ClaimDueCampaign :one
-- A queued message is only a hint, so this checks the campaign itself. start_time
-- says when a delivery took it. For 30 seconds, longer than a delivery may run, no
-- other can. In-progress is saved before the first send: left scheduled, a campaign
-- whose delivery failed would be queued on every poll.
update campaigns
set status = 'in-progress', start_time = now()
where id = @id and project_id = @project_id
  and status in ('scheduled', 'in-progress') and scheduled_time <= now()
  and (start_time is null or start_time <= now() - interval '30 seconds')
returning *;

-- name: IsCampaignDue :one
-- True for a campaign that ClaimDueCampaign refused only because a delivery has it.
select exists (
  select 1 from campaigns
  where id = @id and project_id = @project_id
    and status in ('scheduled', 'in-progress') and scheduled_time <= now()
)::boolean as due;

-- name: ReleaseCampaign :exec
-- Ends the claim of a delivery that failed, so that a retry can take the campaign.
update campaigns set start_time = null
where id = @id and start_time = @start_time;

-- name: UpdateCampaignStatus :one
update campaigns
set status = @status
where id = @id
returning *;
