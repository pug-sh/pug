-- name: CreateCampaign :one
insert into campaigns (id, name, notification_data, project_id, scheduled_time, status)
values (@id, @name, @notification_data, @project_id, @scheduled_time, @status)
returning *;

-- name: DeleteCampaign :exec
delete from campaigns
where id = @id and project_id = @project_id;

-- name: UpdateCampaign :one
update campaigns
set name = coalesce(nullif(@name::text, ''), name),
    notification_data = coalesce(nullif(@notification_data::text, '')::jsonb, notification_data),
    scheduled_time = coalesce(@scheduled_time, scheduled_time)
where id = @id and project_id = @project_id
returning *;

-- name: ClaimDueCampaign :one
-- A queued message is only a hint. Lock the current row before delivery, and
-- let duplicates skip rows another worker is delivering. Older attempts that
-- persisted in-progress may also be retried.
select * from campaigns
where id = @id and project_id = @project_id
  and status in ('scheduled', 'in-progress') and scheduled_time <= now()
for no key update skip locked;

-- name: UpdateCampaignStatus :one
update campaigns
set status = @status
where id = @id
returning *;
