# Ideas

Status: built. `dashboard.ideas.v1.IdeasService`, `shared.ideas.v1.IdeasService`, `pug cron ideas`,
`internal/core/ideas`.

An idea is a guess about why people come back or reach a goal, such as "people who invite a friend
on their first day come back in the second week more often". A project's team writes ideas down, and
pug tests them on what its visitors did. Once a week it also tries by itself what many of them did.
When the team then gets more people to do something, pug says each night whether that works.

Counting is the easy part. People who do anything at all are keener than those who don't, so nearly
everything looks good at first sight. Pug compares those who did something with people like them who
had been just as active and hadn't done it. That still doesn't prove that one thing led to the other,
since they may have had another reason for both.

## What an idea is

An idea has an event and an outcome. The event is what a goal has (`goals.md`, "What a goal is"), so
an idea can become a goal as it is. Landing on a page isn't opening it either, and an idea about any
page is about the next one, since everybody lands on one.

There are two kinds of outcomes:

- **Coming back in the second week**, 7 to 14 days after the first visit. It is tested on new people.
- **Doing an event on the same day**, such as a goal's. It is tested on visits: one person on one day,
  new or not, with or without cookies.

An idea can be renamed, but what it says can't change, or one could bend it until it holds up. The
same idea written down twice is one, whatever order its filters are in.

## Who counts

Somebody arrives with a page view, an app's screen or the opening of an app. Distinct ids that belong
to one profile are one person, and bots are left out. What somebody does counts from when they
arrive until they reach the outcome, or until their day is over. A new person's first day is 24 hours
long, and a visit ends at midnight.

Days and months are the project's own, by its reporting time zone, as in its charts. A visitor without
cookies gets another id at midnight UTC, whatever that zone is, so one who is there then counts as two.

For coming back, some people don't count:

- Visitors without cookies, whom pug can't recognize the next day.
- Whoever came in the last 14 days, since their second week isn't over.
- Whoever came in a project's first 28 days. Everybody looks new then, also those who had used it long
  before pug was there. The days start once the first 1 in 100 of its people have come, or a few
  testers before the launch would use them up.

For an event on the same day, visits of people who had done it on an earlier day don't count. Whoever
signed up last week can't sign up again, so every page that customers read would look bad. Without
cookies pug can't know that, and the test says how many such visitors there were.

## Who is compared

At the moment somebody does the thing for the first time that day, the others are all those who had
been as active by then and hadn't done it yet. That means two things.

They are in one group: they came in the same month, on the same system, and on a website from the
same source. For an event on the same day they also both came for the first time, or both had come
before.

And they had taken as many steps, in as many stretches of ten minutes. The more steps somebody has
taken, the less one more tells, so up to nine each number is a class of its own, and from ten on the
classes get wider.

Whoever does it later that day is one of the others until then. Those who stay longer have more
chances to do it later, so without them only the less keen would be left, and anything at all would
hold up.

**Each of the others counts once for every step they took while they were as active**, since each step
is a chance to do it. Landing on a page isn't one. Keen people take more steps. If everybody counted
once, those who did it would be a little keener than the others, whatever it was, and beside something
that works strongly that is enough to hold up.

**An idea whose event has filters** is compared within its kind of event. Beside those who opened the
pricing page are people who had opened as many other pages by then, and beside those who took one
lesson are people who had taken as many others. Whoever presses anything is keener than whoever reads,
so beside any other step every button would look good. Each of the others then counts once for
everything of its kind they did. Some filters leave hardly anybody who did something else of the kind,
fewer than a tenth of those who did it. The others are then those who had been as active in any way, and
keen people count again. `others_same_kind` says which others a comparison has.

**Coming back has a second comparison**, over the whole first day. It is with those who never did it
that day and were active in as many stretches of ten minutes, each counted once for every step of that
day. So whoever went no further than the page they landed on isn't among them. They had no chance to do
anything, and they come back least. For those who did it, a stretch that holds nothing else doesn't
count. An idea has to be ahead in both comparisons, and one of them is enough to say no. When they
contradict each other, it depends on which one shows a lead:

