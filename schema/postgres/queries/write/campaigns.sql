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

-- name: StartDueCampaign :exec
-- Runs before ClaimDueCampaign and outside its transaction, so a failed delivery
-- can't undo it. Left scheduled, the campaign would be queued on every poll.
update campaigns set status = 'in-progress'
where id = @id and project_id = @project_id
  and status = 'scheduled' and scheduled_time <= now();

-- name: ClaimDueCampaign :one
-- A queued message is only a hint. Lock the current row before delivery, and
-- let duplicates skip rows another worker is delivering. A retry finds the
-- campaign still in-progress.
select * from campaigns
where id = @id and project_id = @project_id
  and status = 'in-progress' and scheduled_time <= now()
for no key update skip locked;

-- name: UpdateCampaignStatus :one
update campaigns
set status = @status
where id = @id
returning *;
