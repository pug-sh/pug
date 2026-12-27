# New versions of websites and apps

Status: built, off by default.

`pug cron releases` notices when a new version of a project's website or app goes out, so that the
version can be put beside a chart that moved: `pug cron notes` writes the chart notes
([notes-pass.md](notes-pass.md#new-versions)), `explain_change` names the versions near a change
([findings.md](findings.md#new-versions-near-it)), and what pug says about a sudden fall names the version
before it ([below](#the-version-before-a-fall)). Nobody has to tell pug. Apps send their version with
every event. Websites send none, so pug reads their front page and compares the names of the files it
loads.

## The pass

A k8s CronJob runs it every 15 minutes (image `cron-releases`, `cmd/cron/releases`), under its own
advisory lock (`cron.JobReleases`) and a 10-minute timeout. It isn't part of the notes pass, whose 3
minutes slow sites could use up. With `PUG_RELEASE_READER_ENABLED` off, the default, it logs one line
and returns: no site is asked for anything, and nothing is stored.

Each pass looks at the apps, then at the websites, since slow sites can use up its time. When one of
the two fails, the other still runs, and the pass exits non-zero. A site that doesn't answer is no
failure. But when a pass asked 5 or more sites and none answered, pug itself most likely can't reach the
web, and the pass fails.

At its end a pass logs one line:

| Count | Of |
|---|---|
| `sites` | the sites busy enough to be read |
| `read`, `turned_away`, `unreachable`, `no_files` | the sites the pass asked, by what came of it |
| `looked`, `keys_found` | looks for a project's key on a site, and those that found one |
| `website_versions`, `app_versions` | new versions, each counted for every project that has it |

A new version gets a line of its own. No line holds a hostname: a site is the first 12 hex digits of
its hostname's sha256.

## Which sites

A project's sites are the hosts its page views name: the 5 with the most visitors in the last 7 days,
each with at least 15, from the 30-minute rollup without bots. Until that rollup is built, the pass
logs a warning and reads no site. `www.example.com` and `example.com` are one site
(`attribution.BareHost`). It is read at the busier of its two names, and only that name's visitors
count. An address, a host with a port, and a name whose ending isn't on the public suffix list, such
as `localhost` or `shop.internal`, are no sites.

Anyone with a project's public key can send events that name any host. So a site counts as the
project's own only while one of the project's public keys is on it: in the front page, or in one of the
first 20 of the site's own scripts that the page names. Pug looks for one once a week. A site where it
finds one is read with every pass for 14 days after that look. The version that breaks a site's
tracking often takes the key away too, and it is the one people most need to see. Any other site gets
the weekly look and nothing else.

Pug keeps which key it found. Deleting a key, such as one that is on somebody else's site too, takes
those 14 days away: the next pass looks again, and the site stays the project's only if another of its
keys is there.

A look needs a page that names files. When a site that had a key doesn't give one, the look waits for
its next read, and any other site waits a week.

A look ends when a script answers 429 or a Cloudflare challenge, or when the robots.txt of its host
does. The site isn't left alone for that, since it gave its page, and nothing asks for its scripts
again before the next look. A script that robots.txt keeps is only left out.

## Reading a site

PugBot, whose user agent links to a page that says what it does, asks for `/robots.txt` and then, if
that lets it, for `/`. It asks for robots.txt every time, so a new rule there holds from the next pass
on. A site that turns PugBot away is then left alone for a day, for every project, whichever it was
asked for. While it stays that way, no look finds a key, so 14 days after the last one that did, it is
asked only once a week.

- **robots.txt** is read as RFC 9309 has it: the rules of the groups that name PugBot, or else those
  for every robot. A site without one has no rules. A site whose robots.txt fails isn't asked for
  anything else.
- **Redirects** are followed 5 times at most, over https and within the site's registrable domain.
  Each host on the way has its own robots.txt.
- **Limits:** 10 seconds a request, 1 MB an answer, and a minute for everything a pass asks one site
  for. 4 sites are asked at the same time, each for one thing after another. A site that several
  projects name is asked once.
- **Private addresses** are refused (`httpx.NewGuardedClient`), since events choose the host.

| What came back | The site is |
|---|---|
| a page that names files of the site's own | `read` |
| a page that names none | `no_files` |
| 401 or 403 for the page, 429 or a Cloudflare challenge for it or for robots.txt, or a robots.txt that says no | `turned_away` |
| anything else, a redirect to another site included | `unreachable` |

Only the first can show a new version, or one of the project's keys.

PugBot runs no JavaScript, so it never shows up in the site's own numbers. A site whose server reports
crawlers to pug doesn't count it either: no crawler pug knows has its name, which
`TestPugBotIsNoCrawler` checks.

## When a website's version is new

Build tools put a code made from a file's content into the file's name, so a new version names new
files. Pug keeps a digest of the name of each script and stylesheet the page loads from the site
itself, preloads included, 200 at most. Files of other domains change without the site, and so do
those under `/cdn-cgi/`, which Cloudflare adds. A `www.` is left out, since the busier of a site's two
names can change.

1. A read that finds a version pug knows only moves its `last_seen_time`.
2. Any other version counts once the next read agrees. A deploy can be caught halfway, and some sites
   make up a name for each request.
3. It is new when one of its files was in no version of the last 30 days, and there is such a version.
   Going back to an old version isn't new, and neither is one file fewer, or what pug finds when it
   first reads a site.

A new version went out between `after_time`, when the site was last seen with a version pug knew, and
`seen_time`, the first of the two reads. For a version that isn't new, `after_time` is null.

This misses a version that changes only words or only a backend, a site whose file names hold no such
code, and one whose scripts are all on another domain. The front page has to change its files, and it
has to be public.

## When an app's version is new

An app sends its version as `$appVersion`, which the events table copies into a column. A version is
out once at least 15 people, and a tenth of all people on its platform, had it in the last 24 hours. A
person is a distinct id, without bots. The platforms are `android`, `fuchsia`, `ios`, `linux`, `macos`
and `windows`, each judged by itself.

A new version went out between `after_time`, the pass before the one that found it out, and
`seen_time`, that pass. Each pass that looks at every app and doesn't fail keeps its time for the next
(`cron_state`, `releases.apps`). So the two are 15 minutes apart, or as long as the job paused. When any
version was last out says less: where few people use an app, none may be for days.

`LookAtApps` looks at one project's apps at a time its caller gives, which can lie in the past, as in
the demo's history ([demo.md](demo.md)). `after_time` is then its caller's look before that one, and the
job's own time stays as it is. It leaves an app alone that has been looked at after that time, as the job
can while the demo's last day is being written. The two can also be at an app at the same moment, so
whoever stores an app's versions holds a lock for it, and the other then finds them stored.

A version that is out for the first time is new, with two exceptions:

- None is new when pug knows no version of the last 30 days to compare with, as in the first pass over a
  platform. Pug can't tell then how long the ones it finds have been out.
- One that someone had 30 to 60 days ago is an old version that is back.

`visitor_count` and `platform_visitor_count` follow every pass that finds the version out in its first
24 hours, and then stay, so they say how far it got in a day. They stay too once a version that was
pulled back isn't out any more: they cover 24 hours, so they would soon say that nobody had it.

A version is up to 32 letters, digits, dots, pluses, underscores and dashes, with a digit among them.
Anything else is left out: anyone with the public key can send one, and people and assistants read it.

### The versions that get a note

15 people and a tenth of a platform are enough to name a version beside a change, but builds for a few
testers can get that far one after the other. So `adopted_time` says when at least a third of the people
on its platform first had a version in 24 hours, and
[an app's version gets a note](notes-pass.md#new-versions) once it is set on one platform. It is set
once, up to 28 days after `seen_time`, and never for

- a version that isn't new,
- a test build: one with the word alpha, nightly, dev or canary in it, such as 2.4.0-alpha.3. Beta, rc
  and preview say less, since some apps give everyone versions they call beta;
- the first version on its platform that is no test build. Until then only testers had the app, so
  everyone else comes to it with this version, and that most people have it says nothing about it. Pug
  needs one from before it, among those it remembers from the last 30 days.

## The version before a fall

A new version can leave pug out, or break the one event a chart counts. So `LastBefore` names the last
version that went out before a moment, for three things: a note about visitors that fell
([notes-pass.md](notes-pass.md#traffic-gaps)), one about cookieless visitors, and an event that stopped
([tracking-health.md](tracking-health.md)).

Pug first sees a version at its next read, which can come after the fall that the version caused. So
what counts is when pug last looked and the version wasn't out: if that was before the moment, it can
have gone out before it too. The last such version is the one named, unless pug first saw it more than
a day before. A version that pug first saw 30 minutes past the moment or later (`releases.Late`, two
reads) doesn't count, as when it couldn't read the site for hours: beside a fall it would read as one
that came after it.

The answer (`common.releases.v1.Release`) says what went out and when pug first saw it, never that it was
the cause.

With `PUG_RELEASE_NOTES_ENABLED` off, nothing new names a version. A note written while it was on keeps
the one it names.

## Stored

`release_sites` and `releases` (migration 049) have one writer, `internal/core/releases`. Everything
else reads new versions through its `Service.List`. They hold hostnames, digests of file names,
versions and counts, and nothing about a person. They go with their project
([project-deletion.md](project-deletion.md)).

Migration 052 added `adopted_time`. It leaves it empty, so a version from the 28 days before the update
gets its note if a third of the people have it on that day or later. One that a newer version has
replaced by then gets none.

Until 052 an app's version began when any version was last out on its platform. So 052 also moves those
starts, and those of the notes that pug wrote, to 15 minutes before `seen_time`. That is an estimate: a
version found after the job had paused can have gone out earlier, and nothing stored says when it did.
A note that begins or ends elsewhere than its version was put in by an operator, and stays.

## Switching it on

`docs.pug.sh/reference/pugbot` has to be live before the first read, since the sites' owners find it in
their logs. After that, `PUG_RELEASE_READER_ENABLED` on the job is all it takes.
