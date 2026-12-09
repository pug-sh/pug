package insights

import (
	"testing"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// "" and "UTC" name UTC, so their buckets never follow the ClickHouse server's zone.
func TestBucketExpr_UTCNamesUTC(t *testing.T) {
	for _, tz := range []string{"", "UTC"} {
		got, err := bucketExpr(insightsv1.Granularity_GRANULARITY_DAY, "occur_time", tz)
		if err != nil {
			t.Fatalf("bucketExpr(%q) error: %v", tz, err)
		}
		want := "toDateTime(toStartOfDay(toTimeZone(occur_time, 'UTC')), 'UTC')"
		if got != want {
			t.Errorf("bucketExpr(%q) = %q, want %q", tz, got, want)
		}
	}
}

func TestBucketExpr_NonUTCWrapsInToTimeZone(t *testing.T) {
	got, err := bucketExpr(insightsv1.Granularity_GRANULARITY_DAY, "occur_time", "Asia/Kolkata")
	if err != nil {
		t.Fatalf("bucketExpr error: %v", err)
	}
	want := "toDateTime(toStartOfDay(toTimeZone(occur_time, 'Asia/Kolkata')), 'Asia/Kolkata')"
	if got != want {
		t.Errorf("bucketExpr = %q, want %q", got, want)
	}
}

// Every granularity takes one template, truncated in-zone then cast to a DateTime there,
// since week and month truncate to a Date.
func TestBucketExpr_NonUTCWrapsEveryGranularity(t *testing.T) {
	cases := []struct {
		gran insightsv1.Granularity
		fn   string
	}{
		{insightsv1.Granularity_GRANULARITY_MINUTE, "toStartOfMinute"},
		{insightsv1.Granularity_GRANULARITY_HOUR, "toStartOfHour"},
		{insightsv1.Granularity_GRANULARITY_DAY, "toStartOfDay"},
		{insightsv1.Granularity_GRANULARITY_WEEK, "toStartOfWeek"},
		{insightsv1.Granularity_GRANULARITY_MONTH, "toStartOfMonth"},
	}
	for _, c := range cases {
		got, err := bucketExpr(c.gran, "occur_time", "Asia/Kolkata")
		if err != nil {
			t.Fatalf("bucketExpr(%v) error: %v", c.gran, err)
		}
		want := "toDateTime(" + c.fn + "(toTimeZone(occur_time, 'Asia/Kolkata')), 'Asia/Kolkata')"
		if got != want {
			t.Errorf("bucketExpr(%v) = %q, want %q", c.gran, got, want)
		}
	}
}

func TestUTCBucketing(t *testing.T) {
	if !utcBucketing("") || !utcBucketing("UTC") {
		t.Error("utcBucketing should be true for \"\" and \"UTC\"")
	}
	for _, tz := range []string{"Asia/Kolkata", tzx.StoredUTC} {
		if utcBucketing(tz) {
			t.Errorf("utcBucketing(%s) = true, want false", tz)
		}
	}
}
