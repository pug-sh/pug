# Alert emails

Status: built, off by default.

`pug cron alerts` emails a project's people about something they would want to know without opening
pug. There are two kinds of alert, each with its own switch:

| Kind | What it is about | Setting |
|---|---|---|
| traffic gap | the project's visitors fell far below usual for two days, which most often means its tracking stopped | `PUG_ALERT_EMAILS_ENABLED` |
| traffic source | a source, such as a site that linked to the project, is sending it far more visitors than usual | `PUG_TRAFFIC_SOURCE_EMAILS_ENABLED` |

Each starts from the chart note about it ([notes-pass.md](notes-pass.md)), so the email and the chart
agree. While many projects fall at once, pug itself has most likely lost their events, so no new gap
note is written and nobody is emailed.

## Who gets one

Everyone in the project's org who is subscribed to that kind of the project's alerts. Until someone
chooses, an admin or a member is subscribed to every kind and a viewer to none. A person's choices
about a project are one row in `alert_subscriptions`, with a column for each kind, null until they
choose. A choice holds whatever role the person has later, and still does if they leave the org and
come back. An address that was never verified gets none, and neither do the two demo accounts.

The first kind's column is just `subscribed`: a release from before there were kinds reads and writes
that one alone. A migration that adds a kind turns it off for everyone who has every other kind off,
since they asked for no more alerts.

Everyone chooses for themselves, whatever their role, through `dashboard.alerts.v1.AlertsService`;
only the demo accounts can't. `GetSubscription` lists each kind with whether the deployment sends it
(`delivery_enabled`), so that a client can hide a setting where it doesn't. Its first two fields, and
`subscribed` in `UpdateSubscription`, are the traffic gap alert's alone, for a client from before there
were kinds. A choice about any kind goes in `choice`, and a server from before that field refuses it.
Had the kind been a field beside `subscribed`, that server would have changed the traffic gap alert.

One query, `ListAlertRecipients`, answers for the setting, for the queue and again before every send.

## What it says

Dates and times are in the project's reporting zone, and an email names it once.

### A traffic gap

The subject says how far visitors fell over the two days, as a share of the usual day that is rounded
down, or that nobody came. The body gives the visitors on each day, the usual day, a chart of the
last 14 days or as many as count, when the last visitor came, three things that can stop visitors
from being counted, and links to the project's own chart and to the install guides. A project can be
a site or an app, so none of it speaks of a site alone.

The chart is made of table cells, since a mail app may block an image and drop an SVG. All its days
share one scale. That ends at the busiest day, but no lower than one and a half usual days, and no
higher than three: a launch day is cut off there, or it would flatten the rest.

All of it comes from the note and the project's row. A note written before pug kept its days gets an
email with no chart and no last visitor.

### A traffic source

The subject says which source is sending visitors. The body gives how many came and since when, how
many the source usually sends, the page they landed on once 15 of them did in a day, three things to
do while it lasts, and a link to the project's chart by the hour. That chart ends a day after the
email, so that it also shows who comes later.

Anyone can send a project events with any referrer and path, so a stranger can choose both names. Each
is escaped and cut to 120 bytes, and links to pug's chart: a mail app makes its own link of a bare
domain, which would lead to the stranger's site. Nothing prevents that in the plain-text part.

## Which surges

A source note asks for 15 visitors on a site of any size, so most of a busy site's would be no news.
One gets an email when all of this holds:

- **It is still going on.** The last half hour in which the source sent anyone ended at most an hour ago.
- **It is big for the project:** at least a fifth of the visitors that the whole project has on a usual
  day. That day is the note's `outcome.usual_visitor_count` over the days it covers, which are the 28
  before the surge, or those since the project was created and at least one. While the notes pass
  hasn't counted it, the email waits.
- **People haven't heard of a bigger one that day.** The first surge in 24 hours gets an email. A
  second does only if it has brought more visitors than the first has by now, and a third doesn't. One
  whose emails all failed or were canceled doesn't count, since nobody heard of it.

The 24 hours count back from when the note was written. Counted from now, a surge that was held back
would go out a day late. When one pass finds two, the bigger goes first. Every surge stays on the
chart.

