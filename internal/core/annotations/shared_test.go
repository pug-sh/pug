package annotations

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
)

// Visitors choose their referrer, their path and their campaign, and the stored text of a note pug wrote quotes them.
// An assistant reads text as pug's own words, so it gets a fixed title there.
func TestPugNotesKeepVisitorsWordsOutOfText(t *testing.T) {
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	for number, name := range annotationsv1.Origin_name {
		origin := annotationsv1.Origin(number)
		if origin == annotationsv1.Origin_ORIGIN_UNSPECIFIED || origin == annotationsv1.Origin_ORIGIN_PERSON {
			continue
		}
		t.Run(name, func(t *testing.T) {
			title := PugTitle(origin)
			if title == "" {
				t.Errorf("PugTitle(%s) is empty", name)
			}
			got := ToShared(annotationsv1.Annotation_builder{
				Id:        proto.String("n1"),
				Text:      proto.String("visitor-sent"),
				StartTime: timestamppb.New(t0),
				Origin:    origin.Enum(),
				Etag:      proto.String("1"),
			}.Build())
			want := sharedannotationsv1.Annotation_builder{
				Id:        proto.String("n1"),
				Text:      proto.String(title),
				StartTime: timestamppb.New(t0),
				Etag:      proto.String("1"),
				Automatic: proto.Bool(true),
			}.Build()
			if !proto.Equal(got, want) {
				t.Errorf("ToShared = %v, want %v", got, want)
			}
		})
	}
}

func TestPersonNoteFields(t *testing.T) {
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	end := timestamppb.New(t0.Add(time.Hour))
	release := commonannotationsv1.Category_CATEGORY_RELEASE.Enum()
	for _, c := range []struct {
		name string
		note *annotationsv1.Annotation
		want *sharedannotationsv1.Annotation
	}{
		{
			"every field",
			annotationsv1.Annotation_builder{
				Id: proto.String("n1"), Text: proto.String("Launch\nOn every plan"), StartTime: timestamppb.New(t0), EndTime: end,
				Origin: annotationsv1.Origin_ORIGIN_PERSON.Enum(), Category: release, Emoji: proto.String("x"),
				Uri: proto.String("https://example.com/releases/1"), UriSetByClient: proto.Bool(true),
				AuthorDisplayName: proto.String("Ada"), ClientHost: proto.String("assistant.example.com"), Etag: proto.String("3"),
			}.Build(),
			sharedannotationsv1.Annotation_builder{
				Id: proto.String("n1"), Text: proto.String("Launch\nOn every plan"), StartTime: timestamppb.New(t0), EndTime: end,
				Category: release, Emoji: proto.String("x"), Uri: proto.String("https://example.com/releases/1"),
				AuthorDisplayName: proto.String("Ada"), ClientHost: proto.String("assistant.example.com"), Etag: proto.String("3"),
			}.Build(),
		},
		{
			"an ongoing note with nothing else set",
			annotationsv1.Annotation_builder{
				Id: proto.String("n2"), Text: proto.String("Outage"), StartTime: timestamppb.New(t0), Ongoing: proto.Bool(true),
				Origin:   annotationsv1.Origin_ORIGIN_PERSON.Enum(),
				Category: commonannotationsv1.Category_CATEGORY_UNSPECIFIED.Enum(), Etag: proto.String("1"),
			}.Build(),
			sharedannotationsv1.Annotation_builder{
				Id: proto.String("n2"), Text: proto.String("Outage"), StartTime: timestamppb.New(t0), Ongoing: proto.Bool(true),
				Etag: proto.String("1"),
			}.Build(),
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := ToShared(c.note); !proto.Equal(got, c.want) {
				t.Errorf("ToShared = %v, want %v", got, c.want)
			}
		})
	}
}

