# Alert emails

Status: built, off by default.

`pug cron alerts` emails a project's people about something they would want to know without opening
pug. There are three kinds of email, each with its own switch:

| Kind | What it is about | Setting |
|---|---|---|
| traffic gap | the project's visitors fell far below usual for two days, which most often means its tracking stopped | `PUG_ALERT_EMAILS_ENABLED` |
| traffic source | a source, such as a site that linked to the project, is sending it far more visitors than usual | `PUG_TRAFFIC_SOURCE_EMAILS_ENABLED` |
| weekly | how last week went, on Monday, when something stood out in it | `PUG_WEEKLY_EMAILS_ENABLED` |

The first two are alerts. Each starts from the chart note about it ([notes-pass.md](notes-pass.md)), so
the email and the chart agree. While many projects fall at once, pug itself has most likely lost their
events, so no new gap note is written and nobody is emailed.

The weekly email starts from the summary that assistants get from `summarize_week`
([findings.md](findings.md#how-a-week-went)), so those two agree as well. It waits too when pug may have
lost events ([below](#a-week-in-which-pug-lost-events)).

## Who gets one

Everyone in the project's org who is subscribed to that kind of the project's emails. Until someone
chooses, an admin or a member is subscribed to both alerts and a viewer to neither. Nobody is
subscribed to the weekly email until they ask for it, since it can wait. A person's choices about a
project are one row in `alert_subscriptions`, with a column for each kind, null until they choose. A
choice holds whatever role the person has later, and still does if they leave the org and come back.
An address that was never verified gets none, and neither do the two demo accounts.

The first kind's column is just `subscribed`: a release from before there were kinds reads and writes
that one alone. A migration that adds an alert turns it off for everyone who has every other alert off,
since they asked for no more.

Everyone chooses for themselves, whatever their role, through `dashboard.alerts.v1.AlertsService`;
only the demo accounts can't. `GetSubscription` lists each kind with whether the deployment sends it
(`delivery_enabled`), so that a client can hide a setting where it doesn't. Its first two fields, and
`subscribed` in `UpdateSubscription`, are the traffic gap alert's alone, for a client from before there
were kinds. A choice about any kind goes in `choice`, and a server from before that field refuses it.
Had the kind been a field beside `subscribed`, that server would have changed the traffic gap alert.

Someone's assistant chooses for them through `shared.alerts.v1.AlertsService`, with the tools
`list_email_subscriptions` and `update_email_subscription`. It hears only of the kinds that the
deployment sends, so that it doesn't offer another. For someone whose address was never verified, it
hears that every kind is off, since they get none. It can turn on neither a kind that isn't sent nor one
for such an address, but it can turn any kind off. A private key is no person, so it can't even read a
choice.

One query, `ListAlertRecipients`, answers for the setting, for the queue and again before every send.

## What it says

Dates and times are in the project's reporting zone. An alert names it once.

### A traffic gap

The subject says how far visitors fell over the two days, as a share of the usual day that is rounded
down, or that nobody came. The body gives the visitors on each day, the usual day, a chart of the
last 14 days or as many as count, when the last visitor came, the new version that went out last
before the fall and when, three things that can stop visitors from being counted, and links to the
project's own chart and to the install guides. A project can be a site or an app, so none of it speaks
of a site alone.

The version is the note's `last_release` ([notes-pass.md](notes-pass.md#traffic-gaps)), and there is
no line about it when the note has none. A stranger can make up an app's version, or put a project's
public key on a site of their own, so its name is cut and linked as a traffic source's is, below.

The chart is made of table cells, since a mail app may block an image and drop an SVG. All its days
share one scale. That ends at the busiest day, but no lower than one and a half usual days, and no
higher than three: a launch day is cut off there, or it would flatten the rest.

All of it comes from the note and the project's row. A note written before pug kept its days gets an
email with no chart and no last visitor.

### A traffic source

The subject says which source is sending visitors. The preview, which an inbox shows beside it, says how
many came in how long, and how many the source usually sends. The body opens with those numbers. Then
come a chart of the source's visitors beside everyone else's, what the source's visitors did so far,
three things to do while it lasts, and a link to the project's chart by the hour. That one ends a day
later than the email's, so that it also shows who comes afterwards.

All of the numbers are from the moment pug counted the note's visitors, which can be some time before
the email is queued or sent. The email's chart ends at that moment too. Its 12 columns are half an hour
each, or one, two or four hours when the surge began long before, so that at least two of them show the
time before it. Only a surge of more than 40 hours can fill them all. The columns are the note's
([notes-pass.md](notes-pass.md#traffic-sources), "Chart"), since this job doesn't read ClickHouse. The
email about a note without them has no chart, and goes by the time it was queued.

What the visitors did so far is the page they landed on, once 15 of them did in a day, and how many
reached each of the project's goals, or took a next step when it has none. A count of 0 is left out,
since most of the visitors still have time to add to it, and so is a goal that pug can't count. The note
keeps the landing page's busiest day alone, so once a surge is on its second day, the email says that at
least so many landed there.

Anyone can send a project events with any referrer and path, so a stranger can choose both names. Each
is escaped and cut to 120 bytes, and links to pug's chart: a mail app makes its own link of a bare
domain, which would lead to the stranger's site. Nothing prevents that in the plain-text part.

### The weekly email

The subject is how many visitors came, when that is outside their usual range. It is too when visitors
who look automated hide that fewer people came than usual, unless pug noted the fall: then that is the
subject. Else it is the first other thing that stood out. The body gives the week's visitors beside the
usual number and a chart of its days, then up to four parts of at most three lines each: what worked,
what went wrong, the project's goals and what else moved. A part with nothing to say is left out. It
ends with a link to the week in the project's own chart.

Its chart is the traffic gap's, but it shows the busiest day in full: that day is often what the email
is about. The chart and the week's number count everyone, and the usual number leaves out visitors who
looked automated in the weeks before. So a sentence says how many of the week's visitors look automated,
when pug noted any, and how many that leaves. When those are certainly fewer than usual, it says so. An
inbox that shows the number has the same sentence. A source's line has the visitors it sent in that week
alone. When its surge began before the week or went on after it, the line also has how many it sent in
all, and what all of those went on to do.

New content in an app has a line too: its name, or an id that people can read, its busiest day's
visitors, and how many of them reached the first goal that any did. The line says that they came in the
app, since the week's number can be a website's.

What a visitor can choose, such as a source, a path, content's name or an event's, is handled as in the
traffic source email. The subject and the preview say less, because an inbox shows them right beside
pug's own name: never a page's path, content's name or id or a country that is none, and an event's name
only when it has at most 32 letters, digits, dashes and underscores. Otherwise they say "a new page",
"new content", "one country" or "an event".

## Which surges

A source note asks for 15 visitors on a site of any size, so most of a busy site's would be no news.
One gets an email when all of this holds:

- **It is still going on.** The last half hour in which the source sent anyone ended at most an hour ago.
- **It is big for the project:** at least a fifth of the visitors that the whole project has on a usual
  day. That day is the note's `outcome.usual_visitor_count` over the days it covers, which are the 28
  before the surge, or those since the project was created and at least one. While the notes pass
  hasn't counted it, the email waits.
- **Most of its visitors look like people.** They don't when at least half as many came with a referrer
  in the bursts that pug noted over the same time ([annotations.md](annotations.md)). A burst's note
  doesn't say which referrer. So a real surge gets no email either when a burst of at least half its
  size comes with one at the same time, which is rare. Pug can note a burst while the email waits for
  another try, so before each try the surge is judged again, by what its note and the bursts say then.
  While the project's bursts can't be read, the email waits. The weekly email leaves a surge out by the
  same rule, and a new page too. For a page everyone in the bursts counts, since their notes don't say
  which pages they saw.
- **People haven't heard of a bigger one that day.** The first surge in 24 hours gets an email. A
  second does only if it has brought more visitors than the first has by now, and a third doesn't. One
  whose emails all failed or were canceled doesn't count, since nobody heard of it. One whose email may
  have arrived, because a try left no result ([below](#the-pass)), does count. If it didn't arrive, a
  smaller surge that day gets no email either.

The 24 hours count back from when the note was written. Counted from now, a surge that was held back
would go out a day late. When one pass finds two, the bigger goes first. A surge that gets big only
when its note is over a day old gets no email. Every surge stays on the chart.

## Which weeks

One in which something stood out ([findings.md](findings.md#what-makes-a-week-stand-out)). A quiet week
gets no email, so that one always means there is something to see. Most projects get a few a year, so
the app's switch must not promise one every Monday.

`pug cron weekly` works the weeks out, as a k8s CronJob every 15 minutes (image `cron-weekly`,
`cmd/cron/weekly`), under its own advisory lock (`cron.JobWeekly`) and a 10-minute timeout. It reads
ClickHouse, which the alerts' pass never does, so a slow count can't hold up an alert. Its counts are the
charts', so it needs the servers' `PUG_ROLLUP_30M_ENABLED` and `PUG_INSIGHTS_MAX_MEMORY_USAGE`.

- **A week is due** from 8:00 AM on Monday until 2:00 PM on Tuesday, by the project's clock, when someone
  in its org has the weekly email on. By then the late events are in.
- **It is worked out once**, and stored in `week_summaries`, quiet or not. The row is dated by the week's
  Monday, so a project that changes its zone that day gets no second one.
- **A project that fails stops no other**, and the next pass tries it again. Each has 2 minutes, and each
  pass takes them in another order, so that a few slow ones can't use up every pass before the others get
  a turn. One whose zone doesn't load fails too, where an alert would use UTC: its days would be wrong,
  and would stay so.
- **A week fails too when an event in it may only have been renamed.** Whether one that stopped goes on
  under pug's own name takes two reads of its own, which have 3 seconds together
  ([tracking-health.md](tracking-health.md#the-checks)). For 2 hours the passes put such a week off.
  From 10:00 AM on it is stored even if they fail, so that a read that never works doesn't cost a
  project its email. That email can call a rename a stop. Moving the project to another zone in the
  meantime can't lose the week: two zones are 26 hours apart at most, and a week is due for 30.
- **A stored week holds copies of notes**, which people may delete later. So it leaves out who wrote them
  and from which app, and a pass empties it 7 days after it was stored.

### A week in which pug lost events

An email about it would tell people that their visitors fell, when only pug's count of them did. So
before a pass works out any week, it asks the traffic gap notes' own rule about each day of that week
([notes-pass.md](notes-pass.md), "Many at once"; `notes.LostEvents`). When at least 3 projects, and at
least half of those that can be judged, fell far below usual on the same day, no week with that day in
it is stored, and nobody gets an email about it. The same goes when nothing can tell, as during a
rebuild of the 30-minute rollup.

The pass then fails and says why, so that the failed job raises an alert, and the next one asks again.
There is no way to send the email anyway. If the events come back, as when a queue is drained late, the
week goes out. Otherwise it is given up on Tuesday at 2:00 PM.

- **A loss of less than about a day isn't seen**, as with the notes: a project fell on a day that kept
  at most a fifth of its usual visitors.
- **The four weeks after a loss** are compared with that week too, unless it had less than half of the
  usual visitors. Their usual number then reads a few percent low, which can hide a small fall.

### The switch

With the setting off, the job does nothing. So nothing empties the weeks stored before either, and they
keep their copies of notes that people may have deleted since. A day after turning it off, when no email
can go out about them any more, empty them by hand: `update week_summaries set details = '{}'`.

## The pass

A k8s CronJob runs it every 5 minutes (image `cron-alerts`, `cmd/cron/alerts`), under its own
advisory lock (`cron.JobAlerts`) and a 3-minute timeout. It reads Postgres alone. Each pass:

1. Reads the notes of both alerts created in the last 24 hours that nobody dismissed, in live projects.
   Extending a note doesn't make it new. A note written 3 days or more after its start, as one about
   past data is, gets no email.
2. Adds a row to `alert_emails` for each person to email about a note, unless they have it already. The
   row keeps the note's `details` as they are then, since later notes passes change them. Of the source
   notes, only those worth an email get rows ("Which surges"), the biggest surge's first.
3. Sends the rows that are due, oldest first, one at a time and for at most 30 seconds each. Those
   about a traffic gap go first, since many about surges could take up the whole pass, and the weekly
   ones last: a Monday has many, and they can wait.
4. Adds the rows about the weeks in live projects that were stored in the last 24 hours and weren't
   quiet, for the next pass to send. It comes last because a Monday has many weeks, and an alert can't
   wait for them. Someone who turns the weekly email on that Monday still gets it.

Of a kind that is off, a pass only logs what it would email, and leaves its waiting rows alone.

| State | An email in it |
|---|---|
| `pending` | hasn't been sent, and is tried at `next_attempt_time` |
| `sent` | was taken by the provider, or may have been: a try left no result, and then it wasn't wanted any more or was refused for good |
| `failed` | was refused for good, or had its five tries |
| `canceled` | wasn't wanted any more: the note was dismissed, most of a surge's visitors look automated by now, the project was deleted, the person unsubscribed or left, or it was too old: 3 hours for a traffic source, a day for the others |

`error` says why for the last two, and why the last try failed for a pending one. The provider's
words go in with the recipient's address taken out: both tables hold ids, and the address is read when
the email is sent.

A try leaves no result when the job dies during it, or can't store how it went. The email may then have
arrived. While it is pending, it has no `error`, even when a later try fails: that reason is only in
the job's log. When it ends as `sent`, its `error` says why it wasn't tried again. When the fifth try
left no result, the next pass stores `failed` and an `error` that says so.

A try that got no answer in time counts as failed, though the provider may have taken the email.
Otherwise an outage of the provider would hold back the next surge.

The pass exits 0 when another holds the lock, and non-zero when a read or a write failed or a send
failed that could have worked. A send refused for good is logged and stored, and the pass succeeds.

## Retries

A failed send is tried again after 5 minutes, 30 minutes, 2 hours and 6 hours, so five times in 8
hours and 35 minutes. An outage longer than that loses the email. A traffic source's is given up after
3 hours, so after four tries, since its surge may be over by then.

**A try is counted before it is made.** Otherwise a job that died after the provider took an email,
but before that was stored, would send it again on every pass. Resend knows a repeat by its
idempotency key, the row's id. SES and Cloudflare don't, so five copies is the most that one person
can get.

**Every try sends the same email.** Resend refuses a key it has seen with other content, for good.
So an alert is made of the copy in its row, not of the note, and dates its chart link by that copy or
by the row's `create_time` instead of the clock. A weekly email is made of the stored week, in the zone
that its days were counted in. Some changes between two tries still show: a renamed project, another
reporting zone in an alert, another sender or base URL, or a release that rewords it.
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

`internal/app/server/unsubscribe` serves the link, outside the Connect chain and with no session.
Emails already sent link to these addresses, so none of them can move:

| Kind | Address |
|---|---|
| traffic gap | `/alerts/unsubscribe` |
| traffic source | `/alerts/unsubscribe/traffic-source` |
| weekly | `/alerts/unsubscribe/week-summary` |

- Opening it says which kind of email it stops and for which project, and changes nothing, since mail
  scanners open every link.
- A POST, from the page's first button or from the mail app, turns off that kind for that person and
  project. The second button posts `all=1` too, which turns off every kind. A firewall in front of the
  server must let a POST to any of them through unchallenged, since a mail app can't answer one. An
  email that is being sent at that moment still arrives.

The page is served whether alerts are on or off, because emails already sent keep their links. The
token is stored whole, not hashed: every try must send the same link, and turning off one person's
alerts for one project is all it can do.

## Stored

`alert_subscriptions` and `alert_emails` go with their person, project, note or week, and
`week_summaries` with its project. Nothing else prunes them: a project has few such notes and at most
one row a week, and an email's row is one for each person and note or week.

## Going back

To run an older release again, keep the database as it is: that release works with it, and people's
choices about the kinds it doesn't know are still there when the newer one returns. The Downs of the
migrations that added a kind are for a development database, since they drop those choices.

A release from before the weekly email reads each email together with its note, so it never sees a
weekly one, and answers its unsubscribe link with 404. There is nothing to do first. Its "Stop every
email" button leaves the weekly email on, since that release doesn't know it. So whoever presses it
there can get another one once the newer release is back, and can stop it from that email.

Before going back to one from before the traffic source alert, cancel what waits of that kind, as
migration 046's Down does. The older release would send it as a traffic gap's, "No visitors to ...":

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
   the traffic source alert. Most of what stands out in a week is in the notes too, so the weekly email
   wants those two, `PUG_MILESTONE_NOTES_ENABLED`, `PUG_PAGE_LAUNCH_NOTES_ENABLED` and
   `PUG_CONTENT_LAUNCH_NOTES_ENABLED`.
2. Choose the provider and the sender, and verify the sender's domain with the provider.
3. Send yourself one from a local database, with the settings the deployment will have (below). A
   provider can refuse a wrong token or an unverified domain for good, and the alerts due then are
   lost. In the email's source, the `h=` list of its `DKIM-Signature` must name `List-Unsubscribe` and
   `List-Unsubscribe-Post`, or mail apps show no button (RFC 8058, section 4).
4. Deploy the CronJob with the alert's setting off. Each pass then logs "alert would be emailed" for
   each note of the last 24 hours that it would email about, with its project and how many people. The
   weekly email has no such trial, since nobody gets it before they turn it on.
5. Turn it on for the job, which then needs `PUG_API_BASE_URL` for the unsubscribe link and
   `PUG_DASHBOARD_BASE_URL` for the chart's. Turn it on for the server too, which tells the dashboard
   to show the setting. A server given `PUG_API_BASE_URL` also takes sign-in for `/mcp`. The first
   pass emails about the notes of the last 24 hours, and no older ones. Each pass logs its provider,
   the setting that chose it and its sender, which is where a misspelled setting shows. The weekly
   email's setting goes on `pug cron weekly` as well, a CronJob of its own.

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

For the weekly email, which needs no notes for this, turn on `PUG_WEEKLY_EMAILS_ENABLED`, after:

```sql
insert into alert_subscriptions (customer_id, project_id, week_summary_subscribed)
select id, '<project id>', true from customers where email = '<your address>'
on conflict (customer_id, project_id) do update set week_summary_subscribed = true;

insert into week_summaries (id, project_id, week, quiet, create_time, details)
values ('testweek000000000001', '<project id>', '2026-03-09', false, now(),
  '{"timeZone": "UTC", "timeRange": {"from": "2026-03-09T00:00:00Z", "to": "2026-03-16T00:00:00Z"},
    "visitors": {"visitorCount": "540", "usualVisitorCount": 860, "usual": false, "usualDailyVisitorCount": 130,
      "dailyVisitorCounts": ["92", "88", "84", "80", "75", "62", "71"]}}');
```
