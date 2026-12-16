-- name: CreateAnnotation :exec
insert into annotations (id, project_id, start_time, text, origin, author_id, emoji, category, uri)
values (@id, @project_id, @start_time, @text, 'ORIGIN_PERSON', @author_id::char(20), @emoji, @category, @uri);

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
insert into annotations (id, project_id, start_time, end_time, new_since_time, text, origin, burst, setup_key, emoji, category)
values (@id, @project_id, @start_time, @end_time, @new_since_time, @text, 'ORIGIN_BURST', @burst, @setup_key::text, @emoji, @category);

-- name: ExtendBurstAnnotation :execrows
update annotations
set start_time = @start_time, end_time = @end_time, text = @text, burst = @burst
where project_id = @project_id and id = @id and origin = 'ORIGIN_BURST';
