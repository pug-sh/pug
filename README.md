# Pug

[![CI](https://github.com/pug-sh/pug/actions/workflows/ci.yaml/badge.svg)](https://github.com/pug-sh/pug/actions/workflows/ci.yaml)
[![codecov](https://codecov.io/gh/pug-sh/pug/branch/main/graph/badge.svg)](https://codecov.io/gh/pug-sh/pug)
[![Discord](https://img.shields.io/badge/Discord-Join%20chat-5865F2?logo=discord&logoColor=white)](https://discord.gg/kDNHDWcBHP)

Pug is an open-source product analytics platform. Capture events, identify the
people behind them, and explore behavior through funnels, retention, trends,
segmentation, and user-flow analysis, all surfaced on customizable dashboards.

Built in Go on PostgreSQL, ClickHouse, NATS, and Dragonfly, with SDKs for web,
mobile, and server:

<table>
  <tr>
    <td align="center" width="72"><a href="https://github.com/pug-sh/sdk-browser"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/sdks/web-dark.svg" /><img src="docs/assets/sdks/web-light.svg" width="32" height="32" alt="" /></picture><br />Web</a></td>
    <td align="center" width="72"><a href="https://github.com/pug-sh/sdk-ios"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/sdks/ios-dark.svg" /><img src="docs/assets/sdks/ios-light.svg" width="32" height="32" alt="" /></picture><br />iOS</a></td>
    <td align="center" width="72"><a href="https://github.com/pug-sh/sdk-android"><img src="docs/assets/sdks/android.svg" width="32" height="32" alt="" /><br />Android</a></td>
    <td align="center" width="72"><a href="https://github.com/pug-sh/sdk-flutter"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/sdks/flutter-dark.svg" /><img src="docs/assets/sdks/flutter-light.svg" width="32" height="32" alt="" /></picture><br />Flutter</a></td>
    <td align="center" width="72"><a href="https://github.com/pug-sh/sdk-react-native"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/sdks/react-native-dark.svg" /><img src="docs/assets/sdks/react-native-light.svg" width="32" height="32" alt="" /></picture><br />React&nbsp;Native</a></td>
    <td align="center" width="72"><a href="https://github.com/pug-sh/sdk-node"><img src="docs/assets/sdks/nodejs.svg" width="32" height="32" alt="" /><br />Node.js</a></td>
    <td align="center" width="72"><a href="https://github.com/pug-sh/sdk-go"><img src="docs/assets/sdks/go.svg" width="32" height="32" alt="" /><br />Go</a></td>
    <td align="center" width="72"><a href="https://github.com/pug-sh/sdk-ruby"><img src="docs/assets/sdks/ruby.svg" width="32" height="32" alt="" /><br />Ruby</a></td>
  </tr>
</table>

## Features

- **Event ingestion**: a NATS-backed pipeline that adds location, device, and
  traffic source to each event, and tags bots.
- **Web analytics**: visitors, sessions, pageviews, bounce rate, and traffic
  sources, built from your events with nothing to set up.
- **Live view**: every visitor on a world map, with the event they just sent.
- **Insights**: trends, formulas, funnels, retention, lifetime value, user flow,
  top lists, maps, new and lost people, how often people do something, and the
  busy hours of the week. Filter, break down, and compare any period.
- **Why did this move?**: whether a count is out of its usual range, and which
  sources, pages, and countries changed.
- **Dashboards**: charts and text on a grid. Share one by link, with a password
  if you like.
- **Notes**: mark releases, campaigns, and incidents on every chart. Pug can also
  add notes about surges, new pages, and new versions.
- **Goals and ideas**: say what you want visitors to do, and test your guesses
  about what makes them do it or come back. Pug also tries by itself what many
  of them did.
- **AI and search crawlers**: see which crawlers read your site, and the visits
  that AI products send you.
- **Profiles**: the people behind the events, with their traits and sessions.
- **Alert emails**: hear when your visitors drop or a source sends far more than
  usual, and how your week went.
- **MCP server**: Claude, ChatGPT, or any MCP client can query your data, build
  dashboards, and add notes and goals for you.
- **Privacy & compliance**: cookieless tracking for visitors who decline consent,
  and GDPR/DPDP erasure of a person's events and profile.

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/dashboards-dark.webp" />
    <img src="docs/assets/dashboards-light.webp" alt="A Pug dashboard with revenue by category, key numbers, a map, and a donut chart" />
  </picture>
  <br /><sub><b>Dashboards</b>: charts and text on a grid, with one date range for the whole board.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/live-dark.webp" />
    <img src="docs/assets/live-light.webp" alt="Pug's live map flying between visitors around the world" />
  </picture>
  <br /><sub><b>Live view</b>: who is on your site now. Click a visitor to fly to them and see their session.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/overview-dark.webp" />
    <img src="docs/assets/overview-light.webp" alt="Pug's overview page with visitors, sessions, pageviews, bounce rate, and notes on the chart" />
  </picture>
  <br /><sub><b>Overview</b>: built from your events as they arrive, with the previous period and notes on the chart.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/explain-change-dark.webp" />
    <img src="docs/assets/explain-change-light.webp" alt="A Pug chart with a panel that explains a rise in visitors" />
  </picture>
  <br /><sub><b>Why did this move?</b> Drag over a stretch of a chart to see whether it was unusual and which sources, pages, and countries changed.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/funnels-dark.webp" />
    <img src="docs/assets/funnels-light.webp" alt="Pug funnels from page view to purchase, one for each traffic channel" />
  </picture>
  <br /><sub><b>Funnels</b>: where people drop off on the way to a purchase, by channel.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/user-flow-dark.webp" />
    <img src="docs/assets/user-flow-light.webp" alt="A Pug Sankey chart of how visits move between page types" />
  </picture>
  <br /><sub><b>User flow</b>: the paths people take, step by step.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/crawlers-dark.webp" />
    <img src="docs/assets/crawlers-light.webp" alt="Pug's view of AI and search crawlers with requests by company" />
  </picture>
  <br /><sub><b>AI and search crawlers</b>: which crawlers read your site, what for, and the visits AI products send you.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/insights-dark.webp" />
    <img src="docs/assets/insights-light.webp" alt="A Pug trends chart of revenue per day, stacked by product category" />
  </picture>
  <br /><sub><b>Insights</b>: revenue per day, split by product category.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/lifetime-value-dark.webp" />
    <img src="docs/assets/lifetime-value-light.webp" alt="A Pug table of what a new visitor spends over 30 days, by channel" />
  </picture>
  <br /><sub><b>Lifetime value</b>: what a new visitor spends in their first 30 days, by the channel that brought them.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/notes-dark.webp" />
    <img src="docs/assets/notes-light.webp" alt="Pug's notes page with traffic sources that worked and incidents" />
  </picture>
  <br /><sub><b>Notes</b>: what happened and what came of it. Your team writes notes, and Pug can add its own about surges, new pages, and releases.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/ideas-dark.webp" />
    <img src="docs/assets/ideas-light.webp" alt="Pug's ideas page with an opened idea that holds up" />
  </picture>
  <br /><sub><b>Ideas</b>: write down what you think brings people back, and Pug tests it against people who were just as active.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/profiles-dark.webp" />
    <img src="docs/assets/profiles-light.webp" alt="A Pug profile with traits and recent activity" />
  </picture>
  <br /><sub><b>Profiles</b>: one person, with their traits, sessions, and activity.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/breakdowns-dark.webp" />
    <img src="docs/assets/breakdowns-light.webp" alt="Pug's overview breakdowns: pages, sources, a map, locations, devices, and events" />
  </picture>
  <br /><sub><b>Breakdowns</b>: pages, sources, countries, devices, and events. Click any value to filter the whole page.</sub>
</p>

<p>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/events-dark.webp" />
    <img src="docs/assets/events-light.webp" alt="Pug's events explorer with each event's location, platform, and properties" />
  </picture>
  <br /><sub><b>Events</b>: every event as it arrives, and who sent it.</sub>
</p>

## SDKs

Send events from your website, apps, and servers. Setup for each is in the
[SDK docs](https://docs.pug.sh/sdks/).

| SDK | Package |
|---|---|
| [Web](https://github.com/pug-sh/sdk-browser): any website, React, Next.js, Vue | [`@pug-sh/browser`](https://www.npmjs.com/package/@pug-sh/browser) on npm |
| [iOS](https://github.com/pug-sh/sdk-ios): iOS, iPadOS, Mac Catalyst | Swift Package Manager |
| [Android](https://github.com/pug-sh/sdk-android): Kotlin, callable from Java | [`sh.pug:android`](https://central.sonatype.com/artifact/sh.pug/android) on Maven Central |
| [Flutter](https://github.com/pug-sh/sdk-flutter) | [`pug_flutter`](https://pub.dev/packages/pug_flutter) on pub.dev |
| [React Native](https://github.com/pug-sh/sdk-react-native): bare React Native and Expo | [`@pug-sh/react-native`](https://www.npmjs.com/package/@pug-sh/react-native) on npm |
| [Node.js](https://github.com/pug-sh/sdk-node) | [`@pug-sh/node`](https://www.npmjs.com/package/@pug-sh/node) on npm |
| [Go](https://github.com/pug-sh/sdk-go) | [`github.com/pug-sh/sdk-go`](https://pkg.go.dev/github.com/pug-sh/sdk-go) |
| [Ruby](https://github.com/pug-sh/sdk-ruby): Ruby and Rails | [`pug-sh`](https://rubygems.org/gems/pug-sh) on RubyGems |
| [AI crawlers](https://github.com/pug-sh/sdk-crawlers): crawler visits, reported from your server | [`@pug-sh/crawlers`](https://www.npmjs.com/package/@pug-sh/crawlers) on npm |

## MCP server

Pug serves a [Model Context Protocol](https://modelcontextprotocol.io) server,
so an AI assistant can query your analytics. It can read your dashboards,
insights, events, and profiles, explain why a number moved, and sum up your week.
It can also create and edit dashboards, chart notes, goals, and saved events, and
change which emails you get.

| Environment | Endpoint |
|---|---|
| Pug Cloud | `https://api.pug.sh/mcp` |
| Self-hosted | `/mcp` on your API host, e.g. `http://localhost:3000/mcp` |

In Claude, add Pug from the [connectors directory](https://claude.ai/directory/pug).
Other clients take the endpoint as a custom connector. Connect by signing in to
Pug, or with a project's private (`prv_`) API key in the `x-api-key` header. A
self-hosted server offers sign-in only once `PUG_API_BASE_URL` is set. Setup
steps for each client are in the [MCP docs](https://docs.pug.sh/mcp/).

## Tech stack

- **Go**: backend services and workers, exposed over [Connect RPC](https://connectrpc.com/) (HTTP/2)
- **PostgreSQL**: relational store (orgs, projects, dashboards, auth)
- **ClickHouse**: analytical store for events, insights, and profiles
- **NATS**: messaging backbone for the ingestion and worker pipelines
- **Dragonfly** (or any Redis 7+): caches, the cookieless salt, and session stitching, kept off disk

## Self-hosting

See the [self-hosting guide](https://docs.pug.sh/self-hosting/). A Pug
instance is this repo's backend, published as container images on
`ghcr.io/pug-sh`, plus the dashboard from
[`pug-sh/app`](https://github.com/pug-sh/app), served as static files. A small
backend is two processes of one image, `ghcr.io/pug-sh/pug`: `pug start` runs the
server and the workers, and `pug scheduler` the scheduled jobs.

## Quick start

```bash
# Build the binary into bin/pug
make build

# Start dev infrastructure (PostgreSQL, NATS, ClickHouse)
make infra

# Run migrations (Postgres, NATS, ClickHouse)
./bin/pug migrate

# Seed the demo project with events, profiles, and dashboards
# (resets the local Postgres and ClickHouse databases; see "Demo data" below)
./bin/pug seed

# Start the dev server + workers together
./bin/pug dev
```

[`docs/development.md`](docs/development.md) walks through each step, including
signing in as the demo org's admin.

Environment variables are documented in [`.env.example`](.env.example).
Google and generic OIDC sign-in are documented in
[`docs/authentication.md`](docs/authentication.md), with a ready-to-copy
[`config.example.json`](config.example.json).

### Demo data

`./bin/pug seed` fills a "Pug & Pals" demo project with two months of history, so
dashboards, insights, notes, goals and profiles have something to show. It is a shop
with good and bad days, and Pug notes them as it would for a real one.

> **Local databases only.** By default `seed` migrates Postgres and ClickHouse
> all the way down and back up, dropping every table, not just the demo rows.
> There is no confirmation prompt and no environment check: it connects to
> whatever `DATABASE_URL` and `CLICKHOUSE_URL` resolve to, and an already
> exported variable beats `.env`. Point it at a disposable local or demo
> database.

Pass `--no-reset` to delete nothing: it then only writes what has happened in the
shop since the last run. `--months` says how much history a new demo gets, from 1 to
6 months. Run it from the repo root; it reads the same `.env` as the rest of the CLI.

Two read-only accounts are seeded, plus an admin if you ask for one:

- `woof@pug.sh` owns the demo org and its data. It has no password.
- `snoop@pug.sh` is a viewer with no password; open `/demo` with
  `PUG_DEMO_ENABLED=true` to sign in as it.
- `admin@pug.example` is the demo org's admin, seeded only when
  `PUG_DEMO_ADMIN_PASSWORD` is set (16 characters to 72 bytes, no surrounding
  whitespace), with that password. The address can't receive mail. Nothing logs
  the password, and later runs never change it, so change it in the dashboard,
  to 16 characters or more, and update the variable to match, since the seeder
  restores the admin's role only while they match. A default `pug seed` resets
  the database, though, and so recreates the admin from the current value.

For live traffic too, set `PUG_DEMO_ENABLED=true`: `./bin/pug dev` then also runs
the demo worker, which goes on where `pug seed` stopped. Only one process can write
the demo at a time, so `pug seed` refuses to run beside it. If your database has a demo
from before v0.0.108, the worker leaves it as it is and
[builds the new one beside it](docs/architecture/demo.md#in-place-of-an-old-demo).

## Development

```bash
make test    # run tests (race detector enabled)
make cover   # run tests and write coverage.out
make lint    # lint Go code
make sqlc    # regenerate sqlc queries after editing SQL
make rpc     # regenerate protobuf code after editing .proto files
make templ   # regenerate templ email templates
```

## Architecture

Per-subsystem documentation lives in [`docs/architecture/`](docs/architecture/)
(insights, ClickHouse, profiles, ingestion, email, telemetry). Contributor
guidance and conventions are in [`CLAUDE.md`](CLAUDE.md).

## License

Copyright (C) 2025 pug.sh contributors.

Pug is licensed under the [GNU AGPL v3.0](LICENSE), or (at your option) any
later version. Contributors sign a [CLA](CLA.md) before their first pull
request is merged; see [CONTRIBUTING.md](CONTRIBUTING.md).