- **Only the whole day does, by a quarter or more.** Pug can't tell. It is so with something that ends
  a visit, such as signing up. Whoever does it does less afterwards than the others at that moment. If
  they were leaving anyway, the whole day is the fair comparison. If they left because of it, the
  moment is. An idea that works in the first case and one that means nothing in the second give the
  same numbers, so more people don't help either. They only help while that lead isn't clear yet. A
  smaller lead contradicts nothing: over the whole day, what people mostly do late in a visit is a
  little ahead, whatever it is.
- **Only the moment does.** It only shows who is keen. Whoever does it goes on to do more than the
  others that day, as keen people do. It may be the action that kept them there, but a wrong yes sends
  a team after the wrong goal, and a wrong no costs it one idea.

To go the other way, an idea has to be behind in both as well, and over the whole day also where each of
the others counts once. Those who only landed are among them then, except within a kind, where the others
are those who did something of it. Anybody can do something as they leave, but nobody leaves twice,
however many steps they take. So whoever does that would look worse than they are.

**What comes by itself**, such as a push or a renewal (`events.passive`), is nothing that people do. In a
test it is neither an arrival nor a step, so it makes nobody more active. An idea can be about it all the
same, but then a step is no chance for it. It comes while people are away, mostly after the last thing
they did that day, and beside everybody who had done as much and then went on, it would look bad, whatever
it does. So the others are those who had been as active, then took no step for as long, and hadn't got it
by then. How long is in classes, each twice as wide as the one before, and in each of them it is as long as
those who got it had waited on average. Each of the others counts once, also over the whole day, and there
those who only landed are among them.

It is the same for one push among others, though the idea has a filter then. Whoever presses anything is
keener than whoever reads, but getting a push is nothing that anybody does. And those who got as many
others got them at other times, mostly long after they had left. Beside them, a welcome that does nothing
would look many times as good as it is.

An app can send such an event as something that people do, or the other way round (`$passive`). For each
idea, pug goes by what it was for most people.

**Two known limits.** Pug sees how keen somebody is only by how much they do. What keen people pick more
often than others who have done as much looks good, though it means nothing. So do pushes, when it is
mostly keen people who allow them. And of something that more than half of all visitors do, pug may say
that it can't tell, since hardly anybody keen is left who never did it that day.

Each class of a group weighs as much as it holds of those who did it. In one with fewer than five
others a share would be chance, so those who did it there are left out.

## What a test says

The difference between the two shares has a range that it lies in most likely. By how much somebody
is ahead is measured by the others' share, or by how many of them didn't reach the outcome where more
than half did.

| Verdict | When |
|---|---|
| Holds up | The range is above zero, they are ahead by a tenth or more, and they are ahead in each third of those who did it. |
| Not the whole time | The same, but they aren't ahead in each third. |
| Goes the other way | The range is below zero, and they are behind by a tenth or more. |
| Only shows who is keen | The range rules out that they are a quarter ahead, though they look ahead beside everybody who didn't do it. |
| Makes no difference | The range rules it out, and they don't even look ahead. |
| Can't tell | Only for coming back: over the whole day the range is above zero and they are ahead by a quarter or more, and at that moment the range rules that out. |
| Almost everybody does it | Clearly more than 8 in 10 do, so too few others are left. Of a few people all can have done it by chance. Once it isn't so any more, the idea is open again. |
| Needs more people | Fewer than 30 of those who did it have others like them, or less than half of them do, or a range is still too wide for an answer. |
| Stopped holding up | It held up before, and now it only shows who is keen, makes no difference or goes the other way. |

Somebody may have made a goal of an idea while it held up. So `held_up` stays set from then on, whatever
a later test says.

An idea that needs more people says about how many have to do it, and about when that many will have.
It says so only when what pug reads can give an answer then, and names no day that is more than a year
away.

## Luck

Of a hundred ideas that mean nothing, a few look good by chance. Four rules keep that rare:

- **The more ideas a project tries for an outcome, the wider the range.** The first idea has one that
  luck gets past in 5 of 100 cases, and `n` ideas share those 5. An idea keeps the number it had when
  it was written down (`tried_count`). A deleted idea still counts as tried, and pug knows it by a hash
  when somebody writes it down again.
