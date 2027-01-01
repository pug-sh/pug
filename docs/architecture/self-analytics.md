# Events about pug's own customers

Status: built, off by default.

Pug can send events about its own customers, from the sign-up to a paid plan, to one of its own projects.
Whoever runs pug then reads in pug's own charts how many sign-ups send a first event, how many go on to
pay, and where the rest stop.

`PUG_SELF_ANALYTICS_PROJECT_ID` names the project. It is on the same server, and any project will do.
While the setting is empty, the default, nothing is read, stored or sent.

## The events

| Event | When | Its own properties |
|---|---|---|
| `signup` | an account was made | `method`: `email`, `sso` for an organization's own connection, or the id of the provider in the config file. `joinedBy`: `invite` or `domain`, for whoever joined an organization instead of getting their own |
| `workspace_created` | somebody made an organization after their sign-up | |
| `workspace_joined` | somebody joined an organization | `role`: `admin`, `member` or `viewer`. `joinedBy`: `invite` or `domain` |
| `workspace_role_changed` | a member of an organization got another role | `memberId`, `previousRole`, `newRole` |
| `workspace_settings_updated` | an organization added a domain or an SSO connection | `setting`: `domain` or `sso` |
| `invite_sent` | somebody invited a person to an organization | `inviteId`, `inviterId`, `role` |
| `invite_accepted` | that person joined it | `inviteId`, `inviteeId`, `role` |
| `project_created` | a project was made, beside the one that an organization starts with | |
| `project_went_quiet` | a project's visitors stayed away, by pug's own chart note about it | |
| `integration_connected`, `integration_disconnected` | an AI assistant was connected over MCP, or disconnected | `integrationId`, `integrationType`: `mcp` |
| `first_event_received` | a project's first event arrived | `sdk`, if it is one of pug's |
| `first_insight_created` | a project's first chart was saved | `chartCount`: how many were saved with it, since a template fills a dashboard at one click |
| `subscription_started` | a subscription began to run | `subscriptionId`, `planId`, `planName`, and `amount` with `currency` if the plan has a fixed price in US dollars, the currency pug sells in |
| `subscription_renewed` | a new period of it began | `subscriptionId`, `planId`, `planName` |
| `subscription_changed` | it moved to another plan | `subscriptionId`, `previousPlanId`, `previousPlanName`, `newPlanId`, `newPlanName` |
| `subscription_paused`, `subscription_resumed`, `subscription_canceled` | what their names say | `subscriptionId`, `planId`, `planName` |
| `payment_succeeded`, `payment_failed` | what their names say | `paymentId`, `subscriptionId`, `planId`, `planName`, `amount` with `currency` if it was in US dollars, without the tax, and `reason`, the provider's code for why it failed |
| `free_events_used_up` | an organization used up the free events of a usage period | `planId`, which is `free` without a subscription |

The two that start with `first_`, the two that start with `project_` and `free_events_used_up` are pug's
own. The others are standard events (`proto/common/events/v1`), and are held to their contracts.

Every event also has `workspaceId`, the organization's id, if there is one, and those about a project have
`projectId`. `$lib` is `pug` and `$platform` is `server`.

An event is about a person: its `distinct_id` is the customer's id, which the dashboard identifies them by
too. What somebody did is told of them: who made or joined an organization, sent or accepted an
invitation, or connected an assistant. A new role is told of the member who has it, since nothing says who
gave it to them. The rest belongs to an organization, and is told of its first admin, the one who has been in
it the longest.

