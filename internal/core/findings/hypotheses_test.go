package findings

import (
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/core/insights"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

func change(value string, count int64, baseline float64, whole float64) *findingsv1.ValueChange {
	b := findingsv1.ValueChange_builder{
		EventCount: proto.Int64(count),
		Baseline:   proto.Float64(baseline),
		Change:     proto.Float64(float64(count) - baseline),
	}
	if value != "" {
		b.Value = proto.String(value)
	}
	if whole != 0 {
		b.ChangeShare = proto.Float64((float64(count) - baseline) / whole)
	}
	return b.Build()
}

// observed is a change of the whole from baseline to count, led by lead, with controls. A tenth more or less than the baseline
// would be usual.
func observed(count int64, baseline float64, lead *findingsv1.ValueChange, controls ...*findingsv1.ValueChange) *findingsv1.Observed {
	whole := float64(count) - baseline
	b := findingsv1.Observed_builder{
		EventCount: proto.Int64(count),
		Baseline:   proto.Float64(baseline),
		Change:     proto.Float64(whole),
		Usual:      proto.Bool(false),
		UsualLow:   proto.Int64(int64(math.Ceil(0.9 * baseline))),
		UsualHigh:  proto.Int64(int64(1.1 * baseline)),
	}
	if lead != nil {
		b.Lead = findingsv1.Lead_builder{Property: proto.String("$os"), Value: lead, Controls: controls}.Build()
	}
	return b.Build()
}

// within is o with a usual range of its own.
func within(o *findingsv1.Observed, low, high int64) *findingsv1.Observed {
	o.SetUsualLow(low)
	o.SetUsualHigh(high)
	return o
}

// people is o on a chart of people: the same numbers, counting who did the event.
func people(o *findingsv1.Observed) *findingsv1.Observed {
	o = proto.CloneOf(o)
	o.SetUserCount(o.GetEventCount())
	o.ClearEventCount()
	for _, v := range append([]*findingsv1.ValueChange{o.GetLead().GetValue()}, o.GetLead().GetControls()...) {
		v.SetUserCount(v.GetEventCount())
		v.ClearEventCount()
		v.ClearChangeShare()
	}
	return o
}

func nearNote(id string, category commonannotationsv1.Category, emoji, title string, before time.Duration) *findingsv1.NearbyNote {
	b := findingsv1.NearbyNote_builder{
		AnnotationId: proto.String(id),
		Emoji:        proto.String(emoji),
		Title:        proto.String(title),
		Category:     category.Enum(),
	}
	if before > 0 {
		b.BeforeWindow = durationpb.New(before)
	}
	return b.Build()
}

func TestHypotheses(t *testing.T) {
	release := nearNote("rel", commonannotationsv1.Category_CATEGORY_RELEASE, rocket, "iOS 2.4.0", 40*time.Minute)
	// iOS had half the events and took 190 of a drop of 240.
	ios := change("iOS", 310, 500, -240)
	android := change("Android", 425, 435, -240)
	movedAndroid := change("Android", 335, 435, -240)
	for _, tc := range []struct {
		name  string
		o     *findingsv1.Observed
		notes []*findingsv1.NearbyNote
		want  []string
		value string
		prop  string // the property the sentences rest on, if any
	}{
		{
			name:  "a release, a value and a control",
			o:     observed(760, 1000, ios, android),
			notes: []*findingsv1.NearbyNote{release},
			want:  []string{rocket + " iOS 2.4.0 (started 40 minutes before this window) may explain the drop: iOS accounts for 190 of the 240 fewer checkout_completed events, and Android stayed near its baseline."},
			value: "iOS",
			prop:  "$os",
		},
		{
			// A value splits people into those who have it and the rest, so what it accounts for
			// is a fact, though several values' parts overlap.
			name:  "people, a value and a control",
			o:     people(observed(760, 1000, ios, android)),
			notes: []*findingsv1.NearbyNote{release},
			want:  []string{rocket + " iOS 2.4.0 (started 40 minutes before this window) may explain the drop: iOS accounts for 190 of the 240 fewer checkout_completed users, and Android stayed near its baseline."},
			value: "iOS",
			prop:  "$os",
		},
		{
			name:  "people, a rise",
			o:     people(observed(1600, 1000, change("iOS", 760, 400, 600))),
			notes: []*findingsv1.NearbyNote{release},
			want:  []string{rocket + " iOS 2.4.0 (started 40 minutes before this window) may explain the rise: iOS accounts for 360 of the 600 more checkout_completed users."},
			value: "iOS",
			prop:  "$os",
		},
		{
			name:  "no control stayed near its baseline",
			o:     observed(760, 1000, ios, movedAndroid),
			notes: []*findingsv1.NearbyNote{release},
			want:  []string{rocket + " iOS 2.4.0 (started 40 minutes before this window) may explain the drop: iOS accounts for 190 of the 240 fewer checkout_completed events."},
			value: "iOS",
			prop:  "$os",
		},
		{
			// 30 against 100 over three weeks is 10% down exactly, though in floats the change
			// comes out a little over 0.1 times the baseline.
			name:  "a control exactly 10% off its baseline",
			o:     observed(760, 1000, ios, change("Android", 30, 100.0/3, -240)),
			notes: []*findingsv1.NearbyNote{release},
			want:  []string{rocket + " iOS 2.4.0 (started 40 minutes before this window) may explain the drop: iOS accounts for 190 of the 240 fewer checkout_completed events, and Android stayed near its baseline."},
			value: "iOS",
			prop:  "$os",
		},
		{
			// 299,999 against 1,000,000 over three weeks is 10.0003% down.
			name:  "a control just past 10% off its baseline",
			o:     observed(760, 1000, ios, change("Android", 299_999, 1_000_000.0/3, -240)),
			notes: []*findingsv1.NearbyNote{release},
			want:  []string{rocket + " iOS 2.4.0 (started 40 minutes before this window) may explain the drop: iOS accounts for 190 of the 240 fewer checkout_completed events."},
			value: "iOS",
			prop:  "$os",
		},
		{
			name:  "a value with as much of the drop as of the events",
			o:     observed(400, 1000, change("iOS", 240, 600, -600)),
			notes: []*findingsv1.NearbyNote{release},
			want:  []string{rocket + " iOS 2.4.0 may explain the drop: it started 40 minutes before this window."},
		},
		{
			// 360 of 600 is 0.6 of the rise, on 0.4 of the events: exactly the 0.2 over it needed,
			// though 0.4 + 0.2 comes out a little over 0.6 in floats.
			name:  "a value exactly 0.2 over its part of the events",
			o:     observed(1600, 1000, change("iOS", 760, 400, 600)),
			notes: []*findingsv1.NearbyNote{release},
			want:  []string{rocket + " iOS 2.4.0 (started 40 minutes before this window) may explain the rise: iOS accounts for 360 of the 600 more checkout_completed events."},
			value: "iOS",
			prop:  "$os",
		},
		{
			name:  "values that moved against each other",
			o:     observed(998, 1000, change("iOS", 400, 500, -2), change("Android", 598, 500, -2)),
			notes: []*findingsv1.NearbyNote{release},
			want:  []string{rocket + " iOS 2.4.0 may explain the drop: it started 40 minutes before this window."},
		},
		{
			name: "no lead",
			o:    observed(760, 1000, nil),
			notes: []*findingsv1.NearbyNote{
				nearNote("camp", commonannotationsv1.Category_CATEGORY_CAMPAIGN, "", "Winter sale", 3*time.Hour),
			},
			want: []string{"Winter sale may explain the drop: it started 3 hours before this window."},
		},
		{
			name:  "a rise, by events without the property",
			o:     observed(1500, 1000, change("", 900, 400, 500), change("iOS", 300, 300, 500)),
			notes: []*findingsv1.NearbyNote{nearNote("exp", commonannotationsv1.Category_CATEGORY_EXPERIMENT, "", "New checkout", 2*24*time.Hour)},
			want:  []string{"New checkout (started 2 days before this window) may explain the rise: not set accounts for 500 of the 500 more checkout_completed events, and iOS stayed near its baseline."},
			prop:  "$os",
		},
		{
			name:  "a note inside the window, and a value that doesn't qualify",
			o:     observed(400, 1000, change("iOS", 240, 600, -600)),
			notes: []*findingsv1.NearbyNote{nearNote("in", commonannotationsv1.Category_CATEGORY_INCIDENT, "", "API down", 0)},
		},
		{
			name:  "a note inside the window, and a value that does",
			o:     observed(760, 1000, ios, android),
			notes: []*findingsv1.NearbyNote{nearNote("in", commonannotationsv1.Category_CATEGORY_INCIDENT, "", "API down", 0)},
			want:  []string{"API down (started in this window) may explain the drop: iOS accounts for 190 of the 240 fewer checkout_completed events, and Android stayed near its baseline."},
			value: "iOS",
			prop:  "$os",
		},
		{
			name:  "no note",
			o:     observed(760, 1000, ios, android),
			notes: nil,
		},
		{
			name:  "a data note",
			o:     observed(760, 1000, ios, android),
			notes: []*findingsv1.NearbyNote{nearNote("gap", commonannotationsv1.Category_CATEGORY_DATA, "", "Tracking gap", time.Hour)},
		},
		{
			name: "within its usual range",
			o: func() *findingsv1.Observed {
				o := observed(760, 1000, ios, android)
				o.SetUsual(true)
				return o
			}(),
			notes: []*findingsv1.NearbyNote{release},
		},
		{
			// Few for its chart, though the four weeks had fewer still on average: neither a drop nor a rise.
			name:  "under its usual range, and over its baseline",
			o:     within(observed(1240, 1000, change("iOS", 690, 500, 240), android), 1300, 1500),
			notes: []*findingsv1.NearbyNote{release},
		},
		{
			name:  "over its usual range, and under its baseline",
			o:     within(observed(760, 1000, ios, android), 500, 700),
			notes: []*findingsv1.NearbyNote{release},
		},
		{
			name:  "in its usual range, where the visitors fell",
			o:     within(observed(760, 1000, ios, android), 700, 1300),
			notes: []*findingsv1.NearbyNote{release},
			want:  []string{rocket + " iOS 2.4.0 (started 40 minutes before this window) may explain the drop: iOS accounts for 190 of the 240 fewer checkout_completed events, and Android stayed near its baseline."},
			value: "iOS",
			prop:  "$os",
		},
		{
			name: "at most 3, nearest first, rounded",
			o:    observed(760, 1000.4, change("iOS", 310, 499.6, -240.4), android),
			notes: []*findingsv1.NearbyNote{
				nearNote("a", commonannotationsv1.Category_CATEGORY_RELEASE, "", "A", time.Minute),
				nearNote("b", commonannotationsv1.Category_CATEGORY_RELEASE, "", "B", 2*time.Minute),
				nearNote("traffic", commonannotationsv1.Category_CATEGORY_TRAFFIC, "", "Burst", 3*time.Minute),
				nearNote("c", commonannotationsv1.Category_CATEGORY_RELEASE, "", "C", 90*time.Minute),
				nearNote("d", commonannotationsv1.Category_CATEGORY_RELEASE, "", "D", 25*time.Hour),
			},
			want: []string{
				"A (started 1 minute before this window) may explain the drop: iOS accounts for 190 of the 240 fewer checkout_completed events, and Android stayed near its baseline.",
				"B (started 2 minutes before this window) may explain the drop: iOS accounts for 190 of the 240 fewer checkout_completed events, and Android stayed near its baseline.",
				"C (started 1 hour before this window) may explain the drop: iOS accounts for 190 of the 240 fewer checkout_completed events, and Android stayed near its baseline.",
			},
			value: "iOS",
			prop:  "$os",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := hypotheses(tc.o, tc.notes, nil, "checkout_completed")
			var texts []string
			for _, h := range got {
				texts = append(texts, h.GetText())
				if h.GetValue() != tc.value || h.GetProperty() != tc.prop {
					t.Errorf("%q rests on %q %q, want %q %q", h.GetText(), h.GetProperty(), h.GetValue(), tc.prop, tc.value)
				}
			}
			if !slices.Equal(texts, tc.want) {
				t.Errorf("got %q\nwant %q", texts, tc.want)
			}
		})
	}
}

