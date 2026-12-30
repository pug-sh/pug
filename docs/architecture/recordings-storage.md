# Storing recordings in fewer files

> **Status: BUILT.** Designed and built 2026-12-25, before any SDK could upload.
> [`recordings.md`](recordings.md) says how session replay works. This says why its chunks wait in
> NATS, what that saves, and how far one job goes.
>
> "Before" means one file per chunk, as replay was first built. That never shipped.

## Context

A chunk is about ten seconds of a session, and R2 charges for every write. With a file per chunk a
5-minute session costs 30 writes, and playing it back takes 30 reads, one after another.

## Short answer

1. **Chunks wait in NATS** instead of going straight to file storage.
2. **A job saves them every 5 minutes**, as one file per session: `pug cron recordings`.
3. **A 5-minute session then costs about 2 writes**, not 30.
4. **The price is a delay.** A recording shows up about 5 minutes late.

## What it saves

Estimated R2 bill a month:

| Recordings a month | Writes before | Writes after | Storage, the same | Total before | Total after |
|---|---|---|---|---|---|
| 10,000 | $0 | $0 | $0.20 | **$0.20** | **$0.20** |
| 100,000 | $9 | $0 | $4 | **$13** | **$4** |
| 1 million | $131 | $5 | $39 | **$169** | **$43** |
| 10 million | $1,346 | $135 | $388 | **$1,733** | **$523** |

Where the numbers come from:

- Sessions of 5 minutes, a chunk every 10 seconds, 2 MiB a recording, kept 30 days. 2 MiB is about
  the heaviest web recording measured. App recordings are heavier.
- R2 at $4.50 per million writes, and $0.0185 per GB a month, its price from March 2027. The first
  1 million writes and 10 GB a month are free. Pug Cloud's backups use the same free writes.
- A simulation of the job gives 1.97 files per session. At 10 million it gives 3.05, because the
  2 GB batch limit below splits more sessions. A 10 GB limit brings that back to 1.97, and the
  writes to $86.
- Sessions too short to count are stored too. They cost about one write each, before and after, and
  aren't in the table.
- Servers aren't in it either. It assumes NATS and the job fit on the ones already running.

Storage is most of the bill now.

## Reading from NATS

[`recordings.md`](recordings.md) lists the job's steps. It has two rules for reading:

- **It uses the Go client's ordered consumer.** That notices a missed message and goes back for it.
  Nothing is acknowledged here, so a plain consumer could miss one, and the job would then delete a
  chunk that nobody saved.
- **It asks for at most 32 MB at a time**, not a number of messages. The default is 500 messages,
  which could be 450 MB. NATS cuts off a client that falls more than 64 MB behind.

The batch it is on when 3 minutes are up may finish, even past 5 minutes, up to the run's limit of
30. A connection too slow for that repeats the same batch forever, until
`PUG_RECORDINGS_BATCH_MAX_BYTES` is lowered.

## Why a repeat is safe

1. A batch leaves NATS only after its files and its rows are saved.
2. A repeat starts at the same message and reads in the same order. Each session's file gets the
   same name, with the same chunks in the same places, and maybe newer ones after them. It replaces
   the first file.
3. The rows are inserted again under the same key. `recording_chunks` keeps one of them, and
   `recording_sessions` counts a chunk once however often it arrives.

A file's name has the time in it as well as the NATS number, because the numbers start again at 1
if the stream is ever rebuilt.

## Limits

| What | Value | Setting | Why |
|---|---|---|---|
| Chunk | 900 KiB | none, it is in the proto | Fits in a NATS message on a default server. NATS refuses one over 1 MiB, and a stream can only set a lower limit. |
| Batch, by size | 2 GB | `PUG_RECORDINGS_BATCH_MAX_BYTES` | Protects the job's temporary disk |
| Batch, by count | 100,000 chunks | `PUG_RECORDINGS_BATCH_MAX_CHUNKS` | Protects its memory, since it keeps a note of each chunk |
| Stream, by size | 1 GB; 20 GB proposed for Pug Cloud | `NATS_RECORDINGS_MAX_BYTES`, read by `pug nats migrate` | Events share NATS's disk, and recordings must not fill it |
| Stream, by age | 30 days | none | Project deletion counts on it |