// Each number differs, so a field copied from the wrong one shows.
func TestPugNoteFields(t *testing.T) {
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	day, earlier := timestamppb.New(t0), timestamppb.New(t0.Add(-24*time.Hour))
	for _, c := range []struct {
		name   string
		origin annotationsv1.Origin
		note   annotationsv1.Annotation_builder
		want   sharedannotationsv1.Annotation_builder
	}{
		{
			"a burst", annotationsv1.Origin_ORIGIN_BURST,
			annotationsv1.Annotation_builder{Burst: annotationsv1.BurstDetails_builder{
				NewVisitorCount: proto.Int64(180), PageViewCount: proto.Int64(361), ReferredVisitorCount: proto.Int64(2),
				SetupPeakVisitorCount: proto.Int64(5), ProjectMedianVisitorCount: proto.Int64(14), Hostname: proto.String("example.com"),
				Browser: proto.String("Firefox"), BrowserVersion: proto.String("140.0"), Os: proto.String("Windows"),
				OsVersion: proto.String("10"), ScreenSize: proto.String("1366x768"), TimeZone: proto.String("Asia/Tokyo"),
			}.Build()},
			sharedannotationsv1.Annotation_builder{Burst: sharedannotationsv1.Burst_builder{
				NewVisitorCount: proto.Int64(180), PageViewCount: proto.Int64(361), ReferredVisitorCount: proto.Int64(2),
				SetupBusiestHalfHourVisitorCount: proto.Int64(5), ProjectMedianHalfHourVisitorCount: proto.Int64(14),
				Hostname: proto.String("example.com"), Browser: proto.String("Firefox"), BrowserVersion: proto.String("140.0"),
				Os: proto.String("Windows"), OsVersion: proto.String("10"), ScreenSize: proto.String("1366x768"),
				TimeZone: proto.String("Asia/Tokyo"),
			}.Build()},
		},
		{
			"a burst whose events carried no screen size", annotationsv1.Origin_ORIGIN_BURST,
			annotationsv1.Annotation_builder{Burst: annotationsv1.BurstDetails_builder{
				NewVisitorCount: proto.Int64(180), Browser: proto.String("Firefox"), ScreenSize: proto.String(""),
			}.Build()},
			sharedannotationsv1.Annotation_builder{Burst: sharedannotationsv1.Burst_builder{
				NewVisitorCount: proto.Int64(180), Browser: proto.String("Firefox"),
			}.Build()},
		},
		{
			"a traffic source", annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
			annotationsv1.Annotation_builder{TrafficSource: annotationsv1.TrafficSourceDetails_builder{
				ReferrerDomain: proto.String("news.example"), VisitorCount: proto.Int64(340), PeakDayVisitorCount: proto.Int64(200),
				DayCount: proto.Int32(3), UsualDailyVisitors: proto.Float64(4.5),
				LandingPage: annotationsv1.TrafficSourcePage_builder{
					Path: proto.String("/pricing"), PeakDayVisitorCount: proto.Int64(150),
				}.Build(),
				Campaign: annotationsv1.TrafficSourceCampaign_builder{
					UtmCampaign: proto.String("spring"), UtmSource: proto.String("newsletter"), UtmMedium: proto.String("email"),
					PeakDayVisitorCount: proto.Int64(110),
				}.Build(),
				Outcome: annotationsv1.TrafficSourceOutcome_builder{
					VisitorCount: proto.Int64(338), NextStepVisitorCount: proto.Int64(12), UsualVisitorCount: proto.Int64(900),
					UsualNextStepVisitorCount: proto.Int64(45), PendingVisitorCount: proto.Int64(7),
					UsualNextStepVisitorsInSpan: proto.Float64(3.25),
				}.Build(),
			}.Build()},
			sharedannotationsv1.Annotation_builder{TrafficSource: sharedannotationsv1.TrafficSource_builder{
				ReferrerDomain: proto.String("news.example"), VisitorCount: proto.Int64(340), PeakDayVisitorCount: proto.Int64(200),
				DayCount: proto.Int32(3), UsualDailyVisitors: proto.Float64(4.5),
				LandingPath: proto.String("/pricing"), LandingPathPeakDayVisitorCount: proto.Int64(150),
				UtmCampaign: proto.String("spring"), UtmSource: proto.String("newsletter"), UtmMedium: proto.String("email"),
				UtmCampaignPeakDayVisitorCount: proto.Int64(110),
				Outcome: sharedannotationsv1.TrafficSourceOutcome_builder{
					VisitorCount: proto.Int64(338), NextStepVisitorCount: proto.Int64(12), PendingVisitorCount: proto.Int64(7),
					UsualNextStepVisitorsInSpan: proto.Float64(3.25),
				}.Build(),
			}.Build()},
		},
		{
			"a traffic source of a project with goals, one of which Pug couldn't see", annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
			annotationsv1.Annotation_builder{TrafficSource: annotationsv1.TrafficSourceDetails_builder{Outcome: annotationsv1.TrafficSourceOutcome_builder{
				VisitorCount: proto.Int64(338), UsualVisitorCount: proto.Int64(900),
				Goals: []*annotationsv1.GoalOutcome{
					annotationsv1.GoalOutcome_builder{
						GoalId: proto.String("g1"), GoalEtag: proto.String("3"), DisplayName: proto.String("Contact"),
						VisitorCount: proto.Int64(12), PendingVisitorCount: proto.Int64(7), UsualVisitorsInSpan: proto.Float64(3.25),
					}.Build(),
					annotationsv1.GoalOutcome_builder{
						GoalId: proto.String("g2"), GoalEtag: proto.String("1"), DisplayName: proto.String("Signed in"),
						UsualVisitorsInSpan: proto.Float64(5.5),
					}.Build(),
				},
			}.Build()}.Build()},
			sharedannotationsv1.Annotation_builder{TrafficSource: sharedannotationsv1.TrafficSource_builder{Outcome: sharedannotationsv1.TrafficSourceOutcome_builder{
				VisitorCount: proto.Int64(338),
				Goals: []*sharedannotationsv1.GoalOutcome{
					sharedannotationsv1.GoalOutcome_builder{
						GoalId: proto.String("g1"), GoalEtag: proto.String("3"), DisplayName: proto.String("Contact"),
						VisitorCount: proto.Int64(12), PendingVisitorCount: proto.Int64(7), UsualVisitorsInSpan: proto.Float64(3.25),
					}.Build(),
					sharedannotationsv1.GoalOutcome_builder{
						GoalId: proto.String("g2"), GoalEtag: proto.String("1"), DisplayName: proto.String("Signed in"),
						UsualVisitorsInSpan: proto.Float64(5.5),
					}.Build(),
				},
			}.Build()}.Build()},
		},
		{
			// Zeros here would say that nobody took a next step.
			"a traffic source whose own visitors Pug couldn't count", annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
			annotationsv1.Annotation_builder{TrafficSource: annotationsv1.TrafficSourceDetails_builder{
				ReferrerDomain: proto.String("news.example"), VisitorCount: proto.Int64(340),
				Outcome: annotationsv1.TrafficSourceOutcome_builder{
					UsualVisitorCount: proto.Int64(900), UsualNextStepVisitorCount: proto.Int64(45),
				}.Build(),
			}.Build()},
			sharedannotationsv1.Annotation_builder{TrafficSource: sharedannotationsv1.TrafficSource_builder{
				ReferrerDomain: proto.String("news.example"), VisitorCount: proto.Int64(340),
				Outcome: &sharedannotationsv1.TrafficSourceOutcome{},
			}.Build()},
		},
		{
			"a traffic gap", annotationsv1.Origin_ORIGIN_TRAFFIC_GAP,
			annotationsv1.Annotation_builder{TrafficGap: annotationsv1.TrafficGapDetails_builder{
				UsualDailyVisitorCount: proto.Int64(500), FirstWindowVisitorCount: proto.Int64(90), SecondWindowVisitorCount: proto.Int64(70),
				VisitorCount: proto.Int64(230), DailyVisitorCounts: []int64{510, 495, 90, 70}, LastVisitorTime: day,
				AverageDailyVisitors: proto.Float64(76.5),
				LastRelease:          commonreleasesv1.Release_builder{Hostname: proto.String("example.com"), ReleaseTime: earlier}.Build(),
			}.Build()},
			sharedannotationsv1.Annotation_builder{TrafficGap: sharedannotationsv1.TrafficGap_builder{
				UsualDailyVisitorCount: proto.Int64(500), FirstDayVisitorCount: proto.Int64(90), SecondDayVisitorCount: proto.Int64(70),
				VisitorCount: proto.Int64(230), DailyVisitorCounts: []int64{510, 495, 90, 70}, LastVisitorTime: day,
				AverageDailyVisitors: proto.Float64(76.5),
				LastRelease:          commonreleasesv1.Release_builder{Hostname: proto.String("example.com"), ReleaseTime: earlier}.Build(),
			}.Build()},
		},
		{
			"a best day", annotationsv1.Origin_ORIGIN_MILESTONE,
			annotationsv1.Annotation_builder{Milestone: annotationsv1.MilestoneDetails_builder{BestDay: annotationsv1.BestDay_builder{
				PeakDayVisitorCount: proto.Int64(1200), PeakDayStartTime: day,
				PreviousBestDayVisitorCount: proto.Int64(800), PreviousBestDayStartTime: earlier, MarkVisitorCount: proto.Int64(1000),
				DayCount: proto.Int32(2), HistoryCut: proto.Bool(true), BurstsLeftOut: proto.Bool(true),
			}.Build()}.Build()},
			sharedannotationsv1.Annotation_builder{BestDay: sharedannotationsv1.BestDay_builder{
				PeakDayVisitorCount: proto.Int64(1200), PeakDayStartTime: day,
				PreviousBestDayVisitorCount: proto.Int64(800), PreviousBestDayStartTime: earlier, MarkVisitorCount: proto.Int64(1000),
				DayCount: proto.Int32(2), HistoryCut: proto.Bool(true), BurstsLeftOut: proto.Bool(true),
			}.Build()},
		},
		{
			"a first AI visit", annotationsv1.Origin_ORIGIN_MILESTONE,
			annotationsv1.Annotation_builder{Milestone: annotationsv1.MilestoneDetails_builder{
				FirstAiVisit: annotationsv1.FirstAiVisit_builder{VisitorCount: proto.Int64(3)}.Build(),
			}.Build()},
			sharedannotationsv1.Annotation_builder{FirstAiVisit: sharedannotationsv1.FirstAiVisit_builder{VisitorCount: proto.Int64(3)}.Build()},
		},
		{
			"a page launch", annotationsv1.Origin_ORIGIN_PAGE_LAUNCH,
			annotationsv1.Annotation_builder{PageLaunch: annotationsv1.PageLaunchDetails_builder{
				Path: proto.String("/blog/launch"), FirstViewTime: earlier, VisitorCount: proto.Int64(140),
				PeakDayVisitorCount: proto.Int64(60), PeakDayStartTime: day,
			}.Build()},
			sharedannotationsv1.Annotation_builder{PageLaunch: sharedannotationsv1.PageLaunch_builder{
				Path: proto.String("/blog/launch"), FirstViewTime: earlier, VisitorCount: proto.Int64(140),
				PeakDayVisitorCount: proto.Int64(60), PeakDayStartTime: day,
			}.Build()},
		},
		{
			"a cookieless shift", annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT,
			annotationsv1.Annotation_builder{CookielessShift: annotationsv1.CookielessShiftDetails_builder{
				VisitorCount: proto.Int64(400), CookielessVisitorCount: proto.Int64(300),
				PreviousVisitorCount: proto.Int64(2800), PreviousCookielessVisitorCount: proto.Int64(280), PreviousDayCount: proto.Int32(14),
				LastRelease: commonreleasesv1.Release_builder{Platform: proto.String("ios"), Version: proto.String("2.4.0"), ReleaseTime: earlier}.Build(),
			}.Build()},
			sharedannotationsv1.Annotation_builder{CookielessShift: sharedannotationsv1.CookielessShift_builder{
				VisitorCount: proto.Int64(400), CookielessVisitorCount: proto.Int64(300),
				PreviousVisitorCount: proto.Int64(2800), PreviousCookielessVisitorCount: proto.Int64(280), PreviousDayCount: proto.Int32(14),
				LastRelease: commonreleasesv1.Release_builder{Platform: proto.String("ios"), Version: proto.String("2.4.0"), ReleaseTime: earlier}.Build(),
			}.Build()},
		},
		{
			"new versions of a website", annotationsv1.Origin_ORIGIN_RELEASE,
			annotationsv1.Annotation_builder{Release: annotationsv1.ReleaseDetails_builder{Website: annotationsv1.WebsiteRelease_builder{
				Hostname: proto.String("app.example.com"), VersionCount: proto.Int64(7),
			}.Build()}.Build()},
			sharedannotationsv1.Annotation_builder{WebsiteRelease: sharedannotationsv1.WebsiteRelease_builder{
				Hostname: proto.String("app.example.com"), VersionCount: proto.Int64(7),
			}.Build()},
		},
		{
			"a new version of an app", annotationsv1.Origin_ORIGIN_RELEASE,
			annotationsv1.Annotation_builder{Release: annotationsv1.ReleaseDetails_builder{App: annotationsv1.AppRelease_builder{
				Version: proto.String("2.4.0"),
				Platforms: []*annotationsv1.AppReleasePlatform{
					annotationsv1.AppReleasePlatform_builder{
						Platform: proto.String("android"), ReleaseTime: earlier, VisitorCount: proto.Int64(214), PlatformVisitorCount: proto.Int64(1840),
					}.Build(),
					annotationsv1.AppReleasePlatform_builder{
						Platform: proto.String("ios"), ReleaseTime: day, VisitorCount: proto.Int64(96), PlatformVisitorCount: proto.Int64(700),
					}.Build(),
				},
			}.Build()}.Build()},
			sharedannotationsv1.Annotation_builder{AppRelease: sharedannotationsv1.AppRelease_builder{
				Version: proto.String("2.4.0"),
				Platforms: []*sharedannotationsv1.AppReleasePlatform{
					sharedannotationsv1.AppReleasePlatform_builder{
						Platform: proto.String("android"), ReleaseTime: earlier, VisitorCount: proto.Int64(214), PlatformVisitorCount: proto.Int64(1840),
					}.Build(),
					sharedannotationsv1.AppReleasePlatform_builder{
						Platform: proto.String("ios"), ReleaseTime: day, VisitorCount: proto.Int64(96), PlatformVisitorCount: proto.Int64(700),
					}.Build(),
				},
			}.Build()},
		},
		{
			"new content", annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH,
			annotationsv1.Annotation_builder{ContentLaunch: annotationsv1.ContentLaunchDetails_builder{
				IdProperty: proto.String("productId"), ContentId: proto.String("rain-jacket"), DisplayName: proto.String("Rain jacket"),
				FirstEventTime: earlier, PeakDayVisitorCount: proto.Int64(240), PeakDayStartTime: day,
				PeakDayAppVisitorCount: proto.Int64(610), UsualDailyVisitorCount: proto.Int64(580), PeakDayOtherLaunchCount: proto.Int64(3),
				Goals: []*annotationsv1.GoalOutcome{annotationsv1.GoalOutcome_builder{
					GoalId: proto.String("g1"), GoalEtag: proto.String("2"), DisplayName: proto.String("Bought something"),
					VisitorCount: proto.Int64(31), PendingVisitorCount: proto.Int64(12),
				}.Build()},
			}.Build()},
			sharedannotationsv1.Annotation_builder{ContentLaunch: sharedannotationsv1.ContentLaunch_builder{
				IdProperty: proto.String("productId"), ContentId: proto.String("rain-jacket"), DisplayName: proto.String("Rain jacket"),
				FirstEventTime: earlier, PeakDayVisitorCount: proto.Int64(240), PeakDayStartTime: day,
				PeakDayAppVisitorCount: proto.Int64(610), UsualDailyVisitorCount: proto.Int64(580), PeakDayOtherLaunchCount: proto.Int64(3),
				Goals: []*sharedannotationsv1.GoalOutcome{sharedannotationsv1.GoalOutcome_builder{
					GoalId: proto.String("g1"), GoalEtag: proto.String("2"), DisplayName: proto.String("Bought something"),
					VisitorCount: proto.Int64(31), PendingVisitorCount: proto.Int64(12),
				}.Build()},
			}.Build()},
		},
		{
			"new content with only what every note has", annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH,
			annotationsv1.Annotation_builder{ContentLaunch: annotationsv1.ContentLaunchDetails_builder{
				IdProperty: proto.String("content_id"), ContentId: proto.String("harbour-lights"), PeakDayVisitorCount: proto.Int64(240),
			}.Build()},
			sharedannotationsv1.Annotation_builder{ContentLaunch: sharedannotationsv1.ContentLaunch_builder{
				IdProperty: proto.String("content_id"), ContentId: proto.String("harbour-lights"), PeakDayVisitorCount: proto.Int64(240),
			}.Build()},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.note.Origin = c.origin.Enum()
			c.want.Id, c.want.Text = proto.String(""), proto.String(PugTitle(c.origin))
			c.want.Etag, c.want.Automatic = proto.String(""), proto.Bool(true)
			if got, want := ToShared(c.note.Build()), c.want.Build(); !proto.Equal(got, want) {
				t.Errorf("ToShared = %v, want %v", got, want)
			}
		})
	}
}

