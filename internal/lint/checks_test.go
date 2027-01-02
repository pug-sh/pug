package lint_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/lint"
)

// knownFindings pins work that is parked on purpose, not a cleanup backlog:
// devices, campaigns and scheduler are complete worker packages held for a
// later release, so no command wires them and no image ships them, and two look
// up consumers schema/nats/consumers.yaml never declared. Listed verbatim so
// drift fails the build in either direction: a new finding, or one of these
// disappearing because the package was deleted rather than shipped. Their RPC
// handlers (rpc/shared/campaigns, rpc/shared/delivery, rpc/sdk/devices) and the
// helpers only parked code calls are parked too; deadcode pins them, and
// unreferenced pins a device query held for them.
var knownFindings = map[string][]string{
	"deadcode": {
		"internal/app/server/rpc/sdk/devices/handler.go: unreachable: NewServer, Server.Subscribe, Server.UpdateStatus, Server.UpdateToken",
		"internal/app/server/rpc/shared/campaigns/handler.go: unreachable: server.BatchGet, server.Delete, NewServer",
		"internal/app/server/rpc/shared/delivery/handler.go: unreachable: Server.RecordEvent, NewServer",
		"internal/app/workers/campaigns/worker.go: unreachable: Run, StartWorker",
		"internal/app/workers/devices/worker.go: unreachable: Run, StartWorker",
		"internal/app/workers/scheduler/scheduler.go: unreachable: Run, StartWorker, Scheduler.pollAndPublish, init#1",
		"internal/core/campaigns/service.go: unreachable: Service.ProjectExistsForOrgMember",
	},
	"nats-consumer-declared": {
		`internal/app/workers/campaigns/worker.go: consumer "campaign-processor-durable" is not declared in schema/nats/consumers.yaml`,
		`internal/app/workers/devices/worker.go: consumer "device-processor-durable" is not declared in schema/nats/consumers.yaml`,
	},
	"unreferenced": {
		"internal/gen/repo/dbread/profile_devices.sql.go: unreferenced: Queries.GetProfileDevicesByProfileID",
	},
	"worker-reachable": {
		"internal/app/workers/campaigns: declares an entrypoint but no cmd/pug command imports it",
		"internal/app/workers/devices: declares an entrypoint but no cmd/pug command imports it",
		"internal/app/workers/scheduler: declares an entrypoint but no cmd/pug command imports it",
	},
	"worker-shipped": {
		"internal/app/workers/campaigns: declares an entrypoint but no cmd/workers binary imports it",
		"internal/app/workers/devices: declares an entrypoint but no cmd/workers binary imports it",
		"internal/app/workers/scheduler: declares an entrypoint but no cmd/workers binary imports it",
	},
}

func TestChecksAcrossRepo(t *testing.T) {
	for _, c := range lint.Checks() {
		t.Run(c.Name, func(t *testing.T) {
			got, err := c.Run(moduleRoot)
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			slices.Sort(got)
			want := knownFindings[c.Name]
			if !slices.Equal(got, want) {
				t.Errorf("%s\n got: %s\nwant: %s", c.Doc,
					strings.Join(got, "\n      "), strings.Join(want, "\n      "))
			}
		})
	}
}

