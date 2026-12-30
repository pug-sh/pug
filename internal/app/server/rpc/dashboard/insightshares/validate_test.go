package insightshares

import (
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsharesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/insightshares/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// The rules protovalidate enforces, each on a request that is valid but for one change.
func TestCreateRules(t *testing.T) {
	days := func(from, to int64) *commonv1.TimeRange {
		return commonv1.TimeRange_builder{From: &timestamppb.Timestamp{Seconds: from * 86400}, To: &timestamppb.Timestamp{Seconds: to * 86400}}.Build()
	}
	sessions := func(kind insightsv1.InsightType) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{InsightType: kind.Enum(), Events: signups().GetInsight().GetSpec().GetEvents()}.Build()
	}
	for name, c := range map[string]struct {
		change func(*insightsharesv1.CreateRequest)
		ok     bool
	}{
		"as it is":             {func(*insightsharesv1.CreateRequest) {}, true},
		"dates that stay":      {func(r *insightsharesv1.CreateRequest) { r.SetTimeRange(days(1, 2)) }, true},
		"dates that go back":   {func(r *insightsharesv1.CreateRequest) { r.SetTimeRange(days(2, 1)) }, false},
		"dates without an end": {func(r *insightsharesv1.CreateRequest) { r.SetTimeRange(&commonv1.TimeRange{}) }, false},
		"no dates":             {func(r *insightsharesv1.CreateRequest) { r.ClearDates() }, false},
		"a range of no name":   {func(r *insightsharesv1.CreateRequest) { r.SetRollingRange(0) }, false},
		"a range nobody knows": {func(r *insightsharesv1.CreateRequest) { r.SetRollingRange(1000) }, false},
		"no title":             {func(r *insightsharesv1.CreateRequest) { r.ClearDisplayName() }, false},
		"an empty title":       {func(r *insightsharesv1.CreateRequest) { r.SetDisplayName("") }, false},
		"a title of spaces":    {func(r *insightsharesv1.CreateRequest) { r.SetDisplayName(" \u00a0 ") }, false},
		"a title of two lines": {func(r *insightsharesv1.CreateRequest) { r.SetDisplayName("Signups\nby plan") }, false},
		"a title of 150":       {func(r *insightsharesv1.CreateRequest) { r.SetDisplayName(strings.Repeat("ü", 150)) }, true},
		"a title of 151":       {func(r *insightsharesv1.CreateRequest) { r.SetDisplayName(strings.Repeat("u", 151)) }, false},
		"no chart":             {func(r *insightsharesv1.CreateRequest) { r.ClearInsight() }, false},
		"session stats": {func(r *insightsharesv1.CreateRequest) {
			r.GetInsight().SetSpec(sessions(insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS))
		}, false},
		"a usual range": {func(r *insightsharesv1.CreateRequest) {
			r.GetInsight().SetSpec(sessions(insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE))
		}, false},
		"a view nobody knows":   {func(r *insightsharesv1.CreateRequest) { r.SetViewMode(1000) }, false},
		"no granularity":        {func(r *insightsharesv1.CreateRequest) { r.ClearGranularity() }, false},
		"granularity 0":         {func(r *insightsharesv1.CreateRequest) { r.SetGranularity(0) }, false},
		"a password":            {func(r *insightsharesv1.CreateRequest) { r.SetPassword("6 long") }, true},
		"an empty password":     {func(r *insightsharesv1.CreateRequest) { r.SetPassword("") }, true},
		"a short password":      {func(r *insightsharesv1.CreateRequest) { r.SetPassword("short") }, false},
		"a password of 72":      {func(r *insightsharesv1.CreateRequest) { r.SetPassword(strings.Repeat("ü", 36)) }, true},
		"a password of 74":      {func(r *insightsharesv1.CreateRequest) { r.SetPassword(strings.Repeat("ü", 37)) }, false},
		"dates others can pick": {func(r *insightsharesv1.CreateRequest) { r.SetAllowDateChanges(true) }, true},
	} {
		req := signups()
		c.change(req)
		if err := protovalidate.Validate(req); (err == nil) != c.ok {
			t.Errorf("%s: %v, want valid = %t", name, err, c.ok)
		}
	}
}

func TestUpdateRules(t *testing.T) {
	id := strings.Repeat("0", 20)
	for name, c := range map[string]struct {
		req insightsharesv1.UpdateRequest_builder
		ok  bool
	}{
		"a title":               {insightsharesv1.UpdateRequest_builder{Id: &id, DisplayName: proto.String("Signups")}, true},
		"an empty title":        {insightsharesv1.UpdateRequest_builder{Id: &id, DisplayName: proto.String("")}, false},
		"a title of two lines":  {insightsharesv1.UpdateRequest_builder{Id: &id, DisplayName: proto.String("Signups\u2028by plan")}, false},
		"a title of 151":        {insightsharesv1.UpdateRequest_builder{Id: &id, DisplayName: proto.String(strings.Repeat("u", 151))}, false},
		"a password":            {insightsharesv1.UpdateRequest_builder{Id: &id, Password: proto.String("6 long")}, true},
		"no password":           {insightsharesv1.UpdateRequest_builder{Id: &id, Password: proto.String("")}, true},
		"a short password":      {insightsharesv1.UpdateRequest_builder{Id: &id, Password: proto.String("short")}, false},
		"a password of 73":      {insightsharesv1.UpdateRequest_builder{Id: &id, Password: proto.String(strings.Repeat("a", 73))}, false},
		"dates others can pick": {insightsharesv1.UpdateRequest_builder{Id: &id, AllowDateChanges: proto.Bool(true)}, true},
		"its own dates":         {insightsharesv1.UpdateRequest_builder{Id: &id, AllowDateChanges: proto.Bool(false)}, true},
		"nothing":               {insightsharesv1.UpdateRequest_builder{Id: &id}, false},
		"no id":                 {insightsharesv1.UpdateRequest_builder{AllowDateChanges: proto.Bool(true)}, false},
		"an id of another kind": {insightsharesv1.UpdateRequest_builder{Id: proto.String("42"), AllowDateChanges: proto.Bool(true)}, false},
	} {
		if err := protovalidate.Validate(c.req.Build()); (err == nil) != c.ok {
			t.Errorf("%s: %v, want valid = %t", name, err, c.ok)
		}
	}
	for name, id := range map[string]*string{"no id": nil, "an id of another kind": proto.String("42")} {
		if err := protovalidate.Validate(insightsharesv1.DeleteRequest_builder{Id: id}.Build()); err == nil {
			t.Errorf("delete with %s is valid, want it refused", name)
		}
	}
}
