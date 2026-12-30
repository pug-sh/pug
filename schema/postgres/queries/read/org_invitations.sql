-- name: GetOrgInvitationsByOrgID :many
select * from org_invitations
where org_id = @org_id
order by create_time desc;

-- name: GetOrgInvitationEmailContextByID :one
select
  oi.id,
  oi.email,
  oi.org_id,
  oi.status,
  oi.expires_at,
  o.display_name as org_display_name,
  coalesce(c.display_name, '') as inviter_display_name,
  coalesce(c.email, '') as inviter_email,
  (c.email_verified_at is not null)::boolean as inviter_email_verified
from org_invitations oi
join orgs o on o.id = oi.org_id
left join customers c on c.id = oi.inviter_id
where oi.id = @id;
