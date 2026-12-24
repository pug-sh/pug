-- +goose Up
-- client_host is the host of the MCP client that added a person's note for them, with its port if it has one, or '' for
-- a note written in the dashboard. uri_set_by_client says that an MCP client chose the note's link.
alter table annotations
  add column client_host text not null default '',
  add column uri_set_by_client boolean not null default false,
  add constraint annotations_client_host_person check (client_host = '' or origin = 'ORIGIN_PERSON');

-- +goose Down
-- Lossy: notes no longer say which app added them, or chose their link.
alter table annotations
  drop constraint annotations_client_host_person,
  drop column uri_set_by_client,
  drop column client_host;