// billingWrites is one write query per owned table, so a fixture that wants no
// finding does not trip the stale-owner-map rule.
const billingWrites = `-- name: UpsertBillingEntitlement :one
insert into billing_entitlements (org_id) values (@org_id)
on conflict (org_id) do update set plan_slug = excluded.plan_slug
returning *;

-- name: InsertBillingEntitlementHistory :exec
insert into billing_entitlement_history (org_id) values (@org_id);

-- name: ApplyBillingSubscription :execrows
insert into billing_subscriptions (id) values (@id);

-- name: MarkBillingWebhookDeliveryProcessed :execrows
update billing_webhook_deliveries set processed_at = now();

-- name: PruneBillingCheckoutSessions :execrows
delete from billing_checkout_sessions where create_time < @cutoff;

-- name: GetBillingEntitlementForUpdate :one
select * from billing_entitlements where org_id = @org_id for update;

-- name: WriteAheadBillingMeterPeriod :exec
insert into billing_meter_periods (org_id) values (@org_id);

-- name: DeleteBillingProductPrice :exec
delete from billing_product_prices where provider_product_id = @provider_product_id;

-- name: SaveReleaseSite :exec
insert into release_sites (project_id) values (@project_id);

-- name: CreateRelease :exec
insert into releases (id) values (@id);

-- name: UpsertRetentionState :exec
insert into retention_state (org_id) values (@org_id);

-- name: CreateAffiliateReferral :execrows
insert into affiliate_referrals (org_id) values (@org_id);

-- name: CreateAffiliatePayment :execrows
insert into affiliate_payments (org_id) values (@org_id);

-- name: SetAlertSubscription :execrows
insert into alert_subscriptions (customer_id) values (@customer_id);

-- name: CreateAlertEmail :execrows
insert into alert_emails (id) values (@id);

-- name: CreateWeekSummary :execrows
insert into week_summaries (id) values (@id);

-- name: CreateIdea :one
insert into ideas (id) values (@id) returning *;

-- name: SaveSearch :exec
insert into idea_searches (project_id) values (@project_id);

-- name: StartTry :exec
insert into idea_tries (id) values (@id);

-- name: CreateSelfAnalyticsEvents :exec
insert into self_analytics_events (key) values (@key);

-- name: SaveSelfAnalyticsSubscription :exec
insert into self_analytics_subscriptions (subscription_id) values (@subscription_id);

-- name: SaveSelfAnalyticsRoles :exec
insert into self_analytics_members (customer_id) values (@customer_id);

-- name: CreateEndpoint :one
insert into endpoints (id) values (@id) returning *;
`

const fixtureGoMod = "module fixture\n\ngo 1.27\n"

