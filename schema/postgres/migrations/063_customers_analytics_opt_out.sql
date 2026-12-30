-- +goose Up
-- Since when nothing may be told of an account's use of pug (docs/architecture/self-analytics.md), and who entered that.
-- `pug customers opt-out` sets both, and `opt-in` clears them.
alter table customers
  add column analytics_opt_out_time timestamptz,
  add column analytics_opt_out_actor text,
  add constraint customers_analytics_opt_out_check check ((analytics_opt_out_time is null) = (analytics_opt_out_actor is null));

-- +goose Down
alter table customers
  drop constraint customers_analytics_opt_out_check,
  drop column analytics_opt_out_actor,
  drop column analytics_opt_out_time;
