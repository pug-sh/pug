package notes

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// longDomain is a valid domain of 128 characters.
var longDomain = strings.Repeat("a", 63) + "." + strings.Repeat("b", 52) + ".example.com"

func sourceDetails(domain string, visitors int64, usual float64) *annotationsv1.TrafficSourceDetails {
	return annotationsv1.TrafficSourceDetails_builder{
		ReferrerDomain:     proto.String(domain),
		VisitorCount:       proto.Int64(visitors),
		UsualDailyVisitors: proto.Float64(usual),
	}.Build()
}

func TestSourceText(t *testing.T) {
	kolkata := mustLoad(t, "Asia/Kolkata")
	for _, c := range []struct {
		name     string
		domain   string
		visitors int64
		usual    float64
		span     coreannotations.Span
		loc      *time.Location
		want     string
	}{
		{
			"one day", "news.example.com", 64, 1.2, coreannotations.Span{Start: at(4, 9, 30), End: at(4, 21, 0)}, time.UTC,
			"64 visitors from news.example.com on Mar 4, usually about 1 a day",
		},
		{
			"ending at midnight", "news.example.com", 64, 1.2, coreannotations.Span{Start: at(4, 9, 30), End: at(5, 0, 0)}, time.UTC,
			"64 visitors from news.example.com on Mar 4, usually about 1 a day",
		},
		{
			"days in a month", "social.example.com", 520, 2, coreannotations.Span{Start: at(4, 8, 0), End: at(9, 20, 0)}, time.UTC,
			"520 visitors from social.example.com, Mar 4 to 9, usually about 2 a day",
		},
		{
			"days across months", "social.example.com", 520, 2,
			coreannotations.Span{Start: at(30, 8, 0), End: time.Date(2026, 4, 2, 20, 0, 0, 0, time.UTC)}, time.UTC,
			"520 visitors from social.example.com, Mar 30 to Apr 2, usually about 2 a day",
		},
		{
			"the zone's day", "news.example.com", 20, 0, coreannotations.Span{Start: at(3, 19, 0), End: at(3, 20, 0)}, kolkata,
			"20 visitors from news.example.com on Mar 4, usually none",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := sourceText(sourceDetails(c.domain, c.visitors, c.usual), c.span, c.loc); got != c.want {
				t.Errorf("sourceText = %q, want %q", got, c.want)
			}
		})
	}
}

func TestUsually(t *testing.T) {
	for _, c := range []struct {
		perDay float64
		want   string
	}{
		{0, "usually none"},
		{0.4, "usually under 1 a day"},
		{0.5, "usually about 1 a day"},
		{1.2, "usually about 1 a day"},
		{2.5, "usually about 3 a day"},
		{10, "usually about 10 a day"},
	} {
		if got := usually(c.perDay); got != c.want {
			t.Errorf("usually(%v) = %q, want %q", c.perDay, got, c.want)
		}
	}
}

func TestSourceTextCutsALongDomain(t *testing.T) {
	text := sourceText(sourceDetails(longDomain, 20, 0), coreannotations.Span{Start: at(4, 8, 0), End: at(4, 9, 0)}, time.UTC)
	if !strings.Contains(text, longDomain[:100]) || strings.Contains(text, longDomain[:101]) {
		t.Errorf("sourceText = %q, want the domain's first 100 characters and not its 101st", text)
	}
}

func gapDetails(usual, first, second, visitors int64) *annotationsv1.TrafficGapDetails {
	return annotationsv1.TrafficGapDetails_builder{
		UsualDailyVisitorCount:   proto.Int64(usual),
		FirstWindowVisitorCount:  proto.Int64(first),
		SecondWindowVisitorCount: proto.Int64(second),
		VisitorCount:             proto.Int64(visitors),
	}.Build()
}

func TestGapText(t *testing.T) {
	kolkata := mustLoad(t, "Asia/Kolkata")
	sixDays := coreannotations.Span{Start: at(4, 12, 0), End: at(10, 12, 0)}
	for _, c := range []struct {
		name    string
		details *annotationsv1.TrafficGapDetails
		span    coreannotations.Span
		loc     *time.Location
		want    string
	}{
		{
			"two days", gapDetails(170, 6, 1, 7), coreannotations.Span{Start: at(4, 12, 0), End: at(6, 12, 0)}, time.UTC,
			"Visitors fell to 6 and 1 in two days from Mar 4, usually about 170 a day. Tracking may have stopped.",
		},
		{
			"the zone's day", gapDetails(170, 6, 1, 7), coreannotations.Span{Start: at(4, 20, 0), End: at(6, 20, 0)}, kolkata,
			"Visitors fell to 6 and 1 in two days from Mar 5, usually about 170 a day. Tracking may have stopped.",
		},
		{
			"an hour past two days", gapDetails(100, 3, 3, 6), coreannotations.Span{Start: at(12, 12, 0), End: at(14, 13, 0)}, time.UTC,
			"Visitors far below usual from Mar 12 to 14, about 3 a day, usually about 100. Tracking may have stopped.",
		},
		{
			"extended", gapDetails(170, 6, 1, 12), sixDays, time.UTC,
			"Visitors far below usual from Mar 4 to 10, about 2 a day, usually about 170. Tracking may have stopped.",
		},
		{
			"rounded half up", gapDetails(170, 6, 1, 15), sixDays, time.UTC,
			"Visitors far below usual from Mar 4 to 10, about 3 a day, usually about 170. Tracking may have stopped.",
		},
		{
			"no visitors", gapDetails(170, 0, 0, 0), sixDays, time.UTC,
			"Visitors far below usual from Mar 4 to 10, no visitors, usually about 170. Tracking may have stopped.",
		},
		{
			"under one a day", gapDetails(170, 1, 1, 3), sixDays, time.UTC,
			"Visitors far below usual from Mar 4 to 10, under 1 a day, usually about 170. Tracking may have stopped.",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := gapText(c.details, c.span, c.loc); got != c.want {
				t.Errorf("gapText = %q, want %q", got, c.want)
			}
		})
	}
}
