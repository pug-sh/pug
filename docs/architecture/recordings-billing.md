# Recordings: a free tier and deals

How many session replay recordings an org may make, how long they are kept, and what they cost.
[`recordings.md`](recordings.md) says how session replay works, [`billing.md`](billing.md) how an
org gets its terms, and [`payments.md`](payments.md) how a deal is charged.

| | Every org | An org with its own terms |
|---|---|---|
| Recordings a month | `FreeRecordings`, one number in the code | `--recordings 50000` |
| Kept for | 30 days | `--recordings-days 365` |
| Price | nothing | The monthly fee on the deal's product in Dodo |

A month is the org's usage period, as for events.

## 1. How many

An org's number is the first of these that applies:

1. Its own, set with `pug billing set --recordings`.
2. `FreeRecordings`, for every org, paying or not.

`FreeRecordings` is 0, so with billing on, an org records only once an operator gives it a number.
Giving every org 100 is a one-line change and a release. It sits beside the plan in
`internal/core/billing/entitlement/plans.go`. It isn't part of the plan, because a plan's numbers
never change once someone has bought it, and this one has to be able to.

At its number, an org records no new sessions until the next month.

### When an org's own terms apply

Its number and its length follow the rule that a deal's event allowance follows
([`billing.md`](billing.md) section 6):

| The org's row | Its own number and length apply |
|---|---|
| `custom`, a deal | while the deal's subscription is live |
| `free`, a gift | until `--until`, or until someone changes it |

So a customer who cancels falls back to what every org gets, with nobody having to notice.

### The project's cap

A project has a cap only if its admin sets one. Without one, the org's number decides alone. With
billing off no org has a number, and a project without a cap stops at 5,000.

`projects.recording_capped` says whether `recording_monthly_cap` is in force. The cap's own column
is never null, because servers of an earlier version still run while a migration is applied, and
they can't read a null there.

### The day's bytes

A session too short to count is stored too, and uses up no number. A daily limit on bytes holds
those back. It is four times a day's share of the number, at 2 MiB a recording:

| Where | Whose limit | Never under |
|---|---|---|
| The org has a number | The org's, shared by its projects | 200 MiB, so a small org can use its whole number in one day |
| Billing off | Each project's, sized by its cap | 8 MiB |

It is shared because an org can make as many projects as it likes, and each would otherwise bring
its own.

## 2. How long

An org's length is its own, set with `--recordings-days`, or 30 days.

1. **30 days is the least.** The month's count is read back from the recordings, so deleting them
   sooner would make it too low.
2. **A longer length applies at once**, to every recording that is still there.
3. **A shorter one waits 30 days.** That covers a typo, a cleared flag and a deal that ended. A
   customer who comes back within the 30 days loses nothing.

So nobody has to do anything when a deal ends: the org's older recordings go 30 days later. Events
are different: they wait until an operator runs `pug retention expire`. A recording shows a
person's screen and costs storage, so it mustn't stay because someone forgot.

`pug cron retention` does the deleting, whatever `PUG_RETENTION_ENABLED` says.
[`data-retention.md`](data-retention.md#recordings) has how.

### What it costs us

R2 storage a month, once the first recordings have reached their length:

| Recordings a month | 30 days | 90 days | 1 year |
|---|---|---|---|
| 1,000 | $0 | $0 | $0.30 |
| 10,000 | $0.20 | $1 | $4.50 |
| 100,000 | $4 | $11 | $46 |

This is at 2 MiB a recording and $0.0185 per GB a month, R2's price from March 2027, with the first
10 GB free. App recordings are heavier. A free tier of 100 would cost about $4 a month for every
1,000 orgs that use all of it.

## 3. The price

pug stores no price that a person types. What a deal costs lives on its own product in Dodo, made
by hand ([`payments.md`](payments.md) section 5). A customer on the usage plan moves to a deal the
way they do for events: that subscription ends, and they buy the deal.

Every deal's product has a fixed monthly fee, and that fee can cover recordings: "$X a month for
50,000 recordings, kept for a year". Recording stops at the number, so there is nothing more to
bill.

### Not built: a price per recording

For a deal like "10,000 recordings with the fee, then $Y per 1,000", this is missing:

1. In Dodo, one meter for web recordings and one for app recordings, with a rate on each on the
   deal's product. pug refuses a product with a meter it doesn't know, so that check has to learn
   these two.
2. The billing meter states the recordings past the included number. `pug cron usage` already
   counts them per day, web and app apart.
3. A flag, `--recordings-included`, says how many come with the fee. `--recordings` stays where
   recording stops, so the bill has a ceiling.
4. The billing page shows the recordings and their amount beside the events.

Sections 1 and 2 stay as they are when this comes.

## 4. Commands

```bash
# A deal: 50,000 recordings a month, kept for a year. Its product in Dodo has the fee.
pug billing set <org-id> --plan custom --provider-product prod_2f9k \
    --recordings 50000 --recordings-days 365 --until 2027-12-31 --actor <who>

# A gift, with no subscription.
pug billing set <org-id> --plan free --recordings 1000 --actor <who>

# Back to what every org gets.
pug billing set <org-id> --plan free --actor <who>
```

- `set --plan free` without `--until` drops the terms it isn't given again, as it does with
  `--events`. With `--until` it keeps them until that day.
- An org that pays for the usage plan can have a gift too. Its row is `free`, and its subscription
  goes on.
- A deal takes a gift's place at once, but its terms apply only once the customer has bought it. In
  between the org has only what every org gets, so set the deal when the customer is ready to pay.
- `--recordings 0` clears the org's own number. To hold one org back while the others have a free
  tier, give it 1. It can then still record one session a month.
- `pug billing show` prints the number and the length, and whether each is the org's own.

## 5. What a customer sees

- **How much is used, and how long it is kept.** `GetRecordingStatus` returns this month's count,
  the org's number and `retention_days`.
- **With no number**, replay isn't available to the org.
- **No surprises.** A project records only once its admin turns recording on. A free tier doesn't
  change that.

## 6. Cloud and self-hosted

| | Billing on | Billing off |
|---|---|---|
| Number | The org's own while its terms apply, or `FreeRecordings` | None. Each project's cap applies, 5,000 unless changed |
| Length | The org's own while its terms apply, or 30 days | The org's own until its `--until`, or 30 days |

## 7. Before every org gets a number

1. The privacy policy and the data processing agreement say that pug stores recordings.
2. The web SDK with replay is released, and the app has a Recordings page and a switch that turns
   recording on for a project.
3. The queue where uploads wait is larger than its default of 1 GB (`NATS_RECORDINGS_MAX_BYTES`), so
   it can hold them for hours if the job that saves them stops.

## What it doesn't do

1. Keep recordings for less than 30 days. The month's count would first have to be kept somewhere
   else.
2. Let an org's admin choose the length.
3. Email anyone when an org reaches its number.
4. Spread the number over the month. A busy site can use 100 in its first hours. Recording a
   smaller share of its sessions helps.
5. Delete sessions too short to list any sooner. They stay as long as the org's other recordings.

## Not taken

| Idea | Why not |
|---|---|
| Put the delete date in a file's path when it is saved | A longer length would only reach new recordings |
| Have the file storage delete old files itself | It doesn't know an org's length, and pug would still list what is gone |
| Make the free number a setting | The server and `pug billing` would have to be given the same one. The free events are in the code too |
