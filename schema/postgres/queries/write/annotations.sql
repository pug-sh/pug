-- name: CreateAnnotation :exec
insert into annotations (id, project_id, start_time, end_time, ongoing, text, origin, author_id, emoji, category, uri, chart_query, client_host, uri_set_by_client)
values (@id, @project_id, @start_time, @end_time, @ongoing, @text, 'ORIGIN_PERSON', @author_id::char(20), @emoji, @category, @uri, @chart_query, @client_host, @uri_set_by_client);

-- name: UpdatePersonAnnotation :execrows
-- Replaces the fields whose set_ flag is true and keeps the rest (AIP-134), when check_etag is false or the note is
-- still at version.
-- uri_set_by_client follows the link: saving the same one again keeps the mark.
-- The chart_query parameter has no cast: ::jsonb would type it by the global jsonb override, as a map, where the
-- column's own override passes the protojson bytes.
update annotations
set text = case when @set_text::boolean then @text::text else text end,
  start_time = case when @set_start_time::boolean then @start_time::timestamptz else start_time end,
  emoji = case when @set_emoji::boolean then @emoji::text else emoji end,
  category = case when @set_category::boolean then @category::text else category end,
  uri = case when @set_uri::boolean then @uri::text else uri end,
  uri_set_by_client = case when @set_uri::boolean and @uri::text <> uri then @uri_set_by_client::boolean else uri_set_by_client end,
  end_time = case when @set_end_time::boolean then @end_time::timestamptz else end_time end,
  ongoing = case when @set_ongoing::boolean then @ongoing::boolean else ongoing end,
  chart_query = case when @set_chart_query::boolean then @chart_query else chart_query end
where project_id = @project_id and id = @id and origin = 'ORIGIN_PERSON'
  and (not @check_etag::boolean or version = @version);

-- name: DeletePersonAnnotation :execrows
delete from annotations
where project_id = @project_id and id = @id and origin = 'ORIGIN_PERSON'
  and (not @check_etag::boolean or version = @version);

-- name: DismissPugAnnotation :execrows
-- Soft-deletes a note pug wrote, of one of origins, so that later passes find it and don't write it again. A note of
-- an origin the server doesn't know stays as it is, as List leaves it out.
update annotations
set delete_time = now()
where project_id = @project_id and id = @id and origin = any(@origins::text[]) and delete_time is null
  and (not @check_etag::boolean or version = @version);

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

-- name: LockAnnotationWrites :exec
-- Waits for the note writes under way to commit, and holds new ones back until the transaction ends, so a clear
-- that follows sees every note committed before the transaction does. Reads go on. The mode conflicts with the
-- row exclusive lock an insert, update or delete takes, and with itself, so two holders that then write can't
-- deadlock each other.
lock table annotations in share row exclusive mode;

-- name: ClearAnnotationChartQueriesNaming :execrows
-- Clears the chart query of a project's notes that hold one of ids as a whole string value at any depth, such as a
-- filter on a person's distinct id, for erasure. The notes themselves stay.
update annotations
set chart_query = null
where project_id = @project_id and chart_query is not null
  and exists (
    select 1 from jsonb_path_query(chart_query, 'strict $.**') v
    where jsonb_typeof(v) = 'string' and v #>> '{}' = any(@ids::text[]));

-- name: LockPugNote :exec
-- Serializes the notes pug writes of one origin and key in one project, for the rest of the transaction. It takes
-- the two-int form, as LockBurstSetup does, under the class 1886742322 ("pug2"), which is used for nothing else.
select pg_advisory_xact_lock(1886742322, hashtext(@project_id::text || ':' || @origin::text || ':' || @group_key::text));

-- name: CreatePugAnnotation :exec
insert into annotations (id, project_id, start_time, end_time, text, origin, details, group_key, emoji, category)
values (@id, @project_id, @start_time, @end_time, @text, @origin, @details, @group_key::text, @emoji, @category);

-- name: ExtendPugAnnotation :execrows
-- Replaces the span, text and details of a note pug wrote, if the note is still at version. A dismissed note stays
-- dismissed. A write that would change nothing writes no row, so the note's etag holds. The details parameter has no
-- cast, as CreatePugAnnotation's has none: ::jsonb would type it by the global jsonb override, as a map.
update annotations
set start_time = @start_time::timestamptz,
    end_time = @end_time::timestamptz,
    text = @text,
    details = @details
where project_id = @project_id and id = @id and version = @version and group_key is not null
  and (start_time, end_time, text, details) is distinct from
      (@start_time::timestamptz, @end_time::timestamptz, @text, @details);
