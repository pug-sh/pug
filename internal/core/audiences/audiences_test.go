package audiences

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	audiencesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/audiences/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestPreviewResolvesPeopleAndEvaluatesRollingRules(t *testing.T) {
	if testing.Short() {
		t.Skip("requires ClickHouse")
	}
	ch := testutil.SetupClickHouse(t).Conn
	ctx := t.Context()
	now := time.Date(2026, 1, 10, 12, 0, 0, 250_000_000, time.UTC)
	exec := func(sql string, args ...any) {
		t.Helper()
		if err := ch.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	addProfile := func(project, id, externalID, plan string, deleted uint8) {
		exec("INSERT INTO profiles (project_id, id, external_id, properties, is_deleted) VALUES (?, ?, ?, ?, ?)",
			project, id, externalID, `{"plan":"`+plan+`"}`, deleted)
	}
	addProfile("shop", "matching", "maya", "pro", 0)
	addProfile("shop", "converted", "sam", "pro", 0)
	addProfile("shop", "duplicate", "jo", "pro", 0)
	addProfile("shop", "wrong-plan", "lee", "free", 0)
	addProfile("shop", "deleted", "pat", "pro", 1)
	addProfile("shop", "no-activity", "drew", "pro", 0)
	addProfile("shop", "legacy-anonymous", "", "pro", 0)
	addProfile("other", "other-person", "maya", "pro", 0)
	exec("INSERT INTO profile_aliases (project_id, profile_id, alias_id) VALUES (?, ?, ?)", "shop", "matching", "anon-before-login")
	exec("INSERT INTO profile_aliases (project_id, profile_id, alias_id) VALUES (?, ?, ?)", "shop", "converted", "anon-sam")
	event := func(project, id, kind string, at time.Time, eventID uuid.UUID, bot bool) {
		exec("INSERT INTO events (project_id, distinct_id, kind, occur_time, event_id, bot) VALUES (?, ?, ?, fromUnixTimestamp64Milli(?), ?, ?)",
			project, id, kind, at.UnixMilli(), eventID.String(), bot)
	}
	for _, id := range []string{"anon-before-login", "maya", "sam", "anon-sam", "lee", "lee", "pat", "pat"} {
		event("shop", id, "trial_started", now.Add(-time.Hour), uuid.New(), false)
	}
	duplicate := uuid.New()
	event("shop", "jo", "trial_started", now.Add(-time.Hour), duplicate, false)
	event("shop", "jo", "trial_started", now.Add(-time.Hour), duplicate, false)
	event("shop", "jo", "trial_started", now.Add(-time.Hour), uuid.New(), true)
	event("shop", "anon-sam", "trial_converted", now.Add(-time.Minute), uuid.New(), false)
	event("other", "maya", "trial_converted", now.Add(-time.Minute), uuid.New(), false)
	event("shop", "maya", "trial_converted", now, uuid.New(), false)

	rules := ruleSet(trait("pro"), minimum("trial_started", 2), maximum("trial_converted", 0))
	service := NewService(nil, ch)
	got, err := service.Preview(ctx, "shop", rules, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Count != 1 || !slices.Equal(got.ProfileIDs, []string{"matching"}) {
		t.Fatalf("preview = %+v, want matching once", got)
	}
	got, err = service.Preview(ctx, "shop", rules, now.Add(24*time.Hour))
	if err != nil || got.Count != 0 {
		t.Fatalf("expired preview = %+v, %v", got, err)
	}
	got, err = service.Preview(ctx, "shop", ruleSet(trait("pro")), now)
	if err != nil || !slices.Equal(got.ProfileIDs, []string{"converted", "duplicate", "matching", "no-activity"}) {
		t.Fatalf("trait-only preview = %+v, %v", got, err)
	}
	got, err = service.Preview(ctx, "shop", ruleSet(maximum("trial_started", 0)), now)
	if err != nil || !slices.Equal(got.ProfileIDs, []string{"no-activity"}) {
		t.Fatalf("zero-event preview = %+v, %v", got, err)
	}
	empty := ruleSet(minimum("trial_started", 1))
	empty.GetGroups()[0].GetRules()[0].GetEventCount().SetTimeRange(commonv1.TimeRange_builder{
		From: timestamppb.New(now.Add(-time.Minute)), To: timestamppb.New(now),
	}.Build())
	empty.SetGroupsOperator(commonv1.LogicalOperator_LOGICAL_OPERATOR_OR)
	empty.SetGroups(append(empty.GetGroups(), ruleSet(trait("free")).GetGroups()...))
	got, err = service.Preview(ctx, "shop", empty, now)
	if err != nil || !slices.Equal(got.ProfileIDs, []string{"wrong-plan"}) {
		t.Fatalf("fixed range OR trait preview = %+v, %v", got, err)
	}
}

func TestSavedAudiencesAreProjectScopedAndVersioned(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	db := testutil.SetupPostgres(t)
	ctx := t.Context()
	seedProject := func() string {
		t.Helper()
		org, project := xid.New().String(), xid.New().String()
		if _, err := db.PgW.Exec(ctx, "insert into orgs (id, display_name) values ($1, 'org')", org); err != nil {
			t.Fatal(err)
		}
		if _, err := db.PgW.Exec(ctx, "insert into projects (id, org_id, display_name) values ($1, $2, 'project')", project, org); err != nil {
			t.Fatal(err)
		}
		return project
	}
	project, other := seedProject(), seedProject()
	service := NewService(db.PgW, nil)
	rules := ruleSet(trait("pro"), maximum("trial_converted", 0))
	created, err := service.Create(ctx, project, "  Trial users  ", rules)
	if err != nil {
		t.Fatal(err)
	}
	id := created.GetId()
	loaded, err := service.Get(ctx, project, id)
	if err != nil || loaded.GetName() != "Trial users" || !proto.Equal(loaded.GetRuleSet(), rules) {
		t.Fatalf("get = %v, %v", loaded, err)
	}
	if _, err := service.Get(ctx, other, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project get: %v", err)
	}
	if _, err := service.Update(ctx, other, id, 1, "Invalid", rules); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project update: %v", err)
	}
	if err := service.Delete(ctx, other, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project delete: %v", err)
	}
	updated, err := service.Update(ctx, project, id, created.GetRevision(), "Free trials", ruleSet(trait("free")))
	if err != nil || updated.GetRevision() != 2 {
		t.Fatalf("update = %v, %v", updated, err)
	}
	if _, err := service.Update(ctx, project, id, 1, "Stale", rules); !errors.Is(err, ErrChanged) {
		t.Fatalf("stale update: %v", err)
	}
	if _, err := service.Create(ctx, project, "Next", rules); err != nil {
		t.Fatal(err)
	}
	page, next, err := service.List(ctx, project, "", 1)
	if err != nil || len(page) != 1 || next == "" {
		t.Fatalf("first list page = %v, %q, %v", page, next, err)
	}
	page2, next, err := service.List(ctx, project, next, 1)
	if err != nil || len(page2) != 1 || next != "" || page2[0].GetId() == page[0].GetId() {
		t.Fatalf("second list page = %v, %q, %v", page2, next, err)
	}
	if err := service.Delete(ctx, project, id); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Get(ctx, project, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get after delete: %v", err)
	}
	if _, err := db.PgW.Exec(ctx, "delete from projects where id = $1", project); err != nil {
		t.Fatal(err)
	}
	if page, _, err := service.List(ctx, project, "", 10); err != nil || len(page) != 0 {
		t.Fatalf("list after project delete = %v, %v", page, err)
	}
}

func TestInvalidRulesAreRejectedBeforeEvaluation(t *testing.T) {
	f := commonv1.EventFilter_builder{Kind: proto.String("trial_started")}.Build()
	bad := audiencesv1.AudienceRule_builder{
		EventCount: audiencesv1.EventCountRule_builder{Event: f, AtMost: proto.Uint32(0)}.Build(),
	}.Build()
	_, err := NewService(nil, nil).Preview(t.Context(), "shop", ruleSet(bad), time.Now())
	if !errors.Is(err, ErrInvalidRules) {
		t.Fatalf("rule without a window: %v", err)
	}
}

// A rule set that breaks several rules is refused naming the first.
func TestInvalidRulesNameTheFirstBrokenRule(t *testing.T) {
	empty := &audiencesv1.AudienceRule{}
	_, err := NewService(nil, nil).Preview(t.Context(), "shop", ruleSet(empty, empty), time.Now())
	vErr, ok := errors.AsType[*protovalidate.ValidationError](err)
	if !errors.Is(err, ErrInvalidRules) || !ok || len(vErr.Violations) != 1 {
		t.Fatalf("err = %v, want ErrInvalidRules naming one broken rule", err)
	}
}

func TestRulesThatCannotBeEvaluatedCannotBeSaved(t *testing.T) {
	t.Run("expanded query exceeds budget", func(t *testing.T) {
		rules := &audiencesv1.AudienceRuleSet{}
		for range 5 {
			group := &audiencesv1.AudienceRuleGroup{}
			for range 10 {
				rule := minimum("trial_started", 1)
				event := rule.GetEventCount().GetEvent()
				for range 10 {
					event.SetFilters(append(event.GetFilters(), commonv1.PropertyFilter_builder{
						Property: proto.String(strings.Repeat("p", 42)),
						Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(),
						Value:    proto.String("1"),
					}.Build()))
				}
				group.SetRules(append(group.GetRules(), rule))
			}
			rules.SetGroups(append(rules.GetGroups(), group))
		}
		if _, _, err := encodeAudience("shop", "Complex audience", rules); !errors.Is(err, ErrInvalidRules) {
			t.Fatalf("oversized ClickHouse query accepted: %v", err)
		}
	})
	t.Run("event property source disagrees with its key", func(t *testing.T) {
		rule := minimum("trial_started", 1)
		rule.GetEventCount().GetEvent().SetFilters([]*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("$browser"),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
			Value:    proto.String("Chrome"),
			Source:   commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum(),
		}.Build()})
		if _, _, err := encodeAudience("shop", "Chrome users", ruleSet(rule)); !errors.Is(err, ErrInvalidRules) {
			t.Fatalf("mismatched event property source accepted: %v", err)
		}
	})
	// An audience keeps people by single events and by what they are, not by where their sessions began or ended.
	for _, source := range []commonv1.PropertySource{
		commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY, commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT,
	} {
		began := commonv1.PropertyFilter_builder{
			Property: proto.String("$pathname"),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
			Value:    proto.String("/pricing"),
			Source:   source.Enum(),
		}.Build()
		ofEvent := minimum("trial_started", 1)
		ofEvent.GetEventCount().GetEvent().SetFilters([]*commonv1.PropertyFilter{began})
		for name, rule := range map[string]*audiencesv1.AudienceRule{
			"event": ofEvent,
			"trait": audiencesv1.AudienceRule_builder{ProfileTrait: began}.Build(),
		} {
			t.Run(name+" by "+source.String(), func(t *testing.T) {
				if _, _, err := encodeAudience("shop", "From pricing", ruleSet(rule)); !errors.Is(err, ErrInvalidRules) {
					t.Fatalf("a filter by a session accepted: %v", err)
				}
			})
		}
	}
}

func ruleSet(rules ...*audiencesv1.AudienceRule) *audiencesv1.AudienceRuleSet {
	return audiencesv1.AudienceRuleSet_builder{Groups: []*audiencesv1.AudienceRuleGroup{
		audiencesv1.AudienceRuleGroup_builder{Rules: rules}.Build(),
	}}.Build()
}

func trait(plan string) *audiencesv1.AudienceRule {
	return audiencesv1.AudienceRule_builder{
		ProfileTrait: commonv1.PropertyFilter_builder{Property: proto.String("plan"),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(plan)}.Build(),
	}.Build()
}

func minimum(kind string, n uint32) *audiencesv1.AudienceRule {
	return eventCount(kind, audiencesv1.EventCountRule_builder{AtLeast: proto.Uint32(n)}.Build())
}

func maximum(kind string, n uint32) *audiencesv1.AudienceRule {
	return eventCount(kind, audiencesv1.EventCountRule_builder{AtMost: proto.Uint32(n)}.Build())
}

func eventCount(kind string, count *audiencesv1.EventCountRule) *audiencesv1.AudienceRule {
	count.SetEvent(commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build())
	count.SetLookbackSeconds(86_400)
	return audiencesv1.AudienceRule_builder{EventCount: count}.Build()
}
