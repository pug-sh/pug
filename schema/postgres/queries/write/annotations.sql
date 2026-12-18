-- name: CreateAnnotation :exec
insert into annotations (id, project_id, start_time, text, origin, author_id)
values (@id, @project_id, @start_time, @text, 'ORIGIN_PERSON', @author_id::char(20));

-- name: UpdatePersonAnnotation :execrows
update annotations
set text = @text, start_time = @start_time
where project_id = @project_id and id = @id and origin = 'ORIGIN_PERSON';

-- name: DeletePersonAnnotation :execrows
delete from annotations
where project_id = @project_id and id = @id and origin = 'ORIGIN_PERSON';

-- name: DismissBurstAnnotation :execrows
update annotations
set delete_time = now()
where project_id = @project_id and id = @id and origin = 'ORIGIN_BURST' and delete_time is null;

-- name: CreateBurstAnnotation :exec
insert into annotations (id, project_id, start_time, end_time, new_since_time, text, origin, burst, setup_key)
values (@id, @project_id, @start_time, @end_time, @new_since_time, @text, 'ORIGIN_BURST', @burst, @setup_key::text);

-- name: ExtendBurstAnnotation :execrows
update annotations
set start_time = @start_time, end_time = @end_time, text = @text, burst = @burst
where project_id = @project_id and id = @id and origin = 'ORIGIN_BURST';

-- name: LockBurstSetup :exec
-- Serializes the burst notes of one setup in one project, for the rest of the
-- transaction. It takes the two-int form, whose keys never meet the bigint
-- keys the cron jobs lock, and the class 1886742321 ("pug1") is used for
-- nothing else.
select pg_advisory_xact_lock(1886742321, hashtext(@project_id::text || ':' || @setup_key::text));
