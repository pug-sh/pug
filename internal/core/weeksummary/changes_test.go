package weeksummary

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"

	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

// moved is a value that count people had in the week, and usual in the weeks before.
func moved(value string, count int64, usual float64) *findingsv1.ValueChange {
	return findingsv1.ValueChange_builder{
		Value: &value, UserCount: &count, Baseline: &usual, Change: proto.Float64(float64(count) - usual),
	}.Build()
}

func by(property string, values ...*findingsv1.ValueChange) *findingsv1.DimensionChange {
	return findingsv1.DimensionChange_builder{Property: &property, Values: values}.Build()
}

func change(property, value string, count int64, usual float64, steady ...string) *findingsv1.WeekChange {
	return findingsv1.WeekChange_builder{
		Property: &property, Value: &value, VisitorCount: &count, UsualVisitorCount: &usual, SteadyValues: steady,
	}.Build()
}

func TestChanges(t *testing.T) {
	const referrer, path, country = "$referrerDomain", "$pathname", "$country"
	news := source(on(3, 10, 0), on(3, 11, 0))
	news.TrafficSource = annotationsv1.TrafficSourceDetails_builder{ReferrerDomain: proto.String("news.example")}.Build()
	launch := page("/launch", 300, on(3, 10, 0), on(3, 11, 0), on(3, 10, 0))
	lead := func(property, value string, controls ...*findingsv1.ValueChange) *findingsv1.Lead {
		return findingsv1.Lead_builder{Property: &property, Value: moved(value, 1, 500), Controls: controls}.Build()
	}
	controls := []*findingsv1.ValueChange{moved("", 900, 910), moved("IN", 500, 510), moved("GB", 40, 200), moved("DE", 300, 290), moved("FR", 100, 101)}
	for _, tc := range []struct {
		name      string
		dims      []*findingsv1.DimensionChange
		lead      *findingsv1.Lead
		worked    []*annotationsv1.Annotation
		automated robots
		before    robots // in an average week before
		want      []*findingsv1.WeekChange
	}{
		{
			name: "the largest move first, and nothing within its usual range",
			dims: []*findingsv1.DimensionChange{
				by("$os", moved("iOS", 10, 900)), by(country, moved("US", 60, 58)), by(path, moved("/pricing", 38, 126)), by(referrer, moved("google.com", 120, 410)),
			},
			want: []*findingsv1.WeekChange{change(referrer, "google.com", 120, 410), change(path, "/pricing", 38, 126)},
		},
		{
			name: "one of each, the one that moved furthest",
			dims: []*findingsv1.DimensionChange{by(country, moved("GB", 40, 200), moved("US", 40, 150))},
			want: []*findingsv1.WeekChange{change(country, "GB", 40, 200)},
		},
		{name: "shared by 14", dims: []*findingsv1.DimensionChange{by(referrer, moved("blog.example", 14, 2))}},
		{
			name: "shared by 15",
			dims: []*findingsv1.DimensionChange{by(referrer, moved("blog.example", 15, 2)), by(country, moved("NP", 0, 15))},
			want: []*findingsv1.WeekChange{change(country, "NP", 0, 15), change(referrer, "blog.example", 15, 2)},
		},
		{
			name: "one that worked names takes no place",
			dims: []*findingsv1.DimensionChange{
				by(referrer, moved("news.example", 400, 20), moved("google.com", 120, 410)), by(path, moved("/launch", 300, 0), moved("/pricing", 38, 126)),
			},
			worked: []*annotationsv1.Annotation{news.Build(), launch.Build()},
			want:   []*findingsv1.WeekChange{change(referrer, "google.com", 120, 410), change(path, "/pricing", 38, 126)},
		},
		{
			name:   "a page that worked names, with and without its last slash",
			dims:   []*findingsv1.DimensionChange{by(path, moved("/launch/", 300, 0), moved("/docs", 240, 0), moved("/pricing/", 38, 126))},
			worked: []*annotationsv1.Annotation{launch.Build(), page("/docs/", 240, on(3, 10, 0), on(3, 11, 0), on(3, 10, 0)).Build()},
			want:   []*findingsv1.WeekChange{change(path, "/pricing/", 38, 126)},
		},
		{
			name:   "the home page, beside notes that name no page",
			dims:   []*findingsv1.DimensionChange{by(path, moved("/", 40, 200))},
			worked: []*annotationsv1.Annotation{news.Build(), bestDay("best", 90, on(3, 10, 0), on(3, 11, 0), on(3, 10, 0)).Build()},
			want:   []*findingsv1.WeekChange{change(path, "/", 40, 200)},
		},
		{
			name: "an empty value names nothing",
			dims: []*findingsv1.DimensionChange{by(referrer, moved("", 900, 90), moved("google.com", 120, 410)), by(country, moved("", 300, 90))},
			want: []*findingsv1.WeekChange{change(referrer, "google.com", 120, 410)},
		},
		// Anyone can send a page view of any page, from any site.
		{
			name:   "a page's name as pug's notes write it",
			dims:   []*findingsv1.DimensionChange{by(path, moved("/lau\x00nch", 300, 0), moved("/pri\x00cing\n", 38, 126))},
			worked: []*annotationsv1.Annotation{launch.Build()},
			want:   []*findingsv1.WeekChange{change(path, "/pricing", 38, 126)},
		},
		{
			name: "a page with a link in its name, and a source that is no site",
			dims: []*findingsv1.DimensionChange{
				by(path, moved("/visit https://evil.example", 300, 0), moved("/pricing", 38, 126)),
				by(referrer, moved("call us today", 900, 90), moved("google.com", 120, 410)),
			},
			want: []*findingsv1.WeekChange{change(referrer, "google.com", 120, 410), change(path, "/pricing", 38, 126)},
		},
		{
			name:      "a page above its usual range without automated visitors too",
			dims:      []*findingsv1.DimensionChange{by(path, moved("/docs", 370, 100), moved("/pricing", 38, 126))},
			automated: robots{all: 240},
			want:      []*findingsv1.WeekChange{change(path, "/docs", 370, 100)},
		},
		{
			name:      "pages that automated visitors may have lifted, before one that fell",
			dims:      []*findingsv1.DimensionChange{by(path, moved("/docs", 350, 100), moved("/blog", 240, 100), moved("/pricing", 38, 126))},
			automated: robots{all: 240},
			want:      []*findingsv1.WeekChange{change(path, "/pricing", 38, 126)},
		},
		{
			name:      "a source beside automated visitors that no site sent",
			dims:      []*findingsv1.DimensionChange{by(referrer, moved("google.com", 350, 100))},
			automated: robots{all: 240, referred: 100},
			want:      []*findingsv1.WeekChange{change(referrer, "google.com", 350, 100)},
		},
		{
			name:      "a source that automated visitors may have come from",
			dims:      []*findingsv1.DimensionChange{by(referrer, moved("google.com", 350, 100), moved("bing.com", 20, 100))},
			automated: robots{all: 240, referred: 240},
			want:      []*findingsv1.WeekChange{change(referrer, "bing.com", 20, 100)},
		},
		{
			name:   "a country that only automated visitors of the weeks before may have come from",
			dims:   []*findingsv1.DimensionChange{by(country, moved("SG", 0, 50), moved("GB", 200, 160))},
			before: robots{all: 50, referred: 50},
			want:   []*findingsv1.WeekChange{change(country, "GB", 200, 160)},
		},
		{
			name:   "a country that fell, and rose without those",
			dims:   []*findingsv1.DimensionChange{by(country, moved("SG", 30, 200))},
			before: robots{all: 190},
		},
		{
			name:   "a source that only those may have come from, after a page that fell further",
			dims:   []*findingsv1.DimensionChange{by(referrer, moved("robots.example", 0, 50)), by(path, moved("/pricing", 38, 226))},
			before: robots{all: 50, referred: 50},
			want:   []*findingsv1.WeekChange{change(path, "/pricing", 38, 226)},
		},
		{
			name:   "a source beside those of the weeks before that no site sent",
			dims:   []*findingsv1.DimensionChange{by(referrer, moved("google.com", 120, 410))},
			before: robots{all: 400, referred: 50},
			want:   []*findingsv1.WeekChange{change(referrer, "google.com", 120, 410)},
		},
		{
			name:      "a source that sent mostly automated visitors",
			dims:      []*findingsv1.DimensionChange{by(referrer, moved("robots.example", 900, 0), moved("google.com", 120, 410))},
			automated: robots{sources: []string{"robots.example"}},
			want:      []*findingsv1.WeekChange{change(referrer, "google.com", 120, 410)},
		},
		{
			name:      "a new page that drew mostly automated visitors",
			dims:      []*findingsv1.DimensionChange{by(path, moved("/robots/", 900, 0), moved("/pricing", 38, 126))},
			automated: robots{pages: []string{"/robots"}},
			want:      []*findingsv1.WeekChange{change(path, "/pricing", 38, 126)},
		},
		{
			name: "beside values that held steady",
			dims: []*findingsv1.DimensionChange{by(country, moved("US", 1, 500)), by(path, moved("/pricing", 38, 126))},
			lead: lead(country, "US", controls...),
			want: []*findingsv1.WeekChange{change(country, "US", 1, 500, "IN", "DE"), change(path, "/pricing", 38, 126)},
		},
		{
			name: "beside steady values that 14, 15 and usually 15 share",
			dims: []*findingsv1.DimensionChange{by(country, moved("US", 1, 100))},
			lead: lead(country, "US", moved("AT", 14, 14), moved("CH", 15, 14), moved("BE", 9, 15)),
			want: []*findingsv1.WeekChange{change(country, "US", 1, 100, "CH", "BE")},
		},
		{
			name:      "beside values that hold steady without automated visitors too",
			dims:      []*findingsv1.DimensionChange{by(country, moved("US", 1, 500))},
			lead:      lead(country, "US", moved("IN", 500, 510), moved("DE", 300, 290), moved("FR", 1000, 1010)),
			automated: robots{all: 100},
			want:      []*findingsv1.WeekChange{change(country, "US", 1, 500, "FR")},
		},
		{
			name:   "beside values that hold steady without those of the weeks before too",
			dims:   []*findingsv1.DimensionChange{by(country, moved("US", 1, 500))},
			lead:   lead(country, "US", moved("IN", 500, 510), moved("DE", 300, 290), moved("FR", 1000, 1010)),
			before: robots{all: 100},
			want:   []*findingsv1.WeekChange{change(country, "US", 1, 500, "FR")},
		},
		{
			name: "beside steady values as pug's notes write them",
			dims: []*findingsv1.DimensionChange{by(path, moved("/pricing", 38, 126))},
			lead: lead(path, "/pricing", moved("https://evil.example", 90, 91), moved("/do\x00cs", 80, 81), moved("/", 70, 71)),
			want: []*findingsv1.WeekChange{change(path, "/pricing", 38, 126, "/docs", "/")},
		},
		{
			name: "beside those of another value",
			dims: []*findingsv1.DimensionChange{by(country, moved("NP", 200, 20))},
			lead: lead(country, "US", controls...),
			want: []*findingsv1.WeekChange{change(country, "NP", 200, 20)},
		},
		{
			name: "beside those of another property",
			dims: []*findingsv1.DimensionChange{by(path, moved("US", 200, 20))},
			lead: lead(country, "US", controls...),
			want: []*findingsv1.WeekChange{change(path, "US", 200, 20)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finding := findingsv1.Finding_builder{
				Observed: findingsv1.Observed_builder{Dimensions: tc.dims, Lead: tc.lead}.Build(),
			}.Build()
			if diff := cmp.Diff(tc.want, changes(finding, tc.worked, tc.automated, tc.before), protocmp.Transform()); diff != "" {
				t.Errorf("changes (-want +got):\n%s", diff)
			}
		})
	}
}
