# Goals

Status: built. `shared.goals.v1.GoalsService`, `internal/core/goals`.

A goal is something a project wants its visitors to do: sign up, press "Book a call", open the
pricing page. The project's team picks up to three. Pug's note about a surge of visitors then says
how many of them reached each one, so its reader can tell a surge that brought customers from one
that brought only visitors. A project with no goals keeps pug's own guess at what a next step is
(`notes-pass.md`, "Outcome").

That guess goes by the names of events and the texts of buttons, so it can miss what a team cares
about and count what it doesn't. Goals are how the team corrects it.

## What a goal is

A goal has a name and an event: a `common.v1.EventFilter`, the event kind and property filters that
charts and funnels take. So a goal goes into a chart as it is, and it can leave things out, such as
the sign-ins of a demo account.

It can't filter by a profile property. A goal is something visitors do, not who did it, and a
profile changes later: notes written on two days would then count different people for the same
events.

Landing on a goal's page isn't reaching it. An ad that links to `/pricing` would otherwise score
100%.

## The counts

`List`, `Suggest` and `Preview` give two numbers for the last 30 days, bots left out:

- `visitor_count`: the people who did it.
- `after_arriving_visitor_count`: those of them who did it within a day after they arrived.

Somebody arrives with the first page view of each of their distinct ids on each UTC day, and in an
app with the first screen (`screen_view`). Whoever uses both on one day arrives twice. Opening a
goal's page within a day after an earlier arrival is reaching it, also across midnight and when it
is the first page they open that day. A note counts it the same way, since it looks a day ahead of
each arrival. Distinct ids that belong to one profile are one person, so a visitor who signs up and
is identified is still the visitor who arrived.

Two kinds of notes count goals, each for the visitors it is about. A note about a surge of visitors
from another site counts from their first page view of it, and what such a person then does in the
app counts too. A note about new content in an app counts from the first time a visitor opened it on
its busiest day. There the opening can reach a goal itself, since a notification can start a film at
once.

When the first number is well above zero and the second is zero, pug can't tie the goal to visits,
and notes can't count it. The usual cause is an event a server sends under an id the site never
sees. The page or button before it works. In an app that sends no screens it happens to every goal,
since nobody arrives there. A note about new content still counts those goals.

Two projects share no visitors. When a site and its app are two projects, notes on the site can't
count a goal that visitors reach in the app.

`List` counts all of a project's goals in one query and waits at most 10 seconds for it. Past that,
or when the query fails, it answers without counts, since a goal can be read and changed without its
numbers. `GOAL_VIEW_BASIC` skips them, for a page that draws the goals first. `Suggest` and
`Preview` are all numbers, so they fail and say why. Every query runs under the limits of an insight
query (`insights.md`), through `Executor.EachRow`.

## Suggestions

`Suggest` returns up to 10 things that five visitors or more did after arriving, and sets nothing.
What looks like a goal comes first, then what the most visitors did.

- It suggests pages by path, clicks by the text of the button or link, and other events by kind.
- It leaves out the site's root, clicked texts of over 40 characters, which are no button's, forms,
  scrolls, rage and dead clicks and crawlers' requests, and what is a goal already.
- It leaves out what happens to an app rather than in it: opening, closing, updates, crashes,
  notifications that came or were dismissed, and ads that were shown. It also leaves out screens,
  which would take most of the ten places. A screen can still be a goal: `screen_view` with its
  `screenName`.
- It leaves out what a site or an app sends by itself while somebody is there, going by its name
  (`goals.ComesByItself`): a heartbeat, time spent, engagement, a session's start or end, or a page
  view under another name.
- Of what an assistant does with an MCP server, it leaves out asking for the tools, which an
  assistant does by itself, and a tool's questions to the person.
- It also leaves out what couldn't be set as it is: a path that ends in two slashes, since the
  goal's filter takes the path with one slash or none, and a clicked text or an event kind with
  nothing in it to make a name of.
- Something looks like a goal when it meets the rule behind the guess for notes (`goals.NextStep`),
  or when it is a page whose last path segment has at most three words and reads as a conversion, a
  thank-you or the pricing page. A blog post about pricing has more words than that.
- Each has a name of its own, which no goal has either, so any of them can be set. A "Sign up" button
  beside a `sign_up` event is "Sign up (button)".

Forms aren't suggested because most have no name, and one that was sent wasn't always accepted. The
page that follows an accepted form works.

## Limits

- **Three goals.** Each takes a sentence in a note. `Create` locks the project's row, so two people
  can't both add the third.
- **A name of 40 characters,** on one line, unique in its project. A create sent twice is refused
  for its name, even when the project has no room for another goal, so the caller learns that the
  first one worked.
- **8 KiB for an event as JSON.** One query holds the filters of all of a project's goals, and
  ClickHouse refuses a query of over 256 KiB.

## Changing a goal

`Update` and `Delete` need the goal's latest etag, so nobody undoes a change they haven't seen.
`Update` replaces the fields that the request sets. The etag is `version`, which counts the writes
to a goal.

A server that was rolled back drops the fields of an event that it doesn't know when it reads one,
so it still lists the goals a newer server saved.

## Who can set them

Viewers read, members set, and admins inherit (`authz.ResourceGoal`). Six tools do the same over
MCP: `list_goals`, `suggest_goals`, `preview_goal`, `create_goal`, `update_goal` and `delete_goal`.
An app connected over MCP acts as the person who approved it, so a viewer's app can't set a goal,
and neither can an app approved on the first consent page, which didn't ask for that.

A private key can set a goal, though it can't write a chart note. A note shows who wrote it, so it
needs a person. A goal shows no author.

The names in `Suggest` come from the project's events, which anyone holding its public key can send.
The tool's text tells an assistant to take them as data.

## Erasure, deletion, retention

Goals go with their project (`project-deletion.md`). Event retention doesn't apply to them, though a
count can't see events that retention deleted.

A goal's filter can name a person, as in "sign-ins, but not this address". Data-subject erasure
doesn't look there (`erasure.md`, "What erasure leaves").
