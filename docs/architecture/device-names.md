# Device names

> **Status: built.** pug's part was built on 2026-11-30: the generator, both
> tables, the ingest step and the parser. The SDK, app and Leo changes
> shipped by 2026-12-01: sdk-ios, sdk-react-native's vendored copy,
> sdk-flutter#18, app#278 and leo#2. Macs joined the Apple table on
> 2026-12-04. Flutter's switch to sending a Mac's identifier is under
> "Not built yet". The numbers below come from Google's list as published on
> 2026-11-29 and from AppleDB at commit `583229b` (2026-11-29), except the
> Macs', which come from AppleDB at `cfd44aa` (2026-12-03), the commit
> `apple_gen.go` names. Its iPhone, iPad and iPod numbers are the same as
> `583229b`'s.

## The problem

An Android phone reports its model as a code. A Galaxy S23 Ultra reports
`SM-S918B`. A breakdown by `$device` shows these codes, and most people can't
read them.

What reached the server before this change:

| Source | `$device` | `$deviceModel` |
| --- | --- | --- |
| Android SDK, and React Native on Android, which uses it | `Build.MODEL`: `SM-S918B` | the same |
| Flutter on Android | not sent | `Build.MODEL` |
| Browser SDK (`sdk-browser`) in a Chromium browser, with tracking consent | the `model` client hint: `SM-S918B` | not sent |
| User-agent parser, other browsers | uap-go's family: `Samsung SM-S918B` | not sent |
| iOS SDK, and React Native on iOS, which vendors it | a name from its own table: `iPhone 16 Pro` | the same |
| Flutter on iOS | not sent | a name from the device_info_plus plugin |

The browser SDK asks for the hint only once tracking consent is given, so a
cookieless visitor sends no model. The hint also arrives asynchronously, so an
event sent before it can lack the model. Browsers on iOS and on desktops expose
no model at all.

Apple devices arrived named, but each SDK named them its own way. Under
"Apple devices", the server took that over.

## Before and after

What the server stores:

