-- name: CreateAnnotation :exec
insert into annotations (id, project_id, start_time, end_time, ongoing, text, origin, author_id, emoji, category, uri)
values (@id, @project_id, @start_time, @end_time, @ongoing, @text, 'ORIGIN_PERSON', @author_id::char(20), @emoji, @category, @uri);

-- name: UpdatePersonAnnotation :execrows
-- Replaces the fields whose set_ flag is true and keeps the rest (AIP-134).
update annotations
set text = case when @set_text::boolean then @text::text else text end,
  start_time = case when @set_start_time::boolean then @start_time::timestamptz else start_time end,
  emoji = case when @set_emoji::boolean then @emoji::text else emoji end,
  category = case when @set_category::boolean then @category::text else category end,
  uri = case when @set_uri::boolean then @uri::text else uri end,
  end_time = case when @set_end_time::boolean then @end_time::timestamptz else end_time end,
  ongoing = case when @set_ongoing::boolean then @ongoing::boolean else ongoing end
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

-- name: LockBurstSetup :exec
-- Serializes the burst notes of one setup in one project, for the rest of the
-- transaction. It takes the two-int form, whose keys never meet the bigint
-- keys the cron jobs lock, and the class 1886742321 ("pug1") is used for
-- nothing else.
select pg_advisory_xact_lock(1886742321, hashtext(@project_id::text || ':' || @setup_key::text));