## The pass

A k8s CronJob runs it every 5 minutes (image `cron-alerts`, `cmd/cron/alerts`), under its own
advisory lock (`cron.JobAlerts`) and a 3-minute timeout. It reads Postgres alone. Each pass:

1. Reads the notes of both kinds created in the last 24 hours that nobody dismissed, in live projects.
   Extending a note doesn't make it new. A note written 3 days or more after its start, as one about
   past data is, gets no email.
2. Adds a row to `alert_emails` for each person to email about a note, unless they have it already.
   The row keeps the note's `details` as they are then, since later notes passes change them. Of the
   source notes, only those worth an email get rows ("Which surges"), the biggest surge's first.
3. Sends the rows that are due, oldest first, one at a time and for at most 30 seconds each. Those
   about a traffic gap go before the rest, since many about surges could take up the whole pass.

Of a kind that is off, a pass only logs what it would email, and leaves its waiting rows alone.

| State | An email in it |
|---|---|
| `pending` | hasn't been sent, and is tried at `next_attempt_time` |
| `sent` | was taken by the provider |
| `failed` | was refused for good, or had its five tries |
| `canceled` | wasn't wanted any more: the note was dismissed, the project deleted, the person unsubscribed or left, or it was too old: a day for a traffic gap, 3 hours for a traffic source |

`error` says why for the last two, and why the last try failed for a pending one. The provider's
words go in with the recipient's address taken out: both tables hold ids, and the address is read when
the email is sent. When the job dies during a fifth try, or can't store how it went, the next pass
stores `failed` and an `error` that says so, though the email may have arrived.

The pass exits 0 when another holds the lock, and non-zero when a read or a write failed or a send
failed that could have worked. A send refused for good is logged and stored, and the pass succeeds.

## Retries

A failed send is tried again after 5 minutes, 30 minutes, 2 hours and 6 hours, so five times in 8
hours and 35 minutes. An outage longer than that loses the alert. A traffic source's is given up after
3 hours, so after four tries, since its surge may be over by then.

**A try is counted before it is made.** Otherwise a job that died after the provider took an email,
but before that was stored, would send it again on every pass. Resend knows a repeat by its
idempotency key, the row's id. SES and Cloudflare don't, so five copies is the most that one person
can get.

**Every try sends the same email.** Resend refuses a key it has seen with other content, for good.
So the email is made of the copy in its row, not of the note, and dates its chart link by the row's
`create_time` instead of the clock. Some changes between two tries still show in it: a
renamed project, another reporting zone, another sender or base URL, or a release that rewords it.
Resend may then refuse the rest. Another provider doesn't know the key at all, so its try can be a
second copy.

## The provider

Alerts go through `PUG_ALERT_EMAIL_PROVIDER`, from `PUG_ALERT_EMAIL_FROM`. Unset, each falls back to
sign-in email's, `PUG_EMAIL_PROVIDER` and `PUG_EMAIL_FROM`.

Sharing a provider has a cost. When someone marks an alert as spam, the provider can stop sending them
anything, sign-in links included. Resend blocks the address for the whole team, and SES for the
account's whole region unless its suppression list is set otherwise. Any of these keeps the two apart:

- another provider for alerts;
- Cloudflare for both, with alerts from another sending domain;
- the key of a second Resend team, given to this job alone.

## Unsubscribing

Each email has a token of its own, in a link in its footer and in the two headers behind a mail app's
unsubscribe button ([email.md](email.md)). The headers need https, so in development, with
`PUG_API_BASE_URL` at http on localhost, the email has only the footer's link. The job refuses plain
http on any other host.

`internal/app/server/unsubscribe` serves the link, outside the Connect chain and with no session: a
traffic gap email's at `/alerts/unsubscribe`, and a traffic source email's at
`/alerts/unsubscribe/traffic-source`. Emails already sent link there, so neither can move.

- Opening it says which kind of alert it stops and for which project, and changes nothing, since mail
  scanners open every link.
- A POST, from the page's first button or from the mail app, turns off that kind for that person and
  project. The second button posts `all=1` too, which turns off every kind. A firewall in front of the
  server must let a POST to either address through unchallenged, since a mail app can't answer one. An
  alert that is being sent at that moment still arrives.