- **After an idea's first test its range is 1.4 times as wide.** Pug tests it again every night, on
  mostly the same people, and each night is another chance for luck. In a simulation of a year of
  nights, ideas that mean nothing held up on some night in 13 to 17 of 100 runs without this rule,
  and in 2 to 3 with it. The price is time: a true idea is found later, in a small project by months.
- **Whoever came after an idea was written down counts alone** as soon as there are enough of them
  for an answer. Nobody can have looked at them before.
- **A verdict stays until the numbers say otherwise just as clearly.** It would go back and forth from
  night to night.

## What is read

A test looks at the last 90 days. Only an idea that still needs more people gets a year, which takes
four times as long to read. Whatever is older never counts.

One query counts everybody, so `arrival_count` and `reached_count` are exact. A second one reads what
a sample of them did, at most 300 steps each. What came while they were away has a limit of its own,
300 as well, so an idea about a push changes nothing for the others. An event that is stored twice is
one step. Who is in the sample goes by a hash of the person and the day, so it is the same people every
night. It has three parts:

- Of those who did it, up to about 1,900 who reached the outcome and as many who didn't.
- Ten times as many of everybody. Only those who had been as active are any use, and they are few when
  people do the thing late in their day.
- For an idea with filters, as many of those who did something of its kind.

Those are the numbers for the first idea about an outcome. A later one has a wider range, which takes
more people, so its numbers grow with it. Up to 20 ideas about one outcome are read together.

Every query runs under the limits of an insight query (`insights.md`), through `Executor.EachRow`.
Two more limits keep tests from filling a server's memory:

- One read holds at most 300,000 people, which take about 100 MB. When it would be more, fewer are
  read of each part. How many are in a sample is partly chance, and some people can come between the
  two queries, so there is room for a few more than expected. The test fails when even more come.
- All tests on a server share that room. A test that finds it taken waits, and fails only when its
  time is up. The idea then keeps the test it had, and the nightly job, which has a room of its own
  and does one read at a time, never has to wait.

A comparison keeps only the groups in which somebody did it. The names of systems come from events,
which anyone holding the project's public key can send, so there can be as many as there are visitors,
and one can be about a single person. So a test names ten at most, and only those on which at least 15
of the people it read did it. Whoever did it on several days is one of them.

## Testing

`Test` tests one idea now and has 55 seconds, since the app waits a minute. Whoever asks for the same
idea meanwhile waits for that test. When another server or the job stored one first, or one of a later
time is there, that one stays and is the answer. A test that fails leaves the idea the one it had.

## The nightly job

`pug cron ideas` tests every project's ideas on the people of one more day. A k8s CronJob runs it every
hour (image `cron-ideas`, `cmd/cron/ideas`), under its own advisory lock (`cron.JobIdeas`) and a
45-minute timeout. A project has its turn in the first run after its own midnight, when the last of its
day's visits are over, and most runs have little to do. Where the job runs once a day, every project has
its turn then. Schedule it only once every server has the version that brought the job. One from before
it stores a test without taking the job's mark away (`attempt_time`, below), so that idea would come last
for one more night.

- Each idea has one turn a day. It is left out when it was tested since its project's midnight, since
  nobody new counts before the next one, and also when the job tried it in vain since then. So a run that
  was missed or ran out of time is made up for by the next one.
- The ideas untested for longest come first.
- It lists the ideas once, when it begins. One that was tested or deleted before its turn, or whose
  project was deleted, isn't read any more. When somebody tests an idea while the job does, the test that
  was stored first stays, and the job is done with that idea.
- When somebody changes a project's time zone before its turn, the next run tests its ideas, by the new
  one. An idea that was tested since the new zone's midnight has its next turn after the one that follows.
- Ideas it tried in vain come after all others, the longest untried first. A few that run into the 2
  minutes would otherwise take its time every night. It marks the ideas that it reads next, and only
  those (`attempt_time`), and a stored test takes the mark away, also one that somebody asked for. So an
  idea that brings the whole job down keeps the mark too, and the others have had their turn before it
  does so again.
- A project's ideas about one outcome are read together, up to 20 at a time, those it tried in vain
  apart from the others.
