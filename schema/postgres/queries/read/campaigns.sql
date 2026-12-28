-- name: GetCampaignByID :one
select * from campaigns where id = @id;

-- name: GetCampaignByIDAndProjectID :one
select * from campaigns where id = @id and project_id = @project_id;

-- name: GetCampaignsByProjectID :many
select * from campaigns where project_id = @project_id;

-- name: GetScheduledCampaigns :many
select * from campaigns where scheduled_time <= now() and status = 'scheduled';

-- name: IsCampaignDue :one
-- True for a campaign that ClaimDueCampaign refused only because a delivery has it.
select exists (
  select 1 from campaigns
  where id = @id and project_id = @project_id and scheduled_time = coalesce(@scheduled_time, scheduled_time)
    and status in ('scheduled', 'in-progress') and scheduled_time <= now()
)::boolean as due;
