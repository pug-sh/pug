# User flow

What people do in a session, step by step: a Sankey.

## How to ask

- `spec.user_flow` takes the place of events and breakdowns.
- `node_kind` says what names a step: `NODE_KIND_EVENT_KIND` the event, or `NODE_KIND_PROPERTY` the
  value of `node_property`, such as `$pathname` for pages.
- `scope` says which events can be a step, by `kind` and `filters`. For the way through pages, set
  it to `page_view`: otherwise a click is a step too.
- `filter_groups` hold for each event, so filter by what all events of a session have, such as `$os`
  or `$country`. On many sites, only the page that a session begins on says where somebody came
  from, and a filter on `$referrerDomain` or `$utmCampaign` leaves nothing after that page.
- `max_hops` is how many steps to follow after the first, 5 if you don't set it and at most 10.
- `max_nodes` is how many names to keep for each step, 20 if you don't set it and at most 50.
- `granularity` only limits how long `time_range` can be. Send `GRANULARITY_DAY`, or
  `GRANULARITY_MONTH` for more than a year.

## How to read the answer

- Each session has one path. It begins with the first event in `time_range` that can be a step.
- `user_flow.nodes` are the steps. `depth` is where in the path one is, from 0, and `label` names
  it. The same page second and fourth is two nodes, and twice in a row it is two steps. A node with
  `is_others` holds the rarer names of its step.
- `user_flow.links` go from one step to the next, by the `id` of the nodes in `source` and `target`.
  `value` is how many sessions went that way.
- What comes into a node and doesn't go on ended there. That can't be said of the last step, or once
  there are as many links as `max_links` allows (250 if you don't set it, at most 500), since only
  the largest are kept.
- With `node_property`, it can only be said if every event in `scope` has the property. One without
  it takes up a step but is no node, so the path has a gap: for A, B, nothing, C there is a link
  from A to B and none from B.

## A request that works

Which pages people see one after another.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_USER_FLOW",
    "user_flow": {
      "node_kind": "NODE_KIND_PROPERTY",
      "node_property": "$pathname",
      "scope": {"kind": "page_view"},
      "max_hops": 4,
      "max_nodes": 8
    }
  },
  "time_range": {"from": "2026-11-01T00:00:00+01:00", "to": "2026-12-01T00:00:00+01:00"},
  "granularity": "GRANULARITY_DAY"
}
```
