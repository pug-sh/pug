// Package cron holds what pug's scheduled jobs share: their advisory-lock keys
// and their persisted task state.
package cron

// LockKey is a job's Postgres advisory-lock id, held for the length of one pass.
// iota rather than hand-picked values because a collision is silent and reads as
// success: the second job finds the lock held and exits 0 having done nothing.
//
// iota only rules that out among pug's own jobs. pg_try_advisory_xact_lock takes
// one global 64-bit keyspace per database, shared with anything else that takes an
// advisory lock there, so the keys start at a distinctive offset rather than at 1,
// the value an unrelated tool is likeliest to pick.
type LockKey int64

// "pug" high bytes: arbitrary, just far from any hand-picked small integer.
const lockKeyNamespace = 0x7075670000000000

const (
	LockUsage LockKey = lockKeyNamespace + iota + 1
	LockBillingReconcile
	LockPurge
	LockBillingMeter
	LockRetention
	LockExpiredTokens
	LockAffiliates
	LockErasure
	LockTiles
	LockBursts
	LockNotes
	LockAlerts
	LockWeekly
	LockReleases
	LockIdeas
	LockRecordings
	LockSelfAnalytics
	LockRepairRollups
	LockEndpoints

	// Keep last: the count the test checks AllJobs against.
	lockKeyCount = iota
)

// Task is one unit of work inside a job, held to its own cadence through
// cron_state. A named type rather than a bare string because a mistyped task is
// silent and expensive: LastRun finds no row, reports the zero time forever, and
// a task meant to run once a day runs on every single pass.
type Task string

// Job is a scheduled job's identity, carrying both halves of it: the
// advisory-lock key that makes its passes mutually exclusive, and the cron_state
// prefix its task timestamps live under. They used to travel separately, a typed
// key and a bare string handed to NewState, with nothing tying them together, so
// a job could take one job's lock while stamping another's state. Passing the Job
// itself makes that unrepresentable.
type Job struct {
	Key  LockKey
	Name string
}

var (
	JobUsage            = Job{Key: LockUsage, Name: "usage"}
	JobBillingReconcile = Job{Key: LockBillingReconcile, Name: "billing_reconcile"}
	JobPurge            = Job{Key: LockPurge, Name: "purge"}
	JobBillingMeter     = Job{Key: LockBillingMeter, Name: "billing_meter"}
	JobRetention        = Job{Key: LockRetention, Name: "retention"}
	JobExpiredTokens    = Job{Key: LockExpiredTokens, Name: "expired_tokens"}
	JobAffiliates       = Job{Key: LockAffiliates, Name: "affiliates"}
	JobErasure          = Job{Key: LockErasure, Name: "erasure"}
	JobTiles            = Job{Key: LockTiles, Name: "tiles"}
	JobBursts           = Job{Key: LockBursts, Name: "bursts"}
	JobNotes            = Job{Key: LockNotes, Name: "notes"}
	JobAlerts           = Job{Key: LockAlerts, Name: "alerts"}
	JobWeekly           = Job{Key: LockWeekly, Name: "weekly"}
	JobReleases         = Job{Key: LockReleases, Name: "releases"}
	JobIdeas            = Job{Key: LockIdeas, Name: "ideas"}
	JobRecordings       = Job{Key: LockRecordings, Name: "recordings"}
	JobSelfAnalytics    = Job{Key: LockSelfAnalytics, Name: "self_analytics"}
	JobRepairRollups    = Job{Key: LockRepairRollups, Name: "repair_rollups"}
	JobEndpoints        = Job{Key: LockEndpoints, Name: "endpoints"}
)

// AllJobs is every job. A test holds the scheduler's table to it.
var AllJobs = []Job{
	JobUsage, JobBillingReconcile, JobPurge, JobBillingMeter, JobRetention, JobExpiredTokens, JobAffiliates, JobErasure,
	JobTiles, JobBursts, JobNotes, JobAlerts, JobWeekly, JobReleases, JobIdeas, JobRecordings, JobSelfAnalytics,
	JobRepairRollups, JobEndpoints,
}

// What JobIdeas does: it tests the projects' ideas, and then looks for ideas by itself. The server reads when each was last done.
const (
	TaskTestIdeas   Task = "test"
	TaskSearchIdeas Task = "search"
)

// TaskCheckEndpoints is all that JobEndpoints does. The server reads when it was last done.
const TaskCheckEndpoints Task = "check"