// A person reads what pug saw in the note's words, and an assistant has only these fields. So each detail pug keeps must
// change the note an assistant reads when it is the only one set, unless leftOut says why not.
func TestEveryDetailReachesAssistants(t *testing.T) {
	unused := maps.Clone(leftOut)
	kinds := (&annotationsv1.Annotation{}).ProtoReflect().Descriptor().Oneofs().ByName("details").Fields()
	for i := range kinds.Len() {
		name := "ORIGIN_" + strings.ToUpper(string(kinds.Get(i).Name()))
		origin, ok := annotationsv1.Origin_value[name]
		if !ok {
			t.Fatalf("%s holds the details of no origin named %s", kinds.Get(i).FullName(), name)
		}
		var check func(path ...protoreflect.FieldDescriptor)
		check = func(path ...protoreflect.FieldDescriptor) {
			parents, last := path[:len(path)-1], path[len(path)-1]
			if last.Message() != nil {
				for i := range last.Message().Fields().Len() {
					check(append(slices.Clone(path), last.Message().Fields().Get(i))...)
				}
				return
			}
			read := func(set bool) *sharedannotationsv1.Annotation {
				note := annotationsv1.Annotation_builder{Origin: annotationsv1.Origin(origin).Enum()}.Build()
				m := note.ProtoReflect()
				for _, f := range parents {
					if f.IsList() {
						m = m.Mutable(f).List().AppendMutable().Message()
					} else {
						m = m.Mutable(f).Message()
					}
				}
				if set {
					setNonZero(t, m, last)
				}
				return ToShared(note)
			}
			names := make([]string, len(path))
			for i, f := range path {
				names[i] = string(f.Name())
			}
			name := strings.Join(names, ".")
			why, out := leftOut[name]
			delete(unused, name)
			switch reaches := !proto.Equal(read(true), read(false)); {
			case !reaches && !out:
				t.Errorf("%s never reaches assistants. Add a field for it to proto/shared/annotations/v1/annotations.proto, "+
					"run make rpc, and set it in this package's shared.go.", name)
			case reaches && out:
				t.Errorf("%s reaches assistants. Leave it out, or take it off leftOut, which says why not: %s", name, why)
			}
		}
		check(kinds.Get(i))
	}
	for name := range unused {
		t.Errorf("no note has a detail named %s: take it off leftOut", name)
	}
}