**Some of it reaches somebody who may be away**, and says nothing about when they were last active. Those
events are passive ([ingestion.md](ingestion.md#passive-events)): `subscription_renewed`,
`payment_succeeded` and `payment_failed` by their kind, and `project_went_quiet`, `first_event_received`,
`free_events_used_up` and `workspace_role_changed` with a `$passive` of their own, since only pug knows that
its server noticed them.

No event holds a personal detail, only ids, categories and counts. A deal's name can be the customer's
own, so its plan is just called Custom. And no event names anybody but the person it is told of, so
whoever has their events deleted isn't left in somebody else's.

## Who is left out

Nothing is told of the demo's accounts, nor of anybody who opted out. `ListToldPersons` is the one place
that leaves somebody out, for the job and for live events alike. If that is an organization's first admin,
nothing is told of the organization either. Its events don't pass to the next admin.

When a customer objects to these events, whoever runs pug enters it:

```
pug customers opt-out <email> --actor <who>
pug customers opt-in <email>
```

`opt-out` stores the time and the actor on the account. From then on:

- **The job** sends nothing about the person. An event that waits loses its content, also while a pass is
  sending, and whatever happens later gets only the mark that it was told.
- **A live event** is dropped, and isn't counted as lost.
- **A dashboard** that knows `analytics_opted_out` sends no events of its own either. `GetMe` tells it, so a
  tab that is open follows when it is loaded again.

`opt-in` takes that back from then on. What happened before and wasn't sent yet never is, whether or not a
pass ran while the person was out. Of some things pug only notices that they happened: a new role, most
changes of a subscription, and free events that were used up. The first two are told again once a pass has
looked at them since the opt-in (`cron_state` has when the last look began), the third from the next usage
period on.

What was sent before the opt-out stays. `opt-out` prints the call that erases it
([erasure.md](erasure.md)).

## The pass

`pug cron self-analytics` runs every 5 minutes, as a k8s CronJob (image `cron-self-analytics`,
`cmd/cron/self-analytics`) or in `pug scheduler`, under its own advisory lock (`cron.JobSelfAnalytics`)
and a 3-minute timeout, with the servers' `PUG_BILLING_ENABLED`, so that both know how many events are
free. It reads what pug stores anyway: accounts, organizations with their members, invitations, domains and
SSO connections, projects, charts, chart notes, assistants' access, subscriptions, the provider's messages
about payments, usage, and when a project's first event arrived. So no sign-up and no payment waits for an
event about it or fails with it, and the code that handles them knows nothing of this.

1. Each source lists what the project wasn't told of yet, and stores an event for it in
   `self_analytics_events`. A source that fails doesn't stop the others. Together they have 2 of the 3
   minutes, so there is always time for step 2, and what they don't get to is left for the next pass.
2. The pass hands the queue what waits there, oldest first, 500 at a time. The events worker takes it from
   there as it does an SDK's events.
3. Once the queue has an event, its row loses the content. What is left is the mark that this was told.

An event's id is made from its name and from what it is about, such as the project. If a pass stops
between steps 2 and 3, the next one sends the same events again, and ClickHouse keeps one of each.

There is no special first run. A pass tells whatever has no mark, so the first one tells the past, with its
real dates. Naming another project does the same for that one, since marks are kept for each project. Only
roles that changed before the first pass are never told, since they left no trace.

A pass can only tell what is still stored. Messages about payments are deleted after 90 days, and a
disconnected assistant within a day, by `pug cron expired-tokens`. An access that runs out because nobody
used it for 90 days is deleted without a mark, so its end isn't told. Free events that were used up are told
for the present usage period only, with the time at which the usage was last counted. On the first pass,
that can be long after they were.

### Sign-ups, organizations and projects

A sign-up gets an organization and a project by itself, and these two aren't told. Nothing in their rows
says so, but one transaction stores all three, so they have the same `create_time`. In the same way, a
member with the `create_time` of their organization is the one who made it, and everybody else has joined.
An organization whose maker has left it says nothing of having been made.

An invitation doesn't keep when it was accepted. It is the time at which whoever has its email joined. If
they were in the organization before it was sent, or have left since, only the sending is told.

A member's row has only their present role. So the pass keeps the role it last saw of each member in
`self_analytics_members`, and tells when it is another one, with the time of that pass. A change that is
undone between two passes isn't told.

### Subscriptions

A subscription's row says how it is now, not what changed, and `billing-reconcile` writes every row again
each time it runs. So the pass keeps what it last saw of each one in `self_analytics_subscriptions`, and
tells what is different: the status, the plan or the period. The events and the new last look are stored in
one transaction.

A start and a renewal have dates of their own, the row's and the period's. Anything else gets the time the
payments provider last told of the subscription, which is right for something new only. When a pass sees a
subscription for the first time, it therefore tells its start and, if it still runs, its latest renewal. It
tells nothing of earlier renewals, or of an older pause or end.

`past_due` counts as running: a failed card has its time to be replaced. A subscription whose first payment
never came tells nothing, not even when it ends. Neither does a status that pug has no word for: the next look
compares with the one before it.

### Payments

A payment is told by the message that the provider sent about it, which the webhook stores
([payments.md](payments.md)). It can arrive before its subscription does, and then waits for it. A card
that was only replaced comes as a payment of nothing, and isn't told. A message that can't be read fails the
pass every time until it is deleted or pug can read it, and the other payments go out all the same.

## What to know when reading the charts

- **Sessions.** Every event needs a session, and the job's come from no visit. All that it tells of one
  person on one day in UTC share a made-up one. A Sessions chart over all events counts it, unless each of
  them is passive. What an assistant does is in [sessions of its own](#live-events).
- **First events and retention.** Where older events were deleted already ([data-retention.md](data-retention.md)),
  a project's first event is the oldest that is left.
- **An account that is deleted** takes its rows along, those that wait included. What was told of it for an
  organization, such as a first event or a payment, goes out once more, about the organization's next admin
  and under the same id. Only a subscription's events don't, because the last look at it stays.
- **Dates before the project.** The past can be older than the project that is told of it. Tracking health
  points that out ([tracking-health.md](tracking-health.md)), and here nothing is wrong.

## Live events

Some things leave no record that a pass could read. For those there is the `Sender`: whoever calls it goes
on at once, and it sends the events in the background, 100 at a time or once a second. It keeps at most
1,000 in memory, and a server that stops gives it 5 seconds for them. An event is lost when it finds no
room, when it still waits after those 5 seconds, or when Postgres or the queue fails, and
`self_analytics.events_dropped_total` counts it by reason.

So far only the MCP server calls it (`reportUse` in `internal/app/server/mcp/selfanalytics.go`), once a request
has its answer:

| Event | When | Its own properties |
|---|---|---|
| `mcp_tool_called` | an assistant called one of pug's tools, whether it worked or not | `toolName`, `isError`, `duration`, and for a failed call `errorType`, the reason or the code from pug's own lists |
| `mcp_tools_listed` | an assistant asked which tools there are | `toolCount` |

Both have `serverName`, which is `pug`, and the assistant's `clientName` and `clientVersion`, but no
`workspaceId`. The name is what the assistant calls itself in the request. An assistant that speaks a version of
MCP from before 2026-07-28 doesn't say it there. It goes by the name that the person approved, without a
version, or by none if it uses a private key.

**What an assistant does for somebody is a session**, which is over once it has been quiet for half an hour.
Each assistant has its own, and a person's list of sessions shows its name
([profiles.md](profiles.md#profiles-read-api)). `mcp_tools_listed` is passive, since an assistant asks for
the tools by itself. So it starts no session and makes none longer: it goes into the one that runs, or has
an id of its own.

- Redis knows which session runs, as it does for visitors without cookies (`cookieless.Resolver`). It keeps the
  customer's id, the assistant's name and the time for 24 hours at most.
- When Redis doesn't answer, the events go out all the same, after a second at most for a whole batch. An
  assistant then has one session a day for each person.

They are about the person whose assistant it is, or with a private key about the organization's first admin. What
an assistant sends to a tool, what it gets back, an error's message and the name of a tool that doesn't exist
are never sent.
