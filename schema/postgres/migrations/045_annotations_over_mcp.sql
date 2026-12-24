-- +goose Up
-- client_host is the host of the MCP client that added a person's note for them, with its port if it has one, or '' for
-- a note written in the dashboard. uri_set_by_client says that an MCP client chose the note's link.
alter table annotations
  add column client_host text not null default '',
  add column uri_set_by_client boolean not null default false,
  add constraint annotations_client_host_person check (client_host = '' or origin = 'ORIGIN_PERSON');

-- full_access says that the page the person approved asked for what pug adds later too. The first page said an app could
-- read, and create and edit dashboards, and couldn't change anything else, so the grants it made keep to that.
alter table mcp_grants
  add column full_access boolean not null default false;

-- +goose Down
-- Lossy: notes no longer say which app added them, and every connection is back to what the first page allowed. The
-- links apps chose go too, since without the mark the dashboard would ask for the icons of their sites.
update annotations set uri = '' where uri_set_by_client;
alter table mcp_grants
  drop column full_access;
alter table annotations
  drop constraint annotations_client_host_person,
  drop column uri_set_by_client,
  drop column client_host;