func TestBeforeText(t *testing.T) {
	for d, want := range map[time.Duration]string{
		time.Nanosecond:               "less than a minute",
		30 * time.Second:              "less than a minute",
		time.Minute - 1:               "less than a minute",
		time.Minute:                   "1 minute",
		40 * time.Minute:              "40 minutes",
		time.Hour:                     "1 hour",
		90 * time.Minute:              "1 hour",
		47 * time.Hour:                "47 hours",
		48 * time.Hour:                "2 days",
		30*24*time.Hour + 5*time.Hour: "30 days",
	} {
		if got := beforeText(d); got != want {
			t.Errorf("beforeText(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestExplain_SaysWhatMightExplainIt(t *testing.T) {
	f := &fakeCounter{
		counts: []int64{760, 1000, 1000, 1000, 1000},
		total:  value("", 760, 1000),
		dims:   []insights.DimensionCounts{dim("$os", value("Android", 450, 500), value("iOS", 310, 500))},
		newest: longAgo.Add(-time.Minute),
	}
	notes := &fakeNotes{notes: []*annotationsv1.Annotation{
		note("rel", commonannotationsv1.Category_CATEGORY_RELEASE, "iOS 2.4.0", noon.Add(-40*time.Minute), time.Time{}),
	}}
	got, err := (&Service{counts: f, notes: notes}).Explain(t.Context(), "proj", "", anHour().Build(), longAgo)
	if err != nil {
		t.Fatal(err)
	}
	h := got.GetHypotheses()
	if want := "iOS 2.4.0 (started 40 minutes before this window) may explain the drop: iOS accounts for 190 of the 240 fewer sign_up events, and Android stayed near its baseline."; len(h) != 1 || h[0].GetText() != want || h[0].GetAnnotationId() != "rel" {
		t.Errorf("hypotheses %v, want %q", h, want)
	}
}

// A new version pug saw explains a change as a release someone wrote down does, but it went out instead of starting, and
// only about when its note starts: at pug's last read before it. A website's note can be about several, and starts with
// the first.
func TestExplain_ANewVersionMightExplainIt(t *testing.T) {
	website := func(count int64) *annotationsv1.ReleaseDetails {
		return annotationsv1.ReleaseDetails_builder{
			Website: annotationsv1.WebsiteRelease_builder{Hostname: proto.String("app.example.com"), VersionCount: &count}.Build(),
		}.Build()
	}
	app := annotationsv1.ReleaseDetails_builder{App: annotationsv1.AppRelease_builder{
		Version: proto.String("2.4.0"),
		Platforms: []*annotationsv1.AppReleasePlatform{
			annotationsv1.AppReleasePlatform_builder{Platform: proto.String("ios")}.Build(),
			annotationsv1.AppReleasePlatform_builder{Platform: proto.String("android")}.Build(),
		},
	}.Build()}.Build()
	oses := []insights.DimensionCounts{dim("$os", value("Android", 450, 500), value("iOS", 310, 500))}
	const claim = "iOS accounts for 190 of the 240 fewer sign_up events, and Android stayed near its baseline."
	for _, tc := range []struct {
		name    string
		details *annotationsv1.ReleaseDetails
		dims    []insights.DimensionCounts
		start   time.Time
		want    string
	}{
		{"one", website(1), nil, noon.Add(-40 * time.Minute), "A new version may explain the drop: it went out about 40 minutes before this window."},
		{"just before", website(1), nil, noon.Add(-30 * time.Second), "A new version may explain the drop: it went out less than a minute before this window."},
		{"several", website(3), nil, noon.Add(-11 * time.Hour), "New versions may explain the drop: the first went out about 11 hours before this window."},
		{"an app's, on two systems", app, nil, noon.Add(-2 * time.Hour), "A new version may explain the drop: it went out about 2 hours before this window."},
		{"one, and a value", website(1), oses, noon.Add(-40 * time.Minute), "A new version (went out about 40 minutes before this window) may explain the drop: " + claim},
		{"several, and a value", website(3), oses, noon.Add(-11 * time.Hour), "New versions (the first went out about 11 hours before this window) may explain the drop: " + claim},
		{"several within the window, and a value", website(2), oses, noon.Add(time.Minute), "New versions (the first went out in this window) may explain the drop: " + claim},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCounter{counts: []int64{760, 1000, 1000, 1000, 1000}, total: value("", 760, 1000), dims: tc.dims, newest: longAgo.Add(-time.Minute)}
			n := pugNote("rel", annotationsv1.Origin_ORIGIN_RELEASE, tc.start, tc.start.Add(15*time.Minute))
			n.SetCategory(commonannotationsv1.Category_CATEGORY_RELEASE)
			n.SetRelease(tc.details)
			got, err := (&Service{counts: f, notes: &fakeNotes{notes: []*annotationsv1.Annotation{n}}}).Explain(t.Context(), "proj", "", anHour().Build(), longAgo)
			if err != nil {
				t.Fatal(err)
			}
			if h := got.GetHypotheses(); len(h) != 1 || h[0].GetText() != tc.want || h[0].GetAnnotationId() != "rel" {
				t.Errorf("hypotheses %v, want %q", h, tc.want)
			}
		})
	}
}

// Twenty notes nearer than a release leave it off nearby, but not out of the hypotheses: their
// sentence names the note and when it started, as it may be the one place a client shows it.
func TestExplain_ExplainsWithANoteBeyondNearby(t *testing.T) {
	f := &fakeCounter{
		counts: []int64{760, 1000, 1000, 1000, 1000},
		total:  value("", 760, 1000),
		dims:   []insights.DimensionCounts{dim("$os", value("Android", 450, 500), value("iOS", 310, 500))},
		newest: longAgo.Add(-time.Minute),
	}
	notes := &fakeNotes{notes: []*annotationsv1.Annotation{
		note("rel", commonannotationsv1.Category_CATEGORY_RELEASE, "iOS 2.4.0", noon.Add(-40*time.Minute), time.Time{}),
	}}
	for i := range maxNearby {
		notes.notes = append(notes.notes, note(fmt.Sprintf("n%02d", i), commonannotationsv1.Category_CATEGORY_OTHER, "x", noon.Add(time.Duration(i)*time.Minute), time.Time{}))
	}
	got, err := (&Service{counts: f, notes: notes}).Explain(t.Context(), "proj", "", anHour().Build(), longAgo)
	if err != nil {
		t.Fatal(err)
	}
	if n := got.GetNearby(); len(n) != maxNearby || slices.ContainsFunc(n, func(n *findingsv1.NearbyNote) bool { return n.GetAnnotationId() == "rel" }) {
		t.Errorf("nearby %v, want the %d nearer notes", ids(n), maxNearby)
	}
	h := got.GetHypotheses()
	if want := "iOS 2.4.0 (started 40 minutes before this window) may explain the drop: iOS accounts for 190 of the 240 fewer sign_up events, and Android stayed near its baseline."; len(h) != 1 || h[0].GetText() != want || h[0].GetAnnotationId() != "rel" {
		t.Errorf("hypotheses %v, want %q", h, want)
	}
}
