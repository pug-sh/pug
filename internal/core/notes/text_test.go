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