The default stream is small for a reason. NATS sets a stream's full size aside when it creates the
stream. If NATS doesn't have that much left, creating the stream fails, and `pug migrate` with it,
even on a server that never uses replay.

## When something is down

| What | What happens |
|---|---|
| File storage | The job fails and chunks wait in NATS. At 1 million recordings a month, 20 GB holds about 7 hours of them. Then uploads get `UNAVAILABLE`. Before, they got it at once. |
| ClickHouse | The job fails and chunks wait in NATS. A new session's uploads get `UNAVAILABLE` once it reaches the minimum length, because counting it reads ClickHouse. |
| Postgres | The job fails and chunks wait in NATS. Uploads get `UNAVAILABLE` within a minute, once the server's copy of the org's entitlement runs out. |
| NATS or Redis | Uploads get `UNAVAILABLE`. |
| The job, part way through | The next run repeats the batch. |
| The job was never scheduled | No recording shows up, and in the end the stream fills. The server checks every hour, and logs an error when the oldest chunk has waited over an hour. |

A project's deletion starts an hour after the request, and by then waiting chunks are normally
saved. If an outage held some back, their rows show up later and the deletion runs again. It watches
for 30 days.

## Cloud and self-hosted

| | Pug Cloud | Self-hosted |
|---|---|---|
| Schedule | A CronJob every 5 minutes | `pug scheduler` runs it every 5 minutes while file storage is set, or the install's own cron does. |
| Stream size | 20 GB proposed | 1 GB unless set. At 100,000 recordings a month that holds about 3 hours. |
| Temporary disk | A little over 2 GB | The same, or a little over the stream's size if that is smaller |
| No file storage set | Doesn't apply | The job does nothing and exits 0 |
| What it brings | A smaller R2 bill | Where writes are free: fewer files and quicker playback |

## How far it scales

| Recordings a month | Waiting at a busy moment | One run then takes | How long 20 GB lasts if storage is down, at the average rate |
|---|---|---|---|
| 1 million | 0.7 GB | 10 seconds | 7 hours |
| 10 million | 7 GB | 2 minutes | 40 minutes |
| 30 million | 22 GB | 5 minutes, too long | 14 minutes |

This is arithmetic. A busy moment is 3 times the average, so 20 GB lasts a third as long then. It
assumes 100 MB/s out of NATS, and 50 uploads at once of 200 ms each. The most tried is 1 GB in 480
sessions, on a busy laptop with NATS and the storage beside it: 34 seconds and under 100 MB of
memory. 50,000 tiny chunks in 10,000 sessions took 8 seconds and 160 MB.

So one job holds to about 10 million a month. Past that, split the 16 groups over several streams,
each with its own job. Uploads don't change, since they only know the group. Several jobs on one
stream would be worse: each would have to pick its messages out from the others', and could no
longer clear the stream in one go.

## Known limits

- **A session can be split over more files than it needs.** One that crosses a run or a batch gets a
  file in each.
- **A chunk sent again after more than 2 minutes is stored twice**, since NATS drops a repeat only
  within 2. Its row points at one copy.
- **Lowering a batch limit right after a run failed past its insert** makes the repeat's files
  shorter than the rows say. The chunks past the end can't be played until the next batch saves
  them.

[`recordings.md`](recordings.md) has the rest.

## Not taken

| Idea | Why not |
|---|---|
| Add to a file in R2, or merge files later | R2 charges for every part, copy and merge as a write |
| Chunks of 30 seconds | Still 10 writes for a 5-minute session |
| A worker that collects chunks for 5 minutes | It holds them in memory, which limits how many it can group |
| One NATS subject per session | NATS would jump around its disk for each session, then clear thousands of subjects a run |
| Raising NATS's message limit | It is one setting for the whole server, and every self-hosted install would need it too |