The page is served whether alerts are on or off, because emails already sent keep their links. The
token is stored whole, not hashed: every try must send the same link, and turning off one person's
alerts for one project is all it can do.

## Stored

`alert_subscriptions` and `alert_emails` go with their person, project or note. Nothing else prunes
them: a project has few such notes, and one row for each person and note.

## Going back

To run a release from before the traffic source alert again, keep the database as it is: that release
works with it, and people's choices about the other kind are still there when the newer one returns.
Migration 046's Down is for a development database, since it drops those choices.

First cancel what waits of the other kind, as that Down does. The older release would send it as a
traffic gap's, "No visitors to ...":

```sql
update alert_emails e set state = 'canceled', error = 'rolled back to a release without this kind'
from annotations a
where a.id = e.annotation_id and a.origin <> 'ORIGIN_TRAFFIC_GAP' and e.state = 'pending';
```

The older release answers the unsubscribe link of a traffic source email with 404, since it has no page
there. Each kind has its own address for this: at the traffic gap alert's, that release would turn off
the wrong alert and say that it worked.

## Switching it on

1. Turn on the notes for `pug cron notes`, since an alert starts from its note:
   `PUG_TRAFFIC_GAP_NOTES_ENABLED` for the traffic gap alert, `PUG_TRAFFIC_SOURCE_NOTES_ENABLED` for
   the traffic source alert.
2. Choose the provider and the sender, and verify the sender's domain with the provider.
3. Send yourself one from a local database, with the settings the deployment will have (below). A
   provider can refuse a wrong token or an unverified domain for good, and the alerts due then are
   lost. In the email's source, the `h=` list of its `DKIM-Signature` must name `List-Unsubscribe` and
   `List-Unsubscribe-Post`, or mail apps show no button (RFC 8058, section 4).
4. Deploy the CronJob with the alert's setting off. Each pass then logs "alert would be emailed" for
   each note of the last 24 hours that it would email about, with its project and how many people.
5. Turn it on for the job, which then needs `PUG_API_BASE_URL` for the unsubscribe link and
   `PUG_DASHBOARD_BASE_URL` for the chart's. Turn it on for the server too, which tells the dashboard
   to show the setting. A server given `PUG_API_BASE_URL` also takes sign-in for `/mcp`. The first
   pass emails about the notes of the last 24 hours, and no older ones. Each pass logs its provider,
   the setting that chose it and its sender, which is where a misspelled setting shows.

For step 3, sign in to a local pug with an address you read, then give your project a note:

```sql
insert into annotations (id, project_id, start_time, end_time, text, origin, category, group_key, details)
values ('testgap0000000000001', '<project id>', now() - interval '2 days', now(), 'Visitors fell',
  'ORIGIN_TRAFFIC_GAP', 'CATEGORY_DATA', 'project',
  '{"usualDailyVisitorCount": "60", "firstWindowVisitorCount": "3", "secondWindowVisitorCount": "0",
    "dailyVisitorCounts": ["58", "64", "71", "66", "49", "41", "60", "63", "69", "74", "67", "52", "3", "0"]}'::jsonb
  || jsonb_build_object('lastVisitorTime',
    to_char(now() at time zone 'UTC' - interval '26 hours', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')));
```

and run `PUG_ALERT_EMAILS_ENABLED=true ./bin/pug cron alerts`. For the traffic source alert, turn on
`PUG_TRAFFIC_SOURCE_EMAILS_ENABLED` instead, after:

```sql
insert into annotations (id, project_id, start_time, end_time, text, origin, category, group_key, details)
values ('testsource0000000001', '<project id>', now() - interval '2 hours', now(), 'Visitors from example.com',
  'ORIGIN_TRAFFIC_SOURCE', 'CATEGORY_TRAFFIC', 'referrer:example.com',
  '{"referrerDomain": "example.com", "visitorCount": "27", "outcome": {"usualVisitorCount": "100"},
    "landingPage": {"path": "/launch", "peakDayVisitorCount": "20"}}');
```