- It runs one query at a time, on a quarter of ClickHouse's cores and for at most 2 minutes, since
  nobody waits for the answers. A query's memory is an insight query's
  (`PUG_INSIGHTS_MAX_MEMORY_USAGE`).
- It starts nothing in its last 10 minutes. What is left waits for the next run.
- An idea that can't be read or tested is logged and keeps the test it had, and the others go on. The
  run fails when not one could be tested. It doesn't fail when their projects only had too much for one
  query, since nobody could do anything about that at night.
- When the lock's connection breaks, the run goes on without the lock and fails at its end. A second
  one that starts meanwhile has the same ideas to test. Each leaves out what the other has tested or
  marked by then. The time below never goes back.

After the tests it looks at what the projects try ("What a project tries"), and then it searches ("What pug
tries by itself").

At its end it logs how many ideas were tested, how many failed and how many were left. It stamps when it
began (`cron_state`) if it tested an idea, or if there was none to test, not even one that was tried in
vain earlier that day. Any other run can't tell whether the job works. `List` returns the time as
`nightly_test_time`. It says only that the job works: when an idea was tested is in its own test. Where it
is unset or days old, the job doesn't run or tests nothing, so ideas are tested only when somebody asks
for it, and the app says so.

## A few people who got there

Most projects have too few people for any answer. Until they have enough, `ListJourneys` shows a few who
got to an outcome, each with what they did before, and that is where somebody gets an idea of their own.
It stores nothing (`journeys.go`, and `journey.go` for what is told of a visit).

**Who is shown.** It looks at the last 90 days.

- **Coming back:** new people who came again 24 hours later or after that, with their first visit. Those
  who did so in the second week are first, and then whoever came last.
- **An event on the same day:** people who did it for the first time ever, on a day on which they had
  come, with the visit on which they did it, until then. Whoever did it last is first.

It never begins with whoever came back most often. In a small project that is the team itself, and it was
also there first, so it comes at the end. Who reached an event, and when, is the same as in a test
(`addReached`). Unlike in a test, people of a project's first 28 days and of the last 14 are there too, since
nothing is compared.

**Only one visit is told** (`visited`). Somebody can come several times that day, and the app links to the
visit, so whoever follows the link finds there what the list says. A visit from before midnight is told from
its first page or screen on. What a server sent knows no session. It is told with the visit in the middle of
which it came, though the page of that visit doesn't show it. When that is how they reached the event, or when
it came while they were away and on no visit of theirs, it is the last visit before it, with what a server
sent in between too. It isn't known which visit it was where a server sent the page with which they first
came, or for an event all pages of that day and the event itself. Then it is all of their first 24 hours, or
that day until then, and there is no session.

**What is told of it** is at most four things, in the order in which they first did them, each with how many
times. Left out is:

- Where they landed. It is in `arrival`, with the channel, the referrer and the campaign.
- What a site or an app sends of itself, and what doesn't say what somebody did: `goals.NotSuggested`,
  `goals.ComesByItself` and `silent`. So are buttons, pages and screens without a name, and any with an
  email address in it.
- What came while they were away, such as a renewal (`events.passive`). A page view with that mark isn't
  coming, coming back or opening the page either. Another outcome that comes by itself, such as a payment,
  counts all the same.
- Signing in and out, which only leads to what somebody wanted, and buttons that only answer or go on, such
  as "OK" and "Next" (`signingIn`, `onlyAnswers`). Pug knows these words in English only. A cookie banner's
  buttons are known by their `id` and `class`, in any language (`cookieBanner`).
- What more than 9 in 10 others do too. When the outcome is coming back, the others are the 200 people who
  came last, with their first 24 hours. When it is an event, they are 200 visits of the last 28 days, with
  cookies or without. Where hardly anybody accepts cookies, fewer than ten such people come, and then they
  are visits for coming back too. With fewer than ten of both nothing is left out for this.
- What came within a second of something that says more, each time. A button's event says more than the
  button, a page's event more than the page, and a button more than the page it opens.

When more than four are left, events come before pages, screens and buttons, and then what about half of the
others do, which tells people apart the most. Those of whom nothing is left come last, with only how they
came.

**Pages.** All pages together have 40 people at most. They show the list as it was when the first one was
asked for, which the token says. Whoever came later isn't on it, and an event that came in later doesn't
count, however long ago it happened (`storedBefore`). So nobody is on two pages or on none. One thing isn't
kept: whom it looks at for coming back is found in `distinct_id_activity_states`, which doesn't say when an
event came in. A late one can change that, mostly where more than 200 people came again. After a day, or
after an update of pug that tells something else of people, a token goes on in the list as it is by then.
Then somebody can be on two pages, and the app shows them once, or on none.

**It names people,** so it takes the right to read profiles as well as the one to read ideas, and nothing
of it goes into logs. Visitors without cookies are never on the list, and count only where the others are
visits: that mode promises that nobody is singled out. Whoever was deleted isn't shown either, though their
events may still be there.

Each call reads the events again, since a first day can still be going on. An event needs six queries, and
coming back five, or six with visits. Then each person on the page is looked up. People are found first and
their ids put into the next query, which then reads only what is theirs. ClickHouse takes no query of more
than 256 KiB, so somebody with more than 100 ids is left out, and where all of them have many, fewer than
200 are looked at. Of a visit at most the first 2,000 events are read.

## What pug tries by itself

Few teams write an idea down. So once a week pug tries what people did anyway, in one search for coming
back and one for each of the project's goals (`search.go`). What it tries is tested like any idea, and
`ListSearches` returns all of it: what holds up, what doesn't, and what pug can't say yet.

**What it tries** (`candidates.go`) is the events of a kind, the pages and the buttons that 100 people or
more did within a year, in at most 8 in 10 arrivals, if somebody still did in the last 30 days that count.
People are counted for this, since an arrival is a person's day when the outcome is an event: a page that
somebody on the team opens every day would soon have 100 of those. A visitor without cookies is somebody
else each day here too. An app's screens aren't among them, as with the suggestions for goals. It leaves
out:

- **What nobody can be asked to do** (`askable`, `unasked`). That is what isn't told of somebody's day
  either, such as signing in, a cookie banner's buttons, and a push or anything else that came while they
  were away. Beside that it is what others do, what went wrong or was called off or undone, and buttons that
  mean something only where they stand, such as "Save". Names say most of that, and only English ones, so
  some of it gets through.
- **What the project has as an idea of its own** for this outcome, since that is tested every night.
- **Another name for the goal**, such as the button that somebody presses to sign up, or for something
  that is tried already. Two things are one when 9 in 10 of those who did either did both. The event
  stays, and otherwise the page rather than the button.
- **Whatever doesn't fit in 60**, since each thing more makes all of them need more people. Events have
  their places first, then pages and then buttons. What was tried before keeps its place among them, and
  then what most people did comes first.

**Luck** has more chances here than with an idea that somebody wrote down, since there are many things
and a search every week. Everything that was ever tried for the outcome counts, by the team or by pug,
and all that is new in a search counts as tried at once. And the range is 1.4 times as wide from the
first search on, as it otherwise is in an idea's later tests. In simulated years of weekly searches,
something that means nothing then held up at some time in fewer than 3 of 100 projects. A narrower range
didn't keep to that.

**When nothing has an answer yet**, a search says how many people it takes until the first of these things
has one, and when that many will have come (`estimate.go`). It goes by what it will try then, so also by
what fewer than 100 people have done so far, and names no number before 100 will have. A thing that half of
all people do has its answer first, and then only how many reach the outcome counts. Most ranges come out
wider than these numbers alone make them, by a factor that was measured: 9 in 10 of the first answers come
by the day that was named. The price is that it names none in about half of the projects that do get an
answer within a year.

**What it is good for otherwise.** What doesn't hold up for one outcome can still be needed for another, so
every idea and every find says two more things (`finds.go`):

- **Which goals it is a step to**: half or more of those who reached one had done it before. A search
  stores that of everything it found, whether it tried it or not. Who can't buy without opening a product
  shouldn't read that opening one isn't worth anything.
- **For what else it holds up.**

**What is stored.** A find is a row of `ideas` with a `delete_time`, as one that somebody deleted, so that
nothing takes it for one of the project's. Writing it down makes it the project's own, with its id, its
date, its test and the number it was tried as. Deleting that leaves only its hashes, as with any idea, and
the next search may try it again and goes on from its last test. `found` says that it was never the
project's own, and such a row doesn't count as tried for the ideas that the team writes down. Postgres
works that out: a find has had its `delete_time` from the start. So it stays right when an older server,
which doesn't know of `found`, takes a find over as if somebody had deleted it. `idea_searches` has the
last search for each outcome, and a find counts as listed while it was in that one. A search stores
everything in one transaction, or nothing when it couldn't read something, and `ListSearches` reads at one
moment, so what was found is never listed beside another search's counts. What no search tried for a year
is deleted. Everything about a goal that is gone goes in the job's next run (`ForgetGoals`), also when
nobody searches any more.

**When.** The nightly job searches after its tests (`SearchPass`), for each outcome in the first run
after the seventh midnight since its last search. An outcome without a search, such as a new goal, has
its first one in the next run. Those without one come first, then the longest ago. The rules for what
fails, for the last 10 minutes and for two runs at once are the same as for the tests. A project is left
alone on the day it was made. `PUG_IDEA_SEARCH_ENABLED` off, the job tests and doesn't search, and
`ListSearches` says that nobody searches (`searching`) once the last search is two days ago.

A search looks at the last 90 days and then at a year, as a test does, after two queries over the whole
year: who came, and what they did. With four threads that takes 10 to 20 seconds in a big project, and about
one in most.

## What a project tries

Somebody has changed something so that more people do what an idea is about, or what pug found, and presses
"See if it works" on it. `StartTry` notes when (`try.go`). What pug found becomes the project's idea with
that, if there is room for another. One try runs at a time for each outcome, or nobody could tell which of two
it was that helped, so beginning one ends the other. `StopTry` ends it without another. An idea keeps all its
tries.

Both calls name the try that they end, since a page can be older than what a colleague has begun since,
and nobody there has agreed to end that. `StopTry` changes nothing then. `StartTry` is refused
(`IDEA_TRY_RUNNING`): at once, before it counts anybody, and again as it stores the new try, for what
began while it counted.

Every night pug answers two questions about it, until there is a result.

**Do more people do it?** (`more.go`) It sets those who came since the try began beside those who came in the
four weeks before that day. Whoever came earlier on the day itself is in neither. For coming back somebody
counts once their first 24 hours are over, and a visit once its day is. All of this has to be so:

- The try has run for a week. A day says little, and weekends are unlike other days.
- Ten people or more did it since. For a goal the shares are of visits, and one person who looks at the new button
  every day soon has ten of those.
- The share of those who do is higher by a quarter or more than it would be if each system and source did it as
  often as before. An ad can bring people who would have done it anyway.
- That is more than chance, also beside how far the shares of single days lie apart, which is more than chance
  alone makes them.

Then it stays so until no more of them do it than before.

**What is new in those four weeks** would always look as if more people do it, because nobody could do it earlier. So
the weeks before begin in the hour by which 1 in 10 of those who did it in them had, when that took longer than a
quarter of that time (`possibleFrom`). The very first of them would be too early: somebody always tries a thing out before
everybody gets it, and some clocks are slow. What came on the last of those days belongs to the try, as if it had come
on the day itself: all four weeks stay, and more people do it. In a simulation of something that ten or more people a day
do, launched two days or more before the try and then left alone, pug said wrongly that more of them do it in up to
100 of 100 tries without this rule, and in 2 at most with it. Two things still look like more people: what reaches more
of them day by day as the try begins, such as an app's new version, and, in a small project, what the team tried out
so often that it makes up more than 1 in 10 of all who did it.

A server that keeps events for less than a year can delete the weeks before while a try runs. Once all of them are gone,
what pug last said of them stays: their numbers, and whether more people do it. Until then it goes by what is left. New
people who came again count there from their first event that is still stored.

**Do those who do it get there more often?** That is the test of an idea on those who came since, of them alone. The
range is that of a project's first idea, 1.4 times as wide from the first night on.

| What came of it | When |
|---|---|
| It works | More people do it, and it holds up: on the first night on which both are so. |
| It didn't help | For two weeks it only showed who is keen, made no difference or went the other way. |
| Pug can't tell | For two weeks the two comparisons contradicted each other, or almost everybody did it. Or a year is over. |

- **Why two weeks.** In a simulation, pug gave up on up to 14 of 100 tries of something that does help when one
  such night was enough, and on 3 at most when it took 14 of them. So two weeks are 14 nights on which pug looked
  (`ending_nights`). One on which it couldn't adds nothing, and `expected_time`, which says when it will be sure,
  moves on by a day. Another verdict in between begins them anew. The answers that end a try count together, and
  the last one says what came of it.
- **When it holds up but no more people do it,** the try stays open. Nobody was brought to do anything, so
  nothing was tried yet.

**When there will be an answer.** From its first moment on a try says how many have to do it and about when they
will have: at the pace of the weeks before and since, or of the time since alone once more people do it, or when nobody
is left from before. With so many an answer is about as likely as not. With the number that makes it sure, as an idea
has it, hardly any project would see a day at all. It is worked out anew every night, so the day moves. In the
simulation the first one was kept in about half of the tries of something that means nothing, and in 61 to 100 of 100
of something that helps. For an event on the same day it takes half as many people, since one comparison decides there
and not two.

**What is stored.** `idea_tries` has when each one began and ended, and what pug said last, in counts and shares.
Deleting an idea ends its try, and the tries stay with what is left of it: they are there again once somebody writes
the same idea down or pug tries it. A trigger on `ideas` ends it, so that a server from before migration 071 does too,
as during a rollout or after a rollback. Beginning a try locks the idea's row until it is stored, so nobody deletes the
idea in between. When something can't be read as a try begins, nothing has begun and the one before it goes on.

**When.** Beginning one reads the last 90 days, and has 55 seconds as `Test` does. Then it has its turn in the
nightly job (`TryPass`) in the first run after its project's midnight, those that weren't looked at for the longest
first. What can't be read stays as it was until the next night. Once its year is over it ends all the same, with what
pug said last, or a project that has become too big for the query would wait for good. The rules for the last 10
minutes, for two runs at once and for a change of the time zone are the same as for the tests. Once there is a result
nobody looks at it any more, and it stays the project's try until somebody ends it.

## Limits

- **50 ideas.** `Create` locks the project's row, so two people can't both add the last one, and an
  idea that is there already is returned, also when there is no room for another.
- **A name of 40 characters,** on one line, or none.
- **8 KiB for an event as JSON,** as for goals.

## Who can use it

Viewers read, members write ideas down, test and try them, and admins inherit (`authz.ResourceIdea`). It
takes a person who is signed in. `ListJourneys` names people, so it takes `authz.ResourceProfile` too.

Private keys and apps connected over MCP only read them, through `shared.ideas.v1` (the tool
`list_ideas`). It says less than the app's API, since an assistant passes on whatever it reads: the two
shares come only with a verdict that compares them, and where nobody counts yet it says that instead of
`NEEDS_MORE_PEOPLE`. `ObstacleTo` decides when that is, by the same rule as the app's page. It goes by
the last test: nobody counts until a later one has run. What the project tries isn't in it yet, and isn't read
for it either (`ListWithoutTries`).

## Erasure, deletion, retention

Ideas go with their project (`project-deletion.md`). One that somebody deleted leaves a row, for the
ideas that were tried, but its name, its event and its outcome are gone. In their place are two hashes,
one of the event and one of the outcome, each with the project's id in it. When somebody writes the same
idea down again, pug finds the row by them, and it comes back with its date and its last test.

A test holds counts, shares and times, and names nobody: the only words in it that come from events are
the names of systems that at least 15 people had. So it stays when a person's data is erased, and when the
idea is deleted. It can only see the events that retention has left.

An idea's filter can name a person, as a goal's can, and data-subject erasure doesn't look there
(`erasure.md`, "What erasure leaves"). Since what an idea says can't change, somebody on the team has to
delete it.

What pug tried by itself has the path of a page or the text of a button that 100 people or more had,
and none with an email address in it. Its outcome is a goal's, whose filter can name a person. Once
somebody has deleted or changed that goal, the next run of the job takes out everything that was tried for it.
