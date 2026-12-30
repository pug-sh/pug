package selfanalytics

import (
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/deps/postgres"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

func TestChanges(t *testing.T) {
	const id, org, usage = "s1", "o1", entitlement.SlugUsage
	made, last, heard, nextMonth := day(1), day(15), day(20), day(31).Add(time.Hour)
	plan, ok := entitlement.PlanBySlug(usage)
	if !ok {
		t.Fatal("the test needs a plan")
	}
	now := func(status, plan string, period time.Time) dbread.ListChangedSubscriptionsRow {
		return dbread.ListChangedSubscriptionsRow{
			ID: id, OrgID: org, CreateTime: postgres.NewTimestamptz(made), Status: status, PlanSlug: plan, PriceCents: 1999, Currency: billing.Currency,
			CurrentPeriodStart: postgres.NewTimestamptz(period), ProviderUpdatedAt: postgres.NewTimestamptz(heard),
		}
	}
	// then is now with what the last look saw.
	then := func(status, plan string, period time.Time, row dbread.ListChangedSubscriptionsRow) dbread.ListChangedSubscriptionsRow {
		row.LastStatus, row.LastPlanSlug, row.LastPeriodStart = postgres.NewText(status), postgres.NewText(plan), postgres.NewTimestamptz(period)
		return row
	}
	free := now("active", usage, made)
	free.PriceCents = 0
	yen := now("active", usage, made)
	yen.Currency = "JPY" // 1,999 of them, since a yen has no hundredths
	noPeriod := now("active", usage, made)
	noPeriod.CurrentPeriodStart = pgtype.Timestamptz{}

	atHeard := id + "/2026-12-20T00:00:00Z"
	started := commoneventsv1.SubscriptionStartedProperties_builder{SubscriptionId: new(id), PlanId: new(usage), PlanName: &plan.DisplayName, Amount: new(19.99), Currency: new(billing.Currency)}
	firstReport := report{key: id, at: made, event: started.Build()}
	renewed := report{key: id + "/2026-12-31T01:00:00Z", at: nextMonth, event: commoneventsv1.SubscriptionRenewedProperties_builder{SubscriptionId: new(id), PlanId: new(usage), PlanName: &plan.DisplayName}.Build()}
	resumed := report{key: atHeard, at: heard, earliest: last, event: commoneventsv1.SubscriptionResumedProperties_builder{SubscriptionId: new(id), PlanId: new(usage), PlanName: &plan.DisplayName}.Build()}
	canceled := report{key: atHeard, at: heard, earliest: last, event: commoneventsv1.SubscriptionCanceledProperties_builder{SubscriptionId: new(id), PlanId: new(usage), PlanName: &plan.DisplayName}.Build()}
	startedLate := report{key: id, at: heard, earliest: last, event: started.Build()}
	withoutPrice := started
	withoutPrice.Amount, withoutPrice.Currency = nil, nil
	custom := started
	custom.PlanId, custom.PlanName = new("custom"), new("Custom")
	retired := started
	retired.PlanId, retired.PlanName = new("retired"), nil

	for name, test := range map[string]struct {
		row  dbread.ListChangedSubscriptionsRow
		want []report
	}{
		"first look":                               {now("active", usage, made), []report{firstReport}},
		"first look, without a fixed price":        {free, []report{{key: id, at: made, event: withoutPrice.Build()}}},
		"first look, a price in another currency":  {yen, []report{{key: id, at: made, event: withoutPrice.Build()}}},
		"first look, a deal":                       {now("active", "custom", made), []report{{key: id, at: made, event: custom.Build()}}},
		"first look, a plan the catalog forgot":    {now("active", "retired", made), []report{{key: id, at: made, event: retired.Build()}}},
		"first look, a later period":               {now("active", usage, nextMonth), []report{firstReport, renewed}},
		"first look, no period named":              {noPeriod, []report{firstReport}},
		"first look, its card failed":              {now("past_due", usage, made), []report{firstReport}},
		"first look, over since":                   {now("cancelled", usage, nextMonth), []report{firstReport}},
		"first look, paused since":                 {now("paused", usage, made), []report{firstReport}},
		"first look, never paid":                   {now("failed", usage, made), nil},
		"first look, a status pug has no word for": {now("pending", usage, made), nil},
		"paid at last":                             {then("pending", usage, made, now("active", usage, heard)), []report{startedLate}},
		"never paid":                               {then("pending", usage, made, now("failed", usage, made)), nil},
		"over, and never paid":                     {then("pending", usage, made, now("expired", usage, nextMonth)), nil},
		"a card that fails":                        {then("active", usage, made, now("past_due", usage, made)), nil},
		"a card that works again":                  {then("past_due", usage, made, now("active", usage, made)), nil},
		"a new period":                             {then("active", usage, made, now("active", usage, nextMonth)), []report{renewed}},
		"a period that moved by an hour":           {then("active", usage, nextMonth.Add(-time.Hour), now("active", usage, nextMonth)), nil},
		"over":                                     {then("active", usage, made, now("cancelled", usage, nextMonth)), []report{canceled}},
		"over after its card failed":               {then("past_due", usage, made, now("expired", usage, made)), []report{canceled}},
		"over in another word":                     {then("cancelled", usage, made, now("expired", usage, made)), nil},
		"paused": {then("active", usage, made, now("paused", usage, made)), []report{{
			key: atHeard, at: heard, earliest: last, event: commoneventsv1.SubscriptionPausedProperties_builder{SubscriptionId: new(id), PlanId: new(usage), PlanName: &plan.DisplayName}.Build(),
		}}},
		"resumed":                       {then("paused", usage, made, now("active", usage, made)), []report{resumed}},
		"resumed with a new period":     {then("paused", usage, made, now("active", usage, nextMonth)), []report{resumed, renewed}},
		"back after it was called over": {then("cancelled", usage, made, now("active", usage, made)), []report{resumed}},
		"another plan and a new period": {then("active", usage, made, now("active", "custom", nextMonth)), []report{{
			key: atHeard + "/custom", at: heard, earliest: last, event: commoneventsv1.SubscriptionChangedProperties_builder{
				SubscriptionId: new(id), PreviousPlanId: new(usage), PreviousPlanName: &plan.DisplayName, NewPlanId: new("custom"), NewPlanName: new("Custom"),
			}.Build(),
		}}},
	} {
		got := changes(test.row, last)
		if len(got) != len(test.want) {
			t.Errorf("%s: got %v, want %v", name, got, test.want)
			continue
		}
		for i, r := range got {
			want := test.want[i]
			if r.key != want.key || !r.at.Equal(want.at) || !r.earliest.Equal(want.earliest) || !proto.Equal(r.event, want.event) {
				t.Errorf("%s: got %s at %s, after %s: %v, want %s at %s, after %s: %v", name, r.key, r.at, r.earliest, r.event, want.key, want.at, want.earliest, want.event)
			}
			if r.about != (subject{orgID: org}) || r.extra["workspaceId"].GetStringValue() != org {
				t.Errorf("%s: it is about %v with %v, want the organization", name, r.about, r.extra)
			}
			if _, _, err := r.build("customer"); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}

func TestSubscriptions(t *testing.T) {
	f := newFixture(t)
	ada := f.newCustomer("ada@example.com", day(1))
	org, empty := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	paid, waits := f.newSubscription(org, day(2)), f.newSubscription(empty, day(2))
	s, told := f.service(), 0
	// pass looks at the subscriptions once, and want is what it has to tell of them.
	pass := func(want ...string) {
		t.Helper()
		if err := s.subscriptions(t.Context()); err != nil {
			t.Fatal(err)
		}
		rows, err := f.pg.Query(t.Context(), "select kind || ' ' || left(key, 20) from self_analytics_events order by create_time offset $1", told)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("got %q, %v; want %q", got, err, want)
		}
		told += len(got)
	}
	pass("subscription_started " + paid)
	f.exec("update billing_subscriptions set provider_updated_at = now()") // as the reconcile job does on every run
	pass()
	changed, err := s.reads.ListChangedSubscriptions(t.Context(), dbread.ListChangedSubscriptionsParams{ProjectID: f.project, PageSize: 10})
	if err != nil || len(changed) != 1 || changed[0].ID != waits {
		t.Errorf("got %v, %v; want a look only at the one that nobody was told of", changed, err)
	}
	f.exec("update billing_subscriptions set current_period_start = $1 where id = $2", day(31), paid)
	pass("subscription_renewed " + paid)
	for _, plan := range []string{"custom", entitlement.SlugUsage} { // there and back, both of which the provider dates to one second
		f.exec("update billing_subscriptions set plan_slug = $1 where id = $2", plan, paid)
		pass("subscription_changed " + paid)
	}
	f.exec("update billing_subscriptions set status = 'a new word of theirs' where id = $1", paid)
	pass()
	f.exec("update billing_subscriptions set status = 'cancelled' where id = $1", paid)
	pass("subscription_canceled " + paid)
	pass()

	f.join(empty, f.newCustomer("bo@example.com", day(1)), admin, day(10)) // now there is somebody to tell of
	pass("subscription_started " + waits)
}