func TestChecksDetectViolations(t *testing.T) {
	tests := []struct {
		check string
		files map[string]string
		want  string
	}{
		{
			check: "table-has-one-writer",
			files: map[string]string{
				"schema/postgres/queries/write/billing.sql": billingWrites,
				"internal/core/billing/subscription/a.go":   "package subscription\n\nfunc f(w q) { w.UpsertBillingEntitlement(nil) }\n",
			},
			want: "calls UpsertBillingEntitlement, which writes billing_entitlements; only internal/core/billing/entitlement may",
		},
		{
			check: "table-has-one-writer",
			files: map[string]string{
				// A data-modifying CTE puts the write mid-statement, under a read's name.
				"schema/postgres/queries/write/billing.sql": billingWrites +
					"\n-- name: ListAndPrune :many\nwith d as (delete from billing_checkout_sessions returning *) select * from d;\n",
				"internal/core/billing/entitlement/a.go": "package entitlement\n\nfunc f(w q) { w.ListAndPrune(nil) }\n",
			},
			want: "calls ListAndPrune, which writes billing_checkout_sessions",
		},
		{
			check: "table-has-one-writer",
			files: map[string]string{
				"schema/postgres/queries/write/billing.sql": billingWrites,
				"internal/core/billing/entitlement/a.go": "package entitlement\n\n" +
					"func f(w q) { w.UpsertBillingEntitlement(nil); w.InsertBillingEntitlementHistory(nil) }\n",
				"internal/core/billing/subscription/a.go": "package subscription\n\nfunc f(w q) { w.ApplyBillingSubscription(nil) }\n",
				// A row lock is not a write, so any package may take one.
				"internal/app/x/lock.go": "package x\n\nfunc f(w q) { w.GetBillingEntitlementForUpdate(nil) }\n",
				// Seeding a row in a test is not a second writer.
				"internal/app/x/a_test.go": "package x\n\nfunc f(w q) { w.ApplyBillingSubscription(nil) }\n",
			},
			want: "",
		},
		{
			check: "table-has-one-writer",
			files: map[string]string{
				// A table renamed out from under the owner map must fail, not pass unguarded.
				"schema/postgres/queries/write/billing.sql": "-- name: UpsertBillingEntitlement :one\n" +
					"insert into billing_entitlements (org_id) values (@org_id) returning *;\n",
			},
			want: "billing_subscriptions has an owner but no write query mutates it",
		},
		{
			check: "sqlc-read-is-read-only",
			files: map[string]string{
				"schema/postgres/queries/read/a.sql": "-- name: GetThing :one\nselect * from things;\n\n-- name: BumpThing :exec\nupdate things set n = n + 1;\n",
			},
			want: "UPDATE statement in the read query set",
		},
		{
			check: "sqlc-read-is-read-only",
			files: map[string]string{
				// Grouping the query set into subdirectories must not hide it.
				"schema/postgres/queries/read/campaigns/a.sql": "-- name: BumpThing :exec\nupdate things set n = n + 1;\n",
			},
			want: "UPDATE statement in the read query set",
		},
		{
			check: "sqlc-read-is-read-only",
			files: map[string]string{
				"schema/postgres/queries/read/a.sql": "-- name: GetAndPurge :many\nwith d as (delete from things returning *) select * from d;\n",
			},
			want: "DELETE FROM statement in the read query set",
		},
		{
			check: "sqlc-read-is-read-only",
			files: map[string]string{
				// `for update` is a row lock, not a mutation.
				"schema/postgres/queries/read/a.sql": "-- name: LockThing :one\nselect 1\nfor update;\n",
			},
			want: "",
		},
		{
			check: "sqlc-read-is-read-only",
			files: map[string]string{
				// A CTE puts the UPDATE mid-line, where a line-anchored pattern
				// cannot see it.
				"schema/postgres/queries/read/a.sql": "-- name: GetAndBump :many\nwith d as (select id from things) update things set n = n + 1 from d;\n",
			},
			want: "UPDATE statement in the read query set",
		},
		{
			check: "sqlc-read-is-read-only",
			files: map[string]string{
				// Neither a locking clause nor a column called updated_at.
				"schema/postgres/queries/read/a.sql": "-- name: LockThing :one\nselect updated_at from things for no key update;\n",
			},
			want: "",
		},
		{
			check: "sqlc-read-is-read-only",
			files: map[string]string{
				// An apostrophe in a comment or a -- in a string must not hide the next query.
				"schema/postgres/queries/read/a.sql": "-- name: GetThing :one\n-- Don't lock it.\nselect * from things where note like '%--%';\n\n" +
					"-- name: BumpThing :exec\nupdate things set note = 'x';\n",
			},
			want: "UPDATE statement in the read query set",
		},
		{
			check: "sqlc-write-mutates-or-locks",
			files: map[string]string{
				// A column called update_time is not a write.
				"schema/postgres/queries/write/a.sql": "-- name: BumpThing :exec\nupdate things set n = n + 1;\n\n" +
					"-- name: GetThing :one\nselect * from things order by update_time;\n",
			},
			want: "query GetThing neither mutates nor locks",
		},
		{
			check: "sqlc-write-mutates-or-locks",
			files: map[string]string{
				// A write or lock named only in a comment or a string is still a read.
				"schema/postgres/queries/write/a.sql": "-- name: GetThing :one\n-- Read before we update it.\n" +
					"/* update things set n = 1 */ select * from things where note = 'for share';\n",
			},
			want: "query GetThing neither mutates nor locks",
		},
		{
			check: "sqlc-write-mutates-or-locks",
			files: map[string]string{
				// Row locks, advisory locks, table locks and a data-modifying CTE all need the write tx.
				"schema/postgres/queries/write/a.sql": "-- name: LockThing :one\nselect * from things for update;\n\n" +
					"-- name: LockThingNoKey :one\nselect * from things for no key update;\n\n" +
					"-- name: ShareThing :one\nselect * from things for share;\n\n" +
					"-- name: KeyShareThing :one\nselect * from things for key share;\n\n" +
					"-- name: LockOrg :exec\nselect pg_advisory_xact_lock(hashtext(@id::text));\n\n" +
					"-- name: TryLock :one\nselect pg_try_advisory_xact_lock(@key::bigint) as acquired;\n\n" +
					"-- name: LockThings :exec\nlock table things in share row exclusive mode;\n\n" +
					"-- name: LockOthers :exec\nLOCK others;\n\n" +
					"-- name: ListAndPrune :many\nwith d as (delete from things returning *) select * from d;\n",
			},
			want: "",
		},
		{
			check: "sqlc-write-mutates-or-locks",
			files: map[string]string{
				// A column called lock is not a lock.
				"schema/postgres/queries/write/a.sql": "-- name: GetLock :one\nselect lock from things;\n",
			},
			want: "query GetLock neither mutates nor locks",
		},
		{
			check: "sqlc-query-naming",
			files: map[string]string{
				"schema/postgres/queries/read/a.sql": "-- name: GetThingById :one\nselect 1;\n",
			},
			want: `must spell ID in uppercase`,
		},
		{
			check: "sqlc-query-naming",
			files: map[string]string{
				// A plural Ids mid-name is still a lowercase ID.
				"schema/postgres/queries/read/a.sql": "-- name: ListIdsByProject :many\nselect 1;\n",
			},
			want: `must spell ID in uppercase`,
		},
		{
			check: "sqlc-query-naming",
			files: map[string]string{
				// Id followed by a lowercase letter is a word, not an initialism.
				"schema/postgres/queries/read/a.sql": "-- name: GetIdentityByEmail :one\nselect 1;\n",
			},
			want: "",
		},
		{
			check: "sqlc-query-naming",
			files: map[string]string{
				"schema/postgres/queries/read/a.sql": "-- name: GetProjectIds :many\nselect 1;\n",
			},
			want: `must spell ID in uppercase`,
		},
		{
			check: "sqlc-query-naming",
			files: map[string]string{
				"schema/postgres/queries/read/a.sql": "-- name: get_thing :one\nselect 1;\n",
			},
			want: `is not PascalCase`,
		},
		{
			check: "migration-numbering",
			files: map[string]string{
				"schema/postgres/migrations/001_a.sql":   "",
				"schema/postgres/migrations/002_b.sql":   "",
				"schema/postgres/migrations/002_c.sql":   "",
				"schema/clickhouse/migrations/001_a.sql": "",
			},
			want: "migration 2 is used twice",
		},
		{
			check: "migration-numbering",
			files: map[string]string{
				"schema/postgres/migrations/001_a.sql":   "",
				"schema/postgres/migrations/003_c.sql":   "",
				"schema/clickhouse/migrations/001_a.sql": "",
			},
			want: "numbering has a gap at 2",
		},
		{
			check: "nats-consumer-declared",
			files: map[string]string{
				"schema/nats/consumers.yaml":  "consumers:\n  - name: \"real\"\n    stream_name: \"events\"\n    durable_name: \"real-durable\"\n",
				"schema/nats/streams.yaml":    "streams:\n  - name: \"events\"\n",
				"internal/app/workers/x/w.go": "package x\nfunc Run() { c, _ := n.GetConsumerConfigByName(\"ghost-durable\"); _ = c }\n",
			},
			want: `consumer "ghost-durable" is not declared`,
		},
		{
			check: "nats-consumer-declared",
			files: map[string]string{
				"schema/nats/consumers.yaml": "consumers:\n  - name: \"real\"\n    stream_name: \"nope\"\n    durable_name: \"real-durable\"\n",
				"schema/nats/streams.yaml":   "streams:\n  - name: \"events\"\n",
			},
			want: `binds unknown stream "nope"`,
		},
		{
			check: "worker-reachable",
			files: map[string]string{
				"cmd/pug/main.go":                  "package main\nimport _ \"github.com/pug-sh/pug/internal/app/workers/wired\"\n",
				"internal/app/workers/wired/w.go":  "package wired\nfunc Run() {}\n",
				"internal/app/workers/orphan/w.go": "package orphan\nfunc StartWorker() {}\n",
			},
			want: "internal/app/workers/orphan: declares an entrypoint",
		},
		{
			check: "worker-reachable",
			files: map[string]string{
				// A test binary ships nothing, so its import is not evidence.
				"cmd/pug/main.go":                  "package main\nfunc main() {}\n",
				"cmd/pug/main_test.go":             "package main\nimport _ \"github.com/pug-sh/pug/internal/app/workers/orphan\"\n",
				"internal/app/workers/orphan/w.go": "package orphan\nfunc StartWorker() {}\n",
			},
			want: "internal/app/workers/orphan: declares an entrypoint",
		},
		{
			check: "cron-reachable",
			files: map[string]string{
				"internal/app/cron/orphan/c.go": "package orphan\nimport \"context\"\nfunc Run(ctx context.Context) error { return nil }\n",
				"cmd/cron/.keep":                "",
			},
			want: "no cmd/cron binary imports it",
		},
		{
			check: "depguard-targets-exist",
			files: map[string]string{
				".golangci.yml": "linters:\n  settings:\n    depguard:\n      rules:\n        typo:\n          files: [\"**/internal/coer/**\", \"!$test\"]\n          deny:\n            - pkg: connectrpc.com/connect\n",
			},
			want: "matches no such path",
		},
		{
			check: "depguard-targets-exist",
			files: map[string]string{
				".golangci.yml": "linters:\n  settings:\n    depguard:\n      rules:\n        moved:\n          files: [\"!$test\"]\n          deny:\n            - pkg: github.com/pug-sh/pug/internal/gone\n",
			},
			want: "denies no such package",
		},
		{
			check: "depguard-targets-exist",
			files: map[string]string{
				".golangci.yml": "linters:\n  settings:\n    depguard:\n      rules:\n        moved:\n          files: [\"!$test\"]\n          allow:\n            - github.com/pug-sh/pug/internal/gone$\n",
			},
			want: "allows no such package",
		},
		{
			check: "depguard-targets-exist",
			files: map[string]string{
				// The `$` that makes an entry exact is not part of the path.
				"internal/core/billing/x.go": "package billing\n",
				".golangci.yml":              "linters:\n  settings:\n    depguard:\n      rules:\n        ok:\n          list-mode: lax\n          files: [\"!$test\"]\n          allow:\n            - github.com/pug-sh/pug/internal/core/billing$\n          deny:\n            - pkg: github.com/pug-sh/pug/internal/core\n",
			},
			want: "",
		},
		{
			check: "depguard-targets-exist",
			files: map[string]string{
				// A filename component is not a directory; stat'ing the whole
				// pattern would condemn a glob that matches.
				"internal/core/x.go": "package core\n",
				".golangci.yml":      "linters:\n  settings:\n    depguard:\n      rules:\n        ok:\n          files: [\"**/internal/core/**/*.go\"]\n          deny:\n            - pkg: connectrpc.com/connect\n",
			},
			want: "",
		},
		{
			check: "depguard-targets-exist",
			files: map[string]string{
				"internal/core/x.go": "package core\n",
				".golangci.yml":      "linters:\n  settings:\n    depguard:\n      rules:\n        typo:\n          files: [\"**/internal/coer/**/*.go\"]\n          deny:\n            - pkg: connectrpc.com/connect\n",
			},
			want: "matches no such path",
		},
		{
			check: "property-pattern-pinned",
			files: map[string]string{
				"proto/a.proto": "message M {\n  string property = 1 [(buf.validate.field).string.min_len = 1];\n}\n",
			},
			want: "has no pattern constraint",
		},
		{
			check: "property-pattern-pinned",
			files: map[string]string{
				"proto/a.proto": "message M {\n  repeated string property_keys = 1;\n}\n",
			},
			want: "has no pattern constraint",
		},
		{
			check: "property-pattern-pinned",
			files: map[string]string{
				"proto/a.proto": "message M {\n  optional string property_name = 1;\n}\n",
			},
			want: "has no pattern constraint",
		},
		{
			check: "nats-consumer-declared",
			files: map[string]string{
				"schema/nats/consumers.yaml":  "consumers:\n  - name: \"real\"\n    stream_name: \"events\"\n    durable_name: \"real-durable\"\n",
				"schema/nats/streams.yaml":    "streams:\n  - name: \"events\"\n",
				"internal/app/workers/x/w.go": "package x\nconst durable = \"ghost\"\nfunc Run() { c, _ := n.GetConsumerConfigByName(durable); _ = c }\n",
			},
			want: "is not a literal",
		},
		{
			check: "property-pattern-pinned",
			files: map[string]string{
				"proto/a.proto": "message M {\n  string metric_property = 1 [(buf.validate.field) = {\n    string: {pattern: \"^.*$\"}\n  }];\n}\n",
			},
			want: "uses unreviewed pattern",
		},
		{
			check: "exhaustive-ignore-not-in-tests",
			files: map[string]string{
				"internal/core/x/a_test.go": "package x\n\n//exhaustive:ignore\nvar _ = 1\n",
			},
			want: "in a test is unchecked",
		},
		{
			check: "exhaustive-ignore-not-in-tests",
			files: map[string]string{
				// The directive as fixture data declares nothing.
				"internal/core/x/a_test.go": "package x\n\nconst src = `//exhaustive:ignore`\n",
			},
			want: "",
		},
		{
			check: "deadcode",
			files: map[string]string{
				"go.mod":  fixtureGoMod,
				"main.go": "package main\n\nfunc main() {}\n\nfunc orphan() {}\n",
			},
			want: "main.go: unreachable: orphan",
		},
		{
			check: "deadcode",
			files: map[string]string{
				"go.mod":       fixtureGoMod,
				"main.go":      "package main\n\nfunc main() {}\n\nfunc helper() {}\n",
				"main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestHelper(t *testing.T) { helper() }\n",
			},
			want: "",
		},
		{
			check: "unreferenced",
			files: map[string]string{
				"go.mod": fixtureGoMod,
				"a/a.go": "package a\n\nconst Orphan = 1\n",
			},
			want: "a/a.go: unreferenced: Orphan",
		},
		{
			check: "unreferenced",
			files: map[string]string{
				"go.mod":      fixtureGoMod,
				"a/a.go":      "package a\n\nconst Helper = 1\n",
				"a/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestHelper(t *testing.T) { _ = Helper }\n",
			},
			want: "",
		},
		{
			check: "unreferenced",
			files: map[string]string{
				"go.mod": fixtureGoMod,
				// A const block is one enum or registry, kept whole by any member.
				"a/a.go": "package a\n\nconst (\n\tKindA = \"a\"\n\tKindB = \"b\"\n)\n\nfunc F() string { return KindA }\n",
			},
			want: "",
		},
		{
			check: "unreferenced",
			files: map[string]string{
				"go.mod": fixtureGoMod,
				"a/a.go": "package a\n\nconst (\n\tPublic  = 1\n\tprivate = 2\n)\n\nfunc F() int { return private }\n",
			},
			want: "",
		},
		{
			check: "unreferenced",
			files: map[string]string{
				"go.mod": fixtureGoMod,
				// A sibling's use does not keep the block.
				"a/a.go": "package a\n\nconst (\n\tbase   = 1\n\tPublic = base + 1\n)\n",
			},
			want: "a/a.go: unreferenced: Public",
		},
		{
			check: "unreferenced",
			files: map[string]string{
				"go.mod": fixtureGoMod,
				// An unkeyed literal, here an elided &T{1}, sets a field without naming it.
				"a/a.go": "package a\n\ntype T struct {\n\tValue int\n}\n\nvar _ = []*T{{1}}\n",
			},
			want: "",
		},
		{
			check: "unreferenced",
			files: map[string]string{
				"go.mod": fixtureGoMod,
				"a/a.go": "package a\n\ntype T struct {\n\tUsed int\n\tDead int\n}\n\nfunc F() int { return T{}.Used }\n",
			},
			want: "a/a.go: unreferenced: T.Dead",
		},
		{
			check: "unreferenced",
			files: map[string]string{
				"go.mod": fixtureGoMod,
				// Decoding fills a tagged field without naming it.
				"a/a.go": "package a\n\ntype T struct {\n\tSchema string `json:\"$schema\"`\n}\n\nvar _ T\n",
			},
			want: "",
		},
		{
			check: "unreferenced",
			files: map[string]string{
				"go.mod": fixtureGoMod,
				// Its own receiver is not a use: nothing can call M without a T.
				"a/a.go": "package a\n\ntype T struct{}\n\nfunc (T) M() {}\n",
			},
			want: "a/a.go: unreferenced: T",
		},
		{
			check: "unreferenced",
			files: map[string]string{
				"go.mod":      fixtureGoMod,
				"db/a.sql.go": "// Code generated by sqlc. DO NOT EDIT.\n// source: a.sql\n\npackage db\n\ntype Queries struct{}\n\nfunc (q *Queries) GetThing() {}\n",
			},
			want: "db/a.sql.go: unreferenced: Queries.GetThing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.check+"/"+tt.want, func(t *testing.T) {
			root := t.TempDir()
			for name, body := range tt.files {
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got := runCheck(t, tt.check, root)
			if tt.want == "" {
				if len(got) > 0 {
					t.Errorf("want no findings, got: %v", got)
				}
				return
			}
			if !slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, tt.want) }) {
				t.Errorf("want a finding containing %q, got: %v", tt.want, got)
			}
		})
	}
}

// A query directory that has moved must be an error, not zero findings: a glob
// that matches nothing is indistinguishable from a clean tree.
func TestSqlcChecksFailOnMissingQueryDir(t *testing.T) {
	for _, name := range []string{"sqlc-read-is-read-only", "sqlc-write-mutates-or-locks", "sqlc-query-naming", "table-has-one-writer"} {
		t.Run(name, func(t *testing.T) {
			for _, c := range lint.Checks() {
				if c.Name != name {
					continue
				}
				if _, err := c.Run(t.TempDir()); err == nil {
					t.Errorf("%s: want an error for a missing query directory, got nil", name)
				}
			}
		})
	}
}

func runCheck(t *testing.T, name, root string) []string {
	t.Helper()
	for _, c := range lint.Checks() {
		if c.Name != name {
			continue
		}
		got, err := c.Run(root)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return got
	}
	t.Fatalf("no such check: %s", name)
	return nil
}