// leftOut holds the details assistants don't get, each with why. A field added to shared/ can never be deleted, so
// leave out one that may go.
var leftOut = map[string]string{
	"traffic_source.outcome.usual_visitor_count":           noShares,
	"traffic_source.outcome.usual_next_step_visitor_count": noShares,
	"traffic_source.chart.start_time.seconds":              emailChart,
	"traffic_source.chart.start_time.nanos":                emailChart,
	"traffic_source.chart.column_duration.seconds":         emailChart,
	"traffic_source.chart.column_duration.nanos":           emailChart,
	"traffic_source.chart.visitor_counts":                  emailChart,
	"traffic_source.chart.other_visitor_counts":            emailChart,
}

const (
	noShares   = "from both totals an assistant would work out a share, by which a surge that brought many next steps looks bad"
	emailChart = "it is for an email, whose job can't ask for a chart itself, and an assistant can"
)

// One value for each kind of field the details have so far.
var nonZero = map[protoreflect.Kind]protoreflect.Value{
	protoreflect.BoolKind:   protoreflect.ValueOfBool(true),
	protoreflect.EnumKind:   protoreflect.ValueOfEnum(1),
	protoreflect.Int32Kind:  protoreflect.ValueOfInt32(1),
	protoreflect.Int64Kind:  protoreflect.ValueOfInt64(1),
	protoreflect.DoubleKind: protoreflect.ValueOfFloat64(1),
	protoreflect.StringKind: protoreflect.ValueOfString("x"),
}

func setNonZero(t *testing.T, m protoreflect.Message, f protoreflect.FieldDescriptor) {
	t.Helper()
	v, ok := nonZero[f.Kind()]
	if !ok {
		t.Fatalf("%s is a %s: give nonZero a value for that kind", f.FullName(), f.Kind())
	}
	if f.IsList() {
		m.Mutable(f).List().Append(v)
		return
	}
	m.Set(f, v)
}
