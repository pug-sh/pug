-- name: CreateCustomer :one
insert into customers (id, display_name, email, password_hash, picture_uri)
values (@id, @display_name, @email, @password_hash, @picture_uri)
returning *;

-- name: MarkCustomerEmailVerified :one
update customers
set email_verified_at = now()
where id = @id
returning *;

-- name: UpdateCustomerPasswordHash :one
update customers
set password_hash = @password_hash
where id = @id
returning *;

-- name: OptCustomerOutOfAnalytics :exec
-- Changes nothing for whoever opted out before, so the time and the actor stay those of then.
update customers set analytics_opt_out_time = now(), analytics_opt_out_actor = @actor::text
where id = @id and analytics_opt_out_time is null;

-- name: OptCustomerInToAnalytics :exec
-- Changes nothing for whoever hadn't opted out.
update customers set analytics_opt_out_time = null, analytics_opt_out_actor = null, analytics_opt_in_time = now()
where id = @id and analytics_opt_out_time is not null;