| Device, sent by | Before: `$device` | Before: `$deviceModel` | After: `$device` | After: `$deviceModel` |
| --- | --- | --- | --- | --- |
| Galaxy S23 Ultra, Android SDK or React Native | `SM-S918B` | `SM-S918B` | `Galaxy S23 Ultra` | `SM-S918B` |
| Redmi Note 12, Flutter on Android | none | `23021RAAEG` | `Redmi Note 12` | `23021RAAEG` |
| Fire tablet (not on Google's list), Flutter on Android | none | `KFTRWI` | `KFTRWI` | `KFTRWI` |
| OPPO A18, Chrome on Android with consent | `CPH2591` | none | `OPPO A18` | none |
| Galaxy S23 Ultra, a browser that puts the model in its user agent | `Samsung SM-S918B` | none | `Galaxy S23 Ultra` | none |
| Any phone, Chrome on Android, cookieless | none | none | none | none |
| iPhone 16 Pro, iOS SDK | `iPhone 16 Pro` | `iPhone 16 Pro` | `iPhone 16 Pro` | `iPhone17,1` |
| iPhone 18 Pro, iOS SDK (missing from its table) | `iPhone19,2` | `iPhone19,2` | `iPhone 18 Pro` | `iPhone19,2` |
| iPad Pro 11-inch (3rd generation), iOS SDK | `iPad Pro (11-inch) (3rd generation)` | the same | `iPad Pro 11-inch (3rd generation)` | `iPad13,4` |
| iPhone 13 mini, Flutter on iOS | none | `iPhone 13 Mini` | `iPhone 13 mini` | `iPhone14,4` |
| iPad mini (A17 Pro), Flutter on iOS (unknown to the plugin) | none | `iPad` | `iPad mini (A17 Pro)` | `iPad16,1` |
| Any iPhone, Safari | `iPhone` | none | `iPhone` | none |

What the Overview's Devices panels show:

| Panel | Before | After |
| --- | --- | --- |
| Apps (moves from `$deviceModel` to `$device`) | `SM-S918B`, `23021RAAEG`, `iPhone 16 Pro`, `iPhone19,2`, `iPhone 13 Mini`, `iPad` | `Galaxy S23 Ultra`, `Redmi Note 12`, `iPhone 16 Pro`, `iPhone 18 Pro`, `iPhone 13 mini`, `iPad mini (A17 Pro)` |
| Web (reads `$device`, unchanged) | `CPH2591`, `Samsung SM-S918B`, `iPhone` | `OPPO A18`, `Galaxy S23 Ultra`, `iPhone` |

`$device` becomes the name people read on every SDK. `$deviceModel`, which
only apps send, keeps the exact code the device reported. Safari stays as it
is, and so does Chrome for a cookieless visitor, because neither sends a model
to look up.

## Google's list

Google publishes the code and name of every device certified for Google Play:
https://storage.googleapis.com/play_public/supported_devices.csv

| Fact | Value |
| --- | --- |
| Size | 4.8 MB, UTF-16 |
| Rows | 54,649 |
| Columns | Retail Branding, Marketing Name, Device (`Build.DEVICE`), Model (`Build.MODEL`) |
| Updated | Often. The copy read on 2026-11-30 had changed the day before. |

Google Play Help links it. Its "Google Play supported devices" page (answer
1727131) links an HTML list, and that list's "Download CSV" link is this file.
It covers only publicly launched devices that passed Android's compatibility
program.

The Play Console has a richer export, its device catalog (answer 9859371). It
adds RAM, form factor, chip, screens and ABIs. But it is downloaded by hand from
a signed-in Console, so a workflow can't fetch it. The public file has all we
need.

A code doesn't always name one device. Some codes are shared by many TVs and
set-top boxes. The rules for those are under "Building the tables".

## AppleDB

Apple publishes no list like Google's. AppleDB
(https://github.com/littlebyteorg/appledb) is a community-kept database of
Apple devices, and its data is under the MIT license.

| Fact | Value |
| --- | --- |
| Layout | one JSON file per device in `deviceFiles/`, such as `deviceFiles/iPhone/iPhone19,2.json` |
| Size | 1,892 files, 7.5 MB |
| iPhones, iPads and iPods | 181 kept by the rules below |
| Macs | 147 kept by the rules below, and 38 that Apple reused left out |
| Updated | Often. Its newest commit on 2026-11-30 was from the day before, and it had the iPhone 18 Pro. |

The other sources we looked at fall short:

| Source | Why not |
| --- | --- |
| ipsw.me's JSON list | no stated license, and names such as `iPad Pro 11-inch (M5, WiFi)` |
| Xcode's `device_traits.db` | Apple's own, but it ships inside Xcode, so only a Mac can read it, and Xcode's license is unclear on copying it |
| DeviceKit | a Swift library: the data is code, and it lacked the iPad mini (A20 Pro) |
| Apple's update feed (`gdmf.apple.com`) | identifiers only, no names |
| Community lists on GitHub | missing the 2026 models |

## Where the tables live

The hard part is getting the lists to every server. Pods start and stop at
random. Self-hosted servers run anywhere, and some have no internet access.

| | A. Built into the binary | B. Each pod downloads it | C. A cron job loads Postgres | D. ClickHouse dictionary |
| --- | --- | --- | --- | --- |
| At pod start | nothing to do | 4.8 MB from Google | read about 20,700 rows | nothing to do |
| Same name on every pod | yes, per release | no: a failed download leaves a pod without names | once each pod reloads | yes |
| Air-gapped self-hosting | works | needs a switch to turn it off | an operator imports the file by hand | needs a switch |
| New names arrive | with each release | within hours | within a day | within hours |
| New parts | a generator, and a weekly Leo command | a fetch loop, a switch, a metric | a table, a migration, a cron job, a reload loop, an import command | a lookup in every query builder, the rollup and every filter |

We pick **A**.

- A pod starts with the tables already in it. Nothing is downloaded, and no
  pod can be missing them.
- Every pod of a release maps a code to the same name. A stored name never
  depends on which pod took the request.
- Self-hosters need no config and no internet access.
- The cost: a new device gets its name with the next release. Until then it
  keeps its code, as it does today.

B is how crawler IP ranges load (`internal/crawlerips`). It suits them: a stale
range list marks real crawlers unverified, while a stale name list only leaves
a code. B also fails worse here. Names are stored, so a pod that missed the
download writes codes while the others write names. The same device then
splits in two in every breakdown, for good.

C buys names between releases. It is worth its extra parts only if waiting for
a release turns out to hurt.

D would also rename old events, which is its one real advantage. But ClickHouse
would need internet access, it can't read UTF-16, and every place that reads
`$device` would need the lookup.

The same goes for AppleDB. It has an API, `api.appledb.dev`, but volunteers
run it, so the server never calls it. Only the generator reads AppleDB, from
its repository.

## Building the tables

A generator beside the tables, `internal/devicenames/generate`, builds both.
`make device-names` runs it. It downloads Google's list, and it reads a sparse
checkout of AppleDB's `deviceFiles/` that `make device-names` makes.

### Android

The generator writes `internal/devicenames/android_gen.go`.

1. Read the file as UTF-16. Trim each field and collapse runs of spaces,
   counting invisible characters, such as a zero-width space, as spaces. Drop
   the backslash the list puts before a quote or a backslash (`G\'zOne`), so a
   code reads as the device sends it.
2. Skip rows with no model or no name, and rows with a backtick, which the
   generated Go string can't hold. One row has one: a stray backtick after
   `VOTO V2i`. A model of `unknown` counts as none: it is `Build.MODEL` on a
   device whose maker set nothing, so it names no one device. A name of `TBD`
   counts as none too, so a model's other rows still name it: `9132S` is a
   `TCL TAB Lite`.
3. Group rows by model, exactly as written. Case matters: 48 of the table's
   codes differ from another only by case.
4. Skip a model whose code holds one of its names whole, ignoring case and
   reading underscores and hyphens as spaces. The code is already readable,
   and often names the brand the name leaves out (`Pixel 8`, `moto g54 5G`,
   `A7 Plus` listed as `A7_Plus`, `Coolpad B770S` listed as `B770S`). This
   skips 25,824 models.
5. Treat two names as one when they differ only by case or by a leading brand
   that one of the model's rows names: `A18` and `OPPO A18`, or `realme 5`
   listed under both Oppo and Realme. Keep the longest, then the first in byte
   order.
6. Skip a model that still has two names. We can't tell which device sent it.
   This skips 1,099 models. Many are TVs and set-top boxes, but not all:
   `MTN-NX1` is a HONOR X9d or a HONOR X9e s.
7. Skip a model whose name is a market rather than a device: `India` for
   `GIONEE F205 Pro`, `EU、UK、AP` for a TV. Some rows put the markets a device
   was sold in where its name belongs. The generator lists the ones Google's
   list uses, and counts a name made only of them, split at commas, slashes,
   `&` and `and`, as a market. This skips 196 models. A refresh that brings a
   new market shows it in the pull request as a device named after a place.
8. Skip a model whose name says nothing of which device it is: only one of its
   brands (`AOC` for `A731`) or a kind of device (`Smart TV`, `Google TV`,
   `TABLET_PC`), comparing letters and digits only. The generator lists the
   kinds Google's list uses. Unlike `TBD` rows, rows that give a kind of device
   still count as names, because they show when brands share a code:
   `POLYTRON 2K` is HKC's `Google TV` and Polytron's `R3GS`. This skips 245
   models.
9. Keep the rest: 16,744 models, each with the brands its rows list it under.

### Apple

The generator writes `internal/devicenames/apple_gen.go`.

1. Read every file in `deviceFiles/`. A file's `identifier` is one string or a
   list.
2. Keep iPhone, iPad and iPod identifiers (`iPhone19,2`, `iPad16,3`,
   `iPod9,1`), and those of the Mac families: `Mac`, `MacBook`, `MacBookAir`,
   `MacBookPro`, `MacPro`, `Macmini`, `iMac`, `iMacPro` and `VirtualMac`
   (`Mac14,2`, `MacBookPro18,3`, and `VirtualMac2,1`, which a macOS virtual
   machine reports). PowerPC-era Macs (`PowerMac`, `PowerBook`, `RackMac`),
   Xserves and developer kits (`ADP`) can't run an SDK, so they stay out.
3. Skip what AppleDB marks `internal`: prototypes that never shipped
   (`Unreleased iPad`, `Unreleased MacBook Air`) and some virtual devices
   (`iPhone99,11`, `VirtualMac2,3`). This skips 18: 9 iPhones, iPads and iPods,
   and 9 Macs.
4. Drop the connectivity words (`Wi-Fi`, `Cellular`, `Wi-Fi + Cellular`,
   `Wi-Fi + 3G`).
5. Drop a trailing variant in parentheses: a carrier or region (`(CDMA)`,
   `(GSM)`, `(MM)`, `(VZ)`, `(TD-LTE)`, `(Global)`, `(US)`,
   `(China mainland)`) or a storage size (`(1TB)`, `(1 or 2 TB)`). So
   `iPad Pro 11-inch Wi-Fi (M5)` becomes `iPad Pro 11-inch (M5)`, and
   `iPhone 18 Pro Max (US)` and `iPhone 18 Pro Max (Global)` both become
   `iPhone 18 Pro Max`.
6. Keep the rest as AppleDB writes it, each identifier with one name. Two
   files that give an iPhone, iPad or iPod identifier different names stop the
   run, since the rules above then miss a variant.
7. Leave out a Mac identifier that two files give different names. Apple
   reused some Mac identifiers for a later model: `MacBookAir7,2` is both the
   2015 and the 2017 13-inch MacBook Air, so an event with it could be either.
   This leaves out 38, which keep their codes. All but the 2023 Mac Pro's
   (`Mac14,8`, the tower and the rack) are Intel Macs from 2019 or earlier.
   That leaves 328 identifiers: 181 iPhones, iPads and iPods, and 147 Macs.

### Both

- Each file holds one entry per line, sorted, so a refresh diff shows only
  what changed.
- Each starts with the usual `// Code generated ... DO NOT EDIT.` line, so
  linters skip it, and names its source. The Apple file also carries AppleDB's
  copyright and MIT notice, which the license asks for, and the commit it was
  built from. It keeps its old commit when no name changes, so a refresh that
  names nothing new leaves it alone.
- Each table is one Go string with a line per code: the code, its name and,
  for Android, the brands Google lists it under, separated by tabs.
  `internal/devicenames` reads it into a map on first use.
- The generator writes neither file when Google's list gives fewer than
  15,000 models, or AppleDB fewer than 170 iPhone, iPad and iPod identifiers
  or fewer than 140 Mac identifiers. The two Apple counts are checked apart,
  so plenty of Macs can't hide an iPhone list that was cut short. A list cut
  short or a renamed field then fails the run, so Leo opens its failure issue
  instead of a pull request that deletes thousands of names.

## Keeping it fresh

Leo (`../leo`, `leo-the-pug[bot]`) does it. Leo already keeps the SDKs' protos
in sync the same way, so the refresh reuses that code: one pull request from a
fixed branch, signed commits through its App, and an issue when a run fails.
pug keeps only the generator.

1. A new command, `leo devices`, runs weekly from a new Leo workflow,
   `devices.yml`.
2. It runs in two jobs, like `sync.yml`. The first has no secrets and a
   read-only token. It checks out pug, runs `make device-names` and uploads the
   diff. The second runs no pug tooling. With an App token for pug only, it
   commits the diff through the API, so the commit is signed.
3. The commit goes to `leo/device-names`, and Leo opens or updates a
   `Sync device names` pull request. Its body names the date of Google's list
   (its Last-Modified date) and the AppleDB commit.
4. Once main has the same tables, Leo closes its pull request and deletes the
   branch. If someone else has committed to the branch, Leo comments on the
   pull request instead of pushing.
5. A failed run opens a `Device names sync failed` issue in pug. Leo closes it
   after the next good run.
6. Leo never merges. Someone reviews and merges the pull request, and a renamed
   device shows as a changed line. The next release ships it.

Some things hold because Leo opens the pull request:

- CI runs on it, because an App token opened it. A pull request opened with
  `GITHUB_TOKEN` starts no workflows.
- The CLA gate skips bots.
- The App has no Workflows permission. That doesn't matter, because the tables
  aren't under `.github/workflows/`. If main changes `.github/workflows/` after
  the branch was cut, Leo recreates the branch, as it does for proto syncs.
- It lands on Inbox like any pull request: Kind PR, Priority Normal. The
  failure issue is Normal too, since a stale table isn't urgent.
- GitHub turns off a public repo's scheduled workflows after 60 days with no
  activity. pug's `buf-ci.yaml` turns Leo's `inbox.yml`, `protos.yml` and
  `devices.yml` back on with each push to main.

## Applying it at ingest

A new step, `enrichDevice`, runs in
`internal/app/server/rpc/sdk/events/handler.go` right before `enrichUserAgent`,
so it sees only the device values the event was sent with. After it, the
counter below would also count the parser's values as misses: `iPhone` for
Safari, `Generic Smartphone` for Firefox on Android. It calls
`devicenames.Android(model)` or `devicenames.Apple(identifier)`, each returning
`(string, bool)`.

1. It looks only at events whose `$os` is Android, iOS or macOS, ignoring
   case, and picks the table by it: Google's for Android, AppleDB's for iOS
   and macOS. Flutter sends `android`, `ios` and `macos`, the other SDKs
   `Android` and `iOS`. The browser SDK sends `macOS` for Chrome on a Mac, but
   no model, so there is nothing to look up. This keeps a code like `Phone`, a
   Razer Phone's, from renaming an event from another platform.
2. The key is `$deviceModel` when the event has one, else `$device`.
3. On a hit, `$device` becomes the name, but only when `$device` is missing or
   equals the key. A `$device` the app set itself stays.
4. `$deviceModel` never changes. On an app's events it keeps the exact code,
   so regional variants (`SM-S918B`, `SM-S918U`) stay apart there. Browsers
   send no `$deviceModel`, so a web event keeps only the name.
5. On a miss, `$device` gets the key when it is missing, and nothing else
   changes. Flutter sends no `$device`, so its events still get one, as the
   Android SDK's do.
6. It runs for both key types. The value comes from the event, not from the
   request's headers.
7. The user-agent parser does the same for Android browsers that put the model
   in the user agent. It looks up the model the user agent holds: the field
   before `Build/` (`vivo 1901 Build/RP1A.200720.012`), else the platform's
   last field (`Linux; Android 14; SM-S918B`). Failing that, it looks up
   uap-go's family and then its model, which rewrite or drop a brand some
   browsers add (`HTC_Mecha` becomes `HTC Mecha`, `SAMSUNG SM-S918B` and
   `SonyLT30p` lose theirs), but only when Google lists the code under
   uap-go's brand, comparing letters and digits only. Without that check
   uap-go's codes name other brands' devices: `1901` from `vivo 1901` is a
   Coolpad's, `A700` from `XOLO A700` an Acer's, and `CT3`, the family uap-go
   writes for `Celkon CT3`, an Olive Oil's. Brands that only begin alike don't
   match, since `Blu` begins `Bluebird` and `Le` begins `Lenovo`. Over
   uap-core's 16,129 test user agents, the check stops 9 wrong names and loses
   about 20 right ones, mostly old LG and Sony Ericsson phones that Google
   lists under `LGE` and `Sony Ericsson`, which keep uap-go's family. When the
   table knows the code, `$device` gets the name instead of the family. It
   skips uap-go's Generic and Spider devices, whose model is a placeholder
   such as `Smartphone` or `Tablet` that a refresh could one day add as some
   device's code.

A counter, `events.device_named_total{table=android|apple,result=hit|miss}`,
counts the codes events are sent with. A miss is not always a gap: the
Android table leaves out readable codes such as `Pixel 8` and codes two
devices share, so the Android miss rate follows the mix of phones sending
events, not the table's age. The Apple table misses a device newer than the
release, a Mac identifier Apple reused, such as `MacBookPro15,1`, and, until
sdk-flutter's change under "Not built yet" ships, a Flutter macOS app's
events, which carry the plugin's name for the Mac rather than its identifier.

| Sent | Stored `$device` | Stored `$deviceModel` |
| --- | --- | --- |
| Android SDK, `SM-S918B` in both | `Galaxy S23 Ultra` | `SM-S918B` |
| Flutter on Android, `$deviceModel` `23021RAAEG` | `Redmi Note 12` | `23021RAAEG` |
| Chrome on Android, `$device` `CPH2591` | `OPPO A18` | none |
| Another browser, `SM-S918B` in the user agent | `Galaxy S23 Ultra` | none |
| A shared code, `MTN-NX1` | `MTN-NX1` | `MTN-NX1` |
| `$device` `Kiosk 4` set by the app, `$deviceModel` `SM-X200` | `Kiosk 4` | `SM-X200` |
| Flutter on an Amazon Fire tablet, `$deviceModel` `KFTRWI`, not on the list | `KFTRWI` | `KFTRWI` |

### `$device` and `$deviceModel`

After this, the two have one meaning each, on every platform:

| Property | Holds | Android | iOS |
| --- | --- | --- | --- |
| `$device` | the name people read, or the code when no table knows it | `Galaxy S23 Ultra` | `iPhone 16 Pro` |
| `$deviceModel` | the exact code the device reported, never changed by the server; only apps send it | `SM-S918B` | `iPhone17,1` |

The app's Overview read the wrong one for apps. Its Devices panel for apps
(`../app/src/pages/routegen/overview/traffic-panels.ts`) broke down by
`$deviceModel`, so it would have kept showing Android codes and started
showing iOS identifiers. app#278 moved it to `$device`, which the web panel
already used. It also replaced a comment there that called `$device` noise on
apps, since it once came from the HTTP client's user agent: the server had
stopped parsing that for app events, so the reason no longer held.

## Apple devices

Each SDK used to name Apple devices its own way:

| SDK | How | A model it didn't know |
| --- | --- | --- |
| iOS SDK, and React Native on iOS | its own table, `DeviceModels.swift` | the identifier, `iPhone19,2` |
| Flutter on iOS | the device_info_plus plugin's names | just `iPhone` or `iPad` |

The two disagreed on 69 of the 113 identifiers both knew (`iPhone 13 Mini` and
`iPhone 13 mini`). And a name on the device only changed when the app shipped
an update: on 2026-11-30 the iOS SDK's table already lacked 15 identifiers.

So the SDKs stopped naming, and the server names every Apple device from the
AppleDB table:

1. The iOS SDK dropped `DeviceModels.swift`. It sends the identifier as both
   `$device` and `$deviceModel`, as it already did for a model its table
   lacked. React Native's vendored copy followed.
2. Flutter sends the identifier as `$deviceModel` on iOS. It is
   `utsname.machine`, which device_info_plus already returned, and the
   simulated model's on a simulator. It still sends no `$device`.
3. The server names `$device` with the rules under "Applying it at ingest".
   Every SDK gets the same name for the same model, and a new model gets its
   name from a server release instead of an app update.
4. `$deviceModel` keeps the identifier, as it keeps the code on Android. So
   variants stay apart there, such as `iPad16,3` and `iPad16,4` (Wi-Fi and
   cellular).

The table names Macs too. An app on the iOS SDK that runs on a Mac (a Mac
Catalyst app, or an iPhone or iPad app on Apple silicon) sends the Mac's
identifier, `hw.model`, with `$os` iOS. A Flutter macOS app sends `$os`
`macos`, which the server looks up in the same table. Until sdk-flutter's
change under "Not built yet" ships, Flutter sends the plugin's own name for a
Mac as `$deviceModel`. That misses, so it is copied into `$device`, as
Flutter's iOS names once were.

| Sent | Stored `$device` | Stored `$deviceModel` |
| --- | --- | --- |
| iOS SDK, `iPhone17,1` in both | `iPhone 16 Pro` | `iPhone17,1` |
| iOS SDK, `iPhone19,2` in both | `iPhone 18 Pro` | `iPhone19,2` |
| iOS SDK, `iPad16,4` in both | `iPad Pro 11-inch (M4)` | `iPad16,4` |
| Flutter on iOS, `$deviceModel` `iPhone14,4` | `iPhone 13 mini` | `iPhone14,4` |
| iOS SDK, a Catalyst app on a MacBook Air (M2), `Mac14,2` in both | `MacBook Air (M2, 2022)` | `Mac14,2` |
| Flutter on macOS after its change, `$deviceModel` `MacBookPro18,3` | `MacBook Pro (14-inch, M1 Pro, 2021)` | `MacBookPro18,3` |
| iOS SDK on a 2019 15-inch MacBook Pro, `MacBookPro15,1` in both, which the 2018 one reports too | `MacBookPro15,1` | `MacBookPro15,1` |
| Safari on an iPhone | unchanged: `iPhone`, since the user agent names no model | none |

Some names changed from the iOS SDK's. 96 of the 122 identifiers in its table
got the same name from AppleDB. The other 26 are all iPad Pros: AppleDB writes
`iPad Pro 11-inch (3rd generation)` where the SDK wrote
`iPad Pro (11-inch) (3rd generation)`. No app used the iOS SDK yet, so no
stored data changed. A Flutter app on the new SDK version that sends to a
server without this table shows the identifier in `$deviceModel`, not the
plugin's name.

## Speed

Measured on 2026-11-30 on an AMD Ryzen 7 250 with Go 1.27 and the 16,744-model
Android table:

| | Cost |
| --- | --- |
| Table text in the binary | 501 KB |
| Building the map, once per process | about 1 ms |
| Map memory | 1.8 MB |
| One lookup, hit or miss | 10 to 13 ns, no allocation |
| One lookup under a brand, the user-agent parser's fallback | 10 ns on a miss; 120 ns and two small allocations on a hit |
| Binary search over the sorted table, for comparison | 60 ns |

The Apple table adds 328 entries. The server builds each map once, on first
use, and only reads it after that. A lookup is one map read per Android, iOS
or macOS event. It makes no network call and no database read.

Queries don't change. The name is stored in the events table's `device` column
(`LowCardinality(String)`), which breakdowns, filters, the event rollup and a
profile's latest device already read. Nothing is looked up at query time.
Regional variants of a model now share one value, so the column has fewer
distinct values.

## Cloud and self-hosted

| | Cloud | Self-hosted |
| --- | --- | --- |
| Where the tables come from | built into the binary | the same |
| Network at runtime | none | none, so air-gapped servers work |
| Config | none | none |
| New names arrive | with each release | when they upgrade |
| Turning it off | no switch | no switch |

There is no switch. An app's events keep the code in `$deviceModel`. A browser
sends the model only as `$device`, so on web events the name replaces the code.

## Existing data

- Events stored before the release keep their codes. A breakdown over a window
  that spans the release shows a device twice: as its code before, as its name
  after.
- The same happens once for each new device, when a refresh first names it.
- No backfill. It would rewrite the events table and the event rollup, as
  migration 008 did for attribution. We can add one if someone asks.
- A saved filter on a code, such as `$device = SM-S918B`, matches only older
  events. On app events a filter on `$deviceModel` keeps working. Web events
  have no `$deviceModel`, so a filter on them has to move to the name.
- Flutter events stored before the release have no `$device`. Once the app
  Devices panel reads `$device`, it shows no device for them over the days
  before the release.

## Privacy

- A device model is not personal data on its own. Millions of people own a
  Galaxy S23 Ultra.
- Pug stores it on events tied to a distinct id, so there it is personal data,
  like every other event property. That needs nothing new. The customer's
  lawful basis and our DPA already cover event properties, and erasure deletes
  it with the events.
- Reading it from the device falls under the ePrivacy rule on reading
  information from a device (Article 5(3); PECR in the UK). Analytics isn't
  strictly necessary, so in the EU and the UK this needs consent. Our SDKs
  already send it only with consent: sdk-browser asks for the hint once
  consent is given, and the mobile SDKs drop every event while consent is
  denied.
- sdk-browser asks for no model hint for a cookieless visitor. The user-agent
  parser still fills `$device` on cookieless events, as it did before this
  change, so a browser that puts the model in its user agent, such as Samsung
  Internet, has it recorded there.
- The name changes nothing. It is the same fact in a readable form, and
  neither list holds personal data.
- What must stay out: the name a person gives their device ("Sam's Pixel"),
  hardware ids (Android ID, IMEI, serial number) and advertising ids. The
  Flutter SDK already leaves the device name out for this reason.
- On iOS the identifier (`iPhone17,3`) names a model, not a device. The
  per-device ids device_info_plus also returns, such as `identifierForVendor`,
  stay out.

## Later

- **A Flutter iPhone or iPad app on a Mac.** device_info_plus reports `arm64`
  there, so Flutter sends no identifier. Reading `hw.model` from Dart needs
  FFI.
- **Flutter's `$device`.** Flutter sends no `$device` on any platform. On
  Android, iOS and macOS the server now fills it. Elsewhere it stays empty
  until the SDK sends it.
- **Shared codes.** `Build.DEVICE`, the Device column, would tell most of them
  apart. No SDK sends it today.
- **Devices without Google Play** aren't on the list: Amazon Fire tablets,
  recent Huawei phones, phones sold only in China. They keep their codes.
- **Names between releases.** Option C, if waiting for a release ever hurts.

## Open decisions

1. **Shipping Google's data.** Google publishes the list without a license.
   Neither help page nor the HTML list states a license or a restriction; only
   Google's general terms sit in their footers. We would ship a table built
   from it in an AGPL repo and in every image.
   Open-source projects often ship such tables, but it is redistribution. If
   we'd rather not, B or C downloads it per deployment instead. AppleDB's data
   is MIT, so the Apple table needs only its notice.
2. **Name, or brand and name.** Google's names mostly leave the brand out
   (`Galaxy S23 Ultra`), but some include it (`OPPO A18`, `vivo Y22`). Apple's
   leave out "Apple" (`iPhone 16 Pro`). The plan stores each list's name as it
   is, keeping the longer one when a model's rows differ by a brand
   (`OPPO A18` over `A18`).
3. **Overwrite `$device`, or add a property.** The plan overwrites `$device`,
   because the rollup, filters and profiles read it. A new property would
   avoid the split in history, but nothing would show it.

## Tests

- Android generator: one inline sample per shape. UTF-16 with a BOM, a quoted
  field with a comma, spaces and invisible characters, an empty name, `TBD`
  beside a name, a backslash before a quote, a backtick, a code that is its own name, the same
  but for case or an underscore, a code that is a brand and its name, a brand
  and a kind of device for a name, a market, a list of markets and markets
  joined by `and` for a name, `unknown` for a code, two names that differ by a
  brand, one name under two brands, kept with both, and two different names.
  It refuses a file that isn't UTF-16 and one whose columns changed.
- Apple generator: one inline sample per shape. An identifier as a string and
  as a list, a Wi-Fi name, a carrier variant, a storage variant, an unreleased
  device, and a device that is not an iPhone, iPad, iPod or Mac. Macs from four
  families kept (`Mac14,2`, `MacBookPro18,3`, `iMac21,1`, `VirtualMac2,1`),
  and an unreleased Mac, a PowerPC Mac and an Xserve left out. It refuses two
  names for one iPhone identifier. It leaves out a Mac identifier with two
  names, even when a third file repeats the first, and keeps one that two files
  give the same name, or that only an internal file names differently. It
  keeps the file's commit when no name changes, returning the commit the file
  names.
- The floors: each table at its floor passes; a short Android list, a short
  iPhone, iPad and iPod list however many Macs come with it, and a short Mac
  list each fail.
- Both generated tables are sorted, repeat no key and leave no field empty.
- `devicenames.Android` and `devicenames.Apple`: a hit, a miss, exact case, a
  Mac, and a Mac identifier Apple reused, which misses.
  `devicenames.AndroidFrom`: the brand Google lists, in another case, another
  brand, and none.
- `enrichDevice`: one event per way an SDK sends the code, with codes a
  refresh won't move (`SM-S918B`, `iPhone17,1`, `KFTRWI`, `iPhone`), an event
  from another OS, and one with no code. An app's `$device` of `SM-S918B`
  beside a `$deviceModel` of `KFTRWI` stays, which fails if the key is read
  from the wrong property or a miss overwrites `$device`. From a Mac: an iOS
  SDK event (`$os` iOS, `Mac14,2`), Flutter on macOS with an identifier and
  with the plugin's name, which misses and fills `$device`, and Chrome on a
  Mac, which sends no code and stays as it was. A private-key batch through
  `BatchCreate` gets its name too.
- The parser: a user agent with a known model, one with an unknown model, two
  whose brand uap-go splits off the model (`TECNO KI7`, `vivo 1901`), the
  second sent with an underscore (`vivo_1901`), a family uap-go cut the brand
  from (`Celkon CT3`), one it rewrote (`HTC_Mecha`), and a model after the
  brand Samsung Internet adds (`SAMSUNG SM-S918B`).
- A benchmark for the lookup.

## Files

| File | Change |
| --- | --- |
| `internal/devicenames/generate/` | new: the generator |
| `internal/devicenames/devicenames.go` | new: `Android`, `AndroidFrom`, `Apple`, and the maps built on first use |
| `internal/devicenames/android_gen.go` | new, generated: the Android table |
| `internal/devicenames/apple_gen.go` | new, generated: the Apple table |
| `internal/autoprop/autoprop.go` | `PropDeviceModel` |
| `internal/app/server/rpc/sdk/events/handler.go` | `enrichDevice` and its counter |
| `internal/useragent/normalize.go` | names the model an Android user agent holds |
| `Makefile` | a `device-names` target, with the AppleDB sparse checkout |
| `docs/architecture/ingestion.md` | one bullet |
| `.github/workflows/buf-ci.yaml` | also turns Leo's `devices.yml` back on |

## Not built yet

Release it only once a pug release with Macs is deployed. An older server
looks up no macOS event, so it would store the identifier in `$deviceModel`
and no `$device` at all.

| Repo | File | Change |
| --- | --- | --- |
| `../sdk-flutter` | `lib/src/auto_properties.dart` | `macosProperties` sends `data['model']`, the hardware identifier (`MacBookPro18,3`), as `$deviceModel` instead of the plugin's `modelName`, and `_unknownMacModel` goes. Still no `$device`. The changelog names the pug release it needs. |
