-- +goose Up
-- The bcrypt hash of the password a shared dashboard's link asks for. A null one is no password, and an empty one is
-- refused, so that nothing takes it for that.
alter table dashboard_shares
  add column password_hash text
    constraint dashboard_shares_password_hash_check check (password_hash <> '');

-- +goose Down
alter table dashboard_shares drop column password_hash;
