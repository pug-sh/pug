# User flow

What people do, step by step: from the start of a session, after an event, before one, or between
two. A Sankey.

## How to ask

- `spec.user_flow` takes the place of events and breakdowns.
- `after` and `before` name the event that a path is about, by `kind`, `filters` or both. `after`
  alone says what people did from it on, `before` alone what led to it, and both how they got from
  one to the other. Without them, a path begins with the first event of a session.
- `did_not_arrive`, with both, has those who never got to `before`: what they did instead. Ask for
  the two groups to compare them.
- `within` is how far a path goes from its event, in seconds, such as "604800s" for 7 days. 30 days
  is the most. Set it for things that are days apart, such as a sign-up and a purchase. Without it,
  a path ends with the visit, which is over once somebody does nothing for 30 minutes.
- `node_kind` says what names a step: `NODE_KIND_EVENT_KIND` the event, or `NODE_KIND_PROPERTY` the
  value of `node_property`, such as `$pathname` for pages.
- `scope` says which events can be a step, by `kind` and `filters`. For the way through pages, set
  it to `page_view`: otherwise a click is a step too.
- `leave_out`, with `after` or `before`, takes out steps by their names. Ask once, look, and leave
  out what says little, such as an event that everybody sends all the time. Who counts stays the
  same.
- `filter_groups` are about the event in `after` or `before`, or with both, the one in `after`.
  Without them, they hold for each event, so filter by what all events of a session have, such as
  `$os` or `$country`. On many sites, only the page that a session begins on says where somebody
  came from, and a filter on `$referrerDomain` or `$utmCampaign` leaves nothing after that page.
- `max_hops` is how many steps to follow after the first, at most 10, and `max_nodes` how many names
  to keep for each step, at most 50. If you don't set them, they are 4 and 7 with `after` or
  `before`, and otherwise 5 and 20.
- `granularity` only limits how long `time_range` can be. Send `GRANULARITY_DAY`, or
  `GRANULARITY_MONTH` for more than a year.

## How to read the answer

- `user_flow.nodes` are the steps. `depth` is where in the path one is, from 0, and `label` names
  it. The same page second and fourth is two nodes. A node with `is_others` holds the rarer names of
  its step.
- `user_flow.links` go from one step to the next, by the `id` of the nodes in `source` and `target`.
  `value` is how many went that way. Only the largest are kept once there are as many as `max_links`
  allows (250 if you don't set it, at most 500).

From the start of a session:

- Each session has one path. It begins with the first event in `time_range` that can be a step. The
  same page twice in a row is two steps.
- What comes into a node and doesn't go on ended there, or was still going on when `time_range`
  ended, since later events don't count. Neither can be said of the last step, or once links are
  left out.
- With `node_property`, it can only be said if every event in `scope` has the property. One without
  it takes up a step but is no node, so the path has a gap: for A, B, nothing, C there is a link
  from A to B and none from B.

With `after` or `before`:

- Each person counts once: by their first such event in `time_range`, or with both, by the first
  that led to `before`. The same step twice in a row is one, and an event without `node_property`
  is none.
- `total` people did the event, or the first of the two. `arrived` of them got to `before` in time,
  whichever group you asked for. A funnel of the two with the same time in `conversion_window` and
  no `filter_groups` has the same numbers.
- `pending` of them still have time. If they are many, say that the share can still rise, until
  `final_time` if that is set.
- `value` of a node is how many people took the step, and `ended` how many of them did nothing after
  it, or with `before` alone, nothing before it.
- A node with a `role` is no step: `ROLE_PICKED` is an event you named, `ROLE_CAME_BACK_LATER` a
  pause of more than 30 minutes, `ROLE_ARRIVED` people who are at `before` already, and
  `ROLE_MORE_STEPS` people who took more steps than there are columns.
- Paths say what people did, not why. Nearly everybody starts to pay right before they buy, so that
  isn't what made them buy.

## A request that works

What people did within 7 days of the pricing page instead of buying. Take the project's own names.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_USER_FLOW",
    "user_flow": {
      "after": {
        "kind": "page_view",
        "filters": [
          {"property": "$pathname", "operator": "FILTER_OPERATOR_EQUALS", "value": "/pricing"}
        ]
      },
      "before": {"kind": "purchase"},
      "did_not_arrive": true,
      "within": "604800s"
    }
  },
  "time_range": {"from": "2026-11-01T00:00:00+01:00", "to": "2026-12-01T00:00:00+01:00"},
  "granularity": "GRANULARITY_DAY"
}
```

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
